package agent

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

// LocalModelHints is for the local interactive wizard only. It is deliberately
// not a list of entitlements. Never send these hints to group members, execute
// providers, expand variables or copy CLI credentials into gateway settings.
func LocalModelHints(cfg config.AgentsConfig, name string) ([]string, string) {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return nil, ""
	}
	var hints []string
	var effort string
	add := func(s string) {
		if s == "" || len(hints) >= 8 || config.ValidateModel(name, s, "") != nil ||
			wecom.RedactSecrets(s) != s || slices.Contains(hints, s) {
			return
		}
		hints = append(hints, s)
	}
	switch name {
	case "codex":
		dir := cfg.Codex.CodexHome
		if dir == "" {
			dir = filepath.Join(home, ".codex")
		}
		if raw := readModelFile(filepath.Join(dir, "config.toml")); raw != nil {
			add(codexRootSetting(raw, "model"))
			effort = codexRootSetting(raw, "model_reasoning_effort")
		}
		if alt := os.Getenv("CODEX_HOME"); cfg.Codex.CodexHome == "" && filepath.IsAbs(alt) && alt != dir {
			add(codexRootSetting(readModelFile(filepath.Join(alt, "config.toml")), "model"))
		}
	case "claude":
		read := func(dir string) {
			var settings struct {
				Model       string
				EffortLevel string
				Env         struct {
					Model  string `json:"ANTHROPIC_MODEL"`
					Sonnet string `json:"ANTHROPIC_DEFAULT_SONNET_MODEL"`
					Opus   string `json:"ANTHROPIC_DEFAULT_OPUS_MODEL"`
					Haiku  string `json:"ANTHROPIC_DEFAULT_HAIKU_MODEL"`
					Fable  string `json:"ANTHROPIC_DEFAULT_FABLE_MODEL"`
				}
			}
			if json.Unmarshal(readModelFile(filepath.Join(dir, "settings.json")), &settings) == nil {
				if effort == "" {
					effort = settings.EffortLevel
				}
				add(settings.Model)
				add(settings.Env.Model)
				add(settings.Env.Sonnet)
				add(settings.Env.Opus)
				add(settings.Env.Haiku)
				add(settings.Env.Fable)
			}
		}
		dir := filepath.Join(home, ".claude")
		read(dir)
		if alt := os.Getenv("CLAUDE_CONFIG_DIR"); filepath.IsAbs(alt) && alt != dir {
			read(alt)
		}
	case "opencode":
		dir := os.Getenv("XDG_CONFIG_HOME")
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(home, ".config")
		}
		var settings struct {
			Model    string
			Provider map[string]struct{ Models map[string]json.RawMessage }
		}
		if json.Unmarshal(readModelFile(filepath.Join(dir, "opencode", "opencode.json")), &settings) == nil {
			add(settings.Model)
			var ids []string
			for provider, entry := range settings.Provider {
				for model, raw := range entry.Models {
					if len(provider)+len(model) > 159 || provider == "" || model == "" {
						continue
					}
					id := provider + "/" + model
					ids = append(ids, id)
					var variants struct {
						Variants map[string]struct{ Disabled bool }
					}
					if json.Unmarshal(raw, &variants) == nil {
						for key, variant := range variants.Variants {
							if !variant.Disabled && len(id)+len(key) < 160 {
								ids = append(ids, id+"#"+key)
							}
						}
					}
				}
			}
			slices.Sort(ids)
			for _, id := range ids {
				add(id)
			}
		}
	}
	if !slices.Contains(config.EffortLevels(name), effort) {
		effort = ""
	}
	return hints, effort
}

const maxModelFile = 1 << 20

// HasClaudeModelSettings only reports whether the existing scoped adapter
// can use the user's settings. The caller must still obtain explicit opt-in.
func HasClaudeModelSettings() bool {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) || !modelFile(filepath.Join(home, ".claude", "settings.json")) {
		return false
	}
	_, err = readSafeClaudeModelEnv(home, false)
	return err == nil
}

func modelFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() <= maxModelFile
}

func readModelFile(path string) []byte {
	if !modelFile(path) {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxModelFile+1))
	if err != nil || len(raw) > maxModelFile {
		return nil
	}
	return raw
}
