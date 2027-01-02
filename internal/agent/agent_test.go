package agent

import (
	"context"
	"errors"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/subprocess"
)

func TestParseCodexJSONL(t *testing.T) {
	stream := strings.Join([]string{
		`{"type":"thread.started","thread_id":"th-001"}`,
		`{"type":"item.completed","item":{"type":"agent_message","text":"Let me check logs first."}}`,
		`{"type":"item.started","item":{"type":"command_execution","command":"rg orderStatus C:\\samples\\orders"}}`,
		`{"type":"item.completed","item":{"type":"mcp_tool_call","server":"toolbox-sit3","tool":"activity-execute-sql"}}`,
		`{"type":"item.completed","item":{"type":"agent_message","phase":"commentary","text":"Checking edge case..."}}`,
		`{"type":"item.completed","item":{"type":"agent_message","phase":"final_answer","text":"根因已定位在 CouponService.java:88"}}`,
		`{"type":"turn.completed","usage":{"input_tokens":1500,"cached_input_tokens":400,"output_tokens":260}}`,
	}, "\n")

	var stages []string
	res, err := parseCodexJSONL(strings.NewReader(stream), "", func(ev Event) {
		if ev.Kind == EventStage {
			stages = append(stages, ev.Stage)
		}
	})
	if err != nil {
		t.Fatalf("parseCodexJSONL error: %v", err)
	}
	if res.ThreadID != "th-001" {
		t.Fatalf("expected thread_id th-001, got %q", res.ThreadID)
	}
	if res.Answer != "根因已定位在 CouponService.java:88" {
		t.Fatalf("unexpected answer: %q", res.Answer)
	}
	if !res.Usage.Cumulative || res.Usage.InputTokens != 1500 || res.Usage.OutputTokens != 260 || res.Usage.CachedTokens != 400 {
		t.Fatalf("unexpected usage: %+v", res.Usage)
	}
	if len(res.Tools) != 2 || res.Tools[1] != "toolbox-sit3.activity-execute-sql" {
		t.Fatalf("invalid evidence %v", res.Tools)
	}
	if len(stages) < 2 {
		t.Fatalf("expected progress stages, got %+v", stages)
	}
}

func TestParseClaudeStreamJSON(t *testing.T) {
	stream := strings.Join([]string{
		`{"type":"system","subtype":"init","session_id":"cl-sess-99","model":"claude-sonnet-4-6"}`,
		`{"type":"system","subtype":"thinking_tokens","estimated_tokens":40}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"C:/samples/orders/OrderService.java"}}]}}`,
		`{"type":"result","subtype":"success","session_id":"cl-sess-99","is_error":false,"result":"已核实接口超时来自下游锁竞争。","usage":{"input_tokens":2200,"output_tokens":180,"cache_read_input_tokens":900}}`,
	}, "\n")

	var stages []string
	res, err := parseClaudeStreamJSON(strings.NewReader(stream), "", func(ev Event) {
		if ev.Kind == EventStage {
			stages = append(stages, ev.Stage)
		}
	})
	if err != nil {
		t.Fatalf("parseClaudeStreamJSON error: %v", err)
	}
	if res.ThreadID != "cl-sess-99" || res.Model != "claude-sonnet-4-6" {
		t.Fatalf("unexpected metadata: %+v", res)
	}
	if res.Answer != "已核实接口超时来自下游锁竞争。" {
		t.Fatalf("unexpected answer: %q", res.Answer)
	}
	if len(stages) < 2 || !strings.Contains(stages[1], "OrderService.java") {
		t.Fatalf("unexpected stages: %+v", stages)
	}
}

func TestParseOpenCodeJSONL(t *testing.T) {
	stream := strings.Join([]string{
		`{"type":"step_start","sessionID":"oc-42"}`,
		`{"type":"tool_use","part":{"tool":"grep","state":{"status":"running","input":{"pattern":"issueCoupon"}}}}`,
		`{"type":"text","part":{"synthetic":true,"text":"internal marker"}}`,
		`{"type":"text","part":{"text":"经排查，优惠券状态字段在回调时未更新。"}}`,
		`{"type":"step_finish","part":{"reason":"stop","tokens":{"input":800,"output":120,"cache":{"read":300}}}}`,
	}, "\n")

	var stages []string
	res, err := parseOpenCodeJSONL(strings.NewReader(stream), "", func(ev Event) {
		if ev.Kind == EventStage {
			stages = append(stages, ev.Stage)
		}
	})
	if err != nil {
		t.Fatalf("parseOpenCodeJSONL error: %v", err)
	}
	if res.ThreadID != "oc-42" || res.Answer != "经排查，优惠券状态字段在回调时未更新。" {
		t.Fatalf("unexpected opencode result: %+v", res)
	}
	if res.Usage.InputTokens != 800 || res.Usage.OutputTokens != 120 || res.Usage.CachedTokens != 300 {
		t.Fatalf("unexpected usage: %+v", res.Usage)
	}
	if len(stages) != 1 {
		t.Fatalf("unexpected stages: %+v", stages)
	}
}

// --- Warm Session Pool & Engine abstraction tests ---

type stubPersistentSession struct {
	fp       string
	tid      string
	alive    atomic.Bool
	turns    atomic.Int32
	closed   atomic.Bool
	failNext atomic.Bool
}

func (s *stubPersistentSession) Fingerprint() string { return s.fp }
func (s *stubPersistentSession) ThreadID() string    { return s.tid }
func (s *stubPersistentSession) Alive() bool         { return s.alive.Load() }
func (s *stubPersistentSession) Close() error {
	s.alive.Store(false)
	s.closed.Store(true)
	return nil
}
func (s *stubPersistentSession) SendTurn(_ context.Context, req TurnRequest, _ EventFunc) (*TurnResult, error) {
	if s.failNext.Swap(false) {
		return nil, errors.Join(ErrNotSent, errors.New("broken pipe"))
	}
	n := s.turns.Add(1)
	if s.tid == "" {
		s.tid = "warm-tid-1"
	}
	return &TurnResult{ThreadID: s.tid, Answer: "warm:" + req.UserPrompt, Model: "m1", Usage: TokenUsage{InputTokens: int64(n * 10)}}, nil
}

type stubPersistentAdapter struct {
	mu           sync.Mutex
	opened       []*stubPersistentSession
	oneShotCalls int
}

func (a *stubPersistentAdapter) Name() string        { return "claude" }
func (a *stubPersistentAdapter) DisplayName() string { return "Claude Code" }
func (a *stubPersistentAdapter) Capabilities() Capabilities {
	return Capabilities{NativeSystemPrompt: true, PersistentSession: true}
}
func (a *stubPersistentAdapter) Check(_ context.Context) CheckStatus {
	return CheckStatus{Name: "claude", Available: true}
}
func (a *stubPersistentAdapter) SessionFingerprint(req TurnRequest) string {
	return req.WorkDir + "|" + req.Model
}
func (a *stubPersistentAdapter) OpenSession(_ context.Context, req TurnRequest) (PersistentSession, error) {
	s := &stubPersistentSession{fp: a.SessionFingerprint(req), tid: req.ThreadID}
	s.alive.Store(true)
	a.mu.Lock()
	a.opened = append(a.opened, s)
	a.mu.Unlock()
	return s, nil
}
func (a *stubPersistentAdapter) RunOneShot(_ context.Context, req TurnRequest, _ EventFunc) (*TurnResult, error) {
	a.mu.Lock()
	a.oneShotCalls++
	a.mu.Unlock()
	return &TurnResult{ThreadID: "oneshot-tid", Answer: "oneshot:" + req.UserPrompt}, nil
}

func TestEngineWarmPoolHitEvictionAndFallback(t *testing.T) {
	eng := NewEngine(config.DefaultConfig().Agents, PoolOptions{MaxSessions: 2, IdleTTL: time.Minute})
	defer eng.Close()

	stub := &stubPersistentAdapter{}
	eng.Register(stub)

	// 1. First turn opens warm session (miss)
	res1, err := eng.RunTurn(context.Background(), TurnRequest{
		Agent: "claude", SessionKey: "c1:u1:claude", WorkDir: "/w1",
		PromptInput: PromptInput{Question: "q1"},
	}, nil)
	if err != nil || res1.WarmHit {
		t.Fatalf("turn1 expected warm miss, got %+v, %v", res1, err)
	}

	// 2. Second turn for same user reuses the warm process (hit!)
	res2, err := eng.RunTurn(context.Background(), TurnRequest{
		Agent: "claude", SessionKey: "c1:u1:claude", ThreadID: res1.ThreadID, WorkDir: "/w1",
		PromptInput: PromptInput{Question: "q2"},
	}, nil)
	if err != nil || !res2.WarmHit {
		t.Fatalf("turn2 expected warm hit, got %+v, %v", res2, err)
	}
	if len(stub.opened) != 1 {
		t.Fatalf("expected only 1 opened warm session, got %d", len(stub.opened))
	}

	// 3. Fill pool with u2, then u3 -> oldest idle (u1) must be LRU-evicted and closed!
	_, _ = eng.RunTurn(context.Background(), TurnRequest{
		Agent: "claude", SessionKey: "c1:u2:claude", WorkDir: "/w1",
		PromptInput: PromptInput{Question: "u2"},
	}, nil)
	_, _ = eng.RunTurn(context.Background(), TurnRequest{
		Agent: "claude", SessionKey: "c1:u3:claude", WorkDir: "/w1",
		PromptInput: PromptInput{Question: "u3"},
	}, nil)
	if !stub.opened[0].closed.Load() {
		t.Fatal("expected oldest idle session (u1) to be evicted and closed")
	}

	// 4. A verified pre-dispatch failure may fall back to one-shot.
	stub.opened[2].failNext.Store(true)
	res4, err := eng.RunTurn(context.Background(), TurnRequest{
		Agent: "claude", SessionKey: "c1:u3:claude", ThreadID: "warm-tid-1", WorkDir: "/w1",
		PromptInput: PromptInput{Question: "q-fallback"},
	}, nil)
	if err != nil || !strings.HasPrefix(res4.Answer, "oneshot:") {
		t.Fatalf("expected transparent one-shot fallback, got %+v, %v", res4, err)
	}
	stats := eng.PoolStats()
	if stats.Hits < 1 || stats.Evictions < 1 {
		t.Fatalf("unexpected pool stats: %+v", stats)
	}
}

func TestProcessGuardKillsTree(t *testing.T) {
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("powershell.exe", "-NoProfile", "-Command", "Start-Sleep -Seconds 30")
	} else {
		cmd = exec.Command("sleep", "30")
	}
	guard, err := subprocess.Start(cmd)
	if err != nil {
		t.Fatalf("subprocess.Start: %v", err)
	}
	defer guard.Close()

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	time.Sleep(150 * time.Millisecond)
	guard.Kill()

	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("process did not terminate after guard.Kill()")
	}
}

func TestResolveLocalCLIs(t *testing.T) {
	eng := NewEngine(config.DefaultConfig().Agents, DefaultPoolOptions())
	defer eng.Close()
	checks := eng.CheckAll(context.Background())
	if len(checks) != 7 {
		t.Fatalf("expected 7 adapter checks, got %d", len(checks))
	}
	for _, c := range checks {
		t.Logf("agent=%s available=%v version=%q", c.Name, c.Available, c.Version)
	}
}

type blockingPersistentSession struct {
	stubPersistentSession
	started chan struct{}
	release chan struct{}
}

func (s *blockingPersistentSession) SendTurn(_ context.Context, req TurnRequest, _ EventFunc) (*TurnResult, error) {
	if s.started != nil {
		select {
		case s.started <- struct{}{}:
		default:
		}
	}
	if s.release != nil {
		<-s.release
	}
	return s.stubPersistentSession.SendTurn(context.Background(), req, nil)
}

type reloadTestAdapter struct {
	mu          sync.Mutex
	opened      []*blockingPersistentSession
	nextStarted chan struct{}
	nextRelease chan struct{}
	openStarted chan struct{}
	openRelease chan struct{}
}

func (a *reloadTestAdapter) Name() string        { return "claude" }
func (a *reloadTestAdapter) DisplayName() string { return "Claude Code" }
func (a *reloadTestAdapter) Capabilities() Capabilities {
	return Capabilities{NativeSystemPrompt: true, PersistentSession: true}
}
func (a *reloadTestAdapter) Check(_ context.Context) CheckStatus {
	return CheckStatus{Name: "claude", Available: true}
}
func (a *reloadTestAdapter) SessionFingerprint(req TurnRequest) string {
	return req.WorkDir + "|" + req.Model
}
func (a *reloadTestAdapter) OpenSession(_ context.Context, req TurnRequest) (PersistentSession, error) {
	a.mu.Lock()
	openStarted, openRelease := a.openStarted, a.openRelease
	a.openStarted, a.openRelease = nil, nil
	started, release := a.nextStarted, a.nextRelease
	a.nextStarted, a.nextRelease = nil, nil
	a.mu.Unlock()

	if openStarted != nil {
		close(openStarted)
	}
	if openRelease != nil {
		<-openRelease
	}

	s := &blockingPersistentSession{
		stubPersistentSession: stubPersistentSession{fp: a.SessionFingerprint(req), tid: req.ThreadID},
		started:               started,
		release:               release,
	}
	s.alive.Store(true)
	a.mu.Lock()
	a.opened = append(a.opened, s)
	a.mu.Unlock()
	return s, nil
}
func (a *reloadTestAdapter) RunOneShot(_ context.Context, req TurnRequest, _ EventFunc) (*TurnResult, error) {
	return &TurnResult{ThreadID: "oneshot-tid", Answer: "oneshot:" + req.UserPrompt}, nil
}

func TestSessionPoolEvictAllMarksInUseStale(t *testing.T) {
	eng := NewEngine(config.DefaultConfig().Agents, PoolOptions{MaxSessions: 4, IdleTTL: time.Minute})
	defer eng.Close()

	adapter := &reloadTestAdapter{}
	eng.Register(adapter)

	// Seed an idle warm session for u-idle.
	resIdle, err := eng.RunTurn(context.Background(), TurnRequest{
		Agent: "claude", SessionKey: "c1:u-idle:claude", WorkDir: "/w1",
		PromptInput: PromptInput{Question: "idle"},
	}, nil)
	if err != nil || resIdle.ThreadID == "" {
		t.Fatalf("seed idle failed: %+v %v", resIdle, err)
	}
	idleSess := adapter.opened[0]

	// Start an active in-use turn for u-active that pauses inside SendTurn.
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	adapter.mu.Lock()
	adapter.nextStarted = started
	adapter.nextRelease = release
	adapter.mu.Unlock()

	type turnOut struct {
		res *TurnResult
		err error
	}
	doneCh := make(chan turnOut, 1)
	go func() {
		res, err := eng.RunTurn(context.Background(), TurnRequest{
			Agent: "claude", SessionKey: "c1:u-active:claude", WorkDir: "/w1",
			PromptInput: PromptInput{Question: "in-flight"},
		}, nil)
		doneCh <- turnOut{res: res, err: err}
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight turn did not start")
	}

	adapter.mu.Lock()
	activeSess := adapter.opened[1]
	adapter.mu.Unlock()

	// Trigger /reload -> UpdateConfig -> EvictAll while u-active is inUse.
	eng.UpdateConfig(config.DefaultConfig().Agents)

	if !idleSess.closed.Load() {
		t.Fatal("expected idle session to be closed immediately on reload")
	}
	if activeSess.closed.Load() {
		t.Fatal("expected in-use session to stay alive until its turn finishes")
	}

	// Let in-flight turn finish cleanly; it must be closed and removed rather than returned to pool.
	close(release)
	out := <-doneCh
	if out.err != nil || out.res == nil {
		t.Fatalf("in-flight turn failed: %+v %v", out.res, out.err)
	}
	if !activeSess.closed.Load() {
		t.Fatal("expected stale in-use session to be closed after RunTurn completes")
	}
	stats := eng.PoolStats()
	if stats.Current != 0 || stats.Idle != 0 || stats.InUse != 0 {
		t.Fatalf("expected stale in-use session removed from pool, got stats=%+v", stats)
	}

	// Subsequent turn with the same SessionKey + ThreadID must open a fresh session (no warm hit).
	resNext, err := eng.RunTurn(context.Background(), TurnRequest{
		Agent: "claude", SessionKey: "c1:u-active:claude", ThreadID: out.res.ThreadID, WorkDir: "/w1",
		PromptInput: PromptInput{Question: "after-reload"},
	}, nil)
	if err != nil || resNext.WarmHit {
		t.Fatalf("expected warm miss after reload, got res=%+v err=%v", resNext, err)
	}
	if len(adapter.opened) != 3 {
		t.Fatalf("expected 3 total opened sessions, got %d", len(adapter.opened))
	}

	// Also verify EvictAll occurring while OpenSession is in progress prevents pooling.
	openStarted := make(chan struct{})
	openRelease := make(chan struct{})
	adapter.mu.Lock()
	adapter.openStarted = openStarted
	adapter.openRelease = openRelease
	adapter.mu.Unlock()

	doneOpenCh := make(chan turnOut, 1)
	go func() {
		res, err := eng.RunTurn(context.Background(), TurnRequest{
			Agent: "claude", SessionKey: "c1:u-opening:claude", WorkDir: "/w1",
			PromptInput: PromptInput{Question: "during-open"},
		}, nil)
		doneOpenCh <- turnOut{res: res, err: err}
	}()
	select {
	case <-openStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("OpenSession did not start")
	}
	eng.UpdateConfig(config.DefaultConfig().Agents)
	close(openRelease)
	outOpen := <-doneOpenCh
	if outOpen.err != nil || outOpen.res == nil {
		t.Fatalf("turn opened during reload failed: %+v %v", outOpen.res, outOpen.err)
	}
	adapter.mu.Lock()
	openingSess := adapter.opened[len(adapter.opened)-1]
	adapter.mu.Unlock()
	if !openingSess.closed.Load() {
		t.Fatal("expected session opened during EvictAll to be closed after turn completion")
	}
	if st := eng.PoolStats(); st.Current != 0 {
		t.Fatalf("expected empty pool after post-open reload turn, got %+v", st)
	}
}

func TestSessionPoolEvictUserAllChats(t *testing.T) {
	eng := NewEngine(config.DefaultConfig().Agents, PoolOptions{MaxSessions: 10, IdleTTL: time.Minute})
	defer eng.Close()

	stub := &stubPersistentAdapter{}
	eng.Register(stub)

	keys := []string{
		"alice:alice:claude",      // DM for alice -> evict
		"wrGroup1:alice:claude",   // group 1 for alice -> evict
		"wrGroup2:alice:codex",    // group 2 for alice (different agent suffix) -> evict
		"wrGroup1:bob:claude",     // different user -> keep
		"alice:bob:claude",        // chatID equals "alice", user is bob -> keep
		"wrGroup1:alice2:claude",  // prefix-similar user -> keep
		"wrGroup1:x_alice:claude", // suffix-similar user -> keep
	}
	for _, k := range keys {
		if _, err := eng.RunTurn(context.Background(), TurnRequest{
			Agent: "claude", SessionKey: k, WorkDir: "/w1",
			PromptInput: PromptInput{Question: "hi"},
		}, nil); err != nil {
			t.Fatalf("seed %s failed: %v", k, err)
		}
	}

	// Evicting a userID matching the trailing ":<agent>" segment must not falsely evict anyone.
	if n := eng.EvictUserAllChats("claude"); n != 0 {
		t.Fatalf("expected 0 evictions for agent-named userID, got %d", n)
	}
	if eng.PoolStats().Current != len(keys) {
		t.Fatalf("expected all %d sessions intact, got %+v", len(keys), eng.PoolStats())
	}

	// Evicting "alice" must remove her DM and all group chats while keeping every other user's session.
	if n := eng.EvictUserAllChats("alice"); n != 3 {
		t.Fatalf("expected 3 evicted sessions for alice, got %d", n)
	}
	for i, k := range keys {
		wantClosed := i < 3
		if got := stub.opened[i].closed.Load(); got != wantClosed {
			t.Fatalf("key %q closed=%v, want %v", k, got, wantClosed)
		}
	}
	if st := eng.PoolStats(); st.Current != 4 {
		t.Fatalf("expected 4 remaining sessions, got %+v", st)
	}

	// Direct parser edge cases.
	for _, tc := range []struct {
		key, user string
		want      bool
	}{
		{"wr1:alice:claude", "alice", true},
		{"alice:alice:claude", "alice", true},
		{"ns:wr1:alice:claude", "alice", true},
		{"wr1:bob:claude", "claude", false},
		{"alice:bob:claude", "alice", false},
		{"alice:claude", "alice", false},
		{":alice:claude", "alice", false},
		{"wr1:alice:", "alice", false},
		{"wr1:alice:claude", "", false},
	} {
		if got := sessionKeyMatchesUser(tc.key, tc.user); got != tc.want {
			t.Errorf("sessionKeyMatchesUser(%q, %q) = %v, want %v", tc.key, tc.user, got, tc.want)
		}
	}
}

func TestClaudeSessionFingerprintConfigFields(t *testing.T) {
	baseCfg := config.ClaudeConfig{
		Binary:           "claude",
		Model:            "sonnet",
		Effort:           "medium",
		PermissionMode:   "dontAsk",
		UseModelSettings: false,
		ExtraArgs:        []string{"--foo", "1"},
		Env: map[string]string{
			"Z_KEY": "val-z",
			"A_KEY": "val-a",
		},
	}
	req := TurnRequest{
		WorkDir:    "/repo",
		GroupDir:   "/groups/g1",
		SessionKey: "g1:u1:claude",
	}

	a := NewClaudeAdapter(baseCfg)
	baseFP := a.SessionFingerprint(req)
	if len(baseFP) != 16 {
		t.Fatalf("expected 16-char hex fingerprint, got %q", baseFP)
	}
	otherHome := NewClaudeAdapter(baseCfg)
	otherHome.codexHome = t.TempDir()
	dm := req
	dm.PromptInput.IsAdmin = true
	if otherHome.SessionFingerprint(dm) != a.SessionFingerprint(dm) || otherHome.SessionFingerprint(req) == baseFP {
		t.Fatal("Codex home should only affect scoped Claude sessions")
	}
	// Stability check across repeated calls with multi-key Env map.
	for i := 0; i < 10; i++ {
		if fp := a.SessionFingerprint(req); fp != baseFP {
			t.Fatalf("non-deterministic fingerprint: %q vs %q", fp, baseFP)
		}
	}
	// Plaintext env values must never appear in the fingerprint.
	for _, secret := range []string{"val-a", "val-z", "A_KEY", "Z_KEY"} {
		if strings.Contains(baseFP, secret) {
			t.Fatalf("fingerprint leaked plaintext %q: %q", secret, baseFP)
		}
	}

	cases := []struct {
		name   string
		mutate func(*config.ClaudeConfig)
	}{
		{"binary", func(c *config.ClaudeConfig) { c.Binary = "/opt/bin/claude-v2" }},
		{"permission_mode", func(c *config.ClaudeConfig) { c.PermissionMode = "bypassPermissions" }},
		{"use_model_settings", func(c *config.ClaudeConfig) { c.UseModelSettings = true }},
		{"extra_args_value", func(c *config.ClaudeConfig) { c.ExtraArgs = []string{"--foo", "2"} }},
		{"extra_args_added", func(c *config.ClaudeConfig) { c.ExtraArgs = []string{"--foo", "1", "--bar"} }},
		{"env_value", func(c *config.ClaudeConfig) { c.Env = map[string]string{"Z_KEY": "val-z", "A_KEY": "val-a-changed"} }},
		{"env_key_added", func(c *config.ClaudeConfig) {
			c.Env = map[string]string{"Z_KEY": "val-z", "A_KEY": "val-a", "M_KEY": "m"}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseCfg
			cfg.ExtraArgs = append([]string(nil), baseCfg.ExtraArgs...)
			cfg.Env = map[string]string{}
			for k, v := range baseCfg.Env {
				cfg.Env[k] = v
			}
			tc.mutate(&cfg)
			a.UpdateConfig(cfg)
			if got := a.SessionFingerprint(req); got == baseFP {
				t.Fatalf("changing %s did not alter SessionFingerprint (%q)", tc.name, got)
			}
		})
	}
}
