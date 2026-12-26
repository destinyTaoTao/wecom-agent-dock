package bot

import (
	"os"
	"slices"
	"strings"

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
	for _, key := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "OPENAI_API_KEY"} {
		values = append(values, os.Getenv(key))
		if cfg != nil {
			values = append(values,
				cfg.Agents.Claude.Env[key],
				cfg.Agents.Codex.Env[key],
				cfg.Agents.OpenCode.Env[key],
			)
		}
	}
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
