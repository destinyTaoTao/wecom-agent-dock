package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"gopkg.in/yaml.v3"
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
	effective := e.ResolveProfile(s.Agent, s.Model, s.Effort)
	if err := config.ValidateModel(s.Agent, effective.Model, effective.Effort); err != nil {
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
	if a := configuredAdapter(cfg, name); a != nil {
		return a.ResolveProfile(model, effort)
	}
	return Profile{Model: model, Effort: effort, AdminMode: "本机原生配置"}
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
func ExecutionPolicy(cfg config.AgentsConfig, name string, scoped bool) any {
	// Only scoped Claude turns load skills from the Codex home.
	if !scoped && config.NormalizeAgent(name) == "claude" {
		cfg.Codex.CodexHome = ""
	}
	if a := configuredAdapter(cfg, name); a != nil {
		return a.ExecutionPolicy()
	}
	return nil
}

// ProviderSecrets is used only to construct a reply redactor, never logged.
// Native tools can inherit credentials unknown to the gateway MCP catalog.
// Do not remove or rewrite these variables in the CLI's environment.
func ProviderSecrets(cfg config.AgentsConfig) []string {
	user, _ := os.UserHomeDir()
	adapters := builtinAdapters(cfg)
	var values []string
	add := func(key, value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		if strings.EqualFold(key, "Authorization") {
			// MCP tools may echo the bare credential without the HTTP scheme.
			if parts := strings.Fields(value); len(parts) == 2 && (strings.EqualFold(parts[0], "Bearer") || strings.EqualFold(parts[0], "Basic")) {
				value = parts[1]
			}
			values = append(values, value)
		} else if isSecretKeyName(key) {
			values = append(values, value)
		}
	}
	for _, entry := range os.Environ() {
		if key, value, ok := strings.Cut(entry, "="); ok {
			add(key, value)
		}
	}
	var paths []string
	seenPaths := make(map[string]bool)
	for _, a := range adapters {
		spec := a.CredentialSpec(nil, user)
		for key, value := range spec.Env {
			add(key, value)
		}
		for _, path := range spec.SecretFiles {
			if filepath.IsAbs(path) {
				add("secret", string(readModelFile(path)))
			}
		}
		for _, p := range spec.Paths {
			norm := normalizePathForCompare(p)
			if norm != "" && !seenPaths[norm] {
				seenPaths[norm] = true
				paths = append(paths, p)
			}
		}
	}
	for _, path := range paths {
		collectProviderSecrets(path, add)
	}
	return values
}

func appendCredentialFiles(dst []string, home string, names ...string) []string {
	if strings.TrimSpace(home) == "" {
		return dst
	}
	for _, name := range names {
		dst = append(dst, filepath.Join(home, name))
	}
	return dst
}

func isSecretKeyName(key string) bool {
	upper := strings.ReplaceAll(strings.ToUpper(strings.TrimSpace(key)), "-", "_")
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
		"ACCESSTOKEN", "REFRESHTOKEN", "IDTOKEN", "OAUTHTOKEN", "SESSIONTOKEN", "JWTTOKEN",
		"APIKEY", "SECRETKEY", "CLIENTSECRET", "PRIVATEKEY", "ACCESSKEY",
	} {
		if strings.HasSuffix(upper, suffix) {
			return true
		}
	}
	return false
}

func collectProviderSecrets(path string, add func(key, value string)) {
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
	providerAuth := filepath.Base(path) == "auth.json"
	if filepath.Base(path) == ".credentials.yaml" {
		// DSH refs are secret values even when the aliases are arbitrary.
		var doc struct {
			Refs    map[string]string
			Records map[string]any
		}
		if yaml.Unmarshal(raw, &doc) != nil {
			return
		}
		for _, value := range doc.Refs {
			add("token", value)
		}
		root, providerAuth = doc.Records, true
	} else if json.Unmarshal(bytes.TrimPrefix(raw, []byte("\ufeff")), &root) != nil {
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
					if providerAuth && (k == "key" || k == "access" || k == "refresh") {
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
