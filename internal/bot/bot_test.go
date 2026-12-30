package bot

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/workspace"
)

type mockTransport struct {
	mu      sync.Mutex
	replies []string
	lastID  string
}

func (m *mockTransport) ReplyStreamFrame(_ context.Context, _ wecom.ReplyContext, streamID, content string, finish, _ bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if finish {
		m.replies = append(m.replies, content)
		m.lastID = streamID
	}
	return nil
}

func (m *mockTransport) SendMarkdownConfirmed(_ context.Context, _ wecom.ReplyContext, content, _ string) (int, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.replies = append(m.replies, content)
	return 1, 1, nil
}

func (m *mockTransport) latest() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.replies) == 0 {
		return ""
	}
	return m.replies[len(m.replies)-1]
}

type fakeAdapter struct {
	name      string
	display   string
	nativeSys bool
	mu        sync.Mutex
	calls     []agent.TurnRequest
	failStale bool
}

func (f *fakeAdapter) Name() string        { return f.name }
func (f *fakeAdapter) DisplayName() string { return f.display }
func (f *fakeAdapter) Capabilities() agent.Capabilities {
	return agent.Capabilities{
		NativeSystemPrompt:   f.nativeSys,
		SupportsWorkspaceMCP: true,
		SupportsScopedMCP:    f.name != "opencode",
		SupportsTrustedGroup: f.name != "opencode",
	}
}
func (f *fakeAdapter) Check(_ context.Context) agent.CheckStatus {
	return agent.CheckStatus{Name: f.name, Available: true, Version: "1.0"}
}

func (f *fakeAdapter) RunOneShot(_ context.Context, req agent.TurnRequest, emit agent.EventFunc) (*agent.TurnResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	stale := f.failStale && req.ThreadID != ""
	if stale {
		f.failStale = false
	}
	f.mu.Unlock()

	if stale {
		return nil, agent.ErrStaleSession
	}
	if emit != nil {
		emit(agent.Event{Kind: agent.EventStage, Stage: "🔍 正在检索代码"})
	}
	tid := req.ThreadID
	if tid == "" {
		tid = f.name + "-thread-1"
	}
	return &agent.TurnResult{
		ThreadID: tid,
		Answer:   "[" + f.name + "] 排查结论：根因在 OrderService.java:42",
		Model:    "test-model",
		Usage:    agent.TokenUsage{InputTokens: 500, OutputTokens: 120},
	}, nil
}

func TestEndToEndCommandsMultiAgentAndResume(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.DataDir = tmp
	cfg.ProjectRoot = tmp
	cfg.Admins = []string{"admin1"}
	cfg.Bots = []config.BotConfig{{Name: "main", BotID: "b1", BotSecret: "s1", DefaultAgent: "codex"}}
	cfg.ApplyDefaults()

	st, err := store.Open(filepath.Join(tmp, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	wsMgr := workspace.NewManager(tmp, "负责人")
	eng := agent.NewEngine(cfg.Agents, agent.PoolOptions{MaxSessions: 0})
	defer eng.Close()

	codexFake := &fakeAdapter{name: "codex", display: "Codex", nativeSys: false}
	claudeFake := &fakeAdapter{name: "claude", display: "Claude Code", nativeSys: true}
	eng.Register(codexFake)
	eng.Register(claudeFake)

	b, err := New(cfg, st, wsMgr, eng)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Stop()

	tr := &mockTransport{}
	send := func(msgID, chatID, chatType, userID, text, quote string) string {
		b.HandleMessage(context.Background(), tr, &wecom.IncomingMessage{
			BotName:   "main",
			MsgID:     msgID,
			ChatID:    chatID,
			ChatType:  chatType,
			UserID:    userID,
			Text:      text,
			QuoteText: quote,
			HasQuote:  quote != "",
			ReplyCtx:  wecom.ReplyContext{ReqID: "req-" + msgID, ChatID: chatID, ChatType: chatType, UserID: userID},
		})
		return tr.latest()
	}

	// 1. Uninitialized group blocks ordinary member with zero LLM calls
	if got := send("m1", "g1", "group", "alice", "接口报错了", ""); !strings.Contains(got, "尚未初始化") {
		t.Fatalf("expected uninitialized notice, got %q", got)
	}

	// 2. Admin initializes group
	if got := send("m2", "g1", "group", "admin1", "/init SIT3 活动联调群", ""); !strings.Contains(got, "初始化完成") {
		t.Fatalf("expected init success, got %q", got)
	}

	// 3. Ordinary member asks first question (codex fresh session, inlines <system_rules> per Capabilities)
	if got := send("m3", "g1", "group", "alice", "为什么领券失败？", ""); !strings.Contains(got, "[codex]") {
		t.Fatalf("expected codex reply, got %q", got)
	}
	if len(codexFake.calls) != 1 || codexFake.calls[0].ThreadID != "" || !strings.Contains(codexFake.calls[0].UserPrompt, "<system_rules>") {
		t.Fatalf("expected 1 fresh codex call with inlined system rules, got %+v", codexFake.calls)
	}

	// 4. Follow-up resumes alice's thread_id automatically
	if got := send("m4", "g1", "group", "alice", "哪个字段引起的？", ""); !strings.Contains(got, "[codex]") {
		t.Fatalf("expected codex resume reply, got %q", got)
	}
	if len(codexFake.calls) != 2 || codexFake.calls[1].ThreadID != "codex-thread-1" {
		t.Fatalf("expected resumed thread_id codex-thread-1, got %+v", codexFake.calls)
	}

	// 5. Admin pins latest reply into FAQ.md
	if got := send("m5", "g1", "group", "admin1", "/pin", ""); !strings.Contains(got, "FAQ.md") {
		t.Fatalf("expected pin confirmation, got %q", got)
	}
	if !strings.Contains(wsMgr.ReadFAQ("g1"), "OrderService.java:42") {
		t.Fatalf("expected pinned conclusion in FAQ.md: %s", wsMgr.ReadFAQ("g1"))
	}

	// 6. Admin switches group agent to Claude Code -> isolated fresh session, system prompt NOT inlined!
	if got := send("m6", "g1", "group", "admin1", "/agent claude", ""); !strings.Contains(got, "claude") {
		t.Fatalf("expected agent switch reply, got %q", got)
	}
	if got := send("m7", "g1", "group", "alice", "再帮我看下超时原因", ""); !strings.Contains(got, "[claude]") {
		t.Fatalf("expected claude reply, got %q", got)
	}
	if len(claudeFake.calls) != 1 || claudeFake.calls[0].ThreadID != "" || strings.Contains(claudeFake.calls[0].UserPrompt, "<system_rules>") {
		t.Fatalf("expected fresh claude session without inlined system_rules, got %+v", claudeFake.calls)
	}

	// 7. User-level deny blocks alice
	if got := send("m8", "g1", "group", "admin1", "/deny alice", ""); !strings.Contains(got, "已禁止") {
		t.Fatalf("expected deny confirmation, got %q", got)
	}
	if got := send("m9", "g1", "group", "alice", "还能问吗？", ""); !strings.Contains(got, "未向你开放") {
		t.Fatalf("expected member blocked notice, got %q", got)
	}

	// 8. Admin checks /stats
	if got := send("m10", "g1", "group", "admin1", "/stats", ""); !strings.Contains(got, "排查总数：3") {
		t.Fatalf("expected 3 requests in stats, got %q", got)
	}

	// 9. Engine self-healing stale session auto-recovery
	send("m11", "g1", "group", "admin1", "/allow all confirm", "")
	claudeFake.failStale = true
	if got := send("m12", "g1", "group", "alice", "继续查", ""); !strings.Contains(got, "[claude]") {
		t.Fatalf("expected stale recovery reply, got %q", got)
	}
	if len(claudeFake.calls) != 3 || claudeFake.calls[2].ThreadID != "" {
		t.Fatalf("expected fallback fresh call after stale error, got %d calls", len(claudeFake.calls))
	}
	if !strings.Contains(tr.latest(), "<@alice>") || !strings.Contains(tr.latest(), "Claude Code") {
		t.Fatalf("expected mention & footer in group reply, got %q", tr.latest())
	}

	// 10. Bare /init + /claude shortcut + cross-user business ID follow-up in same group (and strict cross-group isolation)
	if got := send("m13", "g2", "group", "admin1", "/init", ""); !strings.Contains(got, "初始化完成") {
		t.Fatalf("expected bare /init to succeed, got %q", got)
	}
	if got := send("m14", "g2", "group", "admin1", "/claude", ""); !strings.Contains(got, "claude") {
		t.Fatalf("expected /claude shortcut to switch agent, got %q", got)
	}
	send("m15", "g2", "group", "alice", "单号 ORDER-9988 为什么失败？", "")
	send("m16", "g2", "group", "bob", "ORDER-9988 对应的配置在哪里？", "")
	lastBobCall := claudeFake.calls[len(claudeFake.calls)-1]
	if !strings.Contains(lastBobCall.UserPrompt, "<related_group_qa>") || !strings.Contains(lastBobCall.UserPrompt, "ORDER-9988") {
		t.Fatalf("expected cross-user related_group_qa for ORDER-9988, got:\n%s", lastBobCall.UserPrompt)
	}
	if !strings.Contains(lastBobCall.SystemPrompt, "工作范围限制") {
		t.Fatalf("expected work-only scope rule for non-admin member, got:\n%s", lastBobCall.SystemPrompt)
	}
	send("m17", "g1", "group", "charlie", "ORDER-9988 是什么情况？", "")
	lastCharlieCall := claudeFake.calls[len(claudeFake.calls)-1]
	if strings.Contains(lastCharlieCall.UserPrompt, "<related_group_qa>") {
		t.Fatalf("cross-group leakage detected in g1:\n%s", lastCharlieCall.UserPrompt)
	}
}
