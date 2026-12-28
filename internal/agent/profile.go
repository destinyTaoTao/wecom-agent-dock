package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

// Selection contains only explicit group overrides. Empty fields follow the
// current bot/adapter configuration, including after a reload.
type Selection struct {
	Agent, Model, Effort string
}

func (e *Engine) ParseSelection(text string) (Selection, error) {
	fields := strings.Fields(text)
	reset := func(s string) bool { return strings.EqualFold(s, "default") || s == "默认" }
	if len(fields) == 1 && reset(fields[0]) {
		return Selection{}, nil
	}
	if len(fields) < 1 || len(fields) > 3 || reset(fields[0]) {
		return Selection{}, errors.New("用法 /agent <引擎> [模型] [推理强度]，恢复默认请用 /agent default")
	}
	adapter, err := e.Get(strings.ToLower(fields[0]))
	if err != nil {
		return Selection{}, err
	}
	s := Selection{Agent: adapter.Name()}
	if len(fields) >= 2 && !reset(fields[1]) {
		s.Model = fields[1]
	}
	if len(fields) == 3 && !reset(fields[2]) {
		s.Effort = strings.ToLower(fields[2])
	}
	if err := config.ValidateModel(s.Agent, s.Model, s.Effort); err != nil {
		return Selection{}, err
	}
	return s, nil
}

type Profile struct {
	Model, Effort, Variant string
	AdminMode              string
	InjectReadOnlyMCP      bool
}

func override(value, fallback string) string {
	if s := strings.TrimSpace(value); s != "" {
		return s
	}
	return strings.TrimSpace(fallback)
}

// ResolveProfile is shared by status, session invalidation and dispatch.
func ResolveProfile(cfg config.AgentsConfig, name, model, effort string) Profile {
	p := Profile{Model: model, Effort: effort, AdminMode: "本机原生配置"}
	switch name {
	case "codex":
		p.Model = override(model, cfg.Codex.Model)
		p.Effort = override(effort, cfg.Codex.Effort)
		mode := override(cfg.Codex.SandboxMode, "read-only")
		p.AdminMode = fmt.Sprintf("`%s` · 本机原生 MCP", mode)
	case "claude":
		p.Model = override(model, cfg.Claude.Model)
		p.Effort = override(effort, cfg.Claude.Effort)
		p.InjectReadOnlyMCP = cfg.Claude.AdminInjectReadOnlyMCP
		mode := override(cfg.Claude.PermissionMode, "dontAsk")
		p.AdminMode = fmt.Sprintf("`%s` · 本机原生 MCP", mode)
		if p.InjectReadOnlyMCP {
			p.AdminMode += " + 附加 read_only_mcp"
		}
	case "opencode":
		p.Model = override(model, cfg.OpenCode.Model)
		p.Variant = cfg.OpenCode.AgentName
	}
	return p
}

func (p Profile) Label() string {
	label := override(p.Model, "默认")
	for _, value := range []string{p.Effort, p.Variant} {
		if value != "" {
			label += " · " + value
		}
	}
	return label
}

// ExecutionPolicy returns the CLI settings that may change the effective data
// access of a turn. Use only for in-memory comparisons or hashing, never log it.
func ExecutionPolicy(cfg config.AgentsConfig, name string) any {
	switch name {
	case "codex":
		c := cfg.Codex
		c.Model, c.Effort = "", ""
		return c
	case "claude":
		c := cfg.Claude
		c.Model, c.Effort = "", ""
		return c
	case "opencode":
		c := cfg.OpenCode
		c.Model = ""
		return c
	default:
		return nil
	}
}

// ProviderSecrets is used only to construct a reply redactor, never logged.
// Native tools can inherit credentials unknown to the gateway MCP catalog.
// Do not remove or rewrite these variables in the CLI's environment.
func ProviderSecrets(cfg config.AgentsConfig) []string {
	envs := []map[string]string{cfg.Codex.Env, cfg.Claude.Env, cfg.OpenCode.Env}
	var values []string
	add := func(key, value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		if isSecretKeyName(key) {
			values = append(values, value)
		}
	}
	for _, entry := range os.Environ() {
		if key, value, ok := strings.Cut(entry, "="); ok {
			add(key, value)
		}
	}
	for _, env := range envs {
		for key, value := range env {
			add(key, value)
		}
	}
	user, err := os.UserHomeDir()
	if err == nil && strings.TrimSpace(user) != "" {
		// Always read host Claude settings/credentials regardless of UseModelSettings,
		// since native/native-full and admin turns inherit the host CLI config directly.
		collectJSONSecrets(filepath.Join(user, ".claude", "settings.json"), add)
		collectJSONSecrets(filepath.Join(user, ".claude", ".credentials.json"), add)
	}
	seenCodexHomes := make(map[string]bool)
	for _, home := range []string{cfg.Codex.CodexHome, os.Getenv("CODEX_HOME"), filepath.Join(user, ".codex")} {
		home = strings.TrimSpace(home)
		if home == "" || (user == "" && home == ".codex") {
			continue
		}
		norm := normalizePathForCompare(home)
		if seenCodexHomes[norm] {
			continue
		}
		seenCodexHomes[norm] = true
		collectJSONSecrets(filepath.Join(home, "auth.json"), add)
	}
	return values
}

func isSecretKeyName(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if upper == "" || upper == "PWD" || upper == "OLDPWD" {
		return false
	}
	name := "_" + upper
	for _, suffix := range []string{
		"_TOKEN", "_API_KEY", "_APIKEY", "_SECRET", "_PASSWORD", "_PASSWD",
		"_PASS", "_PWD", "_PRIVATE_KEY", "_ACCESS_KEY", "_COOKIE", "_BEARER",
	} {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	// Handle camelCase JSON credential keys such as accessToken, refreshToken, apiKey, clientSecret.
	for _, suffix := range []string{
		"ACCESSTOKEN", "REFRESHTOKEN", "IDTOKEN", "OAUTHTOKEN", "SESSIONTOKEN",
		"APIKEY", "SECRETKEY", "CLIENTSECRET", "PRIVATEKEY", "ACCESSKEY",
	} {
		if strings.HasSuffix(upper, suffix) {
			return true
		}
	}
	return false
}

func collectJSONSecrets(path string, add func(key, value string)) {
	const maxCredentialBytes = 1 << 20
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxCredentialBytes+1))
	if err != nil || len(raw) == 0 || len(raw) > maxCredentialBytes {
		return
	}
	var root any
	if json.Unmarshal(raw, &root) != nil {
		return
	}
	var walk func(v any, depth int)
	walk = func(v any, depth int) {
		if depth > 8 {
			return
		}
		switch node := v.(type) {
		case map[string]any:
			for k, child := range node {
				if s, ok := child.(string); ok {
					add(k, s)
				} else {
					walk(child, depth+1)
				}
			}
		case []any:
			for _, item := range node {
				walk(item, depth+1)
			}
		}
	}
	walk(root, 0)
}
