package bot

import (
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

// Match known credentials even if an agent echoed a bare value without a label.
// A reload can leave the old identity connected until the next process restart.
func credentialFilter(cfg *config.Config, live map[string]botRuntimeConfig) *replyCredentials {
	f := &replyCredentials{known: make(map[string]time.Time), readSecrets: agent.ProviderSecrets}
	f.configure(cfg, live)
	return f
}

// The CLI can refresh its own login during a turn. Keep superseded values
// until work using them has drained. Do not keep credential history on disk.
type replyCredentials struct {
	mu          sync.Mutex
	sources     *credentialSources
	known       map[string]time.Time // zero for current values, expiry for old ones
	replacer    *strings.Replacer
	readSecrets func(config.AgentsConfig) []string
}

type credentialSources struct {
	agents config.AgentsConfig
	static []string
	keep   time.Duration
}

func (f *replyCredentials) configure(cfg *config.Config, live map[string]botRuntimeConfig) {
	var values []string
	next := &credentialSources{keep: 30 * time.Minute}
	if cfg != nil {
		next.agents = cfg.Agents
		// A queued question can still echo an old value after /long or a
		// longer configured turn. Include the proactive delivery window.
		run := max(config.LongTurnTimeoutSec, cfg.Concurrency.TurnTimeoutSeconds)
		seconds := int64(cfg.Concurrency.QueueTimeoutSeconds) + int64(run) + 180
		next.keep = time.Duration(min(seconds, config.MaxTimeoutSec)) * time.Second
		for _, bc := range cfg.Bots {
			values = append(values, bc.BotID, bc.BotSecret)
		}
		for _, key := range cfg.ReadOnlyMCPBearerEnvVars() {
			values = append(values, os.Getenv(key))
		}
	}
	for _, rt := range live {
		values = append(values, rt.botID, rt.botSecret)
	}
	next.static = values
	secrets := f.readSecrets(next.agents)
	f.mu.Lock()
	defer f.mu.Unlock()
	keep := next.keep
	if f.sources != nil {
		keep = max(keep, f.sources.keep)
	}
	f.sources = next
	f.refreshLocked(secrets, keep)
}

func (f *replyCredentials) rememberLocked(values []string, expiry time.Time) {
	for _, value := range values {
		// Very short strings (e.g. test fixtures) must not corrupt ordinary words.
		// Labeled credentials are redacted independently of length by ReplyText.
		if len(value) < 8 {
			continue
		}
		previous, known := f.known[value]
		if !known {
			f.replacer = nil
		}
		// A superseded scan must never retire a current credential.
		if !known || expiry.IsZero() || (!previous.IsZero() && previous.Before(expiry)) {
			f.known[value] = expiry
		}
	}
}

func (f *replyCredentials) refreshLocked(secrets []string, keep time.Duration) {
	now := time.Now()
	for value, expiry := range f.known {
		if expiry.IsZero() {
			f.known[value] = now.Add(keep)
		}
	}
	f.rememberLocked(append(secrets, f.sources.static...), time.Time{})
	for value, expiry := range f.known {
		if !expiry.IsZero() && !now.Before(expiry) {
			delete(f.known, value)
			f.replacer = nil
		}
	}
	if f.replacer != nil {
		return
	}
	values := make([]string, 0, len(f.known))
	for value := range f.known {
		values = append(values, value)
	}
	slices.SortFunc(values, func(a, b string) int { return len(b) - len(a) })
	var pairs []string
	for _, value := range values {
		pairs = append(pairs, value, "[REDACTED]")
	}
	f.replacer = strings.NewReplacer(pairs...)
}

// A snapshot is for adjacent fields of one record. Never carry it across
// a preview, delivery, database operation or subsequent output.
type replySnapshot struct{ credentials *strings.Replacer }

func (f *replyCredentials) snapshot() replySnapshot {
	if f == nil {
		return replySnapshot{}
	}
	// Even an in-place rewrite may preserve file size and modification time.
	// Read bounded files outside the lock. Never publish a stale scan across
	// a configuration change or rebuild the matcher on every preview.
	for {
		f.mu.Lock()
		sources := f.sources
		f.mu.Unlock()
		secrets := f.readSecrets(sources.agents)
		f.mu.Lock()
		if sources != f.sources {
			// A token rotated just before reload may only appear in this
			// scan. Keep it as history, then scan the current sources.
			f.rememberLocked(secrets, time.Now().Add(max(sources.keep, f.sources.keep)))
			f.mu.Unlock()
			continue
		}
		f.refreshLocked(secrets, sources.keep)
		filter := f.replacer
		f.mu.Unlock()
		return replySnapshot{credentials: filter}
	}
}

func (s replySnapshot) text(text string, original bool) string {
	if s.credentials != nil {
		text = s.credentials.Replace(text)
	}
	return wecom.ReplyText(text, original)
}

func (b *Bot) replyText(text string, original bool) string {
	if text == "" {
		return ""
	}
	return b.credentialFilter.snapshot().text(text, original)
}

func (b *Bot) redactResultMetadata(audit *store.AuditLog, res *agent.TurnResult) {
	if len(res.Tools) == 0 && res.Model == "" {
		return
	}
	batch := b.credentialFilter.snapshot()
	for _, tool := range res.Tools {
		audit.Details.Tools = append(audit.Details.Tools, batch.text(tool, false))
	}
	if res.Model != "" {
		audit.Model = batch.text(res.Model, false)
	}
}

// The last delta may end halfway through a phone number, email or bare
// credential. Only publish completed sentences/lines of the redacted text.
// Stage updates remain live even for single-line answers.
func completedPreview(s string) string {
	i := strings.LastIndexAny(s, "。！？\r\n")
	if i < 0 {
		return ""
	}
	_, size := utf8.DecodeRuneInString(s[i:])
	return strings.TrimSpace(s[:i+size])
}
