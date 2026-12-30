package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

// Selection contains only explicit group overrides. Empty fields follow the
// current bot/adapter configuration, including after a reload.
type Selection struct {
	Agent, Model, Effort string
}

func (e *Engine) ParseSelection(text string) (Selection, error) {
	return e.ParseSelectionFor(text, Selection{})
}

// ParseSelectionFor preserves omitted fields when reselecting the same
// adapter. Explicit default clears an override. Never copy model IDs or
// reasoning levels from one provider to another.
func (e *Engine) ParseSelectionFor(text string, prior Selection) (Selection, error) {
	fields := strings.Fields(text)
	reset := func(s string) bool { return strings.EqualFold(s, "default") || s == "默认" }
	if len(fields) == 1 && reset(fields[0]) {
		return Selection{}, nil
	}
	if len(fields) < 1 || len(fields) > 3 || reset(fields[0]) {
		return Selection{}, errors.New("用法 /agent <agent> [model] [effort]，恢复默认请用 /agent default")
	}
	adapter, err := e.Get(strings.ToLower(fields[0]))
	if err != nil {
		return Selection{}, errors.New("未识别引擎，请发 /agent list 查看本机可用引擎")
	}
	s := Selection{Agent: adapter.Name()}
	if len(fields) >= 2 && (strings.EqualFold(fields[1], "list") || strings.EqualFold(fields[1], "help")) {
		return Selection{}, fmt.Errorf("查询请发 /agent list 或 /model。未切换 %s。要使用同名模型，请先核对引擎，再发 /model set %s", s.Agent, fields[1])
	}
	if s.Agent == prior.Agent {
		if len(fields) < 2 {
			s.Model = prior.Model
		}
		if len(fields) < 3 {
			s.Effort = prior.Effort
		}
	}
	if len(fields) == 2 && slices.Contains(config.EffortLevels(s.Agent), strings.ToLower(fields[1])) {
		return Selection{}, fmt.Errorf("第二项是模型名。如需只改当前引擎的强度，请发 `/effort %s`。切换引擎并指定强度请发 `/agent %s default %s`。如需同名模型请明确填写第三项 default", strings.ToLower(fields[1]), s.Agent, strings.ToLower(fields[1]))
	}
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
	for _, path := range providerCredentialPaths(cfg) {
		collectJSONSecrets(path, add)
	}
	return values
}

// providerCredentialPaths includes the host defaults used by scoped profiles
// as well as the inherited and overridden homes used by native CLIs.
func providerCredentialPaths(cfg config.AgentsConfig) []string {
	var paths []string
	seen := make(map[string]bool)
	add := func(home string, names ...string) {
		if strings.TrimSpace(home) == "" {
			return
		}
		for _, name := range names {
			path := filepath.Join(home, name)
			key := normalizePathForCompare(path)
			if !seen[key] {
				seen[key] = true
				paths = append(paths, path)
			}
		}
	}
	claude := func(home string) { add(home, "settings.json", ".credentials.json") }
	codex := func(home string) { add(home, "auth.json") }
	openCode := func(data string) { add(data, filepath.Join("opencode", "auth.json")) }
	if user, err := os.UserHomeDir(); err == nil && user != "" {
		claude(filepath.Join(user, ".claude"))
		codex(filepath.Join(user, ".codex"))
		openCode(filepath.Join(user, ".local", "share"))
	}
	claude(os.Getenv("CLAUDE_CONFIG_DIR"))
	codex(os.Getenv("CODEX_HOME"))
	openCode(os.Getenv("XDG_DATA_HOME"))
	codex(cfg.Codex.CodexHome)
	for name, home := range cfg.Claude.Env {
		if envKeyNorm(name) == "CLAUDE_CONFIG_DIR" {
			claude(home)
		}
	}
	for name, home := range cfg.Codex.Env {
		if envKeyNorm(name) == "CODEX_HOME" {
			codex(home)
		}
	}
	for name, home := range cfg.OpenCode.Env {
		if envKeyNorm(name) == "XDG_DATA_HOME" {
			openCode(home)
		}
	}
	return paths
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
	if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() || st.Size() > maxCredentialBytes {
		return
	}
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
	openCodeAuth := filepath.Base(path) == "auth.json" && filepath.Base(filepath.Dir(path)) == "opencode"
	var walk func(v any, depth int)
	walk = func(v any, depth int) {
		if depth > 8 {
			return
		}
		switch node := v.(type) {
		case map[string]any:
			for k, child := range node {
				if s, ok := child.(string); ok {
					if openCodeAuth && (k == "key" || k == "access" || k == "refresh") {
						add("token", s)
						continue
					}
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
