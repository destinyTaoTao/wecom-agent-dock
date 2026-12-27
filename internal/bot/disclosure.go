package bot

import (
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

// Match known credentials even if an agent echoed a bare value without a label.
// A reload can leave the old identity connected until the next process restart.
func credentialFilter(cfg *config.Config, live map[string]botRuntimeConfig) *strings.Replacer {
	var values []string
	if cfg != nil {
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
	var agents config.AgentsConfig
	if cfg != nil {
		agents = cfg.Agents
	}
	values = append(values, agent.ProviderSecrets(agents)...)
	slices.SortFunc(values, func(a, b string) int { return len(b) - len(a) })
	seen := make(map[string]struct{}, len(values))
	var pairs []string
	for _, value := range values {
		// Very short strings (e.g. test fixtures) must not corrupt ordinary words.
		// Labeled credentials are redacted independently of length by ReplyText.
		if len(value) < 8 {
			continue
		}
		if _, dup := seen[value]; dup {
			continue
		}
		seen[value] = struct{}{}
		pairs = append(pairs, value, "[REDACTED]")
	}
	return strings.NewReplacer(pairs...)
}

func (b *Bot) replyText(text string, original bool) string {
	b.cfgMu.RLock()
	filter := b.credentialFilter
	b.cfgMu.RUnlock()
	if filter != nil {
		text = filter.Replace(text)
	}
	return wecom.ReplyText(text, original)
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
