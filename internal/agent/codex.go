package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

var _ DescribedAdapter = (*CodexAdapter)(nil)

type CodexAdapter struct {
	mu  sync.RWMutex
	cfg config.CodexConfig
}

func NewCodexAdapter(cfg config.CodexConfig) *CodexAdapter {
	return &CodexAdapter{cfg: cfg}
}

func (a *CodexAdapter) getConfig() config.CodexConfig {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.cfg
}

func (a *CodexAdapter) ApplyConfig(cfg config.AgentsConfig) { a.UpdateConfig(cfg.Codex) }

func (a *CodexAdapter) snapshotForTurn() Adapter { return NewCodexAdapter(a.getConfig()) }

func (a *CodexAdapter) UpdateConfig(cfg config.CodexConfig) {
	a.mu.Lock()
	a.cfg = cfg
	a.mu.Unlock()
}

func (a *CodexAdapter) Name() string        { return "codex" }
func (a *CodexAdapter) DisplayName() string { return "Codex" }
func (a *CodexAdapter) Aliases() []string   { return []string{"gpt"} }

func (a *CodexAdapter) WithSelection(s Selection) Adapter {
	c := a.getConfig()
	c.Model, c.Effort = override(s.Model, c.Model), override(s.Effort, c.Effort)
	return NewCodexAdapter(c)
}

func (a *CodexAdapter) ResolveProfile(model, effort string) Profile {
	cfg := a.getConfig()
	mode := override(cfg.SandboxMode, "read-only")
	return Profile{
		Model:     override(model, cfg.Model),
		Effort:    override(effort, cfg.Effort),
		AdminMode: fmt.Sprintf("`%s` · 本机原生 MCP", mode),
	}
}

func (a *CodexAdapter) ExecutionPolicy() any {
	c := a.getConfig()
	c.Model, c.Effort = "", ""
	return c
}

func (a *CodexAdapter) Capabilities() Capabilities {
	return Capabilities{
		SupportsDraft:        true,
		NativeSystemPrompt:   false,
		PersistentSession:    false,
		SupportsWorkspaceMCP: true,
		SupportsScopedMCP:    true,
		SupportsTrustedGroup: true,
		SupportsNativeGroup:  true,
	}
}

func (a *CodexAdapter) Check(ctx context.Context) CheckStatus {
	return a.CheckScope(ctx, SurfaceScoped, nil)
}

func (a *CodexAdapter) CheckScope(ctx context.Context, surface CheckSurface, cfg *config.Config) CheckStatus {
	acfg := a.getConfig()
	st := CheckBinaryVersion(ctx, a.Name(), acfg.Binary)
	switch surface {
	case SurfaceAdminDM:
		return a.probeSurface(ctx, st, acfg, TurnRequest{PromptInput: PromptInput{IsAdmin: true}})
	case SurfaceGroup:
		if cfg != nil {
			if mode := cfg.NativeGroupMode(); mode != "" {
				if cfg.DMPolicy != config.DefaultDMPolicy {
					st = a.probeSurface(ctx, st, acfg, TurnRequest{PromptInput: PromptInput{IsGroup: true}})
				}
				return a.probeSurface(ctx, st, acfg, TurnRequest{NativeMode: mode, PromptInput: PromptInput{IsGroup: true}})
			}
		}
		fallthrough
	default:
		return a.probeSurface(ctx, st, acfg, TurnRequest{PromptInput: PromptInput{IsGroup: true}})
	}
}

func (a *CodexAdapter) probeSurface(ctx context.Context, st CheckStatus, cfg config.CodexConfig, reqFresh TurnRequest) CheckStatus {
	reqResume := reqFresh
	reqResume.ThreadID = "probe"
	freshFlags := extractCheckFlags(append(a.coreArgs(cfg, reqFresh), "--json"))
	resumeFlags := extractCheckFlags(append(a.coreArgs(cfg, reqResume), "--json"))
	st = checkFlags(ctx, st, "exec", freshFlags...)
	return checkFlags(ctx, st, "exec resume", resumeFlags...)
}

func (a *CodexAdapter) CredentialSpec(cfg *config.Config, userHome string) CredentialSpec {
	acfg := a.getConfig()
	var paths []string
	if userHome != "" {
		paths = appendCredentialFiles(paths, filepath.Join(userHome, ".codex"), "auth.json")
	}
	paths = appendCredentialFiles(paths, os.Getenv("CODEX_HOME"), "auth.json")
	paths = appendCredentialFiles(paths, acfg.CodexHome, "auth.json")
	for name, home := range acfg.Env {
		if envKeyNorm(name) == "CODEX_HOME" {
			paths = appendCredentialFiles(paths, home, "auth.json")
		}
	}
	spec := CredentialSpec{Env: acfg.Env, Paths: paths}
	if cfg != nil && userHome != "" {
		root := strings.TrimSpace(acfg.CodexHome)
		if root == "" {
			root = filepath.Join(userHome, ".codex")
		}
		login := hasRegularNonEmptyFile(filepath.Join(root, "auth.json"))
		spec.NeedLinks = login || cfg.IsTrustedGroupMode()
		if !login && os.Getenv("OPENAI_API_KEY") == "" {
			spec.Warnings = append(spec.Warnings, "Codex 群聊未检测到 auth.json 或 OPENAI_API_KEY，请用运行账号确认登录。")
		}
	}
	return spec
}

func (a *CodexAdapter) coreArgs(cfg config.CodexConfig, req TurnRequest) []string {
	isResume := strings.TrimSpace(req.ThreadID) != ""
	var args []string
	if isResume {
		args = []string{"exec", "resume", "--skip-git-repo-check"}
	} else {
		args = []string{"exec", "--skip-git-repo-check"}
	}

	if req.nativeGroup() {
		if req.NativeMode == config.NativeFull {
			args = append(args, "--dangerously-bypass-approvals-and-sandbox")
		}
	} else if req.scoped() {
		args = append(args, "--ignore-rules", "--strict-config")
		if req.draftRoot != "" {
			args = append(args, "--ephemeral", "--sandbox", "read-only")
		}
		if !isResume {
			args = append(args, "--no-subagents")
		}
		for _, feature := range []string{"shell_tool", "unified_exec", "hooks", "plugins", "multi_agent", "skill_mcp_dependency_install", "memories", "browser_use", "image_generation", "view_image"} {
			args = append(args, "--disable", feature)
		}
	} else {
		mode := strings.ToLower(strings.TrimSpace(cfg.SandboxMode))
		switch mode {
		case "read-only", "workspace-write", "danger-full-access":
			if isResume {
				args = append(args, "-c", fmt.Sprintf("sandbox_mode=%q", mode), "-c", `approval_policy="never"`)
			} else {
				args = append(args, "-c", `approval_policy="never"`, "--sandbox", mode)
			}
		case "yolo":
			args = append(args, "--dangerously-bypass-approvals-and-sandbox")
		default:
			args = append(args, "-c", `sandbox_mode="read-only"`, "-c", `approval_policy="never"`)
		}
	}

	if model := override(req.Model, cfg.Model); model != "" {
		args = append(args, "--model", model)
	}
	if effort := override(req.Effort, cfg.Effort); effort != "" {
		args = append(args, "-c", fmt.Sprintf("model_reasoning_effort=%q", effort))
	}
	return args
}

func (a *CodexAdapter) buildArgs(req TurnRequest) []string {
	cfg := a.getConfig()
	isResume := strings.TrimSpace(req.ThreadID) != ""
	args := a.coreArgs(cfg, req)
	if !req.scoped() && !req.nativeGroup() {
		args = append(args, cfg.ExtraArgs...)
	}

	if isResume {
		args = append(args, req.ThreadID)
	} else {
		if req.WorkDir != "" {
			args = append(args, "--cd", req.WorkDir)
		}
		seenDirs := map[string]bool{strings.ToLower(req.WorkDir): true}
		var addDirs []string
		if req.nativeGroup() {
			addDirs = append([]string{req.GroupDir}, req.ExtraDirs...)
		} else if !req.scoped() {
			addDirs = append(append([]string{req.GroupDir}, req.ExtraDirs...), req.SkillDirs...)
		}
		for _, d := range addDirs {
			d = strings.TrimSpace(d)
			if d != "" && !seenDirs[strings.ToLower(d)] {
				args = append(args, "--add-dir", d)
				seenDirs[strings.ToLower(d)] = true
			}
		}
	}
	for _, img := range req.ImagePaths {
		if strings.TrimSpace(img) != "" {
			args = append(args, "--image", img)
		}
	}
	args = append(args, "--json", "-")
	return args
}

func (a *CodexAdapter) RunOneShot(ctx context.Context, req TurnRequest, emit EventFunc) (*TurnResult, error) {
	cfg := a.getConfig()
	stopMCP, err := req.guardScopedTools(cfg.CodexHome)
	if err != nil {
		return nil, err
	}
	defer stopMCP()
	overrides := make(map[string]string, len(cfg.Env)+1)
	for k, v := range cfg.Env {
		overrides[k] = v
	}
	if strings.TrimSpace(cfg.CodexHome) != "" {
		overrides["CODEX_HOME"] = cfg.CodexHome
	}

	if req.scoped() {
		home, err := req.codexHome(cfg.CodexHome)
		if err != nil {
			return nil, err
		}
		overrides = map[string]string{"CODEX_HOME": home}
		req.WorkDir, err = isolatedWorkDir(home)
		if err != nil {
			return nil, err
		}
		if key := os.Getenv("OPENAI_API_KEY"); key != "" {
			overrides["OPENAI_API_KEY"] = key
		}
		if req.trustedOperator() && runtime.GOOS != "windows" {
			overrides["TMPDIR"] = filepath.Join(home, "tmp")
		}
	}
	req.addMCPEnv(overrides)
	if err := req.isolateDraftEnv(overrides, req.WorkDir); err != nil {
		return nil, err
	}
	res, err := RunProcessStream(ctx, a.Name(), req.ThreadID != "", ProcessSpec{
		Restricted:      req.scoped(),
		Binary:          cfg.Binary,
		Args:            a.buildArgs(req),
		WorkDir:         req.WorkDir,
		Stdin:           req.UserPrompt,
		DropEnv:         req.droppedEnvVars("WECOM_BOT_SECRET", "WECOM_BOT_ID"),
		ExtraEnv:        overrides,
		StaleErrorCheck: isStaleCodexError,
	}, func(stdout io.Reader) (*TurnResult, error) {
		return parseCodexJSONL(stdout, req.ThreadID, emit)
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

func parseCodexJSONL(r io.Reader, initialThreadID string, emit EventFunc) (*TurnResult, error) {
	res := &TurnResult{ThreadID: initialThreadID}
	var finalMsgs []string
	calls := make(map[string]bool)
	var completed bool
	var turnErr error

	err := ReadJSONLines(r, func(trimmed []byte) bool {
		var evt map[string]any
		if json.Unmarshal(trimmed, &evt) != nil {
			return false
		}
		kind, _ := evt["type"].(string)
		if kind == "item.started" || kind == "item.completed" {
			item, _ := evt["item"].(map[string]any)
			switch item["type"] {
			case "tool_call", "custom_tool_call", "function_call", "mcp_tool_call", "mcp_tool", "command_execution", "web_search", "file_change":
				res.observedTool = true
			}
		}
		switch kind {
		case "thread.started":
			if tid, _ := evt["thread_id"].(string); !res.bindThread(tid, initialThreadID) {
				turnErr = errSessionMismatch
				return true
			}
		case "item.started":
			if item, ok := evt["item"].(map[string]any); ok {
				it, _ := item["type"].(string)
				if it != "agent_message" && it != "message" && it != "reasoning" && it != "tool_call" {
					finalMsgs = finalMsgs[:0]
					recordCodexTool(res, item, it, calls, kind == "item.completed")
					if emit != nil {
						emit(Event{Kind: EventStage, Stage: codexStageFromItem(item)})
					}
				}
			}
		case "item.completed":
			if item, ok := evt["item"].(map[string]any); ok {
				it, _ := item["type"].(string)
				if it == "command_execution" && (jsonInt64(item["exit_code"]) != 0 || item["status"] == "failed") {
					res.recordCLIError(cliService(it, item), item["aggregated_output"])
				}
				switch it {
				case "agent_message", "message":
					if txt := extractCodexItemText(item); txt != "" {
						phase, _ := item["phase"].(string)
						if phase == "commentary" {
							if emit != nil {
								emit(Event{Kind: EventStage, Stage: codexCommentaryStage(txt)})
							}
						} else {
							finalMsgs = append(finalMsgs, txt)
							if emit != nil {
								if preview := wecom.RedactSecrets(strings.TrimSpace(strings.Join(finalMsgs, "\n\n"))); preview != "" {
									emit(Event{Kind: EventPreview, Text: preview})
								}
							}
						}
					}
				case "reasoning":
					if emit != nil {
						emit(Event{Kind: EventStage, Stage: "💭 正在分析推理并整理结论"})
					}
				default:
					recordCodexTool(res, item, it, calls, kind == "item.completed")
					if emit != nil && (it == "web_search" || it == "mcp_tool_call" || it == "mcp_tool") {
						emit(Event{Kind: EventStage, Stage: codexStageFromItem(item)})
					}
				}
			}
		case "turn.completed":
			completed = true
			if usage, ok := evt["usage"].(map[string]any); ok {
				// exec resume reports the thread total, including earlier turns.
				// Keep the latest snapshot even if multiple completions arrive.
				res.Usage = TokenUsage{
					Cumulative:   true,
					InputTokens:  jsonInt64(usage["input_tokens"]),
					OutputTokens: jsonInt64(usage["output_tokens"]),
					CachedTokens: jsonInt64(usage["cached_input_tokens"]),
				}
			}
		case "turn.failed":
			msg := ""
			if eobj, ok := evt["error"].(map[string]any); ok {
				msg, _ = eobj["message"].(string)
			}
			if msg == "" {
				msg = "codex turn failed"
			}
			completed = false
			turnErr = errors.New(msg)
			return true
		case "error":
			msg, _ := evt["message"].(string)
			if msg != "" && !strings.Contains(msg, "Reconnecting") && !strings.Contains(msg, "Falling back") && turnErr == nil {
				turnErr = errors.New(msg)
			}
		}
		return false
	})
	if err != nil {
		return res, err
	}

	if turnErr == errSessionMismatch {
		return nil, turnErr
	}
	if len(finalMsgs) > 0 {
		res.Answer = strings.TrimSpace(strings.Join(finalMsgs, "\n\n"))
	}
	if turnErr != nil && !completed {
		return res, turnErr
	}
	if !completed {
		return res, errors.New("codex exited before turn.completed")
	}
	return res, nil
}

func codexCommentaryStage(txt string) string {
	cleaned := wecom.RedactSecrets(txt)
	firstLine := ""
	for _, rawLine := range strings.Split(cleaned, "\n") {
		line := strings.Join(strings.Fields(strings.TrimSpace(rawLine)), " ")
		if line != "" {
			firstLine = line
			break
		}
	}
	// Truncating a bare credential here would prevent an exact match by the
	// gateway's reply filter. Keep a complete short sentence or a fixed stage.
	if utf8.RuneCountInString(firstLine) > 78 {
		if end := strings.IndexAny(firstLine, "。！？"); end >= 0 {
			_, size := utf8.DecodeRuneInString(firstLine[end:])
			firstLine = firstLine[:end+size]
		}
	}
	if firstLine == "" || utf8.RuneCountInString(firstLine) > 78 {
		return "💭 正在汇总排查线索并组织结论"
	}
	return "💭 " + firstLine
}

func codexStageFromItem(item map[string]any) string {
	it, _ := item["type"].(string)
	switch it {
	case "command_execution":
		cmd, _ := item["command"].(string)
		return FriendlyToolStage("command_execution", cmd)
	case "function_call":
		name, _ := item["name"].(string)
		args, _ := item["arguments"].(string)
		return FriendlyToolStage(name, args)
	case "mcp_tool_call", "mcp_tool":
		tool, _ := item["tool"].(string)
		server, _ := item["server"].(string)
		if server != "" && tool != "" {
			return FriendlyToolStage("mcp__"+server+"__"+tool, "")
		}
		return FriendlyToolStage("mcp__"+tool, "")
	case "web_search":
		return FriendlyToolStage("web_search", "")
	case "file_change":
		return "📝 正在处理文件变更"
	default:
		return FriendlyToolStage(it, "")
	}
}

func extractCodexItemText(item map[string]any) string {
	if t, ok := item["text"].(string); ok && strings.TrimSpace(t) != "" {
		return strings.TrimSpace(t)
	}
	if arr, ok := item["content"].([]any); ok {
		var parts []string
		for _, elem := range arr {
			m, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			if t, ok := m["text"].(string); ok && strings.TrimSpace(t) != "" {
				parts = append(parts, strings.TrimSpace(t))
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func isStaleCodexError(a, b string) bool {
	s := strings.ToLower(a + " " + b)
	return strings.Contains(s, "session not found") ||
		strings.Contains(s, "thread not found") ||
		strings.Contains(s, "no rollout found") ||
		strings.Contains(s, "unknown thread") ||
		strings.Contains(s, "could not find session")
}

func jsonInt64(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int64:
		return x
	case int:
		return int64(x)
	case json.Number:
		n, _ := x.Int64()
		return n
	default:
		return 0
	}
}

func recordCodexTool(r *TurnResult, item map[string]any, kind string, calls map[string]bool, terminal bool) {
	switch kind {
	case "mcp_tool_call", "mcp_tool":
		server, _ := item["server"].(string)
		tool, _ := item["tool"].(string)
		if server != "" && tool != "" {
			r.recordTool(server + "." + tool)
		}
	case "command_execution", "web_search", "file_change":
		r.recordTool(kind)
	case "function_call":
		name, _ := item["name"].(string)
		r.recordTool(name)
	default:
		return
	}
	id, _ := item["id"].(string)
	if id == "" || len(id) > 256 {
		return
	}
	done, seen := calls[id]
	if done {
		return
	}
	if !seen {
		r.ToolCalls++
		calls[id] = false
	}
	if !terminal {
		return
	}
	calls[id] = true
	result, _ := item["result"].(map[string]any)
	status, _ := item["status"].(string)
	switch {
	case status == "failed" || status == "error" || item["error"] != nil || result["isError"] == true || result["is_error"] == true || jsonInt64(item["exit_code"]) != 0:
		r.ToolFailures++
	case status == "completed" || status == "success" || result != nil || item["exit_code"] != nil:
		r.ToolReturns++
	}
}
