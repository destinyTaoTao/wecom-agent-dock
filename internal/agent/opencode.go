package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/manageddir"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

type OpenCodeAdapter struct {
	mu  sync.RWMutex
	cfg config.OpenCodeConfig
}

func NewOpenCodeAdapter(cfg config.OpenCodeConfig) *OpenCodeAdapter {
	return &OpenCodeAdapter{cfg: cfg}
}

func (a *OpenCodeAdapter) getConfig() config.OpenCodeConfig {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.cfg
}

func (a *OpenCodeAdapter) ApplyConfig(cfg config.AgentsConfig) { a.UpdateConfig(cfg.OpenCode) }

func (a *OpenCodeAdapter) snapshotForTurn() Adapter { return NewOpenCodeAdapter(a.getConfig()) }

func (a *OpenCodeAdapter) UpdateConfig(cfg config.OpenCodeConfig) {
	a.mu.Lock()
	a.cfg = cfg
	a.mu.Unlock()
}

func (a *OpenCodeAdapter) Name() string        { return "opencode" }
func (a *OpenCodeAdapter) DisplayName() string { return "OpenCode" }

func (a *OpenCodeAdapter) Capabilities() Capabilities {
	return Capabilities{
		SupportsDraft:        true,
		NativeSystemPrompt:   false,
		NativeImages:         true,
		NativeFiles:          true,
		PersistentSession:    false,
		SupportsScopedMCP:    false,
		SupportsTrustedGroup: false,
	}
}

func (a *OpenCodeAdapter) Check(ctx context.Context) CheckStatus {
	cfg := a.getConfig()
	st := openCodeVersion(ctx, cfg.Binary)
	flags := []string{"--standalone", "--format", "--session"}
	if cfg.Model != "" {
		flags = append(flags, "--model")
	}
	return checkFlags(ctx, st, "run", flags...)
}

func openCodeVersion(ctx context.Context, binary string) CheckStatus {
	st := CheckBinaryVersion(ctx, "opencode", binary)
	if st.Available && !openCodeV2(st.Version) {
		st.Available = false
		st.Error = "受限会话需要支持 permissions 规则的 OpenCode v2。"
		st.hint = st.Error
	}
	return st
}

func openCodeV2(raw string) bool {
	version := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(raw)), "opencode ")
	return strings.HasPrefix(strings.TrimPrefix(version, "v"), "2.")
}

func (a *OpenCodeAdapter) buildArgs(req TurnRequest) []string {
	cfg := a.getConfig()
	args := []string{"run", "--format", "json"}
	if req.scoped() {
		args = append(args, "--standalone")
	} else {
		args = append(args, "--auto")
	}
	if strings.TrimSpace(req.ThreadID) != "" {
		args = append(args, "--session", req.ThreadID)
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = strings.TrimSpace(cfg.Model)
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	if agentName := strings.TrimSpace(cfg.AgentName); agentName != "" && !req.scoped() {
		args = append(args, "--agent", agentName)
	}
	if !req.scoped() {
		for _, p := range append(append([]string{}, req.ImagePaths...), req.FilePaths...) {
			if strings.TrimSpace(p) != "" {
				args = append(args, "--file", p)
			}
		}
		args = append(args, cfg.ExtraArgs...)
	}
	return args
}

func (a *OpenCodeAdapter) buildEnv(req TurnRequest) (string, map[string]string, error) {
	cfg := a.getConfig()
	overrides := make(map[string]string, len(cfg.Env)+2)
	for k, v := range cfg.Env {
		overrides[k] = v
	}
	if req.WorkDir != "" {
		if abs, absErr := filepath.Abs(req.WorkDir); absErr == nil {
			overrides["PWD"] = abs
		} else {
			overrides["PWD"] = req.WorkDir
		}
	}
	basePerm, hasOverride := "", false
	for k, v := range overrides {
		if strings.EqualFold(k, "OPENCODE_PERMISSION") {
			basePerm = v
			hasOverride = true
			if k != "OPENCODE_PERMISSION" {
				delete(overrides, k)
			}
		}
	}
	if !hasOverride {
		basePerm = os.Getenv("OPENCODE_PERMISSION")
	}
	overrides["OPENCODE_PERMISSION"] = mergeOpenCodeQuestionDeny(basePerm)

	work := req.WorkDir
	if req.scoped() {
		user, err := os.UserHomeDir()
		if err != nil {
			return "", nil, err
		}
		home, err := req.privateHome("opencode", "data/opencode/auth.json", filepath.Join(user, ".local", "share", "opencode", "auth.json"))
		if err != nil {
			return "", nil, err
		}
		work = filepath.Join(home, "work")
		tmp := filepath.Join(home, "tmp")
		for _, dir := range []string{work, tmp, filepath.Join(home, "config"), filepath.Join(home, "cache"), filepath.Join(home, "state")} {
			if err := manageddir.Ensure(home, dir); err != nil {
				return "", nil, err
			}
		}
		permissions, err := buildOpenCodeScopedPermissions(append(append([]string{req.WorkDir, req.GroupDir}, req.ExtraDirs...), req.SkillDirs...)...)
		if err != nil {
			return "", nil, err
		}
		content := `{"permissions":[{"action":"*","resource":"*","effect":"deny"}],"share":"disabled","update":"disable"}`
		if req.draftRoot == "" {
			content, err = openCodeScopedConfig(req.ReadOnlyMCP[localServer])
			if err != nil {
				return "", nil, err
			}
		}
		overrides = map[string]string{
			"HOME": home, "USERPROFILE": home, "PWD": work,
			"TMP": tmp, "TEMP": tmp, "TMPDIR": tmp,
			"XDG_CONFIG_HOME": filepath.Join(home, "config"), "XDG_DATA_HOME": filepath.Join(home, "data"),
			"XDG_CACHE_HOME": filepath.Join(home, "cache"), "XDG_STATE_HOME": filepath.Join(home, "state"),
			"OPENCODE_DISABLE_PROJECT_CONFIG": "1", "OPENCODE_DISABLE_CLAUDE_CODE": "1",
			"OPENCODE_DISABLE_DEFAULT_PLUGINS": "1", "OPENCODE_DISABLE_AUTOUPDATE": "1",
			"OPENCODE_DISABLE_MODELS_FETCH": "1", "OPENCODE_NO_TELEMETRY": "1",
			"OPENCODE_PERMISSION": permissions, "OPENCODE_CONFIG_CONTENT": content,
		}
	}
	return work, overrides, nil
}

func (a *OpenCodeAdapter) RunOneShot(ctx context.Context, req TurnRequest, emit EventFunc) (*TurnResult, error) {
	if req.NativeMode != "" {
		return nil, errors.New("当前引擎不支持本机原生群模式")
	}
	cfg := a.getConfig()
	if req.scoped() && req.draftRoot == "" {
		// V1 and V2 have different permission semantics. Never run a scoped
		// turn when the binary cannot interpret the V2 default-deny policy.
		if st := openCodeVersion(ctx, cfg.Binary); !st.Available {
			return nil, errors.New(st.Error)
		}
		req.TrustedGroup = false
		req.ReadOnlyMCP = nil
		stop, err := req.guardScopedTools("")
		if err != nil {
			return nil, err
		}
		defer stop()
	}
	work, overrides, err := a.buildEnv(req)
	if err != nil {
		return nil, err
	}
	if req.draftRoot != "" {
		if err := req.isolateDraftEnv(overrides, work); err != nil {
			return nil, err
		}
		// Even a version probe must not inherit the ordinary CLI home.
		version, err := runBoundedLookup(ctx, cfg.Binary, work, []string{"--version"}, req.droppedEnvVars(), overrides)
		if err != nil || !openCodeV2(version) {
			return nil, errDraftUnavailable
		}
	}
	res, err := RunProcessStream(ctx, a.Name(), req.ThreadID != "", ProcessSpec{
		Restricted:      req.scoped(),
		Binary:          cfg.Binary,
		Args:            a.buildArgs(req),
		WorkDir:         work,
		Stdin:           req.UserPrompt,
		DropEnv:         req.droppedEnvVars("CLAUDECODE", "WECOM_BOT_SECRET", "WECOM_BOT_ID"),
		ExtraEnv:        overrides,
		StaleErrorCheck: isStaleOpenCodeError,
	}, func(stdout io.Reader) (*TurnResult, error) {
		return parseOpenCodeJSONL(stdout, req.ThreadID, emit)
	})
	if res != nil && res.Model == "" {
		if req.Model != "" {
			res.Model = req.Model
		} else {
			res.Model = cfg.Model
		}
	}
	return res, err
}

// Never grant the CLI a directory glob, including the group root (which
// also contains other users' staged attachments). Keep the legacy permission
// variable restrictive for wrappers that still inspect it.
func buildOpenCodeScopedPermissions(dirs ...string) (string, error) {
	for _, raw := range dirs {
		if d := strings.TrimSpace(raw); d != "" && (!filepath.IsAbs(d) || strings.ContainsAny(d, "*?[]{}!")) {
			return "", errors.New("无效的只读目录")
		}
	}
	return `{"*":"deny","read":"deny","external_directory":{}}`, nil
}

func openCodeScopedConfig(local config.ReadOnlyServer) (string, error) {
	if !strings.HasPrefix(local.URL, "http://127.0.0.1:") || len(local.Tools) == 0 {
		return "", errors.New("未建立本地只读工具连接")
	}
	// V2 uses ordered action/resource rules. Do not allow native filesystem
	// tools, shell, code mode, agents or other servers through a wildcard.
	rules := []map[string]string{{"action": "*", "resource": "*", "effect": "deny"}}
	for _, name := range local.Tools {
		rules = append(rules, map[string]string{"action": localServer + "_" + name, "resource": "*", "effect": "allow"})
	}
	server := map[string]any{"type": "remote", "url": local.URL, "oauth": false, "protocol": "legacy"}
	raw, err := json.Marshal(map[string]any{
		"permissions": rules, "share": "disabled", "update": "disable",
		"mcp": map[string]any{"servers": map[string]any{localServer: server}},
	})
	return string(raw), err
}

func mergeOpenCodeQuestionDeny(existing string) string {
	perms := map[string]any{}
	if strings.TrimSpace(existing) != "" {
		_ = json.Unmarshal([]byte(existing), &perms)
	}
	perms["question"] = "deny"
	b, err := json.Marshal(perms)
	if err != nil {
		return `{"question":"deny"}`
	}
	return string(b)
}

func parseOpenCodeJSONL(r io.Reader, initialSessionID string, emit EventFunc) (*TurnResult, error) {
	res := &TurnResult{ThreadID: initialSessionID}
	var textParts []string
	var explicitErr error
	var completed bool

	err := ReadJSONLines(r, func(trimmed []byte) bool {
		var evt map[string]any
		if json.Unmarshal(trimmed, &evt) != nil {
			return false
		}
		if sid, ok := evt["sessionID"].(string); ok && sid != "" {
			res.ThreadID = sid
		}
		part, _ := evt["part"].(map[string]any)
		if part != nil {
			if sid, ok := part["sessionID"].(string); ok && sid != "" {
				res.ThreadID = sid
			}
		}
		kind, _ := evt["type"].(string)
		switch kind {
		case "text":
			if part != nil {
				if synthetic, _ := part["synthetic"].(bool); synthetic {
					return false
				}
				if txt, ok := part["text"].(string); ok && strings.TrimSpace(txt) != "" {
					textParts = append(textParts, strings.TrimSpace(txt))
					if emit != nil {
						if preview := wecom.RedactSecrets(strings.TrimSpace(strings.Join(textParts, "\n\n"))); preview != "" {
							emit(Event{Kind: EventPreview, Text: preview})
						}
					}
				}
			}
		case "tool_use":
			res.observedTool = true
			if part != nil {
				toolName, _ := part["tool"].(string)
				res.recordTool(toolName)
				if st, ok := part["state"].(map[string]any); ok && st["status"] == "error" {
					service := cliService(toolName, st["input"])
					res.recordCLIError(service, st["error"])
					res.recordCLIError(service, st["output"])
				}
				if emit == nil {
					return false
				}
				var inputStr string
				if st, ok := part["state"].(map[string]any); ok {
					if rawIn, err := json.Marshal(st["input"]); err == nil {
						inputStr = string(rawIn)
					}
				}
				emit(Event{Kind: EventStage, Stage: FriendlyToolStage(toolName, inputStr)})
			}
		case "reasoning":
			if emit != nil {
				emit(Event{Kind: EventStage, Stage: "💭 正在分析推理并整理结论"})
			}
		case "step_finish":
			if reason, _ := part["reason"].(string); reason == "stop" {
				completed = true
			}
			if part != nil {
				if tokens, ok := part["tokens"].(map[string]any); ok {
					res.Usage.InputTokens += jsonInt64(tokens["input"])
					res.Usage.OutputTokens += jsonInt64(tokens["output"])
					if cache, ok := tokens["cache"].(map[string]any); ok {
						res.Usage.CachedTokens += jsonInt64(cache["read"])
					}
				}
			}
		case "error":
			if explicitErr == nil {
				explicitErr = errors.New(extractOpenCodeError(evt))
			}
		}
		return false
	})
	if err != nil {
		return res, err
	}
	if len(textParts) > 0 {
		res.Answer = strings.TrimSpace(strings.Join(textParts, "\n\n"))
	}
	if explicitErr != nil {
		return res, explicitErr
	}
	if !completed {
		return res, errors.New("opencode exited before final step_finish")
	}
	return res, nil
}

func extractOpenCodeError(evt map[string]any) string {
	if eobj, ok := evt["error"].(map[string]any); ok {
		if data, ok := eobj["data"].(map[string]any); ok {
			if msg, ok := data["message"].(string); ok && msg != "" {
				return msg
			}
		}
		if msg, ok := eobj["message"].(string); ok && msg != "" {
			return msg
		}
	}
	if s, ok := evt["error"].(string); ok && s != "" {
		return s
	}
	if s, ok := evt["message"].(string); ok && s != "" {
		return s
	}
	return "opencode execution error"
}

func isStaleOpenCodeError(a, b string) bool {
	s := strings.ToLower(a + " " + b)
	return strings.Contains(s, "session not found") || strings.Contains(s, "unknown session")
}
