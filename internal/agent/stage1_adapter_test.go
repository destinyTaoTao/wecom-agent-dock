package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

type customDescribedAdapter struct {
	name      string
	aliases   []string
	model     string
	effort    string
	adminOK   bool
	scopedOK  bool
	nativeCap bool
}

func (a *customDescribedAdapter) Name() string        { return a.name }
func (a *customDescribedAdapter) DisplayName() string { return "Custom CLI" }
func (a *customDescribedAdapter) Aliases() []string   { return a.aliases }
func (a *customDescribedAdapter) Capabilities() Capabilities {
	return Capabilities{
		SupportsDraft:        true,
		SupportsWorkspaceMCP: true,
		SupportsNativeGroup:  a.nativeCap,
	}
}
func (a *customDescribedAdapter) WithSelection(s Selection) Adapter {
	next := *a
	next.model = override(s.Model, next.model)
	next.effort = override(s.Effort, next.effort)
	return &next
}
func (a *customDescribedAdapter) ResolveProfile(model, effort string) Profile {
	return Profile{
		Model:     override(model, a.model),
		Effort:    override(effort, a.effort),
		AdminMode: "`custom` · 原生",
	}
}
func (a *customDescribedAdapter) ExecutionPolicy() any {
	return struct{ Name string }{Name: a.name}
}
func (a *customDescribedAdapter) Check(ctx context.Context) CheckStatus {
	return a.CheckScope(ctx, SurfaceScoped, nil)
}
func (a *customDescribedAdapter) CheckScope(_ context.Context, surface CheckSurface, _ *config.Config) CheckStatus {
	switch surface {
	case SurfaceAdminDM:
		return CheckStatus{Name: a.name, Available: a.adminOK && a.effort != "unsupported"}
	default:
		return CheckStatus{Name: a.name, Available: a.scopedOK && a.model != "bad-model"}
	}
}
func (a *customDescribedAdapter) CredentialSpec(_ *config.Config, _ string) CredentialSpec {
	return CredentialSpec{}
}
func (a *customDescribedAdapter) RunOneShot(_ context.Context, _ TurnRequest, _ EventFunc) (*TurnResult, error) {
	return &TurnResult{Answer: "ok", Model: a.model}, nil
}

func TestDescribedAdapterContractAliasesCapabilitiesAndProfile(t *testing.T) {
	cfg := config.DefaultConfig()
	eng := NewEngine(cfg.Agents, PoolOptions{})
	defer eng.Close()

	// All 3 built-in adapters implement DescribedAdapter and support workspace MCP.
	for _, tc := range []struct {
		name           string
		alias          string
		wantScopedMCP  bool
		wantPersistent bool
	}{
		{"codex", "gpt", true, false},
		{"claude", "cc", true, true},
		{"opencode", "oc", false, false},
	} {
		a, err := eng.Get(tc.alias)
		if err != nil || a.Name() != tc.name {
			t.Fatalf("alias %q failed to resolve to %q: %v", tc.alias, tc.name, err)
		}
		if _, ok := a.(DescribedAdapter); !ok {
			t.Fatalf("%s does not implement DescribedAdapter", tc.name)
		}
		caps := eng.Capabilities(tc.name)
		if !caps.SupportsWorkspaceMCP {
			t.Fatalf("%s must declare SupportsWorkspaceMCP=true", tc.name)
		}
		if caps.SupportsScopedMCP != tc.wantScopedMCP || caps.PersistentSession != tc.wantPersistent {
			t.Fatalf("%s unexpected capabilities: %+v", tc.name, caps)
		}
		if !slices.Contains(eng.Aliases(tc.name), tc.alias) {
			t.Fatalf("%s missing alias %q in %v", tc.name, tc.alias, eng.Aliases(tc.name))
		}
	}

	// Registering a 4th custom DescribedAdapter works without concrete CLI switches.
	custom := &customDescribedAdapter{
		name:     "qwen",
		aliases:  []string{"qw", "qwen-code"},
		model:    "qwen-coder-plus",
		adminOK:  true,
		scopedOK: true,
	}
	eng.Register(custom)

	got, err := eng.Get("QWEN-CODE")
	if err != nil || got.Name() != "qwen" {
		t.Fatalf("custom adapter alias lookup failed: %v", err)
	}
	sel, err := eng.ParseSelection("qw vendor/qwen-max")
	if err != nil || sel.Agent != "qwen" || sel.Model != "vendor/qwen-max" {
		t.Fatalf("ParseSelection via custom alias failed: %+v %v", sel, err)
	}
	prof := eng.ResolveProfile("qw", "", "")
	if prof.Model != "qwen-coder-plus" || prof.AdminMode != "`custom` · 原生" {
		t.Fatalf("unexpected custom profile: %+v", prof)
	}
	if eng.ExecutionPolicy("qw") == nil {
		t.Fatal("expected non-nil custom ExecutionPolicy")
	}
	if !eng.CheckSelection(t.Context(), nil, Selection{Agent: "qw", Effort: "low"}).Available {
		t.Fatal("expected custom admin DM selection check to pass")
	}
	if eng.CheckSelection(t.Context(), nil, Selection{Agent: "qw", Effort: "unsupported"}).Available {
		t.Fatal("expected custom WithSelection override to reach CheckScope")
	}
	if eng.CheckSelection(t.Context(), cfg, Selection{Agent: "qw", Model: "bad-model"}).Available {
		t.Fatal("expected custom group selection check to reject bad-model")
	}
}

func TestScopedWarningsIncludeOpenCodeAuthAndCustomProviders(t *testing.T) {
	home := t.TempDir()
	xdgCfg := filepath.Join(home, "xdg-cfg")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", xdgCfg)

	c := config.DefaultConfig()
	c.DataDir = t.TempDir()
	c.GroupMode = "restricted"
	available := map[string]bool{"opencode": true}

	// 1. Neither auth.json nor opencode.json -> missing auth.json warning.
	w1 := strings.Join(ScopedWarnings(c, available), " ")
	if !strings.Contains(w1, "OpenCode") || !strings.Contains(w1, "auth.json") {
		t.Fatalf("expected OpenCode auth.json warning, got: %q", w1)
	}

	// 2. Local opencode.json without auth.json -> mentions both auth.json and opencode.json isolation.
	ocCfgFile := filepath.Join(xdgCfg, "opencode", "opencode.json")
	putFixture(t, ocCfgFile, `{"model":"openai/gpt-5"}`)
	w2 := strings.Join(ScopedWarnings(c, available), " ")
	if !strings.Contains(w2, "auth.json") || !strings.Contains(w2, "opencode.json") {
		t.Fatalf("expected warning mentioning auth.json and opencode.json, got: %q", w2)
	}

	// 3. auth.json present and opencode.json has no custom providers -> clean (0 warnings).
	authFile := filepath.Join(home, ".local", "share", "opencode", "auth.json")
	putFixture(t, authFile, `{"openai":{"key":"fixture-token"}}`)
	if got := ScopedWarnings(c, available); len(got) != 0 {
		t.Fatalf("expected no warnings when auth.json exists without custom providers, got: %v", got)
	}

	// 4. auth.json present AND opencode.json defines custom providers -> warns scoped sessions don't inherit it.
	putFixture(t, ocCfgFile, `{"providers":{"corp":{"models":{"m1":{}}}}}`)
	w4 := strings.Join(ScopedWarnings(c, available), " ")
	if !strings.Contains(w4, "opencode.json") || !strings.Contains(w4, "不继承") {
		t.Fatalf("expected custom provider isolation warning, got: %q", w4)
	}
}

func TestCustomCodexHomeConsistentAcrossVisibleReferenceDirsAndClaudeTrusted(t *testing.T) {
	InvalidateLiveSkillCache()
	t.Cleanup(InvalidateLiveSkillCache)

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	customCodex := filepath.Join(t.TempDir(), "custom-codex-home")
	allowedSkillDir := filepath.Join(customCodex, "skills", "sit-log-probe")
	blockedSkillDir := filepath.Join(customCodex, "skills", "admin-prod-secret")
	putFixture(t, filepath.Join(allowedSkillDir, "SKILL.md"), "# sit-log-probe")
	putFixture(t, filepath.Join(allowedSkillDir, "references", "runbook.md"), "RUNBOOK-CONTENT-OK")
	putFixture(t, filepath.Join(blockedSkillDir, "SKILL.md"), "# admin-prod-secret")
	putFixture(t, filepath.Join(blockedSkillDir, "references", "secret.md"), "TOP-SECRET")

	cfg := config.DefaultConfig()
	cfg.DataDir = filepath.Join(home, "bot-data")
	cfg.GroupMode = "trusted"
	cfg.Agents.Codex.CodexHome = customCodex
	cfg.PrivilegedSkills = []string{"admin-*"}
	cfg.ReadOnlySkills = map[string]string{
		"sit-log-probe":     "SIT 日志排查",
		"admin-prod-secret": "高敏管理技能",
	}

	// 1. VisibleReferenceDirs resolves sit-log-probe from customCodex and filters admin-prod-secret.
	visible := VisibleReferenceDirs(cfg, true, nil)
	if _, ok := visible["admin-prod-secret"]; ok {
		t.Fatal("privileged skill leaked into VisibleReferenceDirs")
	}
	gotAllowedDir := visible["sit-log-probe"]
	if gotAllowedDir == "" || !pathsOverlap(gotAllowedDir, allowedSkillDir) {
		t.Fatalf("VisibleReferenceDirs did not resolve custom codex_home skill: got %q, want %q", gotAllowedDir, allowedSkillDir)
	}

	// 2. Engine wires customCodex into ClaudeAdapter at construction and updates fingerprint on reload.
	eng := NewEngine(cfg.Agents, PoolOptions{})
	defer eng.Close()
	rawAdapter, err := eng.Get("claude")
	if err != nil {
		t.Fatal(err)
	}
	cl := rawAdapter.(*ClaudeAdapter)

	groupDir := filepath.Join(cfg.DataDir, "groups", "room1")
	if err := os.MkdirAll(groupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	req := TurnRequest{
		Agent:            "claude",
		SessionKey:       "room1:member:claude",
		GroupDir:         groupDir,
		WorkDir:          groupDir,
		TrustedGroup:     true,
		PrivilegedSkills: cfg.PrivilegedSkills,
		PromptInput:      PromptInput{IsGroup: true, TrustedGroup: true},
	}

	// Verify claudeTrustedHome mirrors sit-log-probe from customCodex and excludes admin-prod-secret.
	env, err := cl.buildEnv(req)
	if err != nil {
		t.Fatalf("ClaudeAdapter.buildEnv failed: %v", err)
	}
	claudeHome := env["CLAUDE_CONFIG_DIR"]
	mirroredAllowed := filepath.Join(claudeHome, "skills", "sit-log-probe", "references", "runbook.md")
	if data, rerr := os.ReadFile(mirroredAllowed); rerr != nil || string(data) != "RUNBOOK-CONTENT-OK" {
		t.Fatalf("Claude trusted home missing mirrored custom codex_home skill reference: %v", rerr)
	}
	if _, serr := os.Lstat(filepath.Join(claudeHome, "skills", "admin-prod-secret")); !os.IsNotExist(serr) {
		t.Fatal("privileged skill from custom codex_home was mirrored into Claude trusted home")
	}

	// Verify --add-dir includes the allowed skill from customCodex and never exposes admin-prod-secret.
	args := cl.buildBaseArgs(req, "", false)
	var addDirs []string
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--add-dir" {
			addDirs = append(addDirs, args[i+1])
		}
	}
	if !slices.ContainsFunc(addDirs, func(d string) bool { return pathsOverlap(d, allowedSkillDir) }) {
		t.Fatalf("Claude --add-dir missing custom codex_home skill %q: %v", allowedSkillDir, addDirs)
	}
	if slices.ContainsFunc(addDirs, func(d string) bool { return pathsOverlap(d, blockedSkillDir) }) {
		t.Fatalf("Claude --add-dir leaked privileged custom codex_home skill %q: %v", blockedSkillDir, addDirs)
	}

	// Also check unfiltered trustedSkillAddDirsFrom(customCodex) uses customCodex/skills.
	reqUnfiltered := req
	reqUnfiltered.PrivilegedSkills = nil
	unfilteredDirs := reqUnfiltered.trustedSkillAddDirsFrom(customCodex)
	if !slices.ContainsFunc(unfilteredDirs, func(d string) bool { return pathsOverlap(d, filepath.Join(customCodex, "skills")) }) {
		t.Fatalf("unfiltered trustedSkillAddDirsFrom missing customCodex/skills: %v", unfilteredDirs)
	}

	// Verify dock_read readScope(customCodex) permits reading references/runbook.md both via skill= and mirrored alias.
	scope := req.readScope(customCodex)
	tools := scope.tools()
	outBySkill, err := tools["read_text"].run(t.Context(), map[string]string{
		"skill": "sit-log-probe",
		"path":  "references/runbook.md",
	})
	if err != nil || !strings.Contains(outBySkill, "RUNBOOK-CONTENT-OK") {
		t.Fatalf("dock_read read_text by skill= failed for custom codex_home: %q %v", outBySkill, err)
	}
	outByAlias, err := tools["read_text"].run(t.Context(), map[string]string{
		"path": mirroredAllowed,
	})
	if err != nil || !strings.Contains(outByAlias, "RUNBOOK-CONTENT-OK") {
		t.Fatalf("dock_read read_text via claude-trusted alias failed for custom codex_home: %q %v", outByAlias, err)
	}

	// Verify SessionFingerprint changes if agents.codex.codex_home changes on UpdateConfig.
	fpBefore := cl.SessionFingerprint(req)
	updated := cfg.Agents
	updated.Codex.CodexHome = filepath.Join(t.TempDir(), "other-codex-home")
	eng.UpdateConfig(updated)
	if fpAfter := cl.SessionFingerprint(req); fpAfter == fpBefore {
		t.Fatal("changing agents.codex.codex_home did not invalidate Claude SessionFingerprint")
	}
}

func TestParseOpenCodeJSONLToolAccountingAndCacheWrite(t *testing.T) {
	stream := strings.Join([]string{
		`{"type":"step_start","sessionID":"oc-acct-1"}`,
		// Call 1: pending -> running -> completed -> duplicate completed (1 call, 1 return, 1 stage)
		`{"type":"tool_use","part":{"callID":"call_1","tool":"dock_read_read_text","state":{"status":"pending","input":{"path":"a.go"}}}}`,
		`{"type":"tool_use","part":{"callID":"call_1","tool":"dock_read_read_text","state":{"status":"running","input":{"path":"a.go"}}}}`,
		`{"type":"tool_use","part":{"callID":"call_1","tool":"dock_read_read_text","state":{"status":"completed","input":{"path":"a.go"},"output":"ok"}}}`,
		`{"type":"tool_use","part":{"callID":"call_1","tool":"dock_read_read_text","state":{"status":"completed","input":{"path":"a.go"},"output":"dup"}}}`,
		// Call 2: running -> error (1 call, 1 failure, 1 stage)
		`{"type":"tool_use","part":{"callID":"call_2","tool":"dock_read_read_text","state":{"status":"running","input":{"path":"secret.pem"}}}}`,
		`{"type":"tool_use","part":{"callID":"call_2","tool":"dock_read_read_text","state":{"status":"error","input":{"path":"secret.pem"},"error":"denied"}}}`,
		// Call 3: started only without terminal state (1 call, 0 return, 0 failure)
		`{"type":"tool_use","part":{"id":"prt_3","tool":"grep","state":{"status":"running","input":{"pattern":" Order "}}}}`,
		// Call 4: single terminal completed event (1 call, 1 return)
		`{"type":"tool_use","part":{"callID":"call_4","tool":"list_files","state":{"status":"completed","input":{}}}}`,
		// Unpaired event without callID/id: records tool name, does not inflate paired counts
		`{"type":"tool_use","part":{"tool":"unpaired_probe","state":{"status":"completed"}}}`,
		`{"type":"text","part":{"text":"排查完毕。"}}`,
		`{"type":"step_finish","part":{"reason":"stop","tokens":{"input":500,"output":90,"cache":{"read":300,"write":150}}}}`,
	}, "\n")

	var stages []string
	res, err := parseOpenCodeJSONL(strings.NewReader(stream), "", func(ev Event) {
		if ev.Kind == EventStage {
			stages = append(stages, ev.Stage)
		}
	})
	if err != nil {
		t.Fatalf("parseOpenCodeJSONL failed: %v", err)
	}
	if res.ToolCalls != 4 || res.ToolReturns != 2 || res.ToolFailures != 1 {
		t.Fatalf("unexpected OpenCode tool counts: calls=%d returns=%d failures=%d", res.ToolCalls, res.ToolReturns, res.ToolFailures)
	}
	if len(stages) != 5 {
		t.Fatalf("expected 5 deduplicated tool stages (4 unique IDs + 1 ID-less), got %d: %v", len(stages), stages)
	}
	if res.Usage.InputTokens != 500 || res.Usage.OutputTokens != 90 || res.Usage.CachedTokens != 450 {
		t.Fatalf("unexpected OpenCode usage: %+v", res.Usage)
	}
}

func TestParseClaudeStreamJSONIncludesCacheCreationTokens(t *testing.T) {
	stream := strings.Join([]string{
		`{"type":"system","subtype":"init","session_id":"cl-cache-1","model":"claude-sonnet-4-6"}`,
		`{"type":"result","subtype":"success","session_id":"cl-cache-1","is_error":false,"result":"缓存统计正常。","usage":{"input_tokens":120,"output_tokens":60,"cache_read_input_tokens":900,"cache_creation_input_tokens":350}}`,
	}, "\n")

	res, err := parseClaudeStreamJSON(strings.NewReader(stream), "", nil)
	if err != nil {
		t.Fatalf("parseClaudeStreamJSON failed: %v", err)
	}
	if res.Usage.InputTokens != 120 || res.Usage.OutputTokens != 60 || res.Usage.CachedTokens != 1250 {
		t.Fatalf("expected Input=120 Output=60 Cached=1250 (900+350), got %+v", res.Usage)
	}
}

func TestDraftTurnReturnsSanitizedAuditMetadata(t *testing.T) {
	eng := NewEngine(config.DefaultConfig().Agents, DefaultPoolOptions())
	defer eng.Close()

	probe := &draftProbe{
		result: &TurnResult{
			ThreadID: "ephemeral-thread-must-not-leak",
			Answer:   "  整理后的标准 FAQ 结论 sk-1234567890abcdef1234567890abcdef  ",
			Model:    "claude-sonnet-4-6",
			Usage: TokenUsage{
				InputTokens:  320,
				OutputTokens: 85,
				CachedTokens: 140,
			},
		},
	}
	eng.Register(probe)

	turnRes, err := eng.DraftTurn(t.Context(), Selection{Agent: "claude"}, "提炼 FAQ", "原始长对话", nil)
	if err != nil {
		t.Fatalf("DraftTurn failed: %v", err)
	}
	if turnRes.ThreadID != "" {
		t.Fatalf("DraftTurn leaked ephemeral ThreadID %q", turnRes.ThreadID)
	}
	if strings.Contains(turnRes.Answer, "sk-123456") || !strings.Contains(turnRes.Answer, "整理后的标准 FAQ 结论") {
		t.Fatalf("DraftTurn failed to redact or preserve answer: %q", turnRes.Answer)
	}
	if turnRes.Model != "claude-sonnet-4-6" || turnRes.Usage.InputTokens != 320 || turnRes.Usage.OutputTokens != 85 || turnRes.Usage.CachedTokens != 140 {
		t.Fatalf("DraftTurn lost model or token usage metadata: %+v", turnRes)
	}

	textOut, err := eng.Draft(t.Context(), Selection{Agent: "claude"}, "提炼 FAQ", "原始长对话", nil)
	if err != nil || textOut != turnRes.Answer {
		t.Fatalf("Draft text mismatch: got %q (%v), want %q", textOut, err, turnRes.Answer)
	}
}

func TestFailureHintContextWindowAndUpstreamTransient(t *testing.T) {
	for _, rawErr := range []string{
		"APIError: context_length_exceeded: prompt is 215000 tokens (/Users/secret/path)",
		"prompt is too long: 204123 tokens > 200000 maximum",
		"This model's maximum context length is 128000 tokens",
	} {
		hint := FailureHintFor(errors.New(rawErr), Selection{}, Profile{})
		if strings.Contains(hint, "换话题") || !strings.Contains(hint, "/new <问题>") || strings.Contains(hint, "/Users/secret") {
			t.Fatalf("unexpected context-window hint for %q: %q", rawErr, hint)
		}
	}

	for _, rawErr := range []string{
		"upstream request failed: 502 Bad Gateway https://internal-gateway.corp/v1",
		"HTTP 503 Service Unavailable",
		"api error (status code: 504): gateway timeout",
		`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`,
		"read tcp 10.0.0.2:443: connection reset by peer",
		"FetchError: request failed, reason: read ECONNRESET",
	} {
		hint := FailureHintFor(errors.New(rawErr), Selection{}, Profile{})
		if !strings.Contains(hint, "稍后重试") || strings.Contains(hint, "internal-gateway") {
			t.Fatalf("unexpected upstream transient hint for %q: %q", rawErr, hint)
		}
	}

	// Local port containing "502" must NOT false-match HTTP 502 gateway errors.
	if got := FailureHint(errors.New("unexpected local port 127.0.0.1:50234 closed")); got != "" {
		t.Fatalf("port 50234 falsely matched gateway 502 hint: %q", got)
	}
}

func TestSkillJournalDecoupledAcrossAgentsCodeSHAAndLegacyFallback(t *testing.T) {
	if _, _, e := ResolveCommand(queryPython()); e != nil {
		t.Skip("Python is optional")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	dir := filepath.Join(home, ".agents", "skills", "order-probe")
	putFixture(t, filepath.Join(dir, "SKILL.md"), "guide")
	putFixture(t, filepath.Join(dir, "scripts", "check.py"), "print('{\"status\":\"ok\"}')")
	putFixture(t, filepath.Join(dir, "scripts", "knowledge_store.py"), fixtureStore)
	hashV1, err := skillCodeHash(dir)
	if err != nil {
		t.Fatal(err)
	}

	q := config.TrustedQuery{
		Skill:       "order-probe",
		CodeSHA256:  hashV1,
		Script:      "scripts/check.py",
		Journal:     "state/journal.md",
		Description: "probe orders",
		Args:        []string{"--env", "{env}"},
		Params:      map[string]config.QueryParam{"env": {Type: "environment", Values: []string{"sit3"}}},
	}
	groupDir := filepath.Join(home, "data", "groups", "orders-room")
	mcp := map[string]config.ReadOnlyServer{"toolbox": {Scopes: []string{"sit3"}}}

	makeReq := func(sessionKey string, query config.TrustedQuery) TurnRequest {
		return TurnRequest{
			SessionKey:     sessionKey,
			GroupDir:       groupDir,
			TrustedGroup:   true,
			PromptInput:    PromptInput{IsGroup: true, TrustedGroup: true},
			TrustedQueries: map[string]config.TrustedQuery{"order": query},
			ReadOnlyMCP:    mcp,
		}
	}
	active := &turnResources{}
	bindTools := func(r TurnRequest) localTools {
		active.set(r)
		tools := localTools{}
		r.addTrustedQueries(tools, "", active)
		return tools
	}

	// 1. Seed a legacy notebook ONLY at the old pre-Stage-1 path with a 30-day-old ModTime.
	reqCodex := makeReq("orders-room:alice:codex", q)
	params, ok := queryParams(q, queryScopes(mcp))
	if !ok {
		t.Fatal("queryParams failed")
	}
	jb, ok := reqCodex.journalBinding(dir, "query_order", q, params)
	if !ok || jb.legacyRoot == "" || jb.legacyRoot == jb.root {
		t.Fatalf("invalid journalBinding: %+v ok=%v", jb, ok)
	}
	legacyFile := filepath.Join(jb.legacyRoot, "state", "journal.md")
	putFixture(t, legacyFile, "\n## 2026-01-01T00:00:00Z · query_order · deadbeef\n- 条件　历史遗留条件\n- 观察　历史经验线索\n- 待核实　核对旧链路\n")
	oldTime := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(legacyFile, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	// Transparent fallback read from legacy path + os.Chtimes refresh!
	tools := bindTools(reqCodex)
	out, err := tools["read_skill_notes"].run(t.Context(), map[string]string{"action": "query_order"})
	if err != nil || !strings.Contains(out, "历史经验线索") {
		t.Fatalf("failed to fall back to legacy journal path: %q %v", out, err)
	}
	stAfterRead, err := os.Stat(legacyFile)
	if err != nil || !stAfterRead.ModTime().After(oldTime.Add(24*time.Hour)) {
		t.Fatalf("expected read_skill_notes to refresh ModTime via os.Chtimes, got %v", stAfterRead.ModTime())
	}

	// 2. Run query & append new note -> carries forward legacy note into new decoupled path!
	if _, err := tools["query_order"].run(t.Context(), map[string]string{"env": "sit3"}); err != nil {
		t.Fatalf("query_order failed: %v", err)
	}
	if _, err := tools["record_skill_note"].run(t.Context(), map[string]string{
		"action":      "query_order",
		"condition":   "库存扣减超时",
		"observation": "热点行锁排队",
		"next_check":  "检查批次拆分配置",
	}); err != nil {
		t.Fatalf("record_skill_note migration append failed: %v", err)
	}

	// 3. Switch agent from codex -> claude (and claude:exec): notes remain visible!
	for _, key := range []string{"orders-room:alice:claude", "orders-room:alice:opencode", "orders-room:alice:claude:exec"} {
		tClaude := bindTools(makeReq(key, q))
		got, rerr := tClaude["read_skill_notes"].run(t.Context(), map[string]string{"action": "query_order"})
		if rerr != nil || !strings.Contains(got, "历史经验线索") || !strings.Contains(got, "热点行锁排队") {
			t.Fatalf("notes lost after switching session key to %q: %q (%v)", key, got, rerr)
		}
	}

	// 4. Unreviewed tampering of check.py is still strictly rejected before executing query or reading notes!
	putFixture(t, filepath.Join(dir, "scripts", "check.py"), "print('{\"status\":\"ok\",\"v\":2}')")
	toolsTampered := bindTools(makeReq("orders-room:alice:claude", q))
	if _, err := toolsTampered["query_order"].run(t.Context(), map[string]string{"env": "sit3"}); !errors.Is(err, errSkillChanged) {
		t.Fatalf("expected errSkillChanged on unreviewed script change, got %v", err)
	}
	if _, err := toolsTampered["read_skill_notes"].run(t.Context(), map[string]string{"action": "query_order"}); !errors.Is(err, errSkillChanged) {
		t.Fatalf("expected errSkillChanged when reading notes on unreviewed script change, got %v", err)
	}

	// 5. Once admin reviews & updates CodeSHA256 to hashV2, both query execution AND previously saved notes remain intact!
	hashV2, err := skillCodeHash(dir)
	if err != nil || hashV2 == hashV1 {
		t.Fatalf("unexpected hashV2: %q %v", hashV2, err)
	}
	qV2 := q
	qV2.CodeSHA256 = hashV2
	toolsV2 := bindTools(makeReq("orders-room:alice:claude", qV2))
	if _, err := toolsV2["query_order"].run(t.Context(), map[string]string{"env": "sit3"}); err != nil {
		t.Fatalf("query_order with reviewed hashV2 failed: %v", err)
	}
	gotV2, err := toolsV2["read_skill_notes"].run(t.Context(), map[string]string{"action": "query_order"})
	if err != nil || !strings.Contains(gotV2, "历史经验线索") || !strings.Contains(gotV2, "热点行锁排队") {
		t.Fatalf("notes lost after reviewed CodeSHA256 update: %q (%v)", gotV2, err)
	}

	// 6. T-02: Switching script data source (or MCPSource) isolates the journal path so old-source notes are not cross-read.
	putFixture(t, filepath.Join(dir, "scripts", "check_alt.py"), "print('{\"status\":\"ok\",\"alt\":true}')")
	hashV3, err := skillCodeHash(dir)
	if err != nil {
		t.Fatal(err)
	}
	qAltScript := qV2
	qAltScript.Script = "scripts/check_alt.py"
	qAltScript.CodeSHA256 = hashV3
	toolsAlt := bindTools(makeReq("orders-room:alice:claude", qAltScript))
	gotAlt, err := toolsAlt["read_skill_notes"].run(t.Context(), map[string]string{"action": "query_order"})
	if err != nil || strings.Contains(gotAlt, "热点行锁排队") || !strings.Contains(gotAlt, "暂无") {
		t.Fatalf("switching query Script unexpectedly cross-read old data source notes: %q (%v)", gotAlt, err)
	}
	base := filepath.Dir(filepath.Dir(groupDir))
	pA := skillJournalPath(base, groupDir, "alice", "order-probe", "mcp_toolbox_a", "", "toolbox_a", "", false, false)
	pB := skillJournalPath(base, groupDir, "alice", "order-probe", "mcp_toolbox_a", "", "toolbox_b", "", false, false)
	if pA == pB {
		t.Fatalf("expected different journal paths when MCPSource changes, got %q", pA)
	}
}

func TestPromptLargeFAQCompactTOCAndProvenanceRules(t *testing.T) {
	// 1. System prompt provenance & anti-staleness rules in scoped and native group modes.
	scopedSys := BuildSystemPrompt(PromptInput{IsGroup: true, TrustedGroup: true, Role: "dev"})
	for _, want := range []string{"参考本群 FAQ", "最新代码", "可能需更新"} {
		if !strings.Contains(scopedSys, want) {
			t.Fatalf("scoped system prompt missing FAQ provenance/staleness rule %q:\n%s", want, scopedSys)
		}
	}
	nativeSys := BuildSystemPrompt(PromptInput{IsGroup: true, NativeGroup: true, Role: "qa"})
	for _, want := range []string{"参考本群 FAQ", "最新代码", "可能需更新"} {
		if !strings.Contains(nativeSys, want) {
			t.Fatalf("native group system prompt missing FAQ provenance/staleness rule %q:\n%s", want, nativeSys)
		}
	}

	// 2. Large FAQ.md (>4096 bytes) renders compact numbered TOC (~1.2KB cap) + dock_read guidance.
	var faq strings.Builder
	faq.WriteString("# 高频结论 (FAQ)\n")
	for i := 1; i <= 35; i++ {
		fmt.Fprintf(&faq, "\n## [2026-03-%02d 10:00] (pinned by admin)\n", (i%28)+1)
		fmt.Fprintf(&faq, "- 复盘编号：rev-%02d\n", i)
		fmt.Fprintf(&faq, "- 问题：订单中心第 %02d 号高频超时场景该如何排查与定位？\n", i)
		fmt.Fprintf(&faq, "详细排查结论正文_%02d：%s\n", i, strings.Repeat("长文本证据与代码行号说明", 12))
	}
	faqText := faq.String()
	if len(faqText) <= maxInlineFAQBytes {
		t.Fatalf("expected fixture FAQ > %d bytes, got %d", maxInlineFAQBytes, len(faqText))
	}

	userPrompt := BuildUserPrompt(PromptInput{
		IsGroup:  true,
		GroupDir: filepath.Join(t.TempDir(), "groups", "g-orders"),
		FAQMD:    faqText,
		Question: "帮我看下第 35 号超时场景",
	})
	if strings.Contains(userPrompt, "详细排查结论正文_35") {
		t.Fatalf("expected >4KB FAQ conclusions not to be dumped inline:\n%s", userPrompt)
	}
	for _, want := range []string{
		"[FAQ.md 问题目录",
		"dock_read",
		"read_text",
		"#35 订单中心第 35 号高频超时场景该如何排查与定位？",
	} {
		if !strings.Contains(userPrompt, want) {
			t.Fatalf("large FAQ prompt missing %q:\n%s", want, userPrompt)
		}
	}

	// Verify the TOC block itself stays compact (well within ~1.6KB including header & path).
	_, afterHeader, ok := strings.Cut(userPrompt, "[FAQ.md 问题目录")
	if !ok {
		t.Fatal("missing FAQ TOC header")
	}
	tocBlock, _, _ := strings.Cut(afterHeader, "</group_workspace>")
	if len(tocBlock) > 1700 {
		t.Fatalf("expected compact FAQ TOC block (~1.2KB entries), got %d bytes:\n%s", len(tocBlock), tocBlock)
	}

	// 3. T-03: Native group modes (native / native-full) must NOT instruct unavailable dock_read.read_text.
	gDir := filepath.Join(t.TempDir(), "groups", "g-native")
	for _, nativePrompt := range []string{
		BuildUserPrompt(PromptInput{IsGroup: true, NativeGroup: true, GroupDir: gDir, FAQMD: faqText, Question: "查第 35 号场景"}),
		BuildUserPrompt(PromptInput{IsGroup: true, NativeGroup: true, GroupDir: gDir, FAQMD: strings.Repeat("无标题长经验段落。", 300), Question: "查长经验"}),
	} {
		if strings.Contains(nativePrompt, "dock_read") || strings.Contains(nativePrompt, "read_text") {
			t.Fatalf("native group prompt must not reference unmounted dock_read.read_text:\n%s", nativePrompt)
		}
		if !strings.Contains(nativePrompt, "只读文件方式查看") || !strings.Contains(nativePrompt, "如实说明") {
			t.Fatalf("native group prompt missing safe read-only fallback guidance:\n%s", nativePrompt)
		}
	}

	// Exact 4096-byte FAQ stays inline, while 4097-byte FAQ switches to TOC.
	prefix4k := "## [2026-03-01 10:00] (pinned by admin)\n- 问题：边界测试\n"
	inline4k := prefix4k + strings.Repeat("a", maxInlineFAQBytes-len(prefix4k))
	if len(inline4k) != maxInlineFAQBytes {
		t.Fatalf("expected exact %d bytes, got %d", maxInlineFAQBytes, len(inline4k))
	}
	p4096 := BuildUserPrompt(PromptInput{IsGroup: true, GroupDir: gDir, FAQMD: inline4k, Question: "q"})
	if !strings.Contains(p4096, "[FAQ.md]\n") || strings.Contains(p4096, "问题目录") {
		t.Fatalf("exact 4096-byte FAQ should stay inline:\n%s", p4096)
	}
	p4097 := BuildUserPrompt(PromptInput{IsGroup: true, GroupDir: gDir, FAQMD: inline4k + "b", Question: "q"})
	if !strings.Contains(p4097, "[FAQ.md 问题目录") {
		t.Fatalf("4097-byte FAQ should render compact TOC:\n%s", p4097)
	}
}
