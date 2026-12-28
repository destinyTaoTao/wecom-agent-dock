package agent

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/subprocess"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

// 只构造用于脱敏测试的 PEM 边界，正文使用占位字符。
const (
	fixturePEMStart      = "-----BEGIN "
	fixturePKCS8Header   = fixturePEMStart + "PRIVATE KEY-----"
	fixtureRSAHeader     = fixturePEMStart + "RSA PRIVATE KEY-----"
	fixtureECHeader      = fixturePEMStart + "EC PRIVATE KEY-----"
	fixtureOpenSSHHeader = fixturePEMStart + "OPENSSH PRIVATE KEY-----"
)

func TestTerminalErrorOverridesProgress(t *testing.T) {
	for _, c := range []struct {
		name, body string
		f          func(io.Reader, string, EventFunc) (*TurnResult, error)
	}{
		{"codex", `{"type":"item.completed","item":{"type":"agent_message","phase":"commentary","text":"checking"}}
{"type":"turn.failed","error":{"message":"denied"}}`, parseCodexJSONL},
		{"claude", `{"type":"assistant","message":{"content":[{"type":"text","text":"checking"}]}}
{"type":"result","is_error":true,"result":"denied"}`, parseClaudeStreamJSON},
		{"opencode", `{"type":"text","part":{"text":"checking"}}
{"type":"error","message":"denied"}`, parseOpenCodeJSONL},
	} {
		r, e := c.f(strings.NewReader(c.body), "", nil)
		if e == nil {
			t.Errorf("%s failed turn returned answer=%q err=nil", c.name, r.Answer)
		}
	}
}

func TestCancellationAfterResult(t *testing.T) {
	if _, e := exec.LookPath("powershell.exe"); e != nil {
		t.Skip("Windows only")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var at time.Time
	_, e := RunProcessStream(ctx, "fake", false, ProcessSpec{Binary: "powershell.exe", Args: []string{"-NoProfile", "-Command", "Write-Output 'ok'; Start-Sleep -Milliseconds 1600"}}, func(r io.Reader) (*TurnResult, error) {
		var b [1]byte
		if _, err := r.Read(b[:]); err != nil {
			return nil, err
		}
		at = time.Now()
		time.AfterFunc(100*time.Millisecond, cancel)
		return &TurnResult{Answer: "ok"}, nil
	})
	if at.IsZero() {
		t.Fatal(e)
	}
	if !errors.Is(e, context.Canceled) || time.Since(at) > time.Second {
		t.Errorf("cancel at 100ms, wait lasted %v, err=%v", time.Since(at), e)
	}
}

type midTurnFailure struct {
	stubPersistentAdapter
	executions int
}
type pendingSession struct {
	stubPersistentSession
	owner *midTurnFailure
}

func (p *pendingSession) SendTurn(_ context.Context, _ TurnRequest, emit EventFunc) (*TurnResult, error) {
	p.owner.executions++
	emit(Event{Kind: EventStage, Stage: "tool done"})
	return nil, io.ErrUnexpectedEOF
}

func (a *midTurnFailure) OpenSession(_ context.Context, _ TurnRequest) (PersistentSession, error) {
	return &pendingSession{owner: a}, nil
}

func TestNeverReplayAfterDispatch(t *testing.T) {
	a := &midTurnFailure{}
	e := &Engine{adapters: map[string]Adapter{}, pool: NewSessionPool(DefaultPoolOptions())}
	defer e.Close()
	e.Register(a)
	_, err := e.RunTurn(context.Background(), TurnRequest{Agent: "claude", SessionKey: "g:u:claude", PromptInput: PromptInput{Question: "question"}}, nil)
	if a.executions != 1 || a.oneShotCalls != 0 || err == nil {
		t.Errorf("replayed after progress: warm=%d, oneShot=%d, err=%v", a.executions, a.oneShotCalls, err)
	}
}

func TestGroupLaunchIgnoresPrivateOverrides(t *testing.T) {
	cfg := config.DefaultConfig().Agents
	cfg.Claude.PermissionMode = "bypassPermissions"
	cfg.Codex.SandboxMode = "yolo"
	cfg.Claude.ExtraArgs = []string{"--unsafe-test"}
	cfg.Codex.ExtraArgs = []string{"--unsafe-test"}
	cfg.OpenCode.ExtraArgs = []string{"--unsafe-test"}
	for _, admin := range []bool{false, true} {
		r := TurnRequest{PromptInput: PromptInput{IsGroup: true, IsAdmin: admin}}
		for name, args := range map[string][]string{
			"claude":   NewClaudeAdapter(cfg.Claude).buildBaseArgs(r, "", true),
			"codex":    NewCodexAdapter(cfg.Codex).buildArgs(r),
			"opencode": NewOpenCodeAdapter(cfg.OpenCode).buildArgs(r),
		} {
			flags := strings.Join(args, " ")
			for _, bad := range []string{"--dangerously", "--unsafe-test", "--auto"} {
				if strings.Contains(flags, bad) {
					t.Errorf("%s: unsafe group args %s", name, flags)
				}
			}
		}
	}
}

func TestProtectedSessionHomeAndToolSelection(t *testing.T) {
	base := t.TempDir()
	t.Setenv("USERPROFILE", base)
	t.Setenv("HOME", base)
	t.Setenv("WECOM_BOT_SECRET", "test-value")
	t.Setenv("CLAUDECODE", "1")
	r := TurnRequest{GroupDir: filepath.Join(base, "bot", "groups", "test"), WorkDir: filepath.Join(base, "work"), SessionKey: "test:u:codex", ReadOnlyMCP: map[string]config.ReadOnlyServer{"gitnexus": {URL: "https://example.invalid/mcp", Tools: []string{"query"}}}}
	home, e := r.codexHome("")
	if e != nil {
		t.Fatal(e)
	}
	data, e := os.ReadFile(filepath.Join(home, "config.toml"))
	if e != nil {
		t.Fatal(e)
	}
	for _, part := range []string{"group_read", "enabled = false", "enabled_tools = [\"query\"]", "[mcp_servers.gitnexus]"} {
		if !strings.Contains(string(data), part) {
			t.Fatal("missing policy", part)
		}
	}
	if runtime.GOOS == "windows" {
		if !strings.Contains(string(data), `sandbox = "unelevated"`) || strings.Contains(string(data), `= "deny"`) {
			t.Fatalf("Windows codex config must use unelevated sandbox without deny-read rules:\n%s", string(data))
		}
	}
	r.SessionKey = "test:v:codex"
	other, e := r.codexHome("")
	if e != nil || other == home {
		t.Fatal("home collision", e)
	}
	a := NewClaudeAdapter(config.ClaudeConfig{Env: map[string]string{"UNSAFE": "1"}})
	env, e := a.buildEnv(r)
	if e != nil {
		t.Fatal(e)
	}
	if env["CLAUDE_CONFIG_DIR"] == "" || env["CLAUDE_CODE_DISABLE_AUTO_MEMORY"] != "1" {
		t.Fatal("not isolated")
	}
	for _, v := range processEnv(true, nil, env) {
		k, _, _ := strings.Cut(v, "=")
		if k == "WECOM_BOT_SECRET" || k == "CLAUDECODE" || k == "UNSAFE" {
			t.Error("leaked", k)
		}
	}
	args := strings.Join(a.buildBaseArgs(r, "", true), " ")
	for _, part := range []string{"--restricted", "--strict-mcp-config", "mcp__gitnexus__query", "--permission-mode dontAsk"} {
		if !strings.Contains(args, part) {
			t.Error(part)
		}
	}
}

func TestNonZeroExitWithAnswer(t *testing.T) {
	if _, e := exec.LookPath("powershell.exe"); e != nil {
		t.Skip("Windows only")
	}
	_, e := RunProcessStream(context.Background(), "fake", false, ProcessSpec{Binary: "powershell.exe", Args: []string{"-NoProfile", "-Command", "exit 4"}}, func(io.Reader) (*TurnResult, error) { return &TurnResult{Answer: "partial"}, nil })
	if e == nil || errors.Is(e, context.Canceled) {
		t.Fatal("exit lost")
	}
}

func TestLinkedLoginReuse(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "fixture")
	if err := os.WriteFile(src, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	r := TurnRequest{GroupDir: filepath.Join(base, "groups", "g"), SessionKey: "g:u:agent"}
	for i := 0; i < 2; i++ {
		home, e := r.privateHome("test", "login", src)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = os.Readlink(filepath.Join(home, "login")); e != nil {
			t.Fatal(e)
		}
	}
}

func TestRestrictedModelAndMCPAuth(t *testing.T) {
	base := t.TempDir()
	t.Setenv("USERPROFILE", base)
	t.Setenv("HOME", base)
	t.Setenv("GITNEXUS_MCP_TOKEN", "fixture-only-value")
	if err := os.MkdirAll(filepath.Join(base, ".claude"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, ".claude", "settings.json"), []byte(`{"env":{"ANTHROPIC_API_KEY":"test-model-key","ANTHROPIC_MODEL":"model","RUN_HOOK":"no","CLAUDE_CODE_AUTO_MODE_SERVER":"no"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	r := TurnRequest{SessionKey: "g:u:claude", GroupDir: filepath.Join(base, "bot", "groups", "g"), WorkDir: filepath.Join(base, "work"), ReadOnlyMCP: map[string]config.ReadOnlyServer{"gitnexus": {URL: "https://example.invalid", Tools: []string{"query"}, DisabledTools: []string{"rename"}, BearerEnv: "GITNEXUS_MCP_TOKEN"}}}
	a := NewClaudeAdapter(config.ClaudeConfig{UseModelSettings: true})
	env, e := a.buildEnv(r)
	if e != nil || env["ANTHROPIC_API_KEY"] != "test-model-key" || env["RUN_HOOK"] != "" || env["CLAUDE_CODE_AUTO_MODE_SERVER"] != "" || env["GITNEXUS_MCP_TOKEN"] != "fixture-only-value" {
		t.Fatal("unexpected environment", e)
	}
	args := strings.Join(a.buildBaseArgs(r, "", true), " ")
	if strings.Contains(args, "fixture-only-value") || strings.Contains(args, "test-model-key") || !strings.Contains(args, "Bearer $"+"{GITNEXUS_MCP_TOKEN}") || !strings.Contains(args, "--disallowedTools mcp__gitnexus__rename") {
		t.Fatal("unsafe arguments")
	}
	home, e := r.codexHome("")
	if e != nil {
		t.Fatal(e)
	}
	raw, e := os.ReadFile(filepath.Join(home, "config.toml"))
	if e != nil || strings.Contains(string(raw), "fixture-only-value") || !strings.Contains(string(raw), `bearer_token_env_var = "GITNEXUS_MCP_TOKEN"`) {
		t.Fatal("incorrect bearer reference")
	}
}

func TestClaudeToolEvidenceMatchesResultsByID(t *testing.T) {
	stream := strings.Join([]string{
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"a","name":"mcp__gitnexus_demo__query"},{"type":"tool_use","id":"b","name":"mcp__gitnexus_demo__query"},{"type":"tool_use","id":"c","name":"Read"}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"b","is_error":true,"content":"private"},{"type":"tool_result","tool_use_id":"a","content":"private"},{"type":"tool_result","tool_use_id":"a","content":"private"}]}}`,
		`{"type":"result","subtype":"success","result":"done"}`,
	}, "\n")
	r, e := parseClaudeStreamJSON(strings.NewReader(stream), "", nil)
	if e != nil || r.ToolReturns != 1 || r.ToolFailures != 1 || r.ToolCalls != 3 {
		t.Fatal("missing or double-counted tool outcome")
	}
}

func TestClaudeMCPConfigFileAndDeterministicOrder(t *testing.T) {
	base := t.TempDir()
	t.Setenv("USERPROFILE", base)
	t.Setenv("HOME", base)
	t.Setenv("GITNEXUS_MCP_TOKEN", "secret-should-never-appear")
	r := TurnRequest{
		SessionKey: "g:u:claude",
		GroupDir:   filepath.Join(base, "bot", "groups", "g"),
		WorkDir:    filepath.Join(base, "work"),
		ReadOnlyMCP: map[string]config.ReadOnlyServer{
			"z_srv":    {URL: "http://127.0.0.1:9002/mcp", Tools: []string{"t2"}},
			"gitnexus": {URL: "http://127.0.0.1:9001/mcp", Tools: []string{"query"}, DisabledTools: []string{"rename"}, BearerEnv: "GITNEXUS_MCP_TOKEN"},
		},
	}
	mcpFile, err := r.writeClaudeMCPFile(base)
	if err != nil || mcpFile == "" {
		t.Fatalf("writeClaudeMCPFile failed: %q %v", mcpFile, err)
	}
	raw, err := os.ReadFile(mcpFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "secret-should-never-appear") || !strings.Contains(string(raw), "Bearer $"+"{GITNEXUS_MCP_TOKEN}") {
		t.Fatalf("unsafe mcp.json contents: %s", string(raw))
	}
	a := NewClaudeAdapter(config.ClaudeConfig{})
	args1 := strings.Join(a.buildBaseArgsWithMCP(r, "", mcpFile, true), " ")
	args2 := strings.Join(a.buildBaseArgsWithMCP(r, "", mcpFile, true), " ")
	if args1 != args2 {
		t.Fatalf("non-deterministic claude args:\n%s\nvs\n%s", args1, args2)
	}
	if !strings.Contains(args1, "--mcp-config "+mcpFile) || strings.Contains(args1, `"mcpServers"`) {
		t.Fatalf("expected file-based --mcp-config, got %s", args1)
	}
	if strings.Index(args1, "mcp__gitnexus__query") > strings.Index(args1, "mcp__z_srv__t2") {
		t.Fatalf("expected sorted MCP tools order: %s", args1)
	}
}

func TestTrustedGroupModeClaudeAndCodexArgs(t *testing.T) {
	base := t.TempDir()
	cfg := config.DefaultConfig().Agents
	cfg.Claude.PermissionMode = "bypassPermissions"
	cfg.Codex.SandboxMode = "yolo"
	r := TurnRequest{
		TrustedGroup: true,
		SessionKey:   "g:u:claude",
		GroupDir:     filepath.Join(base, "groups", "g"),
		WorkDir:      filepath.Join(base, "work"),
		ReadOnlyMCP: map[string]config.ReadOnlyServer{
			"toolbox-sit6": {URL: "http://127.0.0.1:19085/mcp", Tools: []string{"activity-execute-sql"}, DisabledTools: []string{"redis-del"}},
		},
		PromptInput: PromptInput{IsGroup: true, IsAdmin: true, TrustedGroup: true},
	}
	if r.restricted() {
		t.Fatal("TrustedGroup should not be restricted")
	}
	mcpFile, err := r.writeClaudeMCPFile("")
	if err != nil || mcpFile == "" {
		t.Fatalf("expected trusted claude mcp.json file, got %q %v", mcpFile, err)
	}
	cArgs := strings.Join(NewClaudeAdapter(cfg.Claude).buildBaseArgsWithMCP(r, "", mcpFile, true), " ")
	if strings.Contains(cArgs, "--dangerously") || !strings.Contains(cArgs, "--strict-mcp-config") || !strings.Contains(cArgs, "--permission-mode dontAsk") || !strings.Contains(cArgs, "--tools ToolSearch,Skill ") || !strings.Contains(cArgs, "--allowedTools ToolSearch,Skill,mcp__") || !strings.Contains(cArgs, "mcp__toolbox-sit6__activity-execute-sql") || strings.Contains(cArgs, "--restricted") || strings.Contains(cArgs, "--disable-slash-commands") {
		t.Fatalf("trusted claude should allow native skills and guarded MCP only: %s", cArgs)
	}
	if !strings.Contains(cArgs, "--mcp-config "+mcpFile) || !strings.Contains(cArgs, "--disallowedTools mcp__toolbox-sit6__redis-del") {
		t.Fatalf("trusted claude must still mount mcp.json and keep disabled write tools blocked: %s", cArgs)
	}
	xArgs := strings.Join(NewCodexAdapter(cfg.Codex).buildArgs(r), " ")
	if strings.Contains(xArgs, "--dangerously") || !strings.Contains(xArgs, "--strict-config") || !strings.Contains(xArgs, "--ignore-rules") {
		t.Fatalf("trusted codex missing scoped policy: %s", xArgs)
	}
	home, err := r.codexHome(filepath.Join(base, "personal"))
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(home, "config.toml"))
	if err != nil || !strings.Contains(string(data), "[permissions.group_read.network]\nenabled = false") || strings.Contains(string(data), "enabled = true") || !strings.Contains(string(data), `enabled_tools = ["activity-execute-sql"]`) || strings.Contains(string(data), "redis-del") {
		t.Fatal("invalid trusted network/tools")
	}
	// In group_mode=trusted, authorized ordinary group members also get trusted troubleshooting.
	r.PromptInput.IsAdmin = false
	if r.restricted() || !r.trustedOperator() {
		t.Fatal("trusted group member should be allowed trusted troubleshooting")
	}
	// Ordinary DMs must NEVER be elevated by TrustedGroup.
	r.PromptInput.IsGroup = false
	if !r.restricted() || r.trustedOperator() {
		t.Fatal("stale trust flag elevated DM")
	}
	// Without TrustedGroup (group_mode=restricted), group members stay restricted.
	r.TrustedGroup = false
	r.PromptInput.IsGroup = true
	if !r.restricted() || r.trustedOperator() {
		t.Fatal("restricted group member was not restricted")
	}
}

func TestProcessEnvRejectsCredentialOverrides(t *testing.T) {
	for _, restricted := range []bool{true, false} {
		for _, k := range []string{"WECOM_BOT_SECRET", "WECOM_BOT_ID", "CLAUDECODE"} {
			t.Setenv(k, "fixture")
			env := processEnv(restricted, nil, map[string]string{k: "override"})
			for _, pair := range env {
				key, _, _ := strings.Cut(pair, "=")
				if strings.EqualFold(key, k) {
					t.Fatal("credential transmitted")
				}
			}
		}
	}

	// P1-01: In trusted group mode, the loopback guard proxy must authenticate
	// upstream while the spawned CLI subprocess environment must NOT inherit
	// any MCP bearer token variable (selected, unselected, zero-MCP, or casing overrides).
	base := t.TempDir()
	t.Setenv("USERPROFILE", base)
	t.Setenv("HOME", base)
	t.Setenv("REVIEWONLY_MCP_TOKEN", "reviewonly-fixture-marker")
	t.Setenv("OTHER_API_TOKEN", "other-fixture-marker")

	var upstreamAuth atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[]}}`))
	}))
	defer upstream.Close()

	assertNoTokens := func(t *testing.T, label string, env []string) {
		t.Helper()
		for _, pair := range env {
			key, _, _ := strings.Cut(pair, "=")
			if strings.EqualFold(key, "REVIEWONLY_MCP_TOKEN") || strings.EqualFold(key, "OTHER_API_TOKEN") {
				t.Fatalf("%s inherited forbidden MCP bearer variable %s", label, key)
			}
		}
	}

	cl := NewClaudeAdapter(config.ClaudeConfig{})
	cx := NewCodexAdapter(config.CodexConfig{})

	// Case 1: Selected MCP server + unselected server token in DropEnvVars.
	req := TurnRequest{
		TrustedGroup: true,
		SessionKey:   "g:member:claude",
		GroupDir:     filepath.Join(base, "bot", "groups", "g"),
		WorkDir:      filepath.Join(base, "work"),
		DropEnvVars:  []string{"OTHER_API_TOKEN", "REVIEWONLY_MCP_TOKEN"},
		ReadOnlyMCP: map[string]config.ReadOnlyServer{
			"reviewonly": {
				URL:       upstream.URL,
				Tools:     []string{"query"},
				BearerEnv: "REVIEWONLY_MCP_TOKEN",
			},
		},
		PromptInput: PromptInput{IsGroup: true, IsAdmin: false, TrustedGroup: true},
	}
	fpBefore := cl.SessionFingerprint(req)
	reqExtraDrop := req
	reqExtraDrop.DropEnvVars = append(append([]string{}, req.DropEnvVars...), "NEW_SERVER_TOKEN")
	if fpAfter := cl.SessionFingerprint(reqExtraDrop); fpAfter == fpBefore {
		t.Fatal("SessionFingerprint did not change when credential drop list changed")
	}
	// Changing secret value must NOT leak into fingerprint (only variable names matter).
	t.Setenv("REVIEWONLY_MCP_TOKEN", "reviewonly-fixture-marker-v2")
	if fpValChanged := cl.SessionFingerprint(req); fpValChanged != fpBefore {
		t.Fatal("SessionFingerprint must depend on var names, never secret values")
	}
	t.Setenv("REVIEWONLY_MCP_TOKEN", "reviewonly-fixture-marker")

	stopMCP, err := req.guardMCP()
	if err != nil {
		t.Fatalf("guardMCP failed: %v", err)
	}
	defer stopMCP()

	svc := req.ReadOnlyMCP["reviewonly"]
	if svc.BearerEnv != "" {
		t.Fatalf("guardMCP left BearerEnv on CLI server config: %q", svc.BearerEnv)
	}
	// Verify proxy still authenticates upstream with the real bearer token.
	resp, err := http.Post(svc.URL, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatalf("proxy tools/list failed: %v", err)
	}
	resp.Body.Close()
	if got, _ := upstreamAuth.Load().(string); got != "Bearer reviewonly-fixture-marker" {
		t.Fatalf("proxy failed to inject upstream auth header, got %q", got)
	}

	// Claude one-shot & warm subprocess env (plus casing override attempt).
	clEnv, err := cl.buildEnv(req)
	if err != nil {
		t.Fatalf("claude buildEnv failed: %v", err)
	}
	clEnv["reviewonly_mcp_token"] = "sneaky-lower-override"
	clEnv["other_api_token"] = "sneaky-other-override"
	clDrop := req.droppedEnvVars("CLAUDECODE", "WECOM_BOT_SECRET", "WECOM_BOT_ID")
	assertNoTokens(t, "trusted Claude (selected+unselected)", processEnv(req.restricted(), clDrop, clEnv))

	// Codex subprocess env + config.toml exclude list.
	cxReq := req
	cxReq.SessionKey = "g:member:codex"
	cxHome, err := cxReq.codexHome("")
	if err != nil {
		t.Fatalf("codexHome failed: %v", err)
	}
	cxToml, err := os.ReadFile(filepath.Join(cxHome, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(cxToml), `"REVIEWONLY_MCP_TOKEN"`) || !strings.Contains(string(cxToml), `"OTHER_API_TOKEN"`) {
		t.Fatalf("codex config.toml missing MCP bearer excludes:\n%s", string(cxToml))
	}
	cxOverrides := map[string]string{
		"CODEX_HOME":           cxHome,
		"reviewonly_mcp_token": "sneaky-codex-override",
	}
	cxReq.addMCPEnv(cxOverrides)
	_ = cx
	assertNoTokens(t, "trusted Codex (selected+unselected)", processEnv(cxReq.restricted(), cxReq.droppedEnvVars("WECOM_BOT_SECRET", "WECOM_BOT_ID"), cxOverrides))

	// Case 2: Zero MCP mounted on this turn, but DropEnvVars still carries configured MCP token names.
	noMCPReq := TurnRequest{
		TrustedGroup: true,
		SessionKey:   "g:member:claude",
		GroupDir:     filepath.Join(base, "bot", "groups", "g"),
		WorkDir:      filepath.Join(base, "work"),
		DropEnvVars:  []string{"REVIEWONLY_MCP_TOKEN", "OTHER_API_TOKEN"},
		PromptInput:  PromptInput{IsGroup: true, IsAdmin: false, TrustedGroup: true},
	}
	assertNoTokens(t, "trusted zero-MCP", processEnv(noMCPReq.restricted(), noMCPReq.droppedEnvVars("CLAUDECODE", "WECOM_BOT_SECRET", "WECOM_BOT_ID"), nil))

	// Case 3: Ordinary DM remains strictly restricted and strips MCP token vars.
	dmReq := noMCPReq
	dmReq.PromptInput.IsGroup = false
	if !dmReq.restricted() {
		t.Fatal("ordinary DM must remain restricted")
	}
	assertNoTokens(t, "ordinary DM", processEnv(dmReq.restricted(), dmReq.droppedEnvVars("CLAUDECODE", "WECOM_BOT_SECRET", "WECOM_BOT_ID"), nil))

	// Case 4: Admin DM keeps direct MCP bearer passthrough.
	adminDM := TurnRequest{
		SessionKey: "dm:admin:claude",
		GroupDir:   filepath.Join(base, "bot", "groups", "dm"),
		WorkDir:    filepath.Join(base, "work"),
		ReadOnlyMCP: map[string]config.ReadOnlyServer{
			"reviewonly": {URL: upstream.URL, Tools: []string{"query"}, BearerEnv: "REVIEWONLY_MCP_TOKEN"},
		},
		PromptInput: PromptInput{IsGroup: false, IsAdmin: true},
	}
	adminEnv, err := cl.buildEnv(adminDM)
	if err != nil {
		t.Fatalf("admin DM buildEnv failed: %v", err)
	}
	adminProcEnv := processEnv(adminDM.restricted(), adminDM.droppedEnvVars("CLAUDECODE", "WECOM_BOT_SECRET", "WECOM_BOT_ID"), adminEnv)
	foundAdminToken := false
	for _, pair := range adminProcEnv {
		if key, _, _ := strings.Cut(pair, "="); strings.EqualFold(key, "REVIEWONLY_MCP_TOKEN") {
			foundAdminToken = true
		}
	}
	if !foundAdminToken {
		t.Fatal("admin DM lost MCP bearer passthrough")
	}
}

func TestClaudeTrustedCleanHomeAndLiveSkillMirroring(t *testing.T) {
	base := t.TempDir()
	t.Setenv("USERPROFILE", base)
	t.Setenv("HOME", base)

	// Fake user Claude settings with noisy desktop hooks & plugins.
	if err := os.MkdirAll(filepath.Join(base, ".claude", "skills"), 0700); err != nil {
		t.Fatal(err)
	}
	settingsJSON := `{
		"env": {
			"ANTHROPIC_API_KEY": "test-key",
			"ANTHROPIC_MODEL": "deepseek-v4.1-flash[1m]",
			"UNSAFE_DESKTOP_VAR": "should-not-copy"
		},
		"hooks": {"SessionStart": [{"hooks": [{"type": "command", "command": "desktop-agent-hook.exe"}]}]},
		"enabledPlugins": {"superpowers@claude-plugins-official": true},
		"statusLine": {"type": "command", "command": "ccstatusline"}
	}`
	if err := os.WriteFile(filepath.Join(base, ".claude", "settings.json"), []byte(settingsJSON), 0600); err != nil {
		t.Fatal(err)
	}
	// Populate live skills across .agents/skills and .codex/skills plus hidden, excluded & dangling entries.
	for _, p := range []string{
		filepath.Join(base, ".agents", "skills", "demo-logs-query", "SKILL.md"),
		filepath.Join(base, ".agents", "skills", "lark-doc", "SKILL.md"),
		filepath.Join(base, ".agents", "skills", ".system", "SKILL.md"),
		filepath.Join(base, ".codex", "skills", "demo-business-diff", "SKILL.md"),
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("# skill\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.Symlink(filepath.Join(base, ".agents", "skills", "does-not-exist"), filepath.Join(base, ".claude", "skills", "demo-dubbo-invoke"))

	r := TurnRequest{
		TrustedGroup:         true,
		SkillExcludePrefixes: []string{"lark-", "desktop-"},
		SessionKey:           "g:member:claude",
		GroupDir:             filepath.Join(base, "bot", "groups", "g"),
		WorkDir:              filepath.Join(base, "work"),
		ReadOnlyMCP:          map[string]config.ReadOnlyServer{"toolbox-sit6": {URL: "http://127.0.0.1:19085/mcp", Tools: []string{"activity-execute-sql"}}},
		PromptInput:          PromptInput{IsGroup: true, IsAdmin: false, TrustedGroup: true},
	}
	a := NewClaudeAdapter(config.ClaudeConfig{UseModelSettings: true, Model: "deepseek-v4.1-flash[1m]", Effort: "max"})
	env, err := a.buildEnv(r)
	if err != nil {
		t.Fatal(err)
	}
	dir := env["CLAUDE_CONFIG_DIR"]
	if dir == "" {
		t.Fatal("expected clean CLAUDE_CONFIG_DIR for trusted group")
	}
	rawSettings, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(rawSettings)
	// Model auth env must be injected via subprocess env overrides, NEVER written to on-disk settings.json.
	if env["ANTHROPIC_API_KEY"] != "test-key" || env["ANTHROPIC_MODEL"] != "deepseek-v4.1-flash[1m]" {
		t.Fatalf("trusted buildEnv missing model/auth env overrides: %+v", env)
	}
	if env["UNSAFE_DESKTOP_VAR"] != "" {
		t.Fatalf("trusted buildEnv leaked unsafe desktop var: %+v", env)
	}
	for _, bad := range []string{"test-key", "ANTHROPIC_API_KEY", "deepseek-v4.1-flash[1m]", "desktop-agent-hook", "superpowers", "statusLine", "UNSAFE_DESKTOP_VAR"} {
		if strings.Contains(s, bad) {
			t.Fatalf("clean settings.json leaked secret or desktop noise %q: %s", bad, s)
		}
	}
	var parsedSettings map[string]any
	if err := json.Unmarshal(rawSettings, &parsedSettings); err != nil || len(parsedSettings) != 0 {
		t.Fatalf("expected minimal empty settings.json, got %q (err=%v)", s, err)
	}
	for _, want := range []string{"demo-logs-query", "demo-business-diff"} {
		if _, err := os.Stat(filepath.Join(dir, "skills", want, "SKILL.md")); err != nil {
			t.Fatalf("expected mirrored live skill %s: %v", want, err)
		}
	}
	for _, skip := range []string{".system", "demo-dubbo-invoke", "lark-doc"} {
		if _, err := os.Lstat(filepath.Join(dir, "skills", skip)); !os.IsNotExist(err) {
			t.Fatalf("unexpected mirrored skill %s", skip)
		}
	}
	rawArgs := a.buildBaseArgsWithMCP(r, "", filepath.Join(dir, "mcp.json"), true)
	args := strings.Join(rawArgs, " ")
	for _, want := range []string{"--include-partial-messages", "--tools ToolSearch,Skill", "--setting-sources user", "disableAllHooks", "--model deepseek-v4.1-flash[1m]", "--effort max"} {
		if !strings.Contains(args, want) {
			t.Fatalf("missing trusted claude arg %q in %s", want, args)
		}
	}
	// With SkillExcludePrefixes configured (and <= 120 mirrored skills), --add-dir
	// must converge to individual mirrored skill directories instead of parent roots.
	var addDirs []string
	for i := 0; i < len(rawArgs)-1; i++ {
		if rawArgs[i] == "--add-dir" {
			addDirs = append(addDirs, normalizePathForCompare(rawArgs[i+1]))
		}
	}
	hasAddDir := func(p string) bool {
		want := normalizePathForCompare(p)
		for _, d := range addDirs {
			if d == want {
				return true
			}
		}
		return false
	}
	for _, wantDir := range []string{
		filepath.Join(base, ".agents", "skills", "demo-logs-query"),
		filepath.Join(base, ".codex", "skills", "demo-business-diff"),
	} {
		realDir, _ := canonicalPath(wantDir)
		if !hasAddDir(realDir) {
			t.Fatalf("missing converged mirrored skill --add-dir %q in %v", realDir, addDirs)
		}
	}
	for _, forbiddenDir := range []string{
		filepath.Join(base, ".agents", "skills"),
		filepath.Join(base, ".codex", "skills"),
		filepath.Join(base, ".claude", "skills"),
		filepath.Join(base, ".agents", "skills", "lark-doc"),
	} {
		if hasAddDir(forbiddenDir) {
			t.Fatalf("converged --add-dir unexpectedly exposed %q in %v", forbiddenDir, addDirs)
		}
	}
}

func TestClaudePartialPreviewStreamingAndToolReset(t *testing.T) {
	// Normal prose across tool_use resets cleanly and isolates subagent text.
	stream := strings.Join([]string{
		`{"type":"stream_event","parent_tool_use_id":null,"event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"先排查一下订单表和日志的异常原因……"}}}`,
		`{"type":"stream_event","parent_tool_use_id":"sub-1","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"子代理中间输出绝不应泄露到主气泡中"}}}`,
		`{"type":"stream_event","parent_tool_use_id":null,"event":{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"t1","name":"Read"}}}`,
		`{"type":"stream_event","parent_tool_use_id":null,"event":{"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"最终根因：OrderService.java:42 缺少空指针校验。"}}}`,
		`{"type":"result","subtype":"success","result":"最终根因：OrderService.java:42 缺少空指针校验。"}`,
	}, "\n")
	var previews []string
	dec := &claudeTurnDecoder{
		res: &TurnResult{},
		emit: func(ev Event) {
			if ev.Kind == EventPreview {
				previews = append(previews, ev.Text)
			}
		},
	}
	for _, line := range strings.Split(stream, "\n") {
		dec.lastPreviewAt = time.Time{}
		dec.consume([]byte(line))
	}
	if !strings.Contains(dec.res.Answer, "OrderService.java:42") {
		t.Fatalf("unexpected parse result: %+v", dec.res)
	}
	if len(previews) < 2 {
		t.Fatalf("expected >=2 EventPreviews across normal tool reset, got %d (%v)", len(previews), previews)
	}
	for _, p := range previews {
		if strings.Contains(p, "子代理中间输出") {
			t.Fatalf("subagent text leaked into main preview: %q", p)
		}
	}
	lastPreview := previews[len(previews)-1]
	if strings.Contains(lastPreview, "先排查一下订单表") || !strings.Contains(lastPreview, "OrderService.java:42") {
		t.Fatalf("normal tool_use reset failed: %q", lastPreview)
	}
}

type previewCaptureWire struct {
	frames    []string
	proactive []string
	ch        chan string
}

func (w *previewCaptureWire) ReplyStreamFrame(_ context.Context, _ wecom.ReplyContext, _, msg string, finish, _ bool) error {
	clean := wecom.RepairBoldFlanking(wecom.RedactSecrets(msg))
	w.frames = append(w.frames, clean)
	if w.ch != nil && (strings.Contains(clean, "正在生成回答") || finish) {
		select {
		case w.ch <- clean:
		default:
		}
	}
	return nil
}

func (w *previewCaptureWire) SendMarkdownConfirmed(_ context.Context, _ wecom.ReplyContext, content, _ string) (int, int, error) {
	clean := wecom.RepairBoldFlanking(wecom.RedactSecrets(content))
	w.proactive = append(w.proactive, clean)
	return 1, 1, nil
}

func TestClaudeCrossToolUnclosedPEMRedaction(t *testing.T) {
	const secretBody = "dummy-body-in-review-continued"

	// Test BOTH reset paths: content_block_start(tool_use) AND assistant.tool_use,
	// with split BEGIN/body/END deltas, verifying every emitted WeCom frame and final answer.
	for _, resetPath := range []string{"content_block_start", "assistant_tool_use"} {
		t.Run(resetPath, func(t *testing.T) {
			wire := &previewCaptureWire{ch: make(chan string, 16)}
			sr := wecom.NewStreamResponderWithConfig(context.Background(), wire, wecom.ReplyContext{}, wecom.StreamConfig{
				StreamWindow:     time.Minute,
				MinUpdateSpacing: time.Millisecond,
				ProgressInterval: time.Hour,
				MaxStreamBytes:   18000,
			})
			sr.Start("working")

			dec := &claudeTurnDecoder{
				res: &TurnResult{},
				emit: func(ev Event) {
					if ev.Kind == EventPreview {
						sr.UpdatePreview(ev.Text)
					}
				},
			}
			sendDelta := func(txt string) {
				dec.lastPreviewAt = time.Time{}
				esc, _ := json.Marshal(txt)
				dec.consume([]byte(`{"type":"stream_event","parent_tool_use_id":null,"event":{"type":"content_block_delta","delta":{"type":"text_delta","text":` + string(esc) + `}}}`))
			}

			// Split BEGIN across two chunks.
			sendDelta("-----BEGIN RSA ")
			sendDelta("PRIVATE KEY-----\n")
			select {
			case frame := <-wire.ch:
				if strings.Contains(frame, secretBody) {
					t.Fatalf("unexpected secret in first frame: %q", frame)
				}
			case <-time.After(time.Second):
				t.Fatal("first preview frame missing")
			}

			// Trigger tool reset via each code path.
			if resetPath == "content_block_start" {
				dec.consume([]byte(`{"type":"stream_event","parent_tool_use_id":null,"event":{"type":"content_block_start","content_block":{"type":"tool_use","name":"Read","id":"t1"}}}`))
			} else {
				dec.consume([]byte(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","id":"t1","input":{}}]}}`))
			}

			// Post-tool secret body + split END + safe conclusion.
			sendDelta(secretBody + "\n-----END RSA ")
			sendDelta("PRIVATE KEY-----\n安全结论：服务配置正常。")
			var lastFrame string
			deadline := time.After(time.Second)
			for !strings.Contains(lastFrame, "安全结论：服务配置正常") {
				select {
				case frame := <-wire.ch:
					if strings.Contains(frame, secretBody) {
						t.Fatalf("secret body leaked into preview frame (%s): %q", resetPath, frame)
					}
					lastFrame = frame
				case <-deadline:
					t.Fatalf("safe post-END conclusion never appeared in preview (%s); frames=%v", resetPath, wire.frames)
				}
			}

			// Final result containing only post-tool half must ALSO redact secretBody.
			dec.consume([]byte(`{"type":"result","subtype":"success","result":"` + secretBody + `\n-----END RSA PRIVATE KEY-----\n安全结论：服务配置正常。"}`))
			if strings.Contains(dec.res.Answer, secretBody) || !strings.Contains(dec.res.Answer, "安全结论：服务配置正常") {
				t.Fatalf("post-tool-only result leaked or dropped safe suffix: %q", dec.res.Answer)
			}
			_, _ = sr.Finish(context.Background(), dec.res.Answer)
			for _, f := range wire.frames {
				if strings.Contains(f, secretBody) {
					t.Fatalf("secret body found in final/preview frame: %q", f)
				}
			}
		})
	}

	// Standalone full result, unclosed-until-interrupt, multiple PEM blocks, >12KB preview truncation,
	// proactive >18KB delivery, and fresh next turn unaffected.
	t.Run("full_result_unclosed_multi_truncation_and_next_turn", func(t *testing.T) {
		// (a) Full standalone result with safe prefix before BEGIN across tool call.
		dFull := &claudeTurnDecoder{res: &TurnResult{}}
		dFull.consume([]byte(`{"type":"stream_event","parent_tool_use_id":null,"event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"安全前缀\n` + fixtureRSAHeader + `\n"}}}`))
		dFull.consume([]byte(`{"type":"stream_event","parent_tool_use_id":null,"event":{"type":"content_block_start","content_block":{"type":"tool_use","name":"Read","id":"t1"}}}`))
		dFull.consume([]byte(`{"type":"result","subtype":"success","result":"安全前缀\n` + fixtureRSAHeader + `\n` + secretBody + `\n-----END RSA PRIVATE KEY-----\n最终结论"}`))
		if strings.Contains(dFull.res.Answer, secretBody) || !strings.Contains(dFull.res.Answer, "安全前缀") || !strings.Contains(dFull.res.Answer, "最终结论") {
			t.Fatalf("standalone full result sanitization failed: %q", dFull.res.Answer)
		}

		// (b) Unclosed PEM interrupted before END must stay masked in preview AND finalize.
		var previews []string
		dUnclosed := &claudeTurnDecoder{
			res: &TurnResult{},
			emit: func(ev Event) {
				if ev.Kind == EventPreview {
					previews = append(previews, ev.Text)
				}
			},
		}
		dUnclosed.lastPreviewAt = time.Time{}
		dUnclosed.consume([]byte(`{"type":"stream_event","parent_tool_use_id":null,"event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"` + fixturePKCS8Header + `\n` + secretBody + `"}}} `))
		dUnclosed.consume([]byte(`{"type":"stream_event","parent_tool_use_id":null,"event":{"type":"content_block_start","content_block":{"type":"tool_use","name":"Read","id":"t1"}}}`))
		dUnclosed.lastPreviewAt = time.Time{}
		dUnclosed.consume([]byte(`{"type":"stream_event","parent_tool_use_id":null,"event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"` + secretBody + `-more-lines-never-closed"}}} `))
		dUnclosed.consume([]byte(`{"type":"result","subtype":"success","result":"` + secretBody + `-more-lines-never-closed"}`))
		for _, p := range previews {
			if strings.Contains(p, secretBody) {
				t.Fatalf("unclosed PEM leaked in preview: %q", p)
			}
		}
		if strings.Contains(dUnclosed.res.Answer, secretBody) {
			t.Fatalf("unclosed PEM leaked in final answer: %q", dUnclosed.res.Answer)
		}

		// (c) Multiple PEM blocks + >12KB body truncation + >18KB proactive delivery.
		bigBody := secretBody + strings.Repeat("A", 13000)
		wire := &previewCaptureWire{}
		sr := wecom.NewStreamResponderWithConfig(context.Background(), wire, wecom.ReplyContext{}, wecom.StreamConfig{
			StreamWindow:     time.Minute,
			MinUpdateSpacing: time.Millisecond,
			ProgressInterval: time.Hour,
			MaxStreamBytes:   18000,
		})
		sr.Start("working")
		dMulti := &claudeTurnDecoder{
			res: &TurnResult{},
			emit: func(ev Event) {
				if ev.Kind == EventPreview {
					sr.UpdatePreview(ev.Text)
				}
			},
		}
		dMulti.lastPreviewAt = time.Time{}
		esc1, _ := json.Marshal("头\n" + fixtureECHeader + "\n" + bigBody + "\n-----END EC PRIVATE KEY-----\n中间结论\n" + fixtureOpenSSHHeader + "\n")
		dMulti.consume([]byte(`{"type":"stream_event","parent_tool_use_id":null,"event":{"type":"content_block_delta","delta":{"type":"text_delta","text":` + string(esc1) + `}}}`))
		dMulti.consume([]byte(`{"type":"stream_event","parent_tool_use_id":null,"event":{"type":"content_block_start","content_block":{"type":"tool_use","name":"Read","id":"t2"}}}`))
		dMulti.lastPreviewAt = time.Time{}
		esc2, _ := json.Marshal(secretBody + "2\n-----END OPENSSH PRIVATE KEY-----\n末尾结论" + strings.Repeat("长正文说明。", 1200))
		dMulti.consume([]byte(`{"type":"stream_event","parent_tool_use_id":null,"event":{"type":"content_block_delta","delta":{"type":"text_delta","text":` + string(esc2) + `}}}`))
		dMulti.consume([]byte(`{"type":"result","subtype":"success","result":` + string(esc2) + `}`))
		_, _ = sr.Finish(context.Background(), dMulti.res.Answer)
		for _, f := range append(wire.frames, wire.proactive...) {
			if strings.Contains(f, secretBody) {
				t.Fatalf("multi-block / proactive delivery leaked secret: len=%d", len(f))
			}
		}
		if len(wire.proactive) == 0 || !strings.Contains(wire.proactive[0], "末尾结论") {
			t.Fatalf("expected >18KB answer via proactive delivery with safe conclusion, got %d parts", len(wire.proactive))
		}

		// (d) Fresh decoder for next turn has zero residual PEM state.
		var nextPreviews []string
		dNext := &claudeTurnDecoder{
			res: &TurnResult{},
			emit: func(ev Event) {
				if ev.Kind == EventPreview {
					nextPreviews = append(nextPreviews, ev.Text)
				}
			},
		}
		dNext.lastPreviewAt = time.Time{}
		dNext.consume([]byte(`{"type":"stream_event","parent_tool_use_id":null,"event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"下一轮正常回答内容完整可见，不受上一轮未闭合块影响。"}}}`))
		dNext.consume([]byte(`{"type":"result","subtype":"success","result":"下一轮正常回答内容完整可见，不受上一轮未闭合块影响。"}`))
		if len(nextPreviews) == 0 || !strings.Contains(nextPreviews[0], "下一轮正常回答") || !strings.Contains(dNext.res.Answer, "下一轮正常回答") {
			t.Fatalf("next turn was polluted by previous unclosed PEM: previews=%v ans=%q", nextPreviews, dNext.res.Answer)
		}
	})
}

func TestClaudeAdminDMMCPInjection(t *testing.T) {
	base := t.TempDir()
	t.Setenv("GITNEXUS_MCP_TOKEN", "admin-dm-token")
	r := TurnRequest{
		SessionKey:  "dm:admin:claude",
		GroupDir:    filepath.Join(base, "bot", "groups", "dm"),
		WorkDir:     filepath.Join(base, "work"),
		ReadOnlyMCP: map[string]config.ReadOnlyServer{"gitnexus": {URL: "http://127.0.0.1:4173/api/mcp", Tools: []string{"query"}, BearerEnv: "GITNEXUS_MCP_TOKEN"}},
		PromptInput: PromptInput{IsGroup: false, IsAdmin: true},
	}
	a := NewClaudeAdapter(config.ClaudeConfig{PermissionMode: "bypassPermissions"})
	env, err := a.buildEnv(r)
	if err != nil {
		t.Fatal(err)
	}
	if env["GITNEXUS_MCP_TOKEN"] != "admin-dm-token" {
		t.Fatal("admin DM missing MCP bearer env")
	}
	mcpFile, err := r.writeClaudeMCPFile("")
	if err != nil || mcpFile == "" {
		t.Fatalf("expected admin DM mcp.json, got %q %v", mcpFile, err)
	}
	args := strings.Join(a.buildBaseArgsWithMCP(r, "", mcpFile, true), " ")
	if !strings.Contains(args, "--dangerously-skip-permissions") || !strings.Contains(args, "--mcp-config "+mcpFile) {
		t.Fatalf("admin DM should pass unrestricted --mcp-config: %s", args)
	}
	if strings.Contains(args, "--strict-mcp-config") || strings.Contains(args, "--allowedTools") {
		t.Fatalf("admin DM should not restrict tools/MCP: %s", args)
	}
}

func TestCodexTrustedModelInheritSkillsAndWriteStateDirs(t *testing.T) {
	base := t.TempDir()
	t.Setenv("USERPROFILE", base)
	t.Setenv("HOME", base)

	codexPersonal := filepath.Join(base, ".codex")
	skillState := filepath.Join(base, ".skill-state")
	for _, d := range []string{
		codexPersonal,
		skillState,
		filepath.Join(base, ".agents", "skills", "demo-logs-query"),
		filepath.Join(codexPersonal, "skills", "demo-business-diff"),
		filepath.Join(base, "work"),
	} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(codexPersonal, "config.toml"), []byte("approval_policy = \"never\"\nmodel = \"gpt-6.3-astra\"\n[windows]\nsandbox = \"elevated\"\n"), 0600)
	_ = os.WriteFile(filepath.Join(base, ".agents", "skills", "demo-logs-query", "SKILL.md"), []byte("# logs\n"), 0600)
	_ = os.WriteFile(filepath.Join(codexPersonal, "skills", "demo-business-diff", "SKILL.md"), []byte("# diff\n"), 0600)

	r := TurnRequest{
		TrustedGroup: true,
		StateDirs:    []string{".skill-state", ".tool-cache"},
		SessionKey:   "g:member:codex",
		GroupDir:     filepath.Join(base, "bot", "groups", "g"),
		WorkDir:      filepath.Join(base, "work"),
		PromptInput:  PromptInput{IsGroup: true, IsAdmin: false, TrustedGroup: true},
	}
	home, err := r.codexHome(codexPersonal)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(home, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	cfgText := string(raw)
	if !strings.Contains(cfgText, `model = "gpt-6.3-astra"`) {
		t.Fatalf("expected inherited model in codex config.toml:\n%s", cfgText)
	}
	if runtime.GOOS != "windows" {
		if strings.Contains(cfgText, "[windows]") || strings.Contains(cfgText, `"`+filepath.ToSlash(os.TempDir())+`" = "write"`) {
			t.Fatal("Unix sandbox included Windows settings or a shared temp write grant")
		}
	}
	{
		stateReal, err := filepath.EvalSymlinks(skillState)
		if err != nil {
			t.Fatal(err)
		}
		stateSlash := filepath.ToSlash(filepath.Clean(stateReal))
		workSlash := filepath.ToSlash(filepath.Clean(r.WorkDir))
		if !strings.Contains(cfgText, `"`+stateSlash+`" = "write"`) {
			t.Fatalf("expected writable trusted state dir:\n%s", cfgText)
		}
		if strings.Contains(cfgText, `"`+workSlash+`" = "write"`) {
			t.Fatalf("code workdir must remain read-only:\n%s", cfgText)
		}
	}
	for _, want := range []string{"demo-logs-query", "demo-business-diff"} {
		if _, err := os.Stat(filepath.Join(home, "skills", want, "SKILL.md")); err != nil {
			t.Fatalf("expected codex mirrored live skill %s: %v", want, err)
		}
	}
}

func TestFriendlyToolStageDetailedSkillsAndMCP(t *testing.T) {
	cases := []struct {
		tool, input, want string
	}{
		{"mcp__toolbox-sit6__activity-execute-sql", "", "SIT6 数据库"},
		{"mcp__toolbox-sit3__redis-hgetall", "", "SIT3 Redis"},
		{"mcp__toolbox-sit10__redis-hgetall", "", "SIT10 Redis"},
		{"mcp__toolbox-stage__query-plan", "", "STAGE 数据库"},
		{"mcp__gitnexus_demo__query", "", "GitNexus"},
		{"Bash", `{"command":"python demo-logs-query/scripts/query_logs.py"}`, "服务日志"},
		{"Bash", `{"command":"python disconf_api.py get"}`, "Disconf 配置"},
		{"Bash", `{"command":"python sonar_client.py"}`, "Sonar"},
		{"Bash", `{"command":"python api-docs.py"}`, "接口文档"},
		{"Skill", `{"skill":"demo-troubleshoot"}`, "demo-troubleshoot"},
		{"Agent", `{"subagent_type":"Explore"}`, "子任务"},
	}
	for _, tc := range cases {
		got := FriendlyToolStage(tc.tool, tc.input)
		if !strings.Contains(got, tc.want) {
			t.Errorf("FriendlyToolStage(%q, %q) = %q, want substring %q", tc.tool, tc.input, got, tc.want)
		}
	}
}

func TestCodexTrustedWriteScopeAndModeIsolation(t *testing.T) {
	base := t.TempDir()
	t.Setenv("USERPROFILE", base)
	t.Setenv("HOME", base)

	dataDir := filepath.Join(base, "bot")
	groupDir := filepath.Join(dataDir, "groups", "g")
	workDir := filepath.Join(base, "work")
	extraWT := filepath.Join(base, "extra-worktree")
	skillState := filepath.Join(base, ".skill-state")
	cacheState := filepath.Join(base, ".tool-cache")
	logsSkill := filepath.Join(base, ".agents", "skills", "demo-logs-query")
	disconfSkill := filepath.Join(base, ".agents", "skills", "demo-disconf-query")
	apiSkill := filepath.Join(base, ".agents", "skills", "demo-api-test")
	customSkill := filepath.Join(base, ".agents", "skills", "custom-selflearn-skill")
	excludedSkill := filepath.Join(base, ".agents", "skills", "lark-doc")

	for _, d := range []string{groupDir, workDir, extraWT, skillState, cacheState, logsSkill, disconfSkill, apiSkill, customSkill, excludedSkill} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range []string{logsSkill, disconfSkill, apiSkill, customSkill, excludedSkill} {
		if err := os.WriteFile(filepath.Join(s, "SKILL.md"), []byte("# "+filepath.Base(s)+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	const sessionKey = "g:u:codex"
	// Seed a legacy pre-fix private/codex/<hash>/skills symlink to simulate upgrade.
	id := sha256.Sum256([]byte(sessionKey))
	legacyDir := filepath.Join(dataDir, "private", "codex", fmt.Sprintf("%x", id[:16]))
	if err := os.MkdirAll(filepath.Join(legacyDir, "skills"), 0700); err != nil {
		t.Fatal(err)
	}
	_ = os.Symlink(logsSkill, filepath.Join(legacyDir, "skills", "demo-logs-query"))

	r := TurnRequest{
		TrustedGroup:         true,
		StateDirs:            []string{".skill-state", ".tool-cache"},
		SkillExcludePrefixes: []string{"lark-"},
		SessionKey:           sessionKey,
		GroupDir:             groupDir,
		WorkDir:              workDir,
		ExtraDirs:            []string{extraWT},
		PromptInput:          PromptInput{IsGroup: true, IsAdmin: false, TrustedGroup: true},
	}

	// Step 1: Trusted mode — every mirrored (non-excluded) self-learning skill dir
	// plus runtime state dirs must be writable, while repos, worktrees, group dir,
	// parent skills root, and excluded skills must remain read-only.
	homeTrusted, err := r.codexHome("")
	if err != nil {
		t.Fatalf("trusted codexHome failed: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(homeTrusted, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	cfgText := string(raw)
	if runtime.GOOS == "windows" {
		if !strings.Contains(cfgText, `sandbox = "unelevated"`) || strings.Contains(cfgText, `= "deny"`) {
			t.Fatalf("Windows config must stay unelevated without deny rules:\n%s", cfgText)
		}
	}
	{
		var writePaths []string
		for _, line := range strings.Split(cfgText, "\n") {
			trimmed := strings.TrimSpace(line)
			if !strings.HasSuffix(trimmed, `= "write"`) {
				continue
			}
			k, _, ok := strings.Cut(trimmed, "=")
			if !ok {
				continue
			}
			unquoted, uerr := strconv.Unquote(strings.TrimSpace(k))
			if uerr == nil {
				writePaths = append(writePaths, filepath.ToSlash(filepath.Clean(unquoted)))
			}
		}
		protected := []string{
			filepath.ToSlash(filepath.Clean(excludedSkill)),
			filepath.ToSlash(filepath.Clean(filepath.Join(base, ".agents", "skills"))),
			filepath.ToSlash(filepath.Clean(workDir)),
			filepath.ToSlash(filepath.Clean(groupDir)),
			filepath.ToSlash(filepath.Clean(extraWT)),
		}
		for _, wp := range writePaths {
			wpLow := strings.ToLower(wp)
			for _, prot := range protected {
				protLow := strings.ToLower(prot)
				if wpLow == protLow || strings.HasPrefix(protLow, wpLow+"/") {
					t.Fatalf("write grant %q covers protected read-only path %q\nconfig.toml:\n%s", wp, prot, cfgText)
				}
			}
		}
		// Only dedicated state may be updated, never executable skills or CLI logins.
		for _, blocked := range []string{logsSkill, disconfSkill, apiSkill, customSkill, homeTrusted} {
			if containsNormPath(writePaths, blocked) {
				t.Fatalf("writable code or provider home: %q", blocked)
			}
		}
		for _, wantDir := range []string{skillState, cacheState} {
			wantReal, err := filepath.EvalSymlinks(wantDir)
			if err != nil {
				t.Fatal(err)
			}
			wantSlash := filepath.ToSlash(filepath.Clean(wantReal))
			if !strings.Contains(cfgText, `"`+wantSlash+`" = "write"`) {
				t.Fatalf("expected self-learning skill/state dir %q to be writable:\n%s", wantSlash, cfgText)
			}
		}
	}
	for _, wantSkill := range []string{"demo-logs-query", "custom-selflearn-skill"} {
		if _, err := os.Stat(filepath.Join(homeTrusted, "skills", wantSkill, "SKILL.md")); err != nil {
			t.Fatalf("expected mirrored skill %s in trusted home: %v", wantSkill, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(homeTrusted, "skills", "lark-doc")); !os.IsNotExist(err) {
		t.Fatal("excluded skill should not be mirrored in trusted mode")
	}

	// Step 2: Switch same SessionKey to Restricted mode -> must NOT see trusted or legacy skill mirrors.
	r.TrustedGroup = false
	r.PromptInput.TrustedGroup = false
	homeRestricted, err := r.codexHome("")
	if err != nil {
		t.Fatalf("restricted codexHome failed: %v", err)
	}
	if strings.EqualFold(filepath.Clean(homeRestricted), filepath.Clean(homeTrusted)) {
		t.Fatalf("restricted and trusted share the same CODEX_HOME %q", homeRestricted)
	}
	if _, err := os.Stat(filepath.Join(homeRestricted, "skills", "demo-logs-query", "SKILL.md")); !os.IsNotExist(err) {
		t.Fatalf("restricted CODEX_HOME still exposes trusted/legacy skill mirror")
	}

	// Step 3: Switch back to Trusted -> valid skills work, excluded stay excluded, source files untouched.
	r.TrustedGroup = true
	r.PromptInput.TrustedGroup = true
	homeTrusted2, err := r.codexHome("")
	if err != nil {
		t.Fatalf("second trusted codexHome failed: %v", err)
	}
	if !strings.EqualFold(filepath.Clean(homeTrusted2), filepath.Clean(homeTrusted)) {
		t.Fatalf("expected stable trusted home reuse: %q vs %q", homeTrusted2, homeTrusted)
	}
	if _, err := os.Stat(filepath.Join(homeTrusted2, "skills", "demo-logs-query", "SKILL.md")); err != nil {
		t.Fatalf("trusted skill missing after round-trip: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(homeTrusted2, "skills", "lark-doc")); !os.IsNotExist(err) {
		t.Fatal("excluded skill appeared after round-trip")
	}
	// Original source file must remain untouched.
	if b, err := os.ReadFile(filepath.Join(logsSkill, "SKILL.md")); err != nil || string(b) != "# demo-logs-query\n" {
		t.Fatalf("source skill file altered: %q err=%v", string(b), err)
	}
}

func parseCodexWritePaths(t *testing.T, tomlPath string) []string {
	t.Helper()
	raw, err := os.ReadFile(tomlPath)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasSuffix(trimmed, `= "write"`) {
			continue
		}
		k, _, ok := strings.Cut(trimmed, "=")
		if !ok {
			continue
		}
		u, uerr := strconv.Unquote(strings.TrimSpace(k))
		if uerr == nil {
			out = append(out, filepath.ToSlash(filepath.Clean(u)))
		}
	}
	return out
}

func TestCodexTrustedWriteScopeBoundaryLinksAndSimilarNames(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows unelevated filesystem write grants are Windows-specific")
	}
	InvalidateLiveSkillCache()
	base := t.TempDir()
	home := filepath.Join(base, "home")
	safeTmp := filepath.Join(base, "safe-tmp")
	dataDir := filepath.Join(base, "bot")
	groupDir := filepath.Join(dataDir, "groups", "g")
	groupDocs := filepath.Join(groupDir, "docs")
	repo := filepath.Join(base, "repo")
	repoSub := filepath.Join(repo, "subdir")
	repoOld := filepath.Join(base, "repo-old") // similar name to repo, must NOT be falsely blocked!
	extraWT := filepath.Join(base, "worktree-extra")
	extraWTSub := filepath.Join(extraWT, "nested")
	skillState := filepath.Join(home, ".skill-state")
	cacheState := filepath.Join(home, ".tool-cache")
	skillsRoot := filepath.Join(home, ".agents", "skills")
	activeInConfig := filepath.Join(skillsRoot, "review-skill")
	activeOutsideConfig := filepath.Join(skillsRoot, "custom-selflearn")
	excludedTarget := filepath.Join(base, "excluded-real")
	excludedTargetSub := filepath.Join(excludedTarget, "child")

	for _, d := range []string{
		home, safeTmp, groupDocs, repoSub, repoOld, extraWTSub,
		skillState, cacheState, activeInConfig, activeOutsideConfig, excludedTargetSub,
	} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range []string{activeInConfig, activeOutsideConfig, repoSub, repoOld, extraWTSub, groupDocs, excludedTarget, excludedTargetSub} {
		if err := os.WriteFile(filepath.Join(s, "SKILL.md"), []byte("# skill\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	links := [][2]string{
		{excludedTarget, filepath.Join(skillsRoot, "lark-excluded")},
		{repoSub, filepath.Join(skillsRoot, "link-repo-sub")},
		{extraWTSub, filepath.Join(skillsRoot, "link-wt-sub")},
		{groupDocs, filepath.Join(skillsRoot, "link-group-docs")},
		{excludedTarget, filepath.Join(skillsRoot, "link-excl-same")},
		{excludedTargetSub, filepath.Join(skillsRoot, "link-excl-child")},
		{repoOld, filepath.Join(skillsRoot, "link-sibling-similar")},
	}
	for _, pair := range links {
		if err := os.Symlink(pair[0], pair[1]); err != nil {
			t.Fatalf("symlink %s -> %s failed: %v", pair[1], pair[0], err)
		}
	}

	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv("TMP", safeTmp)
	t.Setenv("TEMP", safeTmp)

	r := TurnRequest{
		TrustedGroup:         true,
		StateDirs:            []string{".skill-state", ".tool-cache"},
		SkillExcludePrefixes: []string{"lark-"},
		SessionKey:           "g:member:codex",
		GroupDir:             groupDir,
		WorkDir:              repo,
		ExtraDirs:            []string{extraWT},
		SkillDirs:            []string{activeInConfig},
		PromptInput:          PromptInput{IsGroup: true, IsAdmin: false, TrustedGroup: true, ProjectRoot: repo},
	}
	homeTrusted, err := r.codexHome("")
	if err != nil {
		t.Fatalf("codexHome failed: %v", err)
	}
	tomlPath := filepath.Join(homeTrusted, "config.toml")
	rawBytes, err := os.ReadFile(tomlPath)
	if err != nil {
		t.Fatal(err)
	}
	cfgText := string(rawBytes)
	if !strings.Contains(cfgText, `sandbox = "unelevated"`) || strings.Contains(cfgText, `= "deny"`) {
		t.Fatalf("Windows config violated unelevated/no-deny invariant:\n%s", cfgText)
	}

	writePaths := parseCodexWritePaths(t, tomlPath)
	strictProtected := []string{repo, repoSub, extraWT, extraWTSub, groupDir, groupDocs, excludedTarget, excludedTargetSub}
	containerRoots := []string{home, dataDir, skillsRoot}

	for _, wp := range writePaths {
		for _, prot := range strictProtected {
			if pathsOverlap(wp, prot) {
				t.Fatalf("P2-01 A violated: write grant %q overlaps protected path %q\nconfig.toml:\n%s", wp, prot, cfgText)
			}
		}
		for _, root := range containerRoots {
			if isPathSameOrAncestor(wp, root) {
				t.Fatalf("container root %q covered by write grant %q\nconfig.toml:\n%s", root, wp, cfgText)
			}
		}
	}

	hasWrite := func(target string) bool {
		want := normalizePathForCompare(target)
		for _, wp := range writePaths {
			if normalizePathForCompare(wp) == want {
				return true
			}
		}
		return false
	}
	for _, blocked := range []string{activeInConfig, activeOutsideConfig, repoOld, homeTrusted, safeTmp} {
		if hasWrite(blocked) {
			t.Fatalf("writable code, temp or provider home: %q", blocked)
		}
	}
	for _, wantDir := range []string{skillState, cacheState} {
		if !hasWrite(wantDir) {
			t.Fatalf("P2-01 B / sibling check failed: expected write grant for %q; got %v", wantDir, writePaths)
		}
	}
}

func TestHistoricalDroppedBearerEnvsAcrossClaudeWarmCodexAndProxyAuth(t *testing.T) {
	t.Setenv("OLD_DELETED_MCP_TOKEN", "secret-old-value")
	t.Setenv("RENAMED_OLD_MCP_TOKEN", "secret-renamed-value")
	t.Setenv("NEWLIVE_MCP_TOKEN", "secret-newlive-value")

	var authedHits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret-newlive-value" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		authedHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"ping"}]}}`))
	}))
	defer up.Close()

	base := t.TempDir()
	home := filepath.Join(base, "home")
	_ = os.MkdirAll(home, 0700)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)

	req := TurnRequest{
		TrustedGroup: true,
		DropEnvVars:  []string{"OLD_DELETED_MCP_TOKEN", "RENAMED_OLD_MCP_TOKEN", "NEWLIVE_MCP_TOKEN"},
		ReadOnlyMCP: map[string]config.ReadOnlyServer{
			"newlive": {URL: up.URL, Tools: []string{"ping"}, BearerEnv: "NEWLIVE_MCP_TOKEN"},
		},
		SessionKey:  "g:member:claude",
		GroupDir:    filepath.Join(base, "bot", "groups", "g"),
		WorkDir:     filepath.Join(base, "repo"),
		PromptInput: PromptInput{IsGroup: true, IsAdmin: false, TrustedGroup: true},
	}
	_ = os.MkdirAll(req.GroupDir, 0700)
	_ = os.MkdirAll(req.WorkDir, 0700)

	// Guard proxy still authenticates upstream with NEWLIVE_MCP_TOKEN while CLI drops all bearer vars.
	stopProxy, err := req.guardMCP()
	if err != nil {
		t.Fatal(err)
	}
	defer stopProxy()

	res, err := http.Post(req.ReadOnlyMCP["newlive"].URL, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK || authedHits.Load() != 1 {
		t.Fatalf("new service proxy failed upstream auth: status=%d hits=%d", res.StatusCode, authedHits.Load())
	}

	// Claude one-shot & warm env drop check.
	procEnv := processEnv(req.restricted(), req.droppedEnvVars("CLAUDECODE", "WECOM_BOT_SECRET", "WECOM_BOT_ID"), nil)
	for _, pair := range procEnv {
		k, _, _ := strings.Cut(pair, "=")
		if strings.EqualFold(k, "OLD_DELETED_MCP_TOKEN") || strings.EqualFold(k, "RENAMED_OLD_MCP_TOKEN") || strings.EqualFold(k, "NEWLIVE_MCP_TOKEN") {
			t.Fatalf("bearer env leaked into trusted process env: %s", k)
		}
	}
	// Warm fingerprint changes when DropEnvVars changes and never contains env values.
	cl := NewClaudeAdapter(config.ClaudeConfig{})
	fpWith := cl.SessionFingerprint(req)
	reqWithout := req
	reqWithout.DropEnvVars = nil
	fpWithout := cl.SessionFingerprint(reqWithout)
	if fpWith == fpWithout {
		t.Fatal("SessionFingerprint did not change when DropEnvVars changed")
	}
	for _, secret := range []string{"secret-old-value", "secret-renamed-value", "secret-newlive-value"} {
		if strings.Contains(fpWith, secret) {
			t.Fatal("SessionFingerprint leaked env value")
		}
	}

	// Codex config.toml shell_environment_policy.exclude includes all historical & current dropped env names (never values).
	req.SessionKey = "g:member:codex"
	codexDir, err := req.codexHome("")
	if err != nil {
		t.Fatal(err)
	}
	rawToml, err := os.ReadFile(filepath.Join(codexDir, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	tomlStr := string(rawToml)
	for _, name := range []string{"OLD_DELETED_MCP_TOKEN", "RENAMED_OLD_MCP_TOKEN", "NEWLIVE_MCP_TOKEN"} {
		if !strings.Contains(tomlStr, name) {
			t.Fatalf("Codex shell_environment_policy missing %s:\n%s", name, tomlStr)
		}
	}
	for _, secret := range []string{"secret-old-value", "secret-renamed-value", "secret-newlive-value"} {
		if strings.Contains(tomlStr, secret) {
			t.Fatal("Codex config.toml leaked env values")
		}
	}
}

// P1-03 A & B: Split BEGIN/END across tool resets (content_block_start, assistant.tool_use,
// and duplicate consecutive tool events), error results after tool calls, and clean benign "---".
func TestClaudeSplitPEMAcrossToolsAndErrorSanitization(t *testing.T) {
	const (
		secret = "dummy-body-in-review-continued"
		suffix = "ordinary conclusion after end"
	)
	resetModes := []string{"content_block_start", "assistant_tool_use", "both_consecutive"}

	triggerReset := func(d *claudeTurnDecoder, mode string) {
		switch mode {
		case "content_block_start":
			d.consume([]byte(`{"type":"stream_event","event":{"type":"content_block_start","content_block":{"type":"tool_use","name":"Read","id":"t1"}}}`))
		case "assistant_tool_use":
			d.consume([]byte(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","id":"t1","input":{}}]}}`))
		case "both_consecutive":
			d.consume([]byte(`{"type":"stream_event","event":{"type":"content_block_start","content_block":{"type":"tool_use","name":"Read","id":"t1"}}}`))
			d.consume([]byte(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","id":"t1","input":{}}]}}`))
		}
	}
	sendDelta := func(d *claudeTurnDecoder, txt string) {
		d.lastPreviewAt = time.Time{}
		b, _ := json.Marshal(txt)
		d.consume([]byte(`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":` + string(b) + `}}}`))
	}

	// 1. BEGIN split across tool reset.
	for _, mode := range resetModes {
		t.Run("split_begin_"+mode, func(t *testing.T) {
			wire := &previewCaptureWire{ch: make(chan string, 16)}
			sr := wecom.NewStreamResponderWithConfig(context.Background(), wire, wecom.ReplyContext{}, wecom.StreamConfig{
				StreamWindow:     time.Minute,
				MinUpdateSpacing: time.Millisecond,
				ProgressInterval: time.Hour,
				MaxStreamBytes:   18000,
			})
			sr.Start("working")
			d := &claudeTurnDecoder{
				res: &TurnResult{},
				emit: func(e Event) {
					if e.Kind == EventPreview {
						sr.UpdatePreview(e.Text)
					}
				},
			}
			sendDelta(d, "-----BEGIN RSA ")
			triggerReset(d, mode)
			rest := "PRIVATE KEY-----\n" + secret + "\n-----END RSA PRIVATE KEY-----\n" + suffix
			sendDelta(d, rest)
			select {
			case frame := <-wire.ch:
				if strings.Contains(frame, secret) || !strings.Contains(frame, suffix) {
					t.Fatalf("split BEGIN preview wrong (%s): %q", mode, frame)
				}
			case <-time.After(time.Second):
				t.Fatalf("preview missing (%s)", mode)
			}
			resPayload, _ := json.Marshal(map[string]any{"type": "result", "subtype": "success", "result": rest})
			_, err := d.consume(resPayload)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(d.res.Answer, secret) || !strings.Contains(d.res.Answer, suffix) {
				t.Fatalf("split BEGIN final answer wrong (%s): %q", mode, d.res.Answer)
			}
			_, _ = sr.Finish(context.Background(), d.res.Answer)
			for _, f := range wire.frames {
				if strings.Contains(f, secret) {
					t.Fatalf("secret found in frame (%s): %q", mode, f)
				}
			}
		})
	}

	// 2. END split across tool reset: secret stays masked, post-END conclusion becomes visible.
	for _, mode := range resetModes {
		t.Run("split_end_"+mode, func(t *testing.T) {
			var previews []string
			d := &claudeTurnDecoder{
				res: &TurnResult{},
				emit: func(e Event) {
					if e.Kind == EventPreview {
						previews = append(previews, e.Text)
					}
				},
			}
			sendDelta(d, fixtureRSAHeader+"\n"+secret+"\n-----END RSA ")
			triggerReset(d, mode)
			rest := "PRIVATE KEY-----\n" + suffix + " extra padding for threshold"
			sendDelta(d, rest)
			resPayload, _ := json.Marshal(map[string]any{"type": "result", "subtype": "success", "result": rest})
			if _, err := d.consume(resPayload); err != nil {
				t.Fatal(err)
			}
			for _, p := range previews {
				if strings.Contains(p, secret) {
					t.Fatalf("split END preview leaked secret (%s): %q", mode, p)
				}
			}
			if len(previews) == 0 || !strings.Contains(previews[len(previews)-1], suffix) {
				t.Fatalf("split END did not recover safe conclusion in preview (%s): %v", mode, previews)
			}
			if strings.Contains(d.res.Answer, secret) || !strings.Contains(d.res.Answer, suffix) {
				t.Fatalf("split END final answer wrong (%s): %q", mode, d.res.Answer)
			}
		})
	}

	// 3. Benign trailing "---" before tool call must NOT leak into post-tool text.
	t.Run("benign_dashes_not_carried", func(t *testing.T) {
		var previews []string
		d := &claudeTurnDecoder{
			res: &TurnResult{},
			emit: func(e Event) {
				if e.Kind == EventPreview {
					previews = append(previews, e.Text)
				}
			},
		}
		sendDelta(d, "第一段排查结束，先看代码\n---")
		triggerReset(d, "content_block_start")
		post := "最终根因：OrderService.java:42 缺少空指针校验。"
		sendDelta(d, post)
		resPayload, _ := json.Marshal(map[string]any{"type": "result", "subtype": "success", "result": post})
		if _, err := d.consume(resPayload); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(d.res.Answer, "---") || d.res.Answer != post {
			t.Fatalf("benign pre-tool dashes leaked into answer: %q", d.res.Answer)
		}
		if len(previews) > 0 && strings.HasPrefix(previews[len(previews)-1], "---") {
			t.Fatalf("benign pre-tool dashes leaked into preview: %q", previews[len(previews)-1])
		}
	})

	// 4. P1-03 B: Error result after tool call must redact unclosed PEM while preserving error semantics & stale detection.
	t.Run("error_result_after_tool", func(t *testing.T) {
		d := &claudeTurnDecoder{res: &TurnResult{}}
		sendDelta(d, fixtureRSAHeader+"\n")
		triggerReset(d, "both_consecutive")
		errPayload, _ := json.Marshal(map[string]any{
			"type":     "result",
			"is_error": true,
			"result":   secret + "\n-----END RSA PRIVATE KEY-----\nupstream tool failed: timeout",
		})
		done, err := d.consume(errPayload)
		if !done || err == nil {
			t.Fatalf("expected error result, got done=%v err=%v", done, err)
		}
		cleanErr := wecom.RedactSecrets(err.Error())
		if strings.Contains(cleanErr, secret) {
			t.Fatalf("error result leaked secret body: %q", cleanErr)
		}
		if !strings.Contains(cleanErr, "upstream tool failed: timeout") {
			t.Fatalf("error result dropped safe suffix: %q", cleanErr)
		}

		// Normal stale session error remains recognized.
		dStale := &claudeTurnDecoder{res: &TurnResult{}}
		stalePayload, _ := json.Marshal(map[string]any{
			"type":     "result",
			"is_error": true,
			"result":   "No conversation found with session ID abc",
		})
		_, serr := dStale.consume(stalePayload)
		if serr == nil || !isStaleClaudeError(serr.Error(), "") {
			t.Fatalf("stale session error broken: %v", serr)
		}
	})
}

// P1-04: Subagent full assistant messages must never leak into top-level preview,
// fallback final answer, or PEM parser state while keeping tool stats intact.
func TestClaudeSubagentAssistantIsolation(t *testing.T) {
	const childTag = "CHILD-PRIVATE-TEXT"

	// Case 1: Subagent full assistant -> top-level delta -> empty result must NOT return child text.
	t.Run("child_then_empty_result", func(t *testing.T) {
		var previews []string
		stream := strings.Join([]string{
			`{"type":"stream_event","event":{"type":"content_block_start","content_block":{"type":"tool_use","name":"Agent","id":"t1"}}}`,
			`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Agent","id":"t1","input":{}}]}}`,
			`{"type":"assistant","parent_tool_use_id":"t1","message":{"content":[{"type":"tool_use","name":"Read","id":"sub1","input":{}},{"type":"text","text":"` + childTag + ` ` + fixtureRSAHeader + `\nchild-secret"}]}}`,
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"sub1","is_error":false}]}}`,
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","is_error":false}]}}`,
			`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"top-level ordinary conclusion after subagent completed"}}}`,
			`{"type":"result","subtype":"success","result":""}`,
		}, "\n")
		res, err := parseClaudeStreamJSON(strings.NewReader(stream), "", func(ev Event) {
			if ev.Kind == EventPreview {
				previews = append(previews, ev.Text)
			}
		})
		if err != nil {
			t.Fatalf("unexpected parse error: %v", err)
		}
		for _, p := range previews {
			if strings.Contains(p, childTag) || strings.Contains(p, "REDACTED_PRIVATE_KEY") {
				t.Fatalf("subagent text or PEM state leaked into top-level preview: %q", p)
			}
		}
		if len(previews) == 0 || !strings.Contains(previews[len(previews)-1], "top-level ordinary conclusion") {
			t.Fatalf("top-level preview broken by subagent PEM text: %v", previews)
		}
		if strings.Contains(res.Answer, childTag) || res.Answer != "" {
			t.Fatalf("child assistant became fallback answer: %q", res.Answer)
		}
		if res.ToolCalls != 2 || res.ToolReturns != 2 || res.ToolFailures != 0 {
			t.Fatalf("tool evidence counts corrupted: calls=%d ret=%d fail=%d", res.ToolCalls, res.ToolReturns, res.ToolFailures)
		}
	})

	// Case 2: Top-level full assistant -> subagent full assistant (with tool_use + text) -> empty result
	// must retain top-level candidate and NOT reset top-level preview or flip PEM state.
	t.Run("parent_candidate_preserved_over_child", func(t *testing.T) {
		var previews []string
		d := &claudeTurnDecoder{
			res: &TurnResult{},
			emit: func(ev Event) {
				if ev.Kind == EventPreview {
					previews = append(previews, ev.Text)
				}
			},
		}
		d.lastPreviewAt = time.Time{}
		d.consume([]byte(`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"主代理正在汇总排查结果并继续核对……"}}}`))
		d.consume([]byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"主代理正式候选结论：问题已定位。"}]}}`))
		// Subagent emits both tool_use and END-PEM text; must NOT reset parent preview or overwrite lastAssistantText.
		d.consume([]byte(`{"type":"assistant","parent_tool_use_id":"t1","message":{"content":[{"type":"tool_use","name":"Grep","id":"sub2","input":{}},{"type":"text","text":"` + childTag + `\n-----END RSA PRIVATE KEY-----"}]}}`))
		d.lastPreviewAt = time.Time{}
		d.consume([]byte(`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"补充完毕。"}}}`))
		d.consume([]byte(`{"type":"result","subtype":"success","result":""}`))

		if d.res.Answer != "主代理正式候选结论：问题已定位。" {
			t.Fatalf("expected parent candidate answer preserved, got %q", d.res.Answer)
		}
		if len(previews) < 2 || !strings.Contains(previews[len(previews)-1], "主代理正在汇总排查结果") || strings.Contains(previews[len(previews)-1], childTag) {
			t.Fatalf("subagent unexpectedly reset or polluted parent preview: %v", previews)
		}
	})
}

// P2-01 A1 & A2: Foreign group worktrees, groups root, and out-of-root bound original
// repositories (equal, parent, child, symlink target) must never receive Codex write grants.
func TestCodexForeignGroupAndProtectedOriginsWriteIsolation(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows unelevated filesystem write grants are Windows-specific")
	}
	InvalidateLiveSkillCache()
	base := t.TempDir()
	home := filepath.Join(base, "home")
	safeTmp := filepath.Join(base, "safe-tmp")
	dataDir := filepath.Join(base, "bot")
	groupA := filepath.Join(dataDir, "groups", "A")
	foreignChild := filepath.Join(dataDir, "groups", "B", "worktrees", "other", "child")
	projectRoot := filepath.Join(base, "workspace-root")
	originAlpha := filepath.Join(base, "outside-alpha")
	originAlphaSkill := filepath.Join(originAlpha, "skill")
	originBeta := filepath.Join(base, "outside-beta")
	originBetaSkill := filepath.Join(originBeta, "skill")
	alphaSibling := filepath.Join(base, "outside-alpha-old") // similar name must NOT be falsely blocked
	worktreeA := filepath.Join(groupA, "worktrees", "alpha-main")
	worktreeB := filepath.Join(groupA, "worktrees", "beta-main")
	skillState := filepath.Join(home, ".skill-state")
	cacheState := filepath.Join(home, ".tool-cache")
	skillsRoot := filepath.Join(home, ".agents", "skills")
	normalSkill := filepath.Join(skillsRoot, "normal-selflearn")

	for _, d := range []string{
		home, safeTmp, groupA, foreignChild, projectRoot,
		originAlphaSkill, originBetaSkill, alphaSibling,
		worktreeA, worktreeB, skillState, cacheState, normalSkill,
	} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range []string{foreignChild, originAlpha, originAlphaSkill, originBetaSkill, alphaSibling, normalSkill} {
		if err := os.WriteFile(filepath.Join(s, "SKILL.md"), []byte("# skill\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	links := [][2]string{
		{foreignChild, filepath.Join(skillsRoot, "link-foreign-group")},
		{originAlpha, filepath.Join(skillsRoot, "link-alpha-root")},
		{originAlphaSkill, filepath.Join(skillsRoot, "link-alpha-child")},
		{originBetaSkill, filepath.Join(skillsRoot, "link-beta-child")},
		{alphaSibling, filepath.Join(skillsRoot, "link-alpha-sibling")},
	}
	for _, pair := range links {
		if err := os.Symlink(pair[0], pair[1]); err != nil {
			t.Fatalf("symlink %s -> %s: %v", pair[1], pair[0], err)
		}
	}

	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv("TMP", safeTmp)
	t.Setenv("TEMP", safeTmp)

	r := TurnRequest{
		TrustedGroup:  true,
		StateDirs:     []string{".skill-state", ".tool-cache"},
		SessionKey:    "A:member:codex",
		GroupDir:      groupA,
		WorkDir:       worktreeA,
		ExtraDirs:     []string{worktreeB},
		ProtectedDirs: []string{originAlpha, originBeta},
		PromptInput:   PromptInput{IsGroup: true, IsAdmin: false, TrustedGroup: true, ProjectRoot: projectRoot},
	}
	homeTrusted, err := r.codexHome("")
	if err != nil {
		t.Fatalf("codexHome failed: %v", err)
	}
	tomlPath := filepath.Join(homeTrusted, "config.toml")
	writePaths := parseCodexWritePaths(t, tomlPath)

	protected := []string{
		filepath.Join(dataDir, "groups"),
		groupA,
		foreignChild,
		worktreeA,
		worktreeB,
		originAlpha,
		originAlphaSkill,
		originBeta,
		originBetaSkill,
		projectRoot,
	}
	for _, wp := range writePaths {
		for _, prot := range protected {
			if pathsOverlap(wp, prot) {
				t.Fatalf("write grant %q overlaps protected path %q (all writes=%v)", wp, prot, writePaths)
			}
		}
	}
	hasWrite := func(target string) bool {
		want := normalizePathForCompare(target)
		for _, wp := range writePaths {
			if normalizePathForCompare(wp) == want {
				return true
			}
		}
		return false
	}
	for _, blocked := range []string{normalSkill, alphaSibling, homeTrusted, safeTmp} {
		if hasWrite(blocked) {
			t.Fatalf("writable code, temp or provider home: %q", blocked)
		}
	}
	for _, wantDir := range []string{skillState, cacheState} {
		if !hasWrite(wantDir) {
			t.Fatalf("expected legitimate write grant for %q; got %v", wantDir, writePaths)
		}
	}
}

// P1-03 A/B/C Round 4 & 5: exhaustive BEGIN/END internal cut points across
// success, error, and assistant-fallback paths plus blank-block separation,
// ordinary paragraph separation, and full-result priority.
func TestClaudePEMCutsAllBoundariesAndBlankBlocks(t *testing.T) {
	const (
		body   = "dummy-body-in-review-continued"
		beginH = fixtureRSAHeader
		endH   = "-----END RSA PRIVATE KEY-----"
		suffix = "ordinary conclusion after end"
	)

	// 1. All 174 BEGIN (30) and END (28) internal cuts x 3 paths.
	for _, part := range []string{"begin", "end"} {
		for _, way := range []string{"success", "error", "assistant-fallback"} {
			n := len(beginH)
			if part == "end" {
				n = len(endH)
			}
			for k := 1; k < n; k++ {
				first := beginH[:k]
				rest := beginH[k:] + "\n" + body + "\n" + endH + "\n" + suffix
				if part == "end" {
					first = beginH + "\n" + body + "\n" + endH[:k]
					rest = endH[k:] + "\n" + suffix
				}
				var previewLeak bool
				d := claudeTurnDecoder{
					res: &TurnResult{},
					emit: func(ev Event) {
						if ev.Kind == EventPreview && strings.Contains(wecom.RedactSecrets(ev.Text), body) {
							previewLeak = true
						}
					},
				}
				delta := func(s string) {
					d.lastPreviewAt = time.Time{}
					b, _ := json.Marshal(s)
					_, _ = d.consume([]byte(`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":` + string(b) + `}}}`))
				}
				delta(first)
				_, _ = d.consume([]byte(`{"type":"stream_event","event":{"type":"content_block_start","content_block":{"type":"tool_use","name":"Read","id":"t1"}}}`))
				delta(rest)
				resultText := rest
				if way == "assistant-fallback" {
					raw, _ := json.Marshal(rest)
					_, _ = d.consume([]byte(fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"text","text":%s}]}}`, raw)))
					resultText = ""
				}
				rb, _ := json.Marshal(map[string]any{"type": "result", "is_error": way == "error", "result": resultText})
				_, err := d.consume(rb)
				out := d.res.Answer
				if way == "error" {
					if err == nil {
						t.Fatalf("part=%s cut=%d: missing error", part, k)
					}
					out = err.Error()
				}
				out = wecom.RedactSecrets(out)
				if previewLeak {
					t.Fatalf("part=%s way=%s cut=%d: preview leaked body", part, way, k)
				}
				if strings.Contains(out, body) {
					t.Fatalf("part=%s way=%s cut=%d: final output leaked body: %q", part, way, k, out)
				}
				if !strings.Contains(out, suffix) {
					t.Fatalf("part=%s way=%s cut=%d: missing safe suffix: %q", part, way, k, out)
				}
			}
		}
	}

	// 2. Single-message blank-block separation & space placement without any tool call.
	for _, tc := range []struct {
		name   string
		blocks []string
	}{
		{
			name:   "separate_space_block",
			blocks: []string{"-----BEGIN RSA PRIVATE", " ", "KEY-----\ndummy-fifth\n-----END RSA PRIVATE KEY-----\nnormal suffix"},
		},
		{
			name:   "trailing_space_prev_block",
			blocks: []string{"-----BEGIN RSA PRIVATE ", "KEY-----\ndummy-fifth\n-----END RSA PRIVATE KEY-----\nnormal suffix"},
		},
		{
			name:   "leading_space_next_block",
			blocks: []string{"-----BEGIN RSA PRIVATE", " KEY-----\ndummy-fifth\n-----END RSA PRIVATE KEY-----\nnormal suffix"},
		},
		{
			name:   "split_end_with_blank_block",
			blocks: []string{fixtureRSAHeader + "\ndummy-fifth\n-----END RSA PRIVATE", " ", "KEY-----\nnormal suffix"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var parts []map[string]any
			for _, blk := range tc.blocks {
				parts = append(parts, map[string]any{"type": "text", "text": blk})
			}
			msgLine, _ := json.Marshal(map[string]any{
				"type":    "assistant",
				"message": map[string]any{"content": parts},
			})
			raw := string(msgLine) + "\n" + `{"type":"result","result":""}`
			res, err := parseClaudeStreamJSON(strings.NewReader(raw), "", nil)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(wecom.RedactSecrets(res.Answer), "dummy-fifth") {
				t.Fatalf("%s leaked synthetic body: %q", tc.name, res.Answer)
			}
			if !strings.Contains(res.Answer, "normal suffix") {
				t.Fatalf("%s lost normal suffix: %q", tc.name, res.Answer)
			}
		})
	}

	// 3. Ordinary paragraphs do not stick together or duplicate; whitespace-only assistant
	// does not overwrite prior valid answer; non-empty result still overrides assistant fallback.
	t.Run("ordinary_paragraphs_and_whitespace_blocks", func(t *testing.T) {
		raw := strings.Join([]string{
			`{"type":"assistant","message":{"content":[{"type":"text","text":"First paragraph."},{"type":"text","text":"Second paragraph."}]}}`,
			`{"type":"assistant","message":{"content":[{"type":"text","text":"   \n\t  "}]}}`,
			`{"type":"result","result":""}`,
		}, "\n")
		res, err := parseClaudeStreamJSON(strings.NewReader(raw), "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.Answer != "First paragraph.\n\nSecond paragraph." {
			t.Fatalf("unexpected paragraph join: %q", res.Answer)
		}
	})
}

// P1-03 Round 4: candidate saved before second tool keeps its own parse context,
// and finalize() is strictly idempotent across consume() + parseClaudeStreamJSON().
func TestClaudeCandidateAfterSecondToolAndIdempotentFinalize(t *testing.T) {
	const sample = "dummy-body-in-review-continued"

	// 1. Non-streamed two-tool candidate fallback.
	lines := []string{
		`{"type":"assistant","message":{"content":[{"type":"text","text":"` + fixtureRSAHeader + `\n"},{"type":"tool_use","name":"Read","id":"t1"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"dummy-body-in-review-continued\n-----END RSA PRIVATE KEY-----\nnormal suffix"},{"type":"tool_use","name":"Read","id":"t2"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Grep","id":"t3"}]}}`,
		`{"type":"result","result":"","is_error":false}`,
	}
	res, err := parseClaudeStreamJSON(strings.NewReader(strings.Join(lines, "\n")), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(wecom.RedactSecrets(res.Answer), sample) || !strings.Contains(res.Answer, "normal suffix") {
		t.Fatalf("candidate after second/third tool wrong: %q", res.Answer)
	}

	// 2. Streamed version: stream_event emits text + tool_use(t2) BEFORE full assistant arrives.
	streamed := []string{
		`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"` + fixtureRSAHeader + `\n"}}}`,
		`{"type":"stream_event","event":{"type":"content_block_start","content_block":{"type":"tool_use","name":"Read","id":"t1"}}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"` + fixtureRSAHeader + `\n"},{"type":"tool_use","name":"Read","id":"t1"}]}}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"dummy-body-in-review-continued\n-----END RSA PRIVATE KEY-----\nnormal suffix"}}}`,
		`{"type":"stream_event","event":{"type":"content_block_start","content_block":{"type":"tool_use","name":"Read","id":"t2"}}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"dummy-body-in-review-continued\n-----END RSA PRIVATE KEY-----\nnormal suffix"},{"type":"tool_use","name":"Read","id":"t2"}]}}`,
		`{"type":"result","result":"","is_error":false}`,
	}
	res2, err := parseClaudeStreamJSON(strings.NewReader(strings.Join(streamed, "\n")), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(wecom.RedactSecrets(res2.Answer), sample) || !strings.Contains(res2.Answer, "normal suffix") {
		t.Fatalf("streamed candidate after second tool wrong: %q", res2.Answer)
	}

	// 3. Double finalize idempotency: consume() and parseClaudeStreamJSON() return identical error with reason intact.
	errLines := []string{
		`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"` + fixtureRSAHeader + `\n"}}}`,
		`{"type":"stream_event","event":{"type":"content_block_start","content_block":{"type":"tool_use","name":"Read","id":"t1"}}}`,
		`{"type":"result","is_error":true,"result":"dummy-body-in-review-continued\n-----END RSA PRIVATE KEY-----\nnormal failure reason"}`,
	}
	d := claudeTurnDecoder{res: &TurnResult{}}
	var firstErr error
	for _, l := range errLines {
		_, firstErr = d.consume([]byte(l))
	}
	_, oneShotErr := parseClaudeStreamJSON(strings.NewReader(strings.Join(errLines, "\n")), "", nil)
	if firstErr == nil || oneShotErr == nil {
		t.Fatalf("missing error: first=%v oneShot=%v", firstErr, oneShotErr)
	}
	if firstErr.Error() != oneShotErr.Error() {
		t.Fatalf("double finalize mutated error: first=%q oneShot=%q", firstErr.Error(), oneShotErr.Error())
	}
	if strings.Contains(oneShotErr.Error(), sample) || !strings.Contains(oneShotErr.Error(), "normal failure reason") {
		t.Fatalf("unexpected error text: %q", oneShotErr.Error())
	}
}

// P1-04 Round 4 & 5: subagent events cannot overwrite main ThreadID or terminate
// the main turn early; legitimate main updates, early EOF, and warm two-turn
// sequencing stay intact.
func TestClaudeSubagentSessionIDAndChildResultIsolation(t *testing.T) {
	// 1. Child assistant session_id must not overwrite main-id.
	raw1 := strings.Join([]string{
		`{"type":"system","session_id":"main-id"}`,
		`{"type":"assistant","parent_tool_use_id":"t1","session_id":"child-id","message":{"content":[{"type":"text","text":"child"}]}}`,
		`{"type":"result","result":"main answer"}`,
	}, "\n")
	r1, err := parseClaudeStreamJSON(strings.NewReader(raw1), "", nil)
	if err != nil || r1.ThreadID != "main-id" || r1.Answer != "main answer" {
		t.Fatalf("child session_id override: res=%+v err=%v", r1, err)
	}

	// 2. Child result must not terminate main turn or replace answer/usage.
	raw2 := strings.Join([]string{
		`{"type":"system","session_id":"main-id"}`,
		`{"type":"result","parent_tool_use_id":"t1","session_id":"child-id","result":"child answer","usage":{"input_tokens":55}}`,
		`{"type":"result","result":"main answer","usage":{"input_tokens":10}}`,
	}, "\n")
	r2, err := parseClaudeStreamJSON(strings.NewReader(raw2), "", nil)
	if err != nil || r2.ThreadID != "main-id" || r2.Answer != "main answer" || r2.Usage.InputTokens != 10 {
		t.Fatalf("child result hijacked main turn: res=%+v err=%v", r2, err)
	}

	// 3. Child error result followed by main success succeeds; child success followed by main error fails.
	rawChildErr := strings.Join([]string{
		`{"type":"system","session_id":"main-id"}`,
		`{"type":"result","parent_tool_use_id":"t1","is_error":true,"result":"child failed"}`,
		`{"type":"result","is_error":false,"result":"main ok"}`,
	}, "\n")
	if r, err := parseClaudeStreamJSON(strings.NewReader(rawChildErr), "", nil); err != nil || r.Answer != "main ok" {
		t.Fatalf("child error poisoned main success: res=%+v err=%v", r, err)
	}
	rawMainErr := strings.Join([]string{
		`{"type":"system","session_id":"main-id"}`,
		`{"type":"result","parent_tool_use_id":"t1","is_error":false,"result":"child ok"}`,
		`{"type":"result","is_error":true,"result":"main failed"}`,
	}, "\n")
	if _, err := parseClaudeStreamJSON(strings.NewReader(rawMainErr), "", nil); err == nil || !strings.Contains(err.Error(), "main failed") {
		t.Fatalf("child success hid main error: err=%v", err)
	}

	// 4. Child result ONLY followed by EOF must still fail (never treat child result as main completion).
	rawOnlyChild := strings.Join([]string{
		`{"type":"system","session_id":"main-id"}`,
		`{"type":"result","parent_tool_use_id":"t1","is_error":false,"result":"child ok"}`,
	}, "\n")
	if _, err := parseClaudeStreamJSON(strings.NewReader(rawOnlyChild), "resume-id", nil); err == nil {
		t.Fatal("child-only result before EOF falsely succeeded")
	}

	// 5. Positive control: legitimate main result updates ThreadID and overrides earlier assistant text;
	// early EOF retains initial resume-id and safe assistant text.
	rawPos := strings.Join([]string{
		`{"type":"system","session_id":"main-id"}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"earlier text"}]}}`,
		`{"type":"result","result":"ordinary complete answer","session_id":"new-main-id"}`,
	}, "\n")
	rPos, err := parseClaudeStreamJSON(strings.NewReader(rawPos), "resume-id", nil)
	if err != nil || rPos.ThreadID != "new-main-id" || rPos.Answer != "ordinary complete answer" {
		t.Fatalf("positive control failed: res=%+v err=%v", rPos, err)
	}
	rEOF, err := parseClaudeStreamJSON(strings.NewReader(`{"type":"assistant","message":{"content":[{"type":"text","text":"plain text"}]}}`), "resume-id", nil)
	if err == nil || rEOF.ThreadID != "resume-id" || rEOF.Answer != "plain text" {
		t.Fatalf("early EOF control failed: res=%+v err=%v", rEOF, err)
	}

	// 6. Warm persistent session: two consecutive turns where Turn 1 sees a child result before main result 1.
	pr, pw := io.Pipe()
	defer pr.Close()
	sess := &claudePersistentSession{
		guard:     &subprocess.Guard{},
		stdin:     pw,
		stderrBuf: &subprocess.Output{},
		lines:     make(chan []byte, 16),
		eofCh:     make(chan struct{}),
		stopCh:    make(chan struct{}),
	}
	sess.alive.Store(true)
	go func() {
		defer close(sess.eofCh)
		br := bufio.NewReader(pr)
		// Turn 1
		if _, err := br.ReadBytes('\n'); err != nil {
			return
		}
		sess.lines <- []byte(`{"type":"system","session_id":"warm-main"}`)
		sess.lines <- []byte(`{"type":"result","parent_tool_use_id":"t1","session_id":"warm-child","result":"child-1","usage":{"input_tokens":55}}`)
		sess.lines <- []byte(`{"type":"result","result":"main-1","usage":{"input_tokens":11}}`)
		// Turn 2
		if _, err := br.ReadBytes('\n'); err != nil {
			return
		}
		sess.lines <- []byte(`{"type":"result","result":"main-2","usage":{"input_tokens":22}}`)
	}()

	w1, err := sess.SendTurn(context.Background(), TurnRequest{UserPrompt: "q1"}, nil)
	if err != nil || w1.Answer != "main-1" || w1.ThreadID != "warm-main" || w1.Usage.InputTokens != 11 {
		t.Fatalf("warm turn 1 corrupted by child result: res=%+v err=%v", w1, err)
	}
	w2, err := sess.SendTurn(context.Background(), TurnRequest{UserPrompt: "q2"}, nil)
	if err != nil || w2.Answer != "main-2" || w2.ThreadID != "warm-main" || w2.Usage.InputTokens != 22 {
		t.Fatalf("warm turn 2 desynced: res=%+v err=%v", w2, err)
	}
	_ = pw.Close()
}

// P1-03 B Round 5: RunProcessStream redacts full stderr BEFORE UTF-8-safe tail
// truncation across parse error, non-zero exit, empty answer, and stale-session paths.
func TestRunProcessStreamStderrRedactedBeforeTruncation(t *testing.T) {
	mode := os.Getenv("WECOM_AGENT_DOCK_TEST_STDERR_HELPER")
	if mode != "" {
		const secret = "fifth-review-synthetic"
		switch mode {
		case "long_pem_parse_fail":
			fmt.Fprintln(os.Stderr, fixtureRSAHeader+"\n"+strings.Repeat("x", 520)+"\n"+secret+"\n-----END RSA PRIVATE KEY-----\nnormal failure reason")
			os.Exit(2)
		case "unclosed_pem":
			fmt.Fprintln(os.Stderr, "prefix info\n"+fixtureRSAHeader+"\n"+strings.Repeat("y", 520)+"\n"+secret)
			os.Exit(2)
		case "utf8_boundary":
			fmt.Fprintln(os.Stderr, strings.Repeat("中", 200)+"\n中文结尾原因")
			os.Exit(2)
		case "nonzero_exit":
			fmt.Fprintln(os.Stdout, `{"type":"result","result":"partial answer"}`)
			fmt.Fprintln(os.Stderr, fixtureRSAHeader+"\n"+strings.Repeat("z", 520)+"\n"+secret+"\n-----END RSA PRIVATE KEY-----\nexit reason")
			os.Exit(3)
		case "empty_answer":
			fmt.Fprintln(os.Stdout, `{"type":"result","result":""}`)
			fmt.Fprintln(os.Stderr, fixtureRSAHeader+"\n"+strings.Repeat("k", 520)+"\n"+secret+"\n-----END RSA PRIVATE KEY-----\nempty reason")
			os.Exit(0)
		case "stale_with_pem":
			fmt.Fprintln(os.Stderr, fixtureRSAHeader+"\n"+strings.Repeat("s", 520)+"\n"+secret+"\n-----END RSA PRIVATE KEY-----\nno conversation found")
			os.Exit(2)
		}
		os.Exit(0)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	runHelper := func(helperMode string, isResume bool, parseFn func(io.Reader) (*TurnResult, error)) (*TurnResult, error) {
		return RunProcessStream(context.Background(), "claude", isResume, ProcessSpec{
			Restricted:      true,
			Binary:          exe,
			Args:            []string{"-test.run=^TestRunProcessStreamStderrRedactedBeforeTruncation$"},
			ExtraEnv:        map[string]string{"WECOM_AGENT_DOCK_TEST_STDERR_HELPER": helperMode},
			StaleErrorCheck: isStaleClaudeError,
		}, parseFn)
	}
	parseClaude := func(r io.Reader) (*TurnResult, error) {
		return parseClaudeStreamJSON(r, "", nil)
	}

	// 1. Long PEM + normal failure reason on parse failure.
	_, err = runHelper("long_pem_parse_fail", false, parseClaude)
	if err == nil || strings.Contains(err.Error(), "fifth-review-synthetic") || !strings.Contains(err.Error(), "normal failure reason") {
		t.Fatalf("long_pem_parse_fail unexpected err=%v", err)
	}

	// 2. Unclosed PEM.
	_, err = runHelper("unclosed_pem", false, parseClaude)
	if err == nil || strings.Contains(err.Error(), "fifth-review-synthetic") || !strings.Contains(err.Error(), "[REDACTED_PRIVATE_KEY]") {
		t.Fatalf("unclosed_pem unexpected err=%v", err)
	}

	// 3. Multi-byte UTF-8 boundary stays valid UTF-8 and preserves trailing reason.
	_, err = runHelper("utf8_boundary", false, parseClaude)
	if err == nil || !utf8.ValidString(err.Error()) || !strings.Contains(err.Error(), "中文结尾原因") {
		t.Fatalf("utf8_boundary unexpected err=%v", err)
	}

	// 4. Non-zero exit branch redacts long PEM stderr and keeps exit reason.
	_, err = runHelper("nonzero_exit", false, parseClaude)
	if err == nil || strings.Contains(err.Error(), "fifth-review-synthetic") || !strings.Contains(err.Error(), "exit reason") {
		t.Fatalf("nonzero_exit unexpected err=%v", err)
	}

	// 5. Empty answer branch redacts long PEM stderr and keeps empty reason.
	_, err = runHelper("empty_answer", false, func(r io.Reader) (*TurnResult, error) {
		return &TurnResult{Answer: ""}, nil
	})
	if err == nil || strings.Contains(err.Error(), "fifth-review-synthetic") || !strings.Contains(err.Error(), "empty reason") {
		t.Fatalf("empty_answer unexpected err=%v", err)
	}

	// 6. Stale-session detection works on raw stderr while returned error still redacts secret.
	_, err = runHelper("stale_with_pem", true, func(r io.Reader) (*TurnResult, error) {
		return &TurnResult{Answer: ""}, nil
	})
	if !errors.Is(err, ErrStaleSession) || strings.Contains(err.Error(), "fifth-review-synthetic") {
		t.Fatalf("stale_with_pem unexpected err=%v", err)
	}
}

// P2-01 A2 Round 4: when data_dir lives inside an original repo (ProtectedDirs),
// business subtrees linked via skills remain strictly read-only while independent
// skills and isolated CODEX_HOME remain writable.
func TestCodexOriginRepoContainingDataDirWriteProtection(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows unelevated sandbox write-grant policy")
	}
	base := t.TempDir()
	home := filepath.Join(base, "user")
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	origin := filepath.Join(base, "alpha")
	sub := filepath.Join(origin, "business", "skill")
	data := filepath.Join(origin, ".bot-data")
	g := filepath.Join(data, "groups", "A")
	w := filepath.Join(g, "worktrees", "alpha")
	skills := filepath.Join(home, ".agents", "skills")
	independent := filepath.Join(skills, "independent")
	for _, p := range []string{sub, w, skills, independent} {
		if err := os.MkdirAll(p, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{sub, independent} {
		if err := os.WriteFile(filepath.Join(p, "SKILL.md"), []byte("# test\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(sub, filepath.Join(skills, "linked-sub")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(origin, filepath.Join(skills, "linked-origin")); err != nil {
		t.Fatal(err)
	}

	r := TurnRequest{
		TrustedGroup:  true,
		SessionKey:    "A:m:codex",
		GroupDir:      g,
		WorkDir:       w,
		ProtectedDirs: []string{origin},
		PromptInput:   PromptInput{IsGroup: true, ProjectRoot: filepath.Join(base, "elsewhere")},
	}
	codexDir, err := r.codexHome("")
	if err != nil {
		t.Fatal(err)
	}
	writePaths := parseCodexWritePaths(t, filepath.Join(codexDir, "config.toml"))
	hasExact := func(target string) bool {
		want := normalizePathForCompare(target)
		for _, wp := range writePaths {
			if normalizePathForCompare(wp) == want {
				return true
			}
		}
		return false
	}
	if hasExact(independent) {
		t.Fatalf("independent skill got write grant: %v", writePaths)
	}
	if hasExact(codexDir) {
		t.Fatalf("isolated CODEX_HOME got write grant: %v", writePaths)
	}
	for _, wp := range writePaths {
		if normalizePathForCompare(wp) == normalizePathForCompare(codexDir) {
			continue
		}
		if pathsOverlap(wp, origin) || pathsOverlap(wp, sub) || pathsOverlap(wp, w) || pathsOverlap(wp, g) {
			t.Fatalf("write grant %q overlaps protected repo/business/worktree (origin=%q, sub=%q, writes=%v)", wp, origin, sub, writePaths)
		}
	}
	// Also verify no write grant is an ancestor of origin or sub (including codexDir itself!).
	for _, wp := range writePaths {
		if isPathSameOrAncestor(wp, origin) || isPathSameOrAncestor(wp, sub) {
			t.Fatalf("write grant %q encloses protected origin/sub (%q / %q)", wp, origin, sub)
		}
	}
}

// P1-01 Round 6: non-empty result replaying pre-tool assistant text (success & error),
// full-turn replay, multi-segment replay, fresh ordinary answer priority, unclosed PEM,
// and warm multi-turn isolation.
func TestClaudeResultReplayAfterSecondToolAndVariants(t *testing.T) {
	const body = "dummy-body-in-review-continued"

	t.Run("repeated_result_after_second_tool_success_and_error", func(t *testing.T) {
		for _, isErr := range []bool{false, true} {
			lines := []string{
				`{"type":"assistant","message":{"content":[{"type":"text","text":"` + fixtureRSAHeader + `\n"},{"type":"tool_use","name":"Read","id":"t1"}]}}`,
				`{"type":"assistant","message":{"content":[{"type":"text","text":"` + body + `\n-----END RSA PRIVATE KEY-----\nnormal suffix"},{"type":"tool_use","name":"Read","id":"t2"}]}}`,
				fmt.Sprintf(`{"type":"result","is_error":%t,"result":"%s\n-----END RSA PRIVATE KEY-----\nnormal suffix"}`, isErr, body),
			}
			res, err := parseClaudeStreamJSON(strings.NewReader(strings.Join(lines, "\n")), "", nil)
			if isErr {
				if err == nil {
					t.Fatal("expected error result")
				}
				clean := wecom.RedactSecrets(err.Error())
				if strings.Contains(clean, body) || !strings.Contains(clean, "normal suffix") {
					t.Fatalf("error replay wrong: %q", clean)
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected err: %v", err)
				}
				clean := wecom.RedactSecrets(res.Answer)
				if strings.Contains(clean, body) || !strings.Contains(clean, "normal suffix") {
					t.Fatalf("success replay wrong: %q", clean)
				}
			}
		}
	})

	t.Run("full_turn_and_multi_segment_replay", func(t *testing.T) {
		// Full-turn replay with safe prefix before BEGIN.
		full := []string{
			`{"type":"assistant","message":{"content":[{"type":"text","text":"safe prefix\n` + fixtureRSAHeader + `\n"},{"type":"tool_use","name":"Read","id":"t1"}]}}`,
			`{"type":"assistant","message":{"content":[{"type":"text","text":"` + body + `\n-----END RSA PRIVATE KEY-----\nnormal suffix"},{"type":"tool_use","name":"Read","id":"t2"}]}}`,
			`{"type":"result","is_error":false,"result":"safe prefix\n` + fixtureRSAHeader + `\n` + body + `\n-----END RSA PRIVATE KEY-----\nnormal suffix"}`,
		}
		res, err := parseClaudeStreamJSON(strings.NewReader(strings.Join(full, "\n")), "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(res.Answer, body) || !strings.Contains(res.Answer, "safe prefix") || !strings.Contains(res.Answer, "normal suffix") {
			t.Fatalf("full-turn replay wrong: %q", res.Answer)
		}

		// Multi-segment post-BEGIN replay (Seg 2 + Seg 3 without BEGIN).
		multi := []string{
			`{"type":"assistant","message":{"content":[{"type":"text","text":"` + fixtureRSAHeader + `\n"},{"type":"tool_use","name":"Read","id":"t1"}]}}`,
			`{"type":"assistant","message":{"content":[{"type":"text","text":"` + body + `-part1\n"},{"type":"tool_use","name":"Read","id":"t2"}]}}`,
			`{"type":"assistant","message":{"content":[{"type":"text","text":"` + body + `-part2\n-----END RSA PRIVATE KEY-----\nnormal suffix"},{"type":"tool_use","name":"Read","id":"t3"}]}}`,
			`{"type":"result","is_error":false,"result":"` + body + `-part1\n` + body + `-part2\n-----END RSA PRIVATE KEY-----\nnormal suffix"}`,
		}
		res2, err := parseClaudeStreamJSON(strings.NewReader(strings.Join(multi, "\n")), "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(res2.Answer, body) || !strings.Contains(res2.Answer, "normal suffix") {
			t.Fatalf("multi-segment replay wrong: %q", res2.Answer)
		}
	})

	t.Run("fresh_answer_normal_error_unclosed_and_non_false_redaction", func(t *testing.T) {
		// Brand-new independent ordinary answer takes priority over lastAssistantSafe.
		fresh := []string{
			`{"type":"assistant","message":{"content":[{"type":"text","text":"` + fixtureRSAHeader + `\n"},{"type":"tool_use","name":"Read","id":"t1"}]}}`,
			`{"type":"assistant","message":{"content":[{"type":"text","text":"` + body + `\n-----END RSA PRIVATE KEY-----\ninterim note"},{"type":"tool_use","name":"Read","id":"t2"}]}}`,
			`{"type":"result","is_error":false,"result":"全新的最终普通回答"}`,
		}
		res, err := parseClaudeStreamJSON(strings.NewReader(strings.Join(fresh, "\n")), "", nil)
		if err != nil || res.Answer != "全新的最终普通回答" {
			t.Fatalf("fresh answer priority broken: res=%+v err=%v", res, err)
		}

		// Brand-new normal error stays intact.
		normErr := []string{
			`{"type":"assistant","message":{"content":[{"type":"text","text":"` + fixtureRSAHeader + `\n"},{"type":"tool_use","name":"Read","id":"t1"}]}}`,
			`{"type":"assistant","message":{"content":[{"type":"text","text":"` + body + `\n-----END RSA PRIVATE KEY-----\ninterim note"},{"type":"tool_use","name":"Read","id":"t2"}]}}`,
			`{"type":"result","is_error":true,"result":"upstream rpc timeout"}`,
		}
		if _, err := parseClaudeStreamJSON(strings.NewReader(strings.Join(normErr, "\n")), "", nil); err == nil || err.Error() != "upstream rpc timeout" {
			t.Fatalf("normal error broken: %v", err)
		}

		// Unclosed PEM fragment replayed after tool stays redacted.
		unclosed := []string{
			`{"type":"assistant","message":{"content":[{"type":"text","text":"` + fixtureRSAHeader + `\n"},{"type":"tool_use","name":"Read","id":"t1"}]}}`,
			`{"type":"assistant","message":{"content":[{"type":"text","text":"` + body + `-unclosed"},{"type":"tool_use","name":"Read","id":"t2"}]}}`,
			`{"type":"result","is_error":false,"result":"` + body + `-unclosed"}`,
		}
		resU, err := parseClaudeStreamJSON(strings.NewReader(strings.Join(unclosed, "\n")), "", nil)
		if err != nil || strings.Contains(resU.Answer, body) || !strings.Contains(resU.Answer, pemPlaceholder) {
			t.Fatalf("unclosed replay leaked: res=%+v err=%v", resU, err)
		}

		// Short token "ok" inside earlier PEM segment does NOT cause a brand-new post-END "ok" result to be redacted.
		noFalseRedact := []string{
			`{"type":"assistant","message":{"content":[{"type":"text","text":"` + fixtureRSAHeader + `\n"},{"type":"tool_use","name":"Read","id":"t1"}]}}`,
			`{"type":"assistant","message":{"content":[{"type":"text","text":"ok"},{"type":"tool_use","name":"Read","id":"t2"}]}}`,
			`{"type":"assistant","message":{"content":[{"type":"text","text":"-----END RSA PRIVATE KEY-----\ndone"},{"type":"tool_use","name":"Read","id":"t3"}]}}`,
			`{"type":"result","is_error":false,"result":"ok"}`,
		}
		resOK, err := parseClaudeStreamJSON(strings.NewReader(strings.Join(noFalseRedact, "\n")), "", nil)
		if err != nil || resOK.Answer != "ok" {
			t.Fatalf("false redaction of fresh post-END result: res=%+v err=%v", resOK, err)
		}
	})
}

// P1-02 Round 6: streamed tool_use followed by separate assistant text replay
// and separate assistant tool_use replay (plus multi-block, tool-only, consecutive
// tools, legitimate repeated text, subsequent new answer, and warm session).
func TestClaudeSeparateReplayAfterStreamedToolAndVariants(t *testing.T) {
	const body = "dummy-body-in-review-continued"

	t.Run("split_assistant_replay_after_streamed_tool", func(t *testing.T) {
		var previews []string
		lines := []string{
			`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"` + fixtureRSAHeader + `\n"}}}`,
			`{"type":"stream_event","event":{"type":"content_block_start","content_block":{"type":"tool_use","name":"Read","id":"t1"}}}`,
			`{"type":"assistant","message":{"content":[{"type":"text","text":"` + fixtureRSAHeader + `\n"},{"type":"tool_use","name":"Read","id":"t1"}]}}`,
			`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"` + body + `\n-----END RSA PRIVATE KEY-----\nnormal suffix"}}}`,
			`{"type":"stream_event","event":{"type":"content_block_start","content_block":{"type":"tool_use","name":"Read","id":"t2"}}}`,
			`{"type":"assistant","message":{"content":[{"type":"text","text":"` + body + `\n-----END RSA PRIVATE KEY-----\nnormal suffix"}]}}`,
			`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","id":"t2"}]}}`,
			`{"type":"result","result":"","is_error":false}`,
		}
		res, err := parseClaudeStreamJSON(strings.NewReader(strings.Join(lines, "\n")), "", func(ev Event) {
			if ev.Kind == EventPreview {
				previews = append(previews, ev.Text)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		clean := wecom.RedactSecrets(res.Answer)
		if strings.Contains(clean, body) {
			t.Fatalf("split replay leaked body: %q", clean)
		}
		if strings.Count(clean, "normal suffix") != 1 {
			t.Fatalf("expected single normal suffix, got %q", clean)
		}
		if res.ToolCalls != 2 {
			t.Fatalf("expected ToolCalls=2, got %d", res.ToolCalls)
		}
		for _, p := range previews {
			if strings.Contains(p, body) {
				t.Fatalf("preview leaked body: %q", p)
			}
		}
	})

	t.Run("multiblock_consecutive_tools_repeated_legit_text_and_new_answer", func(t *testing.T) {
		// Multi-block streamed text + tool-only + consecutive tools + legitimate repeated text + subsequent new answer.
		lines := []string{
			`{"type":"stream_event","event":{"type":"message_start","message":{"id":"m1"}}}`,
			`{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}}`,
			`{"type":"stream_event","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"第一段。"}}}`,
			`{"type":"stream_event","event":{"type":"content_block_stop","index":0}}`,
			`{"type":"stream_event","event":{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}}`,
			`{"type":"stream_event","event":{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"第二段。"}}}`,
			`{"type":"stream_event","event":{"type":"content_block_stop","index":1}}`,
			`{"type":"stream_event","event":{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","name":"Read","id":"t1"}}}`,
			`{"type":"stream_event","event":{"type":"content_block_start","index":3,"content_block":{"type":"tool_use","name":"Grep","id":"t2"}}}`,
			`{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"第一段。"},{"type":"text","text":"第二段。"}]}}`,
			`{"type":"assistant","message":{"id":"m1","content":[{"type":"tool_use","name":"Read","id":"t1"}]}}`,
			`{"type":"assistant","message":{"id":"m1","content":[{"type":"tool_use","name":"Grep","id":"t2"}]}}`,
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","is_error":false},{"type":"tool_result","tool_use_id":"t2","is_error":false}]}}`,
			// Legitimate repeated identical text after tool_result (non-streamed): must NOT be dropped!
			`{"type":"assistant","message":{"id":"m2","content":[{"type":"text","text":"第一段。"},{"type":"tool_use","name":"Read","id":"t3"}]}}`,
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t3","is_error":false}]}}`,
			// Final genuine new answer streamed and replayed.
			`{"type":"stream_event","event":{"type":"message_start","message":{"id":"m3"}}}`,
			`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"最终完整排查结论：已定位根因。"}}}`,
			`{"type":"assistant","message":{"id":"m3","content":[{"type":"text","text":"最终完整排查结论：已定位根因。"}]}}`,
			`{"type":"result","result":"","is_error":false}`,
		}
		var previews []string
		dec := &claudeTurnDecoder{
			res: &TurnResult{},
			emit: func(ev Event) {
				if ev.Kind == EventPreview {
					previews = append(previews, ev.Text)
				}
			},
		}
		for _, l := range lines {
			if strings.Contains(l, "最终完整排查结论") {
				dec.lastPreviewAt = time.Time{}
			}
			_, _ = dec.consume([]byte(l))
		}
		dec.finalize()
		res := dec.res
		if res.Answer != "最终完整排查结论：已定位根因。" {
			t.Fatalf("unexpected final answer: %q", res.Answer)
		}
		if res.ToolCalls != 3 || res.ToolReturns != 3 {
			t.Fatalf("unexpected tool counts: calls=%d returns=%d", res.ToolCalls, res.ToolReturns)
		}
		if len(previews) == 0 || !strings.Contains(previews[len(previews)-1], "最终完整排查结论") {
			t.Fatalf("incremental preview lost final streamed text: %v", previews)
		}
		// Also verify identical final answer & tool counts through parseClaudeStreamJSON.
		oneShot, err := parseClaudeStreamJSON(strings.NewReader(strings.Join(lines, "\n")), "", nil)
		if err != nil || oneShot.Answer != "最终完整排查结论：已定位根因。" || oneShot.ToolCalls != 3 || oneShot.ToolReturns != 3 {
			t.Fatalf("one-shot mismatch: res=%+v err=%v", oneShot, err)
		}
	})

	t.Run("warm_session_separate_and_repeated_replay_no_cross_turn_leak", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer pr.Close()
		sess := &claudePersistentSession{
			guard:     &subprocess.Guard{},
			stdin:     pw,
			stderrBuf: &subprocess.Output{},
			lines:     make(chan []byte, 32),
			eofCh:     make(chan struct{}),
			stopCh:    make(chan struct{}),
		}
		sess.alive.Store(true)
		go func() {
			defer close(sess.eofCh)
			br := bufio.NewReader(pr)
			// Turn 1: separate replay + repeated non-empty result after 2nd tool.
			if _, err := br.ReadBytes('\n'); err != nil {
				return
			}
			for _, l := range []string{
				`{"type":"system","session_id":"warm-r6"}`,
				`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"` + fixtureRSAHeader + `\n"}}}`,
				`{"type":"stream_event","event":{"type":"content_block_start","content_block":{"type":"tool_use","name":"Read","id":"t1"}}}`,
				`{"type":"assistant","message":{"content":[{"type":"text","text":"` + fixtureRSAHeader + `\n"},{"type":"tool_use","name":"Read","id":"t1"}]}}`,
				`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"` + body + `\n-----END RSA PRIVATE KEY-----\nnormal suffix"}}}`,
				`{"type":"stream_event","event":{"type":"content_block_start","content_block":{"type":"tool_use","name":"Read","id":"t2"}}}`,
				`{"type":"assistant","message":{"content":[{"type":"text","text":"` + body + `\n-----END RSA PRIVATE KEY-----\nnormal suffix"}]}}`,
				`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","id":"t2"}]}}`,
				`{"type":"result","is_error":false,"result":"` + body + `\n-----END RSA PRIVATE KEY-----\nnormal suffix"}`,
			} {
				sess.lines <- []byte(l)
			}
			// Turn 2: ordinary response must not inherit any matching/PEM state from Turn 1.
			if _, err := br.ReadBytes('\n'); err != nil {
				return
			}
			sess.lines <- []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"第二轮普通答复"}]}}`)
			sess.lines <- []byte(`{"type":"result","is_error":false,"result":""}`)
		}()

		w1, err := sess.SendTurn(context.Background(), TurnRequest{UserPrompt: "q1"}, nil)
		if err != nil {
			t.Fatalf("warm turn 1 err: %v", err)
		}
		if strings.Contains(w1.Answer, body) || strings.Count(w1.Answer, "normal suffix") != 1 || w1.ToolCalls != 2 {
			t.Fatalf("warm turn 1 bad result: %+v", w1)
		}
		w2, err := sess.SendTurn(context.Background(), TurnRequest{UserPrompt: "q2"}, nil)
		if err != nil || w2.Answer != "第二轮普通答复" || w2.ThreadID != "warm-r6" {
			t.Fatalf("warm turn 2 polluted: res=%+v err=%v", w2, err)
		}
		_ = pw.Close()
	})
}

// Positive control from Round 6: child error result isolated on both EOF and main success.
func TestClaudeSubagentChildErrorPositiveControl(t *testing.T) {
	child := `{"type":"result","is_error":true,"result":"child error","parent_tool_use_id":"t1","session_id":"child"}`
	r, err := parseClaudeStreamJSON(strings.NewReader(child), "main", nil)
	if err == nil || !strings.Contains(err.Error(), "before result") || r.ThreadID != "main" || r.Answer != "" {
		t.Fatalf("child-only EOF broken: res=%+v err=%v", r, err)
	}
	r, err = parseClaudeStreamJSON(strings.NewReader(child+"\n"+`{"type":"result","result":"main answer"}`), "main", nil)
	if err != nil || r.ThreadID != "main" || r.Answer != "main answer" {
		t.Fatalf("child error then main success broken: res=%+v err=%v", r, err)
	}
}

// P2-02 Round 6: when a protected repo root (ProtectedDirs or ProjectRoot)
// encloses the user home directory (alone or alongside data_dir), real
// dedicated ~/.skill-state and ~/.tool-cache alone
// retain write grants, while business subtrees linked via skills or redirected
// symlinks/aliases receive zero direct or indirect write grants.
func TestCodexOriginRepoWithUserHomeAndLayoutsWriteProtection(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows unelevated sandbox write-grant policy")
	}

	assertAllowedAndProtected := func(t *testing.T, writePaths []string, mustAllow, mustNotOverlap []string) {
		t.Helper()
		hasExact := func(target string) bool {
			want := normalizePathForCompare(target)
			for _, wp := range writePaths {
				if normalizePathForCompare(wp) == want {
					return true
				}
			}
			return false
		}
		for _, want := range mustAllow {
			if !hasExact(want) {
				t.Fatalf("expected write grant for %q; got %v", want, writePaths)
			}
		}
		for _, wp := range writePaths {
			for _, forbidden := range mustNotOverlap {
				if pathsOverlap(wp, forbidden) {
					t.Fatalf("write grant %q overlaps forbidden path %q (all writes=%v)", wp, forbidden, writePaths)
				}
			}
		}
	}

	t.Run("user_home_inside_protected_origin_and_aliases", func(t *testing.T) {
		InvalidateLiveSkillCache()
		base := t.TempDir()
		origin := filepath.Join(base, "alpha")
		originAlias := filepath.Join(base, "alpha-alias")
		sub := filepath.Join(origin, "business", "skill")
		evilTmp := filepath.Join(origin, "business", "evil-tmp")
		home := filepath.Join(origin, "user")
		stateDir := filepath.Join(home, ".skill-state")
		cacheDir := filepath.Join(home, ".tool-cache")
		userTmp := filepath.Join(home, "AppData", "Local", "Temp")
		skills := filepath.Join(home, ".agents", "skills")
		independent := filepath.Join(skills, "independent")
		excluded := filepath.Join(skills, "excluded-demo")
		data := filepath.Join(base, ".bot-data")
		g := filepath.Join(data, "groups", "A")
		w := filepath.Join(g, "worktrees", "alpha")

		for _, p := range []string{sub, evilTmp, stateDir, cacheDir, userTmp, skills, independent, excluded, w} {
			if err := os.MkdirAll(p, 0700); err != nil {
				t.Fatal(err)
			}
		}
		for _, p := range []string{sub, independent, excluded} {
			if err := os.WriteFile(filepath.Join(p, "SKILL.md"), []byte("test"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(sub, filepath.Join(skills, "linked")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(origin, originAlias); err != nil {
			t.Fatal(err)
		}

		t.Setenv("USERPROFILE", home)
		t.Setenv("HOME", home)
		t.Setenv("TEMP", userTmp)
		t.Setenv("TMP", userTmp)

		// Check ProtectedDirs with real origin, symlink alias, and mixed casing, plus ProjectRoot variant.
		for _, tc := range []struct {
			name        string
			protected   []string
			projectRoot string
		}{
			{"protected_origin", []string{origin}, filepath.Join(base, "elsewhere")},
			{"protected_origin_upper", []string{strings.ToUpper(origin)}, filepath.Join(base, "elsewhere")},
			{"protected_origin_alias", []string{originAlias}, filepath.Join(base, "elsewhere")},
			{"project_root_encloses_user", nil, origin},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := TurnRequest{
					TrustedGroup:         true,
					StateDirs:            []string{".skill-state", ".tool-cache"},
					SessionKey:           "A:" + tc.name + ":codex",
					GroupDir:             g,
					WorkDir:              w,
					ProtectedDirs:        tc.protected,
					SkillExcludePrefixes: []string{"excluded-"},
					PromptInput:          PromptInput{IsGroup: true, ProjectRoot: tc.projectRoot},
				}
				codexDir, err := r.codexHome("")
				if err != nil {
					t.Fatal(err)
				}
				writes := parseCodexWritePaths(t, filepath.Join(codexDir, "config.toml"))
				assertAllowedAndProtected(t, writes,
					[]string{stateDir, cacheDir},
					[]string{independent, userTmp, codexDir, sub, filepath.Join(origin, "business"), g, w, excluded},
				)
				// Ensure NO write grant encloses origin or user as a whole.
				for _, wp := range writes {
					if isPathSameOrAncestor(wp, origin) || isPathSameOrAncestor(wp, home) {
						t.Fatalf("write grant %q encloses origin/home", wp)
					}
				}
			})
		}

		// Redirected TMP pointing into business subtree must NOT get write grant.
		t.Setenv("TEMP", evilTmp)
		t.Setenv("TMP", evilTmp)
		rBadTmp := TurnRequest{
			TrustedGroup:  true,
			SessionKey:    "A:badtmp:codex",
			GroupDir:      g,
			WorkDir:       w,
			ProtectedDirs: []string{origin},
			PromptInput:   PromptInput{IsGroup: true, ProjectRoot: filepath.Join(base, "elsewhere")},
		}
		codexDir, err := rBadTmp.codexHome("")
		if err != nil {
			t.Fatal(err)
		}
		writes := parseCodexWritePaths(t, filepath.Join(codexDir, "config.toml"))
		assertAllowedAndProtected(t, writes, nil, []string{independent, codexDir, sub, evilTmp})
	})

	t.Run("both_user_home_and_data_dir_inside_protected_origin", func(t *testing.T) {
		InvalidateLiveSkillCache()
		base := t.TempDir()
		origin := filepath.Join(base, "alpha")
		sub := filepath.Join(origin, "business", "skill")
		home := filepath.Join(origin, "user")
		stateDir := filepath.Join(home, ".skill-state")
		skills := filepath.Join(home, ".agents", "skills")
		independent := filepath.Join(skills, "independent")
		data := filepath.Join(origin, ".bot-data")
		g := filepath.Join(data, "groups", "A")
		w := filepath.Join(g, "worktrees", "alpha")
		safeTmp := filepath.Join(base, "safe-tmp")

		for _, p := range []string{sub, stateDir, skills, independent, w, safeTmp} {
			if err := os.MkdirAll(p, 0700); err != nil {
				t.Fatal(err)
			}
		}
		for _, p := range []string{sub, independent} {
			if err := os.WriteFile(filepath.Join(p, "SKILL.md"), []byte("test"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(sub, filepath.Join(skills, "linked")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("USERPROFILE", home)
		t.Setenv("HOME", home)
		t.Setenv("TEMP", safeTmp)
		t.Setenv("TMP", safeTmp)

		r := TurnRequest{
			TrustedGroup:  true,
			StateDirs:     []string{".skill-state", ".tool-cache"},
			SessionKey:    "A:both:codex",
			GroupDir:      g,
			WorkDir:       w,
			ProtectedDirs: []string{origin},
			PromptInput:   PromptInput{IsGroup: true, ProjectRoot: filepath.Join(base, "elsewhere")},
		}
		codexDir, err := r.codexHome("")
		if err != nil {
			t.Fatal(err)
		}
		writes := parseCodexWritePaths(t, filepath.Join(codexDir, "config.toml"))
		assertAllowedAndProtected(t, writes,
			[]string{stateDir},
			[]string{independent, safeTmp, codexDir, sub, filepath.Join(origin, "business"), filepath.Join(data, "groups"), g, w},
		)
	})

	t.Run("cross_drive_and_case_path_helpers", func(t *testing.T) {
		if pathsOverlap(`C:\repo\alpha`, `D:\repo\alpha`) {
			t.Fatal("different drives must never overlap")
		}
		if !isPathSameOrAncestor(`C:\Alpha\Repo`, `c:\alpha\repo\business\skill`) {
			t.Fatal("case-insensitive ancestor match failed on Windows")
		}
	})
}

// P1-01 Round 7: full-turn result replay with inter-segment line breaks
// ("", "\n", "\n\n", "\r\n", "\r\n\r\n") across all BEGIN and END cut points,
// safe prefixes, 3-way splits, unclosed blocks, normal Markdown, and fresh results.
func TestClaudeFullReplayNewlineSplitsAndVariants(t *testing.T) {
	const body = "dummy-body-seventh"
	beginHdr := fixtureRSAHeader
	endHdr := "-----END RSA PRIVATE KEY-----"

	msg := func(segment, id string) string {
		b, _ := json.Marshal(segment)
		return fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"text","text":%s},{"type":"tool_use","name":"Read","id":"%s"}]}}`, b, id)
	}

	t.Run("all_begin_cuts_separators_and_error_modes", func(t *testing.T) {
		for _, sep := range []string{"", "\n", "\n\n", "\r\n", "\r\n\r\n"} {
			for _, isErr := range []bool{false, true} {
				leaks, missing := 0, 0
				for k := 1; k < len(beginHdr); k++ {
					first := beginHdr[:k]
					second := beginHdr[k:] + "\n" + body + "\n" + endHdr + "\nnormal suffix"
					val, _ := json.Marshal(first + sep + second)
					lines := []string{
						msg(first, "t1"),
						msg(second, "t2"),
						fmt.Sprintf(`{"type":"result","is_error":%t,"result":%s}`, isErr, val),
					}
					r, err := parseClaudeStreamJSON(strings.NewReader(strings.Join(lines, "\n")), "", nil)
					if (err != nil) != isErr {
						t.Fatalf("sep=%q isErr=%v k=%d wrong error state: err=%v", sep, isErr, k, err)
					}
					out := r.Answer
					if isErr {
						out = err.Error()
					}
					if strings.Contains(wecom.RedactSecrets(out), body) {
						leaks++
					}
					if !strings.Contains(out, "normal suffix") {
						missing++
					}
				}
				if leaks+missing > 0 {
					t.Errorf("BEGIN cuts sep=%q isErr=%v leaks=%d missing=%d", sep, isErr, leaks, missing)
				}
			}
		}
	})

	t.Run("all_end_cuts_with_newlines_and_crlf", func(t *testing.T) {
		for _, sep := range []string{"\n", "\n\n", "\r\n"} {
			for _, isErr := range []bool{false, true} {
				for k := 1; k < len(endHdr); k++ {
					first := "safe prefix\n" + beginHdr + "\n" + body + "\n" + endHdr[:k]
					second := endHdr[k:] + "\nnormal suffix"
					val, _ := json.Marshal(first + sep + second)
					lines := []string{
						msg(first, "t1"),
						msg(second, "t2"),
						fmt.Sprintf(`{"type":"result","is_error":%t,"result":%s}`, isErr, val),
					}
					r, err := parseClaudeStreamJSON(strings.NewReader(strings.Join(lines, "\n")), "", nil)
					if (err != nil) != isErr {
						t.Fatalf("END cut sep=%q isErr=%v k=%d err=%v", sep, isErr, k, err)
					}
					out := r.Answer
					if isErr {
						out = err.Error()
					}
					if strings.Contains(wecom.RedactSecrets(out), body) || !strings.Contains(out, "safe prefix") || !strings.Contains(out, "normal suffix") {
						t.Fatalf("END cut sep=%q isErr=%v k=%d bad out=%q", sep, isErr, k, out)
					}
				}
			}
		}
	})

	t.Run("safe_prefix_three_way_unclosed_fresh_and_markdown", func(t *testing.T) {
		// Safe prefix + split BEGIN + CRLF + unclosed PEM (no END marker).
		first := "safe prefix\n-----BEGIN RSA PRIVATE"
		second := " KEY-----\n" + body + "-unclosed"
		val, _ := json.Marshal(first + "\r\n" + second)
		r, err := parseClaudeStreamJSON(strings.NewReader(strings.Join([]string{
			msg(first, "t1"),
			msg(second, "t2"),
			fmt.Sprintf(`{"type":"result","is_error":false,"result":%s}`, val),
		}, "\n")), "", nil)
		if err != nil || strings.Contains(r.Answer, body) || !strings.Contains(r.Answer, "safe prefix") || !strings.Contains(r.Answer, pemPlaceholder) {
			t.Fatalf("unclosed split replay wrong: res=%+v err=%v", r, err)
		}

		// 3-way split BEGIN with "\n" inserted between each segment.
		s1, s2, s3 := "safe lead\n-----BEGIN ", "RSA PRIVATE", " KEY-----\n"+body+"\n"+endHdr+"\nnormal suffix"
		val3, _ := json.Marshal(s1 + "\n" + s2 + "\n" + s3)
		r3, err := parseClaudeStreamJSON(strings.NewReader(strings.Join([]string{
			msg(s1, "t1"),
			msg(s2, "t2"),
			msg(s3, "t3"),
			fmt.Sprintf(`{"type":"result","is_error":false,"result":%s}`, val3),
		}, "\n")), "", nil)
		if err != nil || strings.Contains(r3.Answer, body) || !strings.Contains(r3.Answer, "safe lead") || !strings.Contains(r3.Answer, "normal suffix") {
			t.Fatalf("3-way split replay wrong: res=%+v err=%v", r3, err)
		}

		// Fresh independent result still takes priority over earlier segments.
		rFresh, err := parseClaudeStreamJSON(strings.NewReader(strings.Join([]string{
			msg(first, "t1"),
			msg(" KEY-----\n"+body+"\n"+endHdr+"\ninterim", "t2"),
			`{"type":"result","is_error":false,"result":"独立全新结论"}`,
		}, "\n")), "", nil)
		if err != nil || rFresh.Answer != "独立全新结论" {
			t.Fatalf("fresh result priority broken: res=%+v err=%v", rFresh, err)
		}

		// Normal multi-paragraph Markdown including horizontal rule "---" preserves line breaks intact.
		md1 := "## 标题\n\n第一段\n\n---"
		md2 := "```go\nfmt.Println(\"ok\")\n```"
		valMD, _ := json.Marshal(md1 + "\n\n" + md2)
		rMD, err := parseClaudeStreamJSON(strings.NewReader(strings.Join([]string{
			msg(md1, "t1"),
			msg(md2, "t2"),
			fmt.Sprintf(`{"type":"result","is_error":false,"result":%s}`, valMD),
		}, "\n")), "", nil)
		if err != nil || rMD.Answer != md1+"\n\n"+md2 {
			t.Fatalf("normal markdown damaged: got=%q want=%q err=%v", rMD.Answer, md1+"\n\n"+md2, err)
		}
	})
}

// P1-02 Round 7: streamed replay variations (trailing LF/CRLF, duplicate message,
// delayed delivery after tool_result, combined drift, message ID vs no ID,
// unclosed PEM, legitimate repeated text, consecutive tools, warm multi-turn,
// and child error positive control).
func TestClaudeStreamReplayDriftDuplicateAndAfterToolResult(t *testing.T) {
	const body = "dummy-body-in-review-continued"

	base := []string{
		`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"` + fixtureRSAHeader + `\n"}}}`,
		`{"type":"stream_event","event":{"type":"content_block_start","content_block":{"type":"tool_use","name":"Read","id":"t1"}}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"` + fixtureRSAHeader + `\n"},{"type":"tool_use","name":"Read","id":"t1"}]}}`,
		`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"` + body + `\n-----END RSA PRIVATE KEY-----\nnormal suffix"}}}`,
		`{"type":"stream_event","event":{"type":"content_block_start","content_block":{"type":"tool_use","name":"Read","id":"t2"}}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"` + body + `\n-----END RSA PRIVATE KEY-----\nnormal suffix"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","id":"t2"}]}}`,
		`{"type":"result","result":"","is_error":false}`,
	}

	t.Run("all_variants_and_exact_counts", func(t *testing.T) {
		trailLF := append([]string(nil), base...)
		trailLF[5] = strings.Replace(trailLF[5], "normal suffix", "normal suffix\\n", 1)

		trailCRLF := append([]string(nil), base...)
		trailCRLF[5] = strings.Replace(trailCRLF[5], "normal suffix", "normal suffix\\r\\n", 1)

		doubleText := append(append([]string(nil), base[:6]...), base[5:]...)

		doubleTextAndTool := []string{
			base[0], base[1], base[2], base[3], base[4],
			base[5], base[6],
			base[5], base[6],
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t2","content":"ok"}]}}`,
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t2","content":"ok"}]}}`,
			base[7],
		}

		afterToolResult := append(append([]string(nil), base[:5]...),
			base[6],
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t2","content":"ok"}]}}`,
			base[5],
			base[7],
		)

		combined := append(append([]string(nil), base[:5]...),
			base[6],
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t2","content":"ok"}]}}`,
			trailLF[5],
			trailCRLF[5],
			base[7],
		)

		cases := []struct {
			name        string
			lines       []string
			wantCalls   int
			wantReturns int
		}{
			{"original", base, 2, 0},
			{"trailingLF", trailLF, 2, 0},
			{"trailingCRLF", trailCRLF, 2, 0},
			{"double", doubleText, 2, 0},
			{"double_text_and_tool", doubleTextAndTool, 2, 1},
			{"afterToolResult", afterToolResult, 2, 1},
			{"combined_afterTool_trailLF_double", combined, 2, 1},
		}
		for _, tc := range cases {
			r, err := parseClaudeStreamJSON(strings.NewReader(strings.Join(tc.lines, "\n")), "", nil)
			if err != nil {
				t.Fatalf("%s unexpected err: %v", tc.name, err)
			}
			clean := wecom.RedactSecrets(r.Answer)
			if strings.Contains(clean, body) {
				t.Errorf("%s retained synthetic body: %q", tc.name, clean)
			}
			if strings.Count(clean, "normal suffix") != 1 {
				t.Errorf("%s expected single normal suffix, got %q", tc.name, clean)
			}
			if r.ToolCalls != tc.wantCalls || r.ToolReturns != tc.wantReturns {
				t.Errorf("%s wrong counts: calls=%d (want %d), returns=%d (want %d)", tc.name, r.ToolCalls, tc.wantCalls, r.ToolReturns, tc.wantReturns)
			}
		}
	})

	t.Run("unclosed_pem_under_drift_duplicate_and_afterToolResult", func(t *testing.T) {
		lines := []string{
			`{"type":"stream_event","event":{"type":"message_start","message":{"id":"m1"}}}`,
			`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"` + fixtureRSAHeader + `\n"}}}`,
			`{"type":"stream_event","event":{"type":"content_block_start","content_block":{"type":"tool_use","name":"Read","id":"t1"}}}`,
			`{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"` + fixtureRSAHeader + `\n"},{"type":"tool_use","name":"Read","id":"t1"}]}}`,
			`{"type":"stream_event","event":{"type":"message_start","message":{"id":"m2"}}}`,
			`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"` + body + `-unclosed"}}}`,
			`{"type":"stream_event","event":{"type":"content_block_start","content_block":{"type":"tool_use","name":"Read","id":"t2"}}}`,
			`{"type":"assistant","message":{"id":"m2","content":[{"type":"tool_use","name":"Read","id":"t2"}]}}`,
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t2","content":"ok"}]}}`,
			`{"type":"assistant","message":{"id":"m2","content":[{"type":"text","text":"` + body + `-unclosed\n"}]}}`,
			`{"type":"assistant","message":{"id":"m2","content":[{"type":"text","text":"` + body + `-unclosed"}]}}`,
			`{"type":"result","result":"","is_error":false}`,
		}
		r, err := parseClaudeStreamJSON(strings.NewReader(strings.Join(lines, "\n")), "", nil)
		if err != nil || strings.Contains(r.Answer, body) || !strings.Contains(r.Answer, pemPlaceholder) {
			t.Fatalf("unclosed PEM drift/duplicate/afterToolResult leaked: res=%+v err=%v", r, err)
		}
	})

	t.Run("legitimate_repeated_short_text_fresh_main_and_warm_isolation", func(t *testing.T) {
		// Legitimate repeated short text + consecutive tools + independent new main result.
		lines := []string{
			`{"type":"stream_event","event":{"type":"message_start","message":{"id":"m1"}}}`,
			`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"收到，继续核查"}}}`,
			`{"type":"stream_event","event":{"type":"content_block_start","content_block":{"type":"tool_use","name":"Read","id":"t1"}}}`,
			`{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"收到，继续核查"},{"type":"tool_use","name":"Read","id":"t1"}]}}`,
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}}`,
			`{"type":"assistant","message":{"id":"m2","content":[{"type":"text","text":"收到，继续核查"},{"type":"tool_use","name":"Grep","id":"t2"}]}}`,
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t2","content":"ok"}]}}`,
			`{"type":"assistant","message":{"id":"m3","content":[{"type":"text","text":"收到，继续核查"}]}}`,
			`{"type":"result","result":"","is_error":false}`,
		}
		r, err := parseClaudeStreamJSON(strings.NewReader(strings.Join(lines, "\n")), "", nil)
		if err != nil || r.Answer != "收到，继续核查" || r.ToolCalls != 2 || r.ToolReturns != 2 {
			t.Fatalf("legitimate repeated short text broken: res=%+v err=%v", r, err)
		}

		// Warm session Turn 1 with all replay anomalies + child error does NOT pollute Turn 2.
		pr, pw := io.Pipe()
		defer pr.Close()
		sess := &claudePersistentSession{
			guard:     &subprocess.Guard{},
			stdin:     pw,
			stderrBuf: &subprocess.Output{},
			lines:     make(chan []byte, 32),
			eofCh:     make(chan struct{}),
			stopCh:    make(chan struct{}),
		}
		sess.alive.Store(true)
		go func() {
			defer close(sess.eofCh)
			br := bufio.NewReader(pr)
			if _, err := br.ReadBytes('\n'); err != nil {
				return
			}
			for _, l := range []string{
				`{"type":"system","session_id":"warm-r7"}`,
				`{"type":"assistant","parent_tool_use_id":"t1","session_id":"child-r7","message":{"content":[{"type":"tool_use","name":"Grep","id":"ct1"}]}}`,
				`{"type":"result","is_error":true,"result":"child error","parent_tool_use_id":"t1","session_id":"child-r7"}`,
				base[0], base[1], base[2], base[3], base[4],
				base[6],
				`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t2","content":"ok"}]}}`,
				strings.Replace(base[5], "normal suffix", "normal suffix\\n", 1),
				base[5],
				`{"type":"result","result":"","is_error":false,"session_id":"warm-r7-updated","usage":{"input_tokens":120,"output_tokens":45}}`,
			} {
				sess.lines <- []byte(l)
			}
			if _, err := br.ReadBytes('\n'); err != nil {
				return
			}
			sess.lines <- []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"第二轮干净结论"}]}}`)
			sess.lines <- []byte(`{"type":"result","result":"","is_error":false}`)
		}()

		w1, err := sess.SendTurn(context.Background(), TurnRequest{UserPrompt: "q1"}, nil)
		if err != nil {
			t.Fatalf("warm r7 turn 1 err: %v", err)
		}
		if strings.Contains(w1.Answer, body) || strings.Count(w1.Answer, "normal suffix") != 1 {
			t.Fatalf("warm r7 turn 1 bad answer: %q", w1.Answer)
		}
		if w1.ThreadID != "warm-r7-updated" || w1.Usage.InputTokens != 120 || w1.Usage.OutputTokens != 45 || w1.ToolCalls != 3 || w1.ToolReturns != 1 {
			t.Fatalf("warm r7 turn 1 metadata/child tool evidence wrong: %+v", w1)
		}
		w2, err := sess.SendTurn(context.Background(), TurnRequest{UserPrompt: "q2"}, nil)
		if err != nil || w2.Answer != "第二轮干净结论" || w2.ThreadID != "warm-r7-updated" {
			t.Fatalf("warm r7 turn 2 polluted: res=%+v err=%v", w2, err)
		}
		_ = pw.Close()
	})
}

func TestClaudePerBlockTrimReplay(t *testing.T) {
	chunks := []string{"safe prefix\n-----BEGIN RSA PRIVATE", " KEY-----\ndummy-eighth-body\n-----END RSA PRIVATE", " KEY-----\nnormal suffix"}
	var lines []string
	for i, c := range chunks {
		v, _ := json.Marshal(c)
		lines = append(lines, fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"text","text":%s},{"type":"tool_use","name":"Read","id":"t%d"}]}}`, v, i+1))
	}
	for _, trim := range []bool{false, true} {
		for _, isErr := range []bool{false, true} {
			copyChunks := append([]string(nil), chunks...)
			if trim {
				for i, c := range copyChunks {
					copyChunks[i] = strings.TrimSpace(c)
				}
			}
			val, _ := json.Marshal(strings.Join(copyChunks, "\n"))
			jsonl := strings.Join(append(lines, fmt.Sprintf(`{"type":"result","is_error":%t,"result":%s}`, isErr, val)), "\n")
			r, e := parseClaudeStreamJSON(strings.NewReader(jsonl), "", nil)
			if (e != nil) != isErr {
				t.Fatal("wrong result condition")
			}
			out := r.Answer
			if isErr {
				out = e.Error()
			}
			if strings.Contains(wecom.RedactSecrets(out), "dummy-eighth-body") {
				t.Errorf("trim=%v err=%v retained synthetic body", trim, isErr)
			}
			if !strings.Contains(out, "safe prefix") || !strings.Contains(out, "normal suffix") {
				t.Errorf("trim=%v err=%v missing normal text", trim, isErr)
			}
		}
	}
}
func TestClaudeLatePrimaryDuplicate(t *testing.T) {
	old := `{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"preliminary"}]}}`
	fresh := `{"type":"assistant","message":{"id":"m2","content":[{"type":"text","text":"final conclusion"}]}}`
	end := `{"type":"result","is_error":false,"result":""}`
	for _, late := range []bool{false, true} {
		lines := []string{old, fresh}
		if late {
			lines = append(lines, old)
		}
		r, e := parseClaudeStreamJSON(strings.NewReader(strings.Join(append(lines, end), "\n")), "", nil)
		if e != nil {
			t.Fatal(e)
		}
		if r.Answer != "final conclusion" {
			t.Errorf("late=%v output=%q", late, r.Answer)
		}
	}
}
func TestClaudeLatestPrimaryDuplicate(t *testing.T) {
	latest := `{"type":"assistant","message":{"id":"m2","content":[{"type":"text","text":"final conclusion"}]}}`
	end := `{"type":"result","is_error":false,"result":""}`
	r, e := parseClaudeStreamJSON(strings.NewReader(strings.Join([]string{latest, latest, end}, "\n")), "", nil)
	if e != nil || r.Answer != "final conclusion" {
		t.Fatal("lost latest result")
	}
}

func TestClaudeTrustedUseModelSettingsBoundary(t *testing.T) {
	base := t.TempDir()
	t.Setenv("USERPROFILE", base)
	t.Setenv("HOME", base)

	if err := os.MkdirAll(filepath.Join(base, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, ".claude", "settings.json"), []byte(`{
		"env": {
			"ANTHROPIC_API_KEY": "fixture-api-key",
			"ANTHROPIC_AUTH_TOKEN": "fixture-auth-token",
			"ANTHROPIC_MODEL": "fixture-model",
			"UNSAFE_EXTRA": "drop-me"
		}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

	req := TurnRequest{
		TrustedGroup: true,
		SessionKey:   "g:member:claude",
		GroupDir:     filepath.Join(base, "bot", "groups", "g"),
		WorkDir:      filepath.Join(base, "work"),
		PromptInput:  PromptInput{IsGroup: true, IsAdmin: false, TrustedGroup: true},
	}

	// Pre-seed a legacy plaintext settings.json in the private trusted dir to ensure it gets scrubbed.
	id := sha256.Sum256([]byte(req.SessionKey))
	legacyDir := filepath.Join(base, "bot", "private", "claude-trusted", fmt.Sprintf("%x", id[:16]))
	if err := os.MkdirAll(legacyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, "settings.json"), []byte(`{"env":{"ANTHROPIC_API_KEY":"legacy-leaked-key"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. use_model_settings=false: must NOT read ~/.claude/settings.json or write keys to disk.
	aOff := NewClaudeAdapter(config.ClaudeConfig{UseModelSettings: false})
	envOff, err := aOff.buildEnv(req)
	if err != nil {
		t.Fatalf("buildEnv with UseModelSettings=false failed: %v", err)
	}
	for _, k := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_MODEL", "UNSAFE_EXTRA"} {
		if envOff[k] != "" {
			t.Fatalf("UseModelSettings=false unexpectedly injected %s=%q", k, envOff[k])
		}
	}
	rawOff, err := os.ReadFile(filepath.Join(envOff["CLAUDE_CONFIG_DIR"], "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"fixture-api-key", "fixture-auth-token", "legacy-leaked-key", "ANTHROPIC_API_KEY"} {
		if strings.Contains(string(rawOff), forbidden) {
			t.Fatalf("UseModelSettings=false left secret %q in settings.json: %s", forbidden, string(rawOff))
		}
	}

	// 2. use_model_settings=true: inject via subprocess env overrides, NEVER persist plaintext key to settings.json.
	aOn := NewClaudeAdapter(config.ClaudeConfig{UseModelSettings: true})
	envOn, err := aOn.buildEnv(req)
	if err != nil {
		t.Fatalf("buildEnv with UseModelSettings=true failed: %v", err)
	}
	if envOn["ANTHROPIC_API_KEY"] != "fixture-api-key" || envOn["ANTHROPIC_AUTH_TOKEN"] != "fixture-auth-token" || envOn["ANTHROPIC_MODEL"] != "fixture-model" {
		t.Fatalf("UseModelSettings=true missing expected env overrides: %+v", envOn)
	}
	if envOn["UNSAFE_EXTRA"] != "" {
		t.Fatalf("UseModelSettings=true leaked non-allowlisted key: %+v", envOn)
	}
	rawOn, err := os.ReadFile(filepath.Join(envOn["CLAUDE_CONFIG_DIR"], "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"fixture-api-key", "fixture-auth-token", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"} {
		if strings.Contains(string(rawOn), forbidden) {
			t.Fatalf("UseModelSettings=true persisted plaintext secret %q to settings.json: %s", forbidden, string(rawOn))
		}
	}

	// 3. use_model_settings=true with missing settings.json fails unless .credentials.json exists.
	if err := os.Remove(filepath.Join(base, ".claude", "settings.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := aOn.buildEnv(req); err == nil {
		t.Fatal("expected error when UseModelSettings=true and neither settings.json nor .credentials.json exists")
	}
	if err := os.WriteFile(filepath.Join(base, ".claude", ".credentials.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := aOn.buildEnv(req); err != nil {
		t.Fatalf("expected OAuth .credentials.json fallback to succeed, got: %v", err)
	}
}

func TestOpenCodeScopedPermissionsSanitization(t *testing.T) {
	base := t.TempDir()
	work := filepath.Join(base, "repo")
	extra := filepath.Join(base, "extra")

	// Neither a registered path nor any variant may grant native read access.
	workVariant := work + string(filepath.Separator)
	if runtime.GOOS == "windows" {
		workVariant = strings.ToLower(workVariant)
	}
	raw, err := buildOpenCodeScopedPermissions("", "   ", work, work, workVariant, extra, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var parsed struct {
		Wildcard          string            `json:"*"`
		Read              string            `json:"read"`
		ExternalDirectory map[string]string `json:"external_directory"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		t.Fatalf("invalid JSON %q: %v", raw, err)
	}
	if parsed.Wildcard != "deny" || parsed.Read != "deny" || len(parsed.ExternalDirectory) != 0 || strings.Contains(raw, "allow") {
		t.Fatalf("unexpected native access: %s", raw)
	}
	if strings.Contains(raw, "repo") || strings.Contains(raw, "extra") {
		t.Fatal("leaked a directory path into the permission rules")
	}

	// All-empty input produces valid empty external_directory object.
	emptyRaw, err := buildOpenCodeScopedPermissions("", "  ")
	if err != nil {
		t.Fatalf("all-empty dirs should produce empty map, got err: %v", err)
	}
	if !strings.Contains(emptyRaw, `"external_directory":{}`) {
		t.Fatalf("expected empty external_directory object, got %s", emptyRaw)
	}

	// Relative paths and all glob metacharacters * ? [ ] { } ! must be rejected.
	badInputs := []string{
		"relative/path",
		filepath.Join(base, "a*b"),
		filepath.Join(base, "a?b"),
		filepath.Join(base, "a[0]"),
		filepath.Join(base, "a]b"),
		filepath.Join(base, "a{1,2}"),
		filepath.Join(base, "a}b"),
		filepath.Join(base, "!negated"),
	}
	for _, bad := range badInputs {
		if _, err := buildOpenCodeScopedPermissions(bad); err == nil {
			t.Errorf("expected invalid dir %q to be rejected", bad)
		}
	}
}
func BenchmarkClaudeDeltaStream(b *testing.B) {
	for _, n := range []int{1024, 4096, 8192} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			msg := []byte(`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"abcdefgh"}}}`)
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				d := claudeTurnDecoder{res: &TurnResult{}}
				for j := 0; j < n; j++ {
					d.consume(msg)
				}
				if len(d.activeStreamRun.raw) != 8*n {
					b.Fatal("length mismatch")
				}
			}
		})
	}
}

func TestPrivateLoginRejectsRedirectedParent(t *testing.T) {
	base := t.TempDir()
	other := t.TempDir()
	src := filepath.Join(base, "fixture.json")
	if err := os.WriteFile(src, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(base, "private")); err != nil {
		t.Fatal(err)
	}
	r := TurnRequest{GroupDir: filepath.Join(base, "groups", "g"), SessionKey: "g:u:claude", ReadOnlyMCP: map[string]config.ReadOnlyServer{
		"docs": {URL: "http://127.0.0.1:4567/mcp", Tools: []string{"read"}},
	}}
	if _, err := r.privateHome("claude", "login", src); err == nil {
		t.Fatal("linked login outside data directory")
	}
	if _, err := r.writeClaudeMCPFile(""); err == nil {
		t.Fatal("wrote configuration outside data directory")
	}
	if entries, err := os.ReadDir(other); err != nil || len(entries) != 0 {
		t.Fatal("unexpected writes to linked directory")
	}
}

func TestClaudeResultErrorsArrayAndTextOnlyPEMClose(t *testing.T) {
	// 1. Error result carrying only `"errors": [...]` without `"result"` must preserve detail & stale detection.
	errLines := []string{
		`{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["No conversation found with session ID: s-dead"]}`,
	}
	_, err := parseClaudeStreamJSON(strings.NewReader(strings.Join(errLines, "\n")), "", nil)
	if err == nil || !strings.Contains(err.Error(), "No conversation found") || !isStaleClaudeError(err.Error(), "") {
		t.Fatalf("expected stale error extracted from errors array, got %v", err)
	}

	// 2. PEM opened before tool_use and closed in a text-only assistant turn (no subsequent tool_use)
	//    must not cause a fresh post-END result string to be falsely redacted.
	textOnlyClose := []string{
		`{"type":"assistant","message":{"content":[{"type":"text","text":"` + fixtureRSAHeader + `\n"},{"type":"tool_use","name":"Read","id":"t1"}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"secret-body\n-----END RSA PRIVATE KEY-----\ndone"}]}}`,
		`{"type":"result","is_error":false,"result":"ok"}`,
	}
	res, err := parseClaudeStreamJSON(strings.NewReader(strings.Join(textOnlyClose, "\n")), "", nil)
	if err != nil || res.Answer != "ok" {
		t.Fatalf("expected post-END result preserved after text-only close, got res=%+v err=%v", res, err)
	}
}
