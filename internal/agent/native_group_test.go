package agent

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

func TestNativeGroupCLIContract(t *testing.T) {
	cfg := config.DefaultConfig().Agents
	cfg.Codex.SandboxMode = "yolo"
	cfg.Codex.ExtraArgs = []string{"--ignore-user-config"}
	cfg.Claude.PermissionMode = "bypassPermissions"
	cfg.Claude.ExtraArgs = []string{"--bare"}
	cfg.Claude.UseModelSettings = true
	cfg.Claude.AdminInjectReadOnlyMCP = true
	cfg.Claude.Env = map[string]string{"SAMPLE_TOOL_SETTING": "enabled"}
	t.Setenv("SAMPLE_MCP_SESSION", "example-state")
	t.Setenv("WECOM_BOT_SECRET", "never-in-agent")
	codex := NewCodexAdapter(cfg.Codex)
	claude := NewClaudeAdapter(cfg.Claude)
	for _, mode := range []config.NativeMode{config.Native, config.NativeFull} {
		for _, thread := range []string{"", "some-session"} {
			workDir, groupDir, extraDir, skillDir := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
			req := TurnRequest{NativeMode: mode, WorkDir: workDir, GroupDir: groupDir, ExtraDirs: []string{extraDir}, SkillDirs: []string{skillDir}, ThreadID: thread, TrustedGroup: true,
				ReadOnlyMCP: map[string]config.ReadOnlyServer{"other": {URL: "https://example.invalid"}},
				PromptInput: PromptInput{IsGroup: true}}
			if req.scoped() || req.adminElevated() || req.trustedOperator() {
				t.Fatal("native is a separate group policy")
			}
			stop, err := req.guardScopedTools("")
			if err != nil {
				t.Fatal(err)
			}
			stop()
			if len(req.ReadOnlyMCP) != 0 {
				t.Fatal("native tools must come only from the CLI")
			}
			ca, cl := codex.buildArgs(req), claude.buildBaseArgs(req, "system.md", false)
			for _, args := range [][]string{ca, cl} {
				for _, bad := range []string{"--disable", "--restricted", "--disable-slash-commands", "--setting-sources", "--settings", "--ignore-rules", "--strict-mcp-config", "--mcp-config", "--tools", "--no-subagents", "--no-chrome", "--exclude-dynamic-system-prompt-sections", "--permission-mode", "--ignore-user-config", "--bare", "--sandbox", "approval_policy", "sandbox_mode"} {
					if strings.Contains(strings.Join(args, " "), bad) {
						t.Fatalf("unexpected %q in %v", bad, args)
					}
				}
				if slices.Contains(args, skillDir) {
					t.Fatalf("native args must not pass SkillDirs via --add-dir: %v", args)
				}
				if thread != "" && !slices.Contains(args, thread) {
					t.Fatalf("lost resume: %v", args)
				}
			}
			// Native group turns must still grant GroupDir and ExtraDirs (for attachments, docs/, and extra repos).
			if !slices.Contains(cl, groupDir) || !slices.Contains(cl, extraDir) {
				t.Fatalf("claude native args missing GroupDir/ExtraDirs: %v", cl)
			}
			if thread == "" && (!slices.Contains(ca, groupDir) || !slices.Contains(ca, extraDir)) {
				t.Fatalf("codex fresh native args missing GroupDir/ExtraDirs: %v", ca)
			}
			if thread != "" && slices.Contains(ca, "--add-dir") {
				t.Fatalf("codex resume args must not include --add-dir: %v", ca)
			}
			if slices.Contains(ca, "--dangerously-bypass-approvals-and-sandbox") != (mode == config.NativeFull) || slices.Contains(cl, "--dangerously-skip-permissions") != (mode == config.NativeFull) {
				t.Fatal("only explicit native-full may override CLI permissions")
			}
			env, err := claude.buildEnv(req)
			if err != nil || len(env) != 1 || env["SAMPLE_TOOL_SETTING"] != "enabled" {
				t.Fatal("native environment was replaced")
			}
			actual := processEnv(req.scoped(), req.droppedEnvVars(), env)
			if !slices.Contains(actual, "SAMPLE_MCP_SESSION=example-state") || slices.Contains(actual, "WECOM_BOT_SECRET=never-in-agent") {
				t.Fatal("unexpected host credential handling")
			}
			for _, path := range []string{req.WorkDir, req.GroupDir} {
				entries, err := os.ReadDir(path)
				if err != nil || len(entries) > 0 {
					t.Fatal("native request generated a tool or skill directory")
				}
			}
		}
	}
}

type nativeProbeAdapter struct {
	stubPersistentAdapter
	seen []TurnRequest
	err  error
}

func (a *nativeProbeAdapter) Capabilities() Capabilities {
	return Capabilities{SupportsNativeGroup: true, PersistentSession: true, NativeSystemPrompt: true}
}
func (a *nativeProbeAdapter) RunOneShot(_ context.Context, r TurnRequest, _ EventFunc) (*TurnResult, error) {
	a.seen = append(a.seen, r)
	return &TurnResult{ThreadID: "native-session", Answer: "ok"}, a.err
}
func TestNativeGroupDispatchAndBoundaries(t *testing.T) {
	eng := NewEngine(config.DefaultConfig().Agents, DefaultPoolOptions())
	defer eng.Close()
	a := &nativeProbeAdapter{}
	eng.Register(a)
	req := TurnRequest{Agent: "claude", SessionKey: "room:person:claude", NativeMode: config.NativeFull, TrustedGroup: true, AdminElevated: true,
		TrustedQueries: map[string]config.TrustedQuery{"injected": {}}, TrustedLarkDocsAs: "user", GrantedSkills: []string{"other"}, SkillDirs: []string{"staged"},
		ReadOnlyMCP: map[string]config.ReadOnlyServer{"injected": {}},
		PromptInput: PromptInput{IsGroup: true, TrustedGroup: true, AdminElevated: true, CurrentSkill: "legacy-document", SkillIndex: "legacy-index", WorkOnly: true, Question: "查项目", ContextMD: "背景"}}
	for i := 0; i < 2; i++ {
		res, err := eng.RunTurn(t.Context(), req, nil)
		if err != nil || res.WarmHit || len(a.seen) != i+1 {
			t.Fatalf("native discovery requires a fresh process on each turn, err=%v", err)
		}
		r := a.seen[i]
		if r.ThreadID != req.ThreadID || r.AdminElevated || r.PromptInput.AdminElevated || !r.PromptInput.NativeGroup || r.TrustedGroup || len(r.ReadOnlyMCP)+len(r.TrustedQueries)+len(r.SkillDirs)+len(r.GrantedSkills) > 0 || r.TrustedLarkDocsAs != "" {
			t.Fatal("mixed native and guarded requests")
		}
		text := r.SystemPrompt + r.UserPrompt
		for _, s := range []string{"dock_read", "query_", "record_skill_note", "fetch_lark_doc", "legacy-", "管理员群内高权接管", "禁止自行执行命令"} {
			if strings.Contains(text, s) {
				t.Fatalf("native prompt contains %s", s)
			}
		}
		for _, s := range []string{"技能", "MCP", "沉淀", "工作", "凭据", "查项目"} {
			if !strings.Contains(text, s) {
				t.Errorf("missing %s", s)
			}
		}
		req.ThreadID = res.ThreadID
	}
	a.err = ErrStaleSession
	if _, err := eng.RunTurn(t.Context(), req, nil); !errors.Is(err, ErrStaleSession) || len(a.seen) != 3 {
		t.Fatal("write-capable native request replayed")
	}
	eng.Register(&customDescribedAdapter{name: "scoped-only"})
	for _, bad := range []TurnRequest{
		{Agent: "claude", NativeMode: config.NativeFull},
		{Agent: "claude", NativeMode: "typo", PromptInput: PromptInput{IsGroup: true}},
		{Agent: "claude", NativeMode: config.Native, AdminElevated: true, PromptInput: PromptInput{IsGroup: true, IsAdmin: true}},
		{Agent: "scoped-only", NativeMode: config.NativeFull, PromptInput: PromptInput{IsGroup: true}},
	} {
		if _, err := eng.RunTurn(t.Context(), bad, nil); err == nil || errors.Is(err, ErrStaleSession) {
			t.Fatal("accepted incompatible native policy")
		}
	}
	if len(a.seen) != 3 {
		t.Fatal("invalid request dispatched")
	}
}

func TestOpenCodeNativeCLIContract(t *testing.T) {
	cfg := config.OpenCodeConfig{Binary: "opencode", AgentName: "local", ExtraArgs: []string{"--admin-only"}, Env: map[string]string{"HOST_SETTING": "yes"}}
	a := NewOpenCodeAdapter(cfg)
	if !a.Capabilities().SupportsNativeGroup {
		t.Fatal("OpenCode missing native support")
	}
	for _, mode := range []config.NativeMode{config.Native, config.NativeFull} {
		req := TurnRequest{NativeMode: mode, WorkDir: t.TempDir(), ThreadID: "ses_example", Model: "provider/small", ImagePaths: []string{"img.png"}, PromptInput: PromptInput{IsGroup: true}}
		args := a.buildArgs(req)
		for _, arg := range []string{"--standalone", "--session", "ses_example", "--model", "provider/small", "--file", "img.png", "--agent", "local"} {
			if !slices.Contains(args, arg) {
				t.Fatalf("missing %s in %v", arg, args)
			}
		}
		if slices.Contains(args, "--auto") != (mode == config.NativeFull) || slices.Contains(args, "--admin-only") {
			t.Fatal(args)
		}
		work, env, err := a.buildEnv(req)
		if err != nil || work != req.WorkDir || env["HOST_SETTING"] != "yes" || env["HOME"] != "" || env["OPENCODE_CONFIG_CONTENT"] != "" || env["OPENCODE_DISABLE_PROJECT_CONFIG"] != "" {
			t.Fatalf("native profile not preserved: %v", err)
		}
	}
	if _, err := a.RunOneShot(t.Context(), TurnRequest{NativeMode: config.NativeFull}, nil); err == nil {
		t.Fatal("non-group native request accepted")
	}
}
