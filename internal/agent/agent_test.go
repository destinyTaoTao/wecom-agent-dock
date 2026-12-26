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
	if res.Usage.InputTokens != 1500 || res.Usage.OutputTokens != 260 || res.Usage.CachedTokens != 400 {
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
func (s *stubPersistentSession) SendTurn(_ context.Context, prompt string, _ EventFunc) (*TurnResult, error) {
	if s.failNext.Swap(false) {
		return nil, errors.Join(ErrNotSent, errors.New("broken pipe"))
	}
	n := s.turns.Add(1)
	if s.tid == "" {
		s.tid = "warm-tid-1"
	}
	return &TurnResult{ThreadID: s.tid, Answer: "warm:" + prompt, Model: "m1", Usage: TokenUsage{InputTokens: int64(n * 10)}}, nil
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
	guard, err := startWithGuard(cmd)
	if err != nil {
		t.Fatalf("startWithGuard: %v", err)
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
	if len(checks) != 3 {
		t.Fatalf("expected 3 adapter checks, got %d", len(checks))
	}
	for _, c := range checks {
		t.Logf("agent=%s available=%v version=%q", c.Name, c.Available, c.Version)
	}
}
