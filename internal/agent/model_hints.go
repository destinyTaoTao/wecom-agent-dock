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

type ModelHints struct {
	Models               []string
	Sources              map[string]string
	Effort, EffortSource string
}

// LocalModelHints is for the local interactive wizard only. It is deliberately
// not a list of entitlements. Never send these hints to group members, execute
// providers, expand variables or copy CLI credentials into gateway settings.
func LocalModelHints(cfg *config.Config, name string) ModelHints {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return ModelHints{}
	}
	hints := ModelHints{Sources: make(map[string]string)}
	var source string
	add := func(s string) {
		if s == "" || len(hints.Models) >= 8 || config.ValidateModel(name, s, "") != nil ||
			wecom.RedactSecrets(s) != s || hints.Sources[s] != "" {
			return
		}
		hints.Models = append(hints.Models, s)
		hints.Sources[s] = source
	}
	// Restricted profiles use the standard directory for login. Native
	// profiles inherit the CLI-specific environment, including gateway
	// overrides. Never infer effort from a different (fallback) source.
	type location struct{ dir, label string }
	locations := func(base, key string, env map[string]string) []location {
		normal := location{filepath.Join(home, base), "~/" + base}
		alt := location{os.Getenv(key), key}
		for k, path := range env {
			if envKeyNorm(k) == key {
				alt = location{path, "agents." + name + ".env." + key}
			}
		}
		if !filepath.IsAbs(alt.dir) || normalizePathForCompare(alt.dir) == normalizePathForCompare(normal.dir) {
			return []location{normal}
		}
		if cfg.NativeGroupMode() != "" {
			return []location{alt, normal}
		}
		return []location{normal, alt}
	}
	switch name {
	case "codex":
		dirs := locations(".codex", "CODEX_HOME", cfg.Agents.Codex.Env)
		if dir := cfg.Agents.Codex.CodexHome; dir != "" {
			dirs = []location{{dir, "agents.codex.codex_home"}}
		}
		for i, loc := range dirs {
			if !filepath.IsAbs(loc.dir) {
				continue
			}
			source = loc.label + "/config.toml"
			raw := readModelFile(filepath.Join(loc.dir, "config.toml"))
			if i == 0 {
				hints.Effort, hints.EffortSource = codexRootSetting(raw, "model_reasoning_effort"), source
			} else {
				source += "（仅供参考）"
			}
			add(codexRootSetting(raw, "model"))
		}
	case "claude":
		for i, loc := range locations(".claude", "CLAUDE_CONFIG_DIR", cfg.Agents.Claude.Env) {
			source = loc.label + "/settings.json"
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
			if json.Unmarshal(readModelFile(filepath.Join(loc.dir, "settings.json")), &settings) == nil {
				if i == 0 {
					hints.Effort, hints.EffortSource = settings.EffortLevel, source
				} else {
					source += "（仅供参考）"
				}
				add(settings.Model)
				add(settings.Env.Model)
				add(settings.Env.Sonnet)
				add(settings.Env.Opus)
				add(settings.Env.Haiku)
				add(settings.Env.Fable)
			}
		}
	case "pi":
		for _, loc := range locations(".pi/agent", "PI_CODING_AGENT_DIR", cfg.Agents.Pi.Env) {
			source = loc.label + "/models.json"
			var catalog struct {
				Providers map[string]struct{ Models []struct{ ID string } }
			}
			if json.Unmarshal(readModelFile(filepath.Join(loc.dir, "models.json")), &catalog) == nil {
				var ids []string
				for provider, p := range catalog.Providers {
					for _, m := range p.Models {
						if m.ID != "" {
							ids = append(ids, provider+"/"+m.ID)
						}
					}
				}
				slices.Sort(ids)
				for _, id := range ids {
					add(id)
				}
			}
		}
	case "workbuddy":
		source = "~/.codebuddy/models.json"
		var catalog struct{ Models []struct{ ID string } }
		if json.Unmarshal(readModelFile(filepath.Join(home, ".codebuddy", "models.json")), &catalog) == nil {
			for _, m := range catalog.Models {
				add(m.ID)
			}
		}
	case "opencode":
		dir := os.Getenv("XDG_CONFIG_HOME")
		source = "XDG_CONFIG_HOME/opencode/opencode.json"
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(home, ".config")
			source = "~/.config/opencode/opencode.json"
		}
		type catalog map[string]struct{ Models map[string]json.RawMessage }
		var settings struct {
			Model               string
			Provider, Providers catalog
		}
		if json.Unmarshal(readModelFile(filepath.Join(dir, "opencode", "opencode.json")), &settings) == nil {
			add(settings.Model)
			var ids []string
			for _, providers := range []catalog{settings.Provider, settings.Providers} {
				for provider, entry := range providers {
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
			}
			slices.Sort(ids)
			for _, id := range ids {
				add(id)
			}
		}
	}
	if !slices.Contains(config.EffortLevels(name), hints.Effort) {
		hints.Effort, hints.EffortSource = "", ""
	}
	return hints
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
