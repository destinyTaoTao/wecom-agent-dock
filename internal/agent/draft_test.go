package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/testcli"
)

type draftProbe struct {
	stubPersistentAdapter
	result  *TurnResult
	failure error
	seen    []TurnRequest
}

func (a *draftProbe) Capabilities() Capabilities {
	return Capabilities{SupportsDraft: true, NativeSystemPrompt: true, PersistentSession: true}
}
func (a *draftProbe) RunOneShot(_ context.Context, r TurnRequest, _ EventFunc) (*TurnResult, error) {
	a.seen = append(a.seen, r)
	return a.result, a.failure
}

func TestDraftFreshOnlyAndFailClosed(t *testing.T) {
	eng := NewEngine(config.DefaultConfig().Agents, DefaultPoolOptions())
	defer eng.Close()
	unsupported := &stubPersistentAdapter{}
	eng.Register(unsupported)
	run := func() (string, error) {
		return eng.Draft(t.Context(), Selection{Agent: "claude"}, "summarize", "demo", []string{"PRIVATE"})
	}
	if _, err := run(); err == nil || unsupported.oneShotCalls != 0 {
		t.Fatal("untrusted adapter received text")
	}
	a := &draftProbe{result: &TurnResult{ThreadID: "ephemeral", Answer: " ok "}}
	eng.Register(a)
	for range 2 {
		if out, err := run(); err != nil || out != "ok" {
			t.Fatal("one-shot draft failed")
		}
	}
	if len(a.seen) != 2 || a.seen[0].WorkDir == a.seen[1].WorkDir || len(a.opened) != 0 {
		t.Fatal("shared draft state")
	}
	for _, r := range a.seen {
		if r.draftRoot == "" || r.GroupDir != "" || r.SessionKey != "" || r.ThreadID != "" || !r.restricted() || r.TrustedGroup || !r.NoReplay || len(r.ExtraDirs)+len(r.ReadOnlyMCP)+len(r.SkillDirs) != 0 || !slices.Contains(r.DropEnvVars, "PRIVATE") || !strings.Contains(r.SystemPrompt, "summarize") || !strings.Contains(r.UserPrompt, "demo") {
			t.Fatal("workspace or policy crossed draft boundary")
		}
		if _, err := os.Stat(r.draftRoot); !os.IsNotExist(err) {
			t.Fatal("temporary profile retained")
		}
	}
	for _, result := range []*TurnResult{nil, {}, {Answer: "  "}, {Answer: "x", ToolCalls: 1}, {Answer: "x", Tools: []string{"read"}}, {Answer: "x", ForcedExit: true}, {Answer: "x", WarmHit: true}} {
		a.result = result
		if out, err := run(); err == nil || out != "" {
			t.Error("unsafe result accepted")
		}
	}
	a.failure = ErrStaleSession
	a.result = &TurnResult{Answer: "private"}
	n := len(a.seen)
	if out, err := run(); err == nil || out != "" || len(a.seen) != n+1 {
		t.Fatal("failed result leaked or replayed")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := eng.Draft(ctx, Selection{Agent: "claude"}, "summary", "demo", nil); !errors.Is(err, context.Canceled) || len(a.seen) != n+1 {
		t.Fatal("canceled draft reached adapter")
	}
}

// Executed via a symlink to this test binary. No installed CLI or network.
func fakeDraftCLI(args []string) int {
	// Simulate a CLI that can serve admin DMs, but lacks scoped flags and --effort.
	switch strings.Join(args, " ") {
	case "--version":
		fmt.Println("2.0.0")
		return 0
	case "exec --help", "exec resume --help":
		fmt.Println("--skip-git-repo-check --json --model --dangerously-bypass-approvals-and-sandbox")
		return 0
	case "--help":
		fmt.Println("--resume --model --output-format --verbose --include-partial-messages --exclude-dynamic-system-prompt-sections --no-chrome --dangerously-skip-permissions")
		return 0
	case "run --help":
		fmt.Println("--auto --format --model --session")
		return 0
	}
	wd, err := os.Getwd()
	if err != nil || len(args) == 0 {
		return 1
	}
	root := filepath.Dir(filepath.Dir(wd))
	if !strings.HasPrefix(filepath.Base(root), "dock-draft-") {
		return 2
	}
	for _, key := range []string{"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_DATA_HOME", "XDG_CONFIG_HOME", "TMP", "TEMP", "TMPDIR"} {
		dir, err := filepath.EvalSymlinks(os.Getenv(key))
		if err != nil || !isPathSameOrAncestor(root, dir) {
			return 3
		}
	}
	if os.Getenv("DOCK_MARKER") != "" || os.Getenv("HTTP_PROXY") != "" {
		return 4
	}
	if args[0] == "--version" {
		fmt.Println("opencode 2.0.0")
		return 0
	}
	for _, bad := range []string{"--resume", "--add-dir", "--mcp-config", "--dangerously-bypass-approvals-and-sandbox", "--dangerously-skip-permissions", "--auto", "--admin-only"} {
		if slices.Contains(args, bad) {
			return 5
		}
	}
	raw, err := io.ReadAll(os.Stdin)
	if err != nil || !strings.Contains(string(raw), "sample-input") || strings.Contains(string(raw), "group_workspace") {
		return 6
	}
	// Tool activity without an audit ID or a valid display name still
	// disqualifies a draft, even if the final text is otherwise successful.
	if strings.Contains(string(raw), "invoke-tool") {
		switch args[0] {
		case "exec":
			fmt.Println(`{"type":"item.started","item":{"type":"tool_call"}}`)
		case "-p":
			fmt.Println(`{"type":"stream_event","event":{"type":"content_block_start","content_block":{"type":"tool_use"}}}`)
		case "run":
			fmt.Println(`{"type":"tool_use","part":{"tool":"malformed/tool"}}`)
		}
	}
	switch args[0] {
	case "exec":
		data, err := os.ReadFile(filepath.Join(os.Getenv("CODEX_HOME"), "config.toml"))
		if err != nil || strings.Contains(string(data), "mcp_servers") || strings.Contains(string(data), "host-only") || !strings.Contains(string(data), "approval_policy = \"never\"") {
			return 7
		}
		for _, part := range []string{"--sandbox read-only", "--ephemeral", "--no-subagents", "--disable shell_tool", "--disable unified_exec", "--disable hooks", "--disable plugins", "--disable memories"} {
			if !strings.Contains(strings.Join(args, " "), part) {
				return 8
			}
		}
		fmt.Println("{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":\"done\"}}")
		fmt.Println("{\"type\":\"turn.completed\"}")
	case "-p":
		i := slices.Index(args, "--tools")
		if strings.Contains(string(raw), "orphan-result") {
			fmt.Println(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"missing-start"}]}}`)
		}
		if i < 0 || i+1 >= len(args) || args[i+1] != "" || !slices.Contains(args, "--restricted") || !slices.Contains(args, "--strict-mcp-config") || !slices.Contains(args, "--disable-slash-commands") || !slices.Contains(args, "--no-session-persistence") {
			return 9
		}
		fmt.Println("{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"result\":\"done\",\"session_id\":\"one\"}")
	case "run":
		c := os.Getenv("OPENCODE_CONFIG_CONTENT")
		if !slices.Contains(args, "--standalone") || !strings.Contains(c, "\"effect\":\"deny\"") || strings.Contains(c, "allow") || strings.Contains(c, "mcp") {
			return 10
		}
		fmt.Println("{\"type\":\"text\",\"part\":{\"text\":\"done\"}}")
		fmt.Println("{\"type\":\"step_finish\",\"part\":{\"reason\":\"stop\"}}")
	default:
		return 11
	}
	return 0
}

func fixtureAgents(t *testing.T, home string) config.AgentsConfig {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(home, "draft-fixture")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if err := os.Symlink(exe, bin); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig().Agents
	cfg.Codex.Binary, cfg.Claude.Binary, cfg.OpenCode.Binary = bin, bin, bin
	cfg.Pi.Binary, cfg.DSH.Binary, cfg.ZCode.Binary, cfg.WorkBuddy.Binary = bin, bin, bin, bin
	cfg.Codex.SandboxMode, cfg.Claude.PermissionMode = "yolo", "bypassPermissions"
	return cfg
}

func TestModelAdminDMProbeUsesActualPermissions(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	eng := NewEngine(fixtureAgents(t, home), DefaultPoolOptions())
	defer eng.Close()
	for _, name := range []string{"codex", "claude", "opencode"} {
		s := Selection{Agent: name, Model: "vendor/route"}
		if st := eng.CheckSelection(t.Context(), nil, s); !st.Available {
			t.Errorf("%s admin DM rejected: %s", name, st.Error)
		}
		if st := eng.CheckSelection(t.Context(), config.DefaultConfig(), s); st.Available {
			t.Errorf("%s missing scoped flags accepted", name)
		}
	}
	if st := eng.CheckSelection(t.Context(), nil, Selection{Agent: "claude", Effort: "high"}); st.Available {
		t.Fatal("accepted missing DM effort flag")
	}
}

func TestCheckScopesSeparatesAdminMemberAndGroup(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	cfg := config.DefaultConfig()
	cfg.Agents = fixtureAgents(t, home)
	cfg.Agents.Codex.SandboxMode, cfg.Agents.Claude.PermissionMode = "read-only", "dontAsk"
	cfg.GroupMode = "native-full"
	eng := NewEngine(cfg.Agents, PoolOptions{})
	defer eng.Close()
	for _, policy := range []string{"admin_only", "open"} {
		cfg.DMPolicy = policy
		checks := eng.CheckScopes(t.Context(), cfg)
		if len(checks) != 7 {
			t.Fatal("missing adapter")
		}
		for _, c := range checks {
			name := c.Group.Name
			nativeFixture := name == "claude" || name == "codex"
			if c.Group.Available != nativeFixture || c.AdminDM.Available != (name == "opencode") {
				t.Fatalf("wrong native or DM probe for %s: %+v", name, c)
			}
			if c.MemberDM == nil != (policy == "admin_only") || c.MemberDM != nil && c.MemberDM.Available {
				t.Fatalf("wrong member DM probe for %s", name)
			}
			if c.ReadyForDefault() != (nativeFixture && policy == "admin_only") {
				t.Fatalf("incorrect default eligibility: %+v", c)
			}
			if name == "codex" && !strings.Contains(c.AdminDM.Hint(), "--config") ||
				name == "claude" && !strings.Contains(c.AdminDM.Hint(), "--permission-mode") ||
				name == "opencode" && !strings.Contains(c.Group.Hint(), "--standalone") {
				t.Fatalf("missing role-specific explanation: %+v", c)
			}
		}
	}
	st := CheckBinaryVersion(t.Context(), "uninstalled", filepath.Join(home, "absent-secret.exe"))
	if !strings.Contains(st.Hint(), "PATH") || strings.Contains(st.Hint(), "absent-secret") {
		t.Fatal("missing CLI explanation leaked a local path or lost the recovery step")
	}
}

func TestDraftCLIIsolation(t *testing.T) {
	home := t.TempDir()
	testcli.Isolate(t, home)
	t.Setenv("DOCK_MARKER", "not-inherited")
	t.Setenv("HTTP_PROXY", "synthetic-value")
	putFixture(t, filepath.Join(home, ".codex", "config.toml"), "sandbox_mode = \"danger-full-access\"\n[mcp_servers.forbidden]\ncommand = \"host-only\"\n")
	cfg := fixtureAgents(t, home)
	cfg.Claude.UseModelSettings = false
	for _, args := range []*[]string{&cfg.Codex.ExtraArgs, &cfg.Claude.ExtraArgs, &cfg.OpenCode.ExtraArgs} {
		*args = []string{"--admin-only"}
	}
	eng := NewEngine(cfg, DefaultPoolOptions())
	defer eng.Close()
	for _, name := range []string{"codex", "claude", "opencode"} {
		t.Run(name, func(t *testing.T) {
			out, err := eng.Draft(t.Context(), Selection{Agent: name}, "summarize", "sample-input", []string{"HTTP_PROXY"})
			if err != nil || out != "done" {
				t.Fatalf("synthetic draft failed: %v", err)
			}
			if out, err := eng.Draft(t.Context(), Selection{Agent: name}, "summarize", "sample-input invoke-tool", []string{"HTTP_PROXY"}); err == nil || out != "" {
				t.Error("accepted tool activity without a valid audit ID")
			}
			if name == "claude" {
				if out, err := eng.Draft(t.Context(), Selection{Agent: name}, "summarize", "sample-input orphan-result", []string{"HTTP_PROXY"}); err == nil || out != "" {
					t.Error("accepted a tool result without its starting event")
				}
			}
		})
	}
}
