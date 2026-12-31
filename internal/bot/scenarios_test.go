package bot

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/workspace"
)

// scenarioAdapter supports controllable latency, custom answers, timeouts, and
// thread tracking for realistic end-to-end scenario and stress verification.
type scenarioAdapter struct {
	name  string
	mu    sync.Mutex
	calls []agent.TurnRequest
	fn    func(ctx context.Context, req agent.TurnRequest, emit agent.EventFunc) (*agent.TurnResult, error)
}

func (a *scenarioAdapter) Name() string        { return a.name }
func (a *scenarioAdapter) DisplayName() string { return strings.ToUpper(a.name) }
func (a *scenarioAdapter) Capabilities() agent.Capabilities {
	return agent.Capabilities{
		NativeSystemPrompt:   a.name == "claude",
		SupportsWorkspaceMCP: true,
		SupportsScopedMCP:    a.name == "claude" || a.name == "codex",
		SupportsTrustedGroup: a.name == "claude" || a.name == "codex",
		SupportsNativeGroup:  a.name == "claude" || a.name == "codex",
	}
}
func (a *scenarioAdapter) Check(_ context.Context) agent.CheckStatus {
	return agent.CheckStatus{Name: a.name, Available: true, Version: "test"}
}
func (a *scenarioAdapter) RunOneShot(ctx context.Context, req agent.TurnRequest, emit agent.EventFunc) (*agent.TurnResult, error) {
	a.mu.Lock()
	a.calls = append(a.calls, req)
	fn := a.fn
	a.mu.Unlock()
	if fn != nil {
		return fn(ctx, req, emit)
	}
	tid := req.ThreadID
	if tid == "" {
		tid = "tid-" + req.SessionKey
	}
	return &agent.TurnResult{ThreadID: tid, Answer: "ok:" + req.PromptInput.Question}, nil
}

func (a *scenarioAdapter) snapshotCalls() []agent.TurnRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]agent.TurnRequest, len(a.calls))
	copy(out, a.calls)
	return out
}

func newScenarioHarness(t *testing.T, fn func(ctx context.Context, req agent.TurnRequest, emit agent.EventFunc) (*agent.TurnResult, error), mutate ...func(*config.Config)) (*Bot, *scenarioAdapter, *mockTransport) {
	t.Helper()
	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.DataDir = tmp
	cfg.ProjectRoot = tmp
	cfg.Admins = []string{"admin1"}
	cfg.GroupMode = "trusted"
	cfg.DefaultAgent = "claude"
	cfg.MentionMode = "always"
	cfg.Concurrency.MergeWindowMS = 200
	cfg.Concurrency.MaxGlobal = 4
	cfg.Concurrency.MaxPerGroup = 3
	cfg.Concurrency.MaxQueuePerUser = 4
	cfg.Concurrency.RateLimitPerMin = 60
	cfg.Concurrency.TurnTimeoutSeconds = 30
	cfg.Bots = []config.BotConfig{{Name: "main", BotID: "b1", BotSecret: "s1", DefaultAgent: "claude"}}
	cfg.ReadOnlyMCP = map[string]config.ReadOnlyServer{
		"toolbox-sit3": {URL: "http://127.0.0.1:19083/mcp", Scopes: []string{"sit3"}, Tools: []string{"activity-list-tables"}},
		"toolbox-sit6": {URL: "http://127.0.0.1:19085/mcp", Scopes: []string{"sit6", "dev"}, Tools: []string{"activity-list-tables"}},
		"gitnexus":     {URL: "http://127.0.0.1:4173/api/mcp", Tools: []string{"query"}},
	}
	for _, m := range mutate {
		if m != nil {
			m(cfg)
		}
	}
	cfg.ApplyDefaults()

	st, err := store.Open(filepath.Join(tmp, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	wsMgr := workspace.NewManager(tmp, "负责人")
	eng := agent.NewEngine(cfg.Agents, agent.PoolOptions{MaxSessions: 0})
	t.Cleanup(eng.Close)

	adp := &scenarioAdapter{name: "claude", fn: fn}
	eng.Register(adp)

	b, err := New(cfg, st, wsMgr, eng)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Stop)
	return b, adp, &mockTransport{}
}

func sendMsg(b *Bot, tr *mockTransport, chat, chatType, user, id, text, quote string) {
	b.HandleMessage(context.Background(), tr, &wecom.IncomingMessage{
		BotName:   "main",
		ChatID:    chat,
		ChatType:  chatType,
		UserID:    user,
		MsgID:     id,
		Text:      text,
		QuoteText: quote,
		HasQuote:  quote != "",
		ReplyCtx:  wecom.ReplyContext{ReqID: "req-" + id, ChatID: chat, ChatType: chatType, UserID: user},
	})
}

// 1. Multi-user, multi-hop quoting (including <@user> + 📌 detached tag + footer + mid-chunk quote + ID-only-in-quote) + clean /pin.
func TestScenarioMultiUserMultiHopQuotingAndMidChunk(t *testing.T) {
	longAnswer1 := "### 第一段总览\n" + strings.Repeat("排查链路详细背景说明文字。", 16) + "\n\n### 第二段具体根因\n订单 ORD20261223999 在 CouponService.java:188 因库存扣减超时抛出 TimeoutException，触发自动回滚。"
	answer2 := "针对 ORD20261223999 的重试策略在 RetryHandler.java:77，当前最大重试 3 次。"
	var turnIdx atomic.Int32

	b, adp, tr := newScenarioHarness(t, func(_ context.Context, req agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		n := turnIdx.Add(1)
		switch n {
		case 1:
			return &agent.TurnResult{ThreadID: "t-a1", Answer: longAnswer1}, nil
		case 2:
			return &agent.TurnResult{ThreadID: "t-b1", Answer: answer2}, nil
		default:
			return &agent.TurnResult{ThreadID: fmt.Sprintf("t-%d", n), Answer: "后续排查完成"}, nil
		}
	})

	sendMsg(b, tr, "g1", "group", "admin1", "m0", "/init SIT6 活动联调群", "")

	// Turn 1: Alice asks about ORD20261223999
	sendMsg(b, tr, "g1", "group", "alice", "m1", "帮我查下订单 ORD20261223999 为什么下单失败", "")

	// Turn 2: Bob quotes CHUNK #2 / middle paragraph of Alice's long answer, decorated with <@alice>, 📌 tag, and footer!
	quotedMidChunk := "<@alice> 📌 abc123 · 订单 ORD20261223999 在 CouponService.java:188 因库存扣减超时抛出 TimeoutException，触发自动回滚。\n\n> ⏱ 5.2s · Claude Code ⚡ · 追问直接 @我"
	sendMsg(b, tr, "g1", "group", "bob", "m2", "这个超时后重试策略是怎么配的？", quotedMidChunk)

	// Turn 3 (Multi-hop A -> B -> C): Carol quotes Bob's reply A2 (which itself linked to Alice's ORD20261223999)
	quotedBob := "<@bob> " + answer2 + "\n> ⏱ 2.1s · Claude Code"
	sendMsg(b, tr, "g1", "group", "carol", "m3", "那重试 3 次间隔多久？", quotedBob)

	// Turn 4: Dave quotes a teammate's raw message that has ORD20261223999 (order ID ONLY in quoteText, NOT in text!)
	sendMsg(b, tr, "g1", "group", "dave", "m4", "帮我看下这个单子现在的落库状态", "刚刚测试反馈 ORD20261223999 一直卡在待支付")

	calls := adp.snapshotCalls()
	if len(calls) != 4 {
		t.Fatalf("expected 4 agent calls, got %d", len(calls))
	}
	// Verify Bob got Alice's original question even though he quoted the middle chunk with decorations.
	if !strings.Contains(calls[1].PromptInput.RelatedGroupQA, "ORD20261223999 为什么下单失败") {
		t.Fatalf("Bob mid-chunk decorated quote missed Alice's question: %q", calls[1].PromptInput.RelatedGroupQA)
	}
	// Verify Carol got BOTH Bob's question AND Alice's earlier root investigation (multi-hop).
	carolRel := calls[2].PromptInput.RelatedGroupQA
	if !strings.Contains(carolRel, "重试策略是怎么配的") || !strings.Contains(carolRel, "CouponService.java:188") {
		t.Fatalf("Carol multi-hop quote missed prior hop context: %q", carolRel)
	}
	// Verify Dave matched ORD20261223999 even when the ID only appeared in QuoteText.
	if !strings.Contains(calls[3].PromptInput.RelatedGroupQA, "ORD20261223999") {
		t.Fatalf("Dave quote-only business ID missed related Q&A: %q", calls[3].PromptInput.RelatedGroupQA)
	}
	// Verify distinct per-user session keys.
	if calls[0].SessionKey == calls[1].SessionKey || calls[1].SessionKey == calls[2].SessionKey {
		t.Fatalf("session keys collided across users: %s vs %s vs %s", calls[0].SessionKey, calls[1].SessionKey, calls[2].SessionKey)
	}

	// Verify /pin strips <@user>, 📌 tag, and footer cleanly.
	sendMsg(b, tr, "g1", "group", "admin1", "m5", "/pin", "<@alice> 📌 abc123 · 最终根因：库存扣减超时\n\n> 工具：Read\n> ⏱ 4.0s · Claude Code")
	faq := b.ws.ReadFAQ("g1")
	if !strings.Contains(faq, "最终根因：库存扣减超时") || strings.Contains(faq, "<@alice>") || strings.Contains(faq, "abc123") || strings.Contains(faq, "⏱ 4.0s") {
		t.Fatalf("FAQ retained reply decorations: %q", faq)
	}
}

// 1b. P2-03: Exact business ID matching (direct, reverse, multi-ID, and multi-hop) must never cross-match prefix/substring IDs.
func TestScenarioExactBusinessIDMatchingAndMultiHop(t *testing.T) {
	var idx atomic.Int32
	b, adp, tr := newScenarioHarness(t, func(_ context.Context, req agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		n := idx.Add(1)
		switch n {
		case 1:
			return &agent.TurnResult{ThreadID: "t-id-1", Answer: "订单 ORD1234 的根因是库存扣减超时（InventoryService.java:99）。"}, nil
		case 2:
			return &agent.TurnResult{ThreadID: "t-id-2", Answer: "已复核 ORD1234 状态。"}, nil
		case 3:
			return &agent.TurnResult{ThreadID: "t-id-3", Answer: "订单 ORD123 排查结论：支付网关返回签名校验失败，请检查商户证书配置。"}, nil
		case 4:
			return &agent.TurnResult{ThreadID: "t-id-4", Answer: "已补充支付签名字段细节。"}, nil
		case 5:
			return &agent.TurnResult{ThreadID: "t-id-5", Answer: "已核对 ORD567 状态，当前处于待回调。"}, nil
		default:
			return &agent.TurnResult{ThreadID: fmt.Sprintf("t-id-%d", n), Answer: "排查完成。"}, nil
		}
	})

	sendMsg(b, tr, "g-id", "group", "admin1", "id-init", "/init", "")

	// 1. Alice asks ORD1234 -> saved in recent_replies.
	sendMsg(b, tr, "g-id", "group", "alice", "id-1", "查 ORD1234", "")

	// 2. Positive control: Bob asks exact same ID (case-insensitive) -> MUST match Alice's Q&A.
	sendMsg(b, tr, "g-id", "group", "bob", "id-2", "查 ord1234", "")
	if rel := adp.snapshotCalls()[1].PromptInput.RelatedGroupQA; !strings.Contains(rel, "ORD1234") {
		t.Fatalf("positive control failed: exact case-insensitive ID did not match: %q", rel)
	}

	// 3. Direct false-match check: Bob asks short prefix ORD123 -> MUST NOT match ORD1234!
	if got := b.findRelatedGroupQA("g-id", "bob", "查 ORD123", ""); got != "" {
		t.Fatalf("P2-03 reproduced (direct): short ID ORD123 matched ORD1234: %q", got)
	}
	sendMsg(b, tr, "g-id", "group", "carol", "id-3", "查 ORD123", "")
	if rel := adp.snapshotCalls()[2].PromptInput.RelatedGroupQA; rel != "" {
		t.Fatalf("P2-03 reproduced (turn direct): ORD123 received unrelated ORD1234 Q&A: %q", rel)
	}

	// 4. Multi-hop false-match check: Dave quotes Carol's ORD123 reply; must attach Carol's question
	//    but MUST NOT pull in Alice's earlier ORD1234 conclusion via substring match!
	sendMsg(b, tr, "g-id", "group", "dave", "id-4", "具体哪个字段签名失败？", "支付网关返回签名校验失败，请检查商户证书配置。")
	daveRel := adp.snapshotCalls()[3].PromptInput.RelatedGroupQA
	if !strings.Contains(daveRel, "查 ORD123") {
		t.Fatalf("multi-hop quote lost quoted reply's own question: %q", daveRel)
	}
	if strings.Contains(daveRel, "ORD1234") || strings.Contains(daveRel, "InventoryService.java:99") {
		t.Fatalf("P2-03 reproduced (multi-hop): quoting ORD123 pulled in unrelated ORD1234 hop: %q", daveRel)
	}

	// 5. Reverse direction: ORD567 saved, longer ORD5678 must NOT match ORD567.
	sendMsg(b, tr, "g-id", "group", "alice", "id-5", "查 ORD567", "")
	if got := b.findRelatedGroupQA("g-id", "bob", "查 ORD5678", ""); got != "" {
		t.Fatalf("P2-03 reproduced (reverse): longer ID ORD5678 matched ORD567: %q", got)
	}

	// 6. Multi-ID: query mentioning unrelated ORD12345 AND exact ORD567 must match ONLY on ORD567.
	if got := b.findRelatedGroupQA("g-id", "bob", "对比 ORD12345 和 ORD567", ""); !strings.Contains(got, "标识 ORD567") || strings.Contains(got, "ORD1234") {
		t.Fatalf("multi-ID exact match failed: %q", got)
	}
	if got := b.findRelatedGroupQA("g-id", "bob", "对比 ORD12345 和 ORD5678", ""); got != "" {
		t.Fatalf("multi-ID with no exact match should be empty, got: %q", got)
	}
}

// 2. Cross-group isolation AND branch/directory switch isolation ("不同群/不同分支互相引用绝不串线").
func TestScenarioCrossGroupAndBranchSwitchIsolation(t *testing.T) {
	b, adp, tr := newScenarioHarness(t, func(_ context.Context, req agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		return &agent.TurnResult{
			ThreadID: "t-" + req.SessionKey,
			Answer:   "群内排查结论：订单 ORD20261223888 命中风控规则 R-901（核心类 RiskCheck.java:55）。",
		}, nil
	})

	dirA := filepath.Join(b.cfg.ProjectRoot, "repo-alpha")
	dirB := filepath.Join(b.cfg.ProjectRoot, "repo-beta")
	_ = os.MkdirAll(dirA, 0700)
	_ = os.MkdirAll(dirB, 0700)
	b.cfg.Repos = map[string]string{"alpha": dirA, "beta": dirB}

	// Init Group A and Group B separately.
	sendMsg(b, tr, "chat-A", "group", "admin1", "cg1", "/init alpha -- SIT3 群A专属秘密背景", "")
	sendMsg(b, tr, "chat-B", "group", "admin1", "cg2", "/init beta -- SIT6 群B背景", "")

	// Group A investigates ORD20261223888 and pins FAQ.
	sendMsg(b, tr, "chat-A", "group", "alice", "cg3", "查一下 ORD20261223888 风控原因", "")
	sendMsg(b, tr, "chat-A", "group", "admin1", "cg4", "/pin 群A专属结论：R-901", "")

	// Group B mentions the EXACT same order ID AND quotes exact text copied from Group A!
	sendMsg(b, tr, "chat-B", "group", "bob", "cg5", "帮我查 ORD20261223888", "群内排查结论：订单 ORD20261223888 命中风控规则 R-901")

	calls := adp.snapshotCalls()
	if len(calls) != 2 {
		t.Fatalf("expected 2 calls, got %d", len(calls))
	}
	callB := calls[1]
	if callB.PromptInput.RelatedGroupQA != "" {
		t.Fatalf("CROSS-GROUP LEAK: Group B received Group A Q&A: %q", callB.PromptInput.RelatedGroupQA)
	}
	if strings.Contains(callB.PromptInput.ContextMD, "群A专属秘密背景") || strings.Contains(callB.PromptInput.FAQMD, "群A专属结论") {
		t.Fatalf("CROSS-GROUP LEAK: Group B received Group A context/FAQ")
	}
	if _, ok := callB.ReadOnlyMCP["toolbox-sit3"]; ok {
		t.Fatalf("CROSS-GROUP LEAK: Group B mounted Group A's SIT3 MCP")
	}

	// Switching /dir keeps personal threads, but never shares one with a new member.
	sendMsg(b, tr, "chat-A", "group", "admin1", "cg6", "/dir beta", "")
	sendMsg(b, tr, "chat-A", "group", "bob", "cg7", "再看下 ORD20261223888", "群内排查结论：订单 ORD20261223888 命中风控规则 R-901")
	calls = adp.snapshotCalls()
	if len(calls) != 3 {
		t.Fatalf("expected 3 calls, got %d", len(calls))
	}
	if calls[2].PromptInput.RelatedGroupQA != "" {
		t.Fatalf("BRANCH-SWITCH LEAK: pre-switch reply leaked after /dir switch: %q", calls[2].PromptInput.RelatedGroupQA)
	}
	if calls[2].ThreadID != "" {
		t.Fatalf("Bob inherited an unrelated thread: %q", calls[2].ThreadID)
	}
}

func TestEnvironmentRefreshAcrossUpgrade(t *testing.T) {
	b, a, tr := newScenarioHarness(t, nil)
	sendMsg(b, tr, "room", "group", "admin1", "init", "/init", "")
	sendMsg(b, tr, "room", "group", "admin1", "default", "/env SIT6", "")
	sendMsg(b, tr, "room", "group", "alice", "first", "查一下 SIT3 的订单表", "")
	s, err := b.store.GetSession("room", "alice", "claude")
	if err != nil || s == nil {
		t.Fatal("missing session", err)
	}
	// Older records contain only the exact workspace fingerprint and route.
	hash, _, _ := strings.Cut(s.ContextHash, "\n")
	s.ContextHash = hash + "\n" + `{"Servers":["toolbox-sit3"]}`
	s.TurnCount = 20
	if err := b.store.SaveSession(s); err != nil {
		t.Fatal(err)
	}
	sendMsg(b, tr, "room", "group", "alice", "next", "再查一下这个表的状态字段", "")
	calls := a.snapshotCalls()
	if len(calls) != 2 || calls[1].ThreadID != s.ThreadID || calls[1].PromptInput.ContextChanged {
		t.Fatal("unchanged legacy workspace lost the thread or was unnecessarily resent")
	}
	if _, ok := calls[1].ReadOnlyMCP["toolbox-sit3"]; !ok {
		t.Fatal("upgrade lost the explicitly selected environment")
	}
	sendMsg(b, tr, "room", "group", "admin1", "change", "/env SIT2", "")
	sendMsg(b, tr, "room", "group", "alice", "after", "再查一下这个表的状态字段", "")
	calls = a.snapshotCalls()
	if len(calls) != 3 || calls[2].ThreadID != s.ThreadID || !calls[2].PromptInput.ContextChanged || !strings.Contains(calls[2].UserPrompt, "SIT2") {
		t.Fatal("upgraded thread failed to follow the new default")
	}
	if _, ok := calls[2].ReadOnlyMCP["toolbox-sit3"]; ok {
		t.Fatal("previous route survived the change of default environment")
	}
}

func TestChangingWorkspaceKeepsEachMembersThread(t *testing.T) {
	for _, mode := range []string{"trusted", "native-full"} {
		t.Run(mode, func(t *testing.T) {
			alpha, beta := t.TempDir(), t.TempDir()
			b, a, tr := newScenarioHarness(t, nil, func(c *config.Config) {
				c.GroupMode = mode
				c.Repos = map[string]string{"alpha": alpha, "beta": beta}
			})
			seq := 0
			send := func(user, text string) string {
				seq++
				sendMsg(b, tr, "chat", "group", user, fmt.Sprint(seq), text, "")
				return tr.latest()
			}
			ask := func(user, text string) agent.TurnRequest {
				t.Helper()
				n := len(a.snapshotCalls())
				reply := send(user, text)
				calls := a.snapshotCalls()
				if len(calls) != n+1 {
					t.Fatalf("expected one agent call for %q, got %s", text, reply)
				}
				return calls[n]
			}
			send("admin1", "/init alpha -- 退款联调")
			send("admin1", "/env SIT3")
			threads := make(map[string]string)
			for _, user := range []string{"alice", "bob"} {
				first := ask(user, "查一下订单表")
				if first.WorkDir != alpha || first.ThreadID != "" || !strings.Contains(first.UserPrompt, "<group_workspace>") {
					t.Fatal("incorrect initial workspace")
				}
				threads[user] = "tid-" + first.SessionKey
			}
			if got := send("admin1", "/env SIT6"); !strings.Contains(got, "停止本群") || !strings.Contains(got, "/last") || !strings.Contains(got, "/continue") {
				t.Fatal(got)
			}
			if got := send("admin1", "/env sit6"); !strings.Contains(got, "设置未变") || strings.Contains(got, "/last") {
				t.Fatal(got)
			}
			if strings.Contains(send("alice", "/last"), "ok:") {
				t.Fatal("replayed an answer from a different environment")
			}
			send("alice", "/continue")
			if len(a.snapshotCalls()) != 2 {
				t.Fatal("automatically resumed an old task in a new environment")
			}
			env := ask("alice", "再看看呢")
			if env.ThreadID != threads["alice"] || !strings.Contains(env.UserPrompt, "<updated_group_workspace>") ||
				!strings.Contains(env.UserPrompt, "SIT6") || strings.Contains(env.UserPrompt, "SIT3") {
				t.Fatal("environment was not refreshed on the existing thread")
			}
			if mode == "trusted" {
				_, old := env.ReadOnlyMCP["toolbox-sit3"]
				if _, current := env.ReadOnlyMCP["toolbox-sit6"]; old || !current {
					t.Fatal("continued using the previous environment's tools")
				}
			}
			if got := send("admin1", "/dir beta"); !strings.Contains(got, "/last") || !strings.Contains(got, "/continue") {
				t.Fatal(got)
			}
			if got := send("admin1", "/dir beta"); !strings.Contains(got, "设置未变") || strings.Contains(got, "/last") {
				t.Fatal(got)
			}
			for _, user := range []string{"alice", "bob"} {
				refreshed := ask(user, "继续查订单")
				if refreshed.ThreadID != threads[user] || refreshed.WorkDir != beta ||
					!strings.Contains(refreshed.UserPrompt, "<updated_group_workspace>") ||
					!strings.Contains(refreshed.UserPrompt, beta) || strings.Contains(refreshed.UserPrompt, alpha) ||
					!strings.Contains(refreshed.UserPrompt, "SIT6") {
					t.Fatalf("incorrect workspace or thread after rebind for %s", user)
				}
				next := ask(user, "还有吗")
				if next.ThreadID != threads[user] || strings.Contains(next.UserPrompt, "group_workspace") {
					t.Fatal("repeated or dropped the workspace")
				}
			}
			fresh := ask("alice", "/new 检查当前订单")
			if fresh.ThreadID != "" || !strings.Contains(fresh.UserPrompt, "<group_workspace>") || !strings.Contains(fresh.UserPrompt, beta) {
				t.Fatal("/new should start fresh with current settings")
			}
			if r := ask("bob", "再看下"); r.ThreadID != threads["bob"] || strings.Contains(r.UserPrompt, "group_workspace") {
				t.Fatal("/new affected another member")
			}
		})
	}
}

// 3. Interactive clarification round-trip (screenshot + delayed text coalescing + dynamic MCP mounting)
// AND supplemental info sent WHILE Turn 1 is still executing (strict per-user FIFO).
func TestScenarioClarificationAndMidTurnSupplement(t *testing.T) {
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var callNum atomic.Int32

	b, adp, tr := newScenarioHarness(t, func(ctx context.Context, req agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		n := callNum.Add(1)
		switch n {
		case 1:
			// Turn 1: bot asks user to clarify missing env & order ID.
			return &agent.TurnResult{ThreadID: "t-clarify-1", Answer: "请补充：1. 哪个环境（SIT3/SIT6）？2. 订单号？"}, nil
		case 2:
			// Turn 2: coalesced screenshot + clarification text; should resume t-clarify-1 with SIT6 mounted.
			return &agent.TurnResult{ThreadID: req.ThreadID, Answer: "收到补充，已定位 SIT6 问题。"}, nil
		case 3:
			// Turn 3: slow turn during which user sends supplemental info.
			close(firstStarted)
			select {
			case <-releaseFirst:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return &agent.TurnResult{ThreadID: "t-slow-3", Answer: "初步排查完成"}, nil
		default:
			// Turn 4: supplemental message queued behind Turn 3, must see ThreadID="t-slow-3".
			return &agent.TurnResult{ThreadID: req.ThreadID, Answer: "已结合补充信息完成复核"}, nil
		}
	})

	sendMsg(b, tr, "g-clar", "group", "admin1", "cl0", "/init 通用排查群", "")

	// Step A: User asks vague question -> bot asks for clarification.
	sendMsg(b, tr, "g-clar", "group", "u1", "cl1", "下单失败了帮我看下", "")

	// Step B: User sends screenshot first, then 60ms later sends clarification text "SIT6 订单 ORD888111".
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		b.HandleMessage(context.Background(), tr, &wecom.IncomingMessage{
			BotName:  "main",
			ChatID:   "g-clar",
			ChatType: "group",
			UserID:   "u1",
			MsgID:    "cl2-img",
			Text:     "",
			Images:   []wecom.MediaAttachment{{Kind: "image", FileName: "err.png", Data: []byte("fake-png")}},
			ReplyCtx: wecom.ReplyContext{ReqID: "req-cl2-img", ChatID: "g-clar", ChatType: "group", UserID: "u1"},
		})
	}()
	time.Sleep(60 * time.Millisecond)
	sendMsg(b, tr, "g-clar", "group", "u1", "cl2-txt", "SIT6 订单 ORD888111", "")
	wg.Wait()

	// Step C: User starts slow Turn 3 and sends supplemental info WHILE Turn 3 is still executing.
	wg.Add(2)
	go func() {
		defer wg.Done()
		sendMsg(b, tr, "g-clar", "group", "u2", "cl3", "查下商品状态流转", "")
	}()
	<-firstStarted
	go func() {
		defer wg.Done()
		sendMsg(b, tr, "g-clar", "group", "u2", "cl4", "补充一下，手机号尾号 8899，环境是 SIT3", "")
	}()
	time.Sleep(60 * time.Millisecond)
	close(releaseFirst)
	wg.Wait()

	calls := adp.snapshotCalls()
	if len(calls) != 4 {
		t.Fatalf("expected 4 agent calls (img+txt coalesced into 1), got %d", len(calls))
	}
	// Verify Turn 2 resumed Turn 1, received coalesced text + image, and dynamically mounted SIT6!
	if calls[1].ThreadID != "t-clarify-1" || !strings.Contains(calls[1].PromptInput.Question, "ORD888111") || len(calls[1].ImagePaths) != 1 {
		t.Fatalf("clarification coalesce/resume failed: tid=%q q=%q imgs=%d", calls[1].ThreadID, calls[1].PromptInput.Question, len(calls[1].ImagePaths))
	}
	if _, ok := calls[1].ReadOnlyMCP["toolbox-sit6"]; !ok {
		t.Fatalf("clarification turn did not dynamically mount toolbox-sit6: %+v", calls[1].ReadOnlyMCP)
	}
	// Verify Turn 4 (mid-turn supplement) ran strictly AFTER Turn 3 and inherited its thread + mounted SIT3.
	if calls[3].ThreadID != "t-slow-3" {
		t.Fatalf("mid-turn supplement lost FIFO thread ordering: got %q want t-slow-3", calls[3].ThreadID)
	}
	if _, ok := calls[3].ReadOnlyMCP["toolbox-sit3"]; !ok {
		t.Fatalf("mid-turn supplement did not mount toolbox-sit3: %+v", calls[3].ReadOnlyMCP)
	}
}

// 4. Long-running timeout recovery (/continue), /last replay, and /stop slot release.
func TestScenarioTimeoutContinueLastAndStopRelease(t *testing.T) {
	started := make(chan struct{}, 4)
	var mode atomic.Int32 // 1=timeout-with-thread, 2=continue-ok, 3=block-until-stop

	b, adp, tr := newScenarioHarness(t, func(ctx context.Context, req agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		switch mode.Load() {
		case 1:
			<-ctx.Done()
			return &agent.TurnResult{ThreadID: "t-timeout-1", Answer: "partial-unconfirmed"}, ctx.Err()
		case 2:
			return &agent.TurnResult{ThreadID: req.ThreadID, Answer: "续接排查完成：问题已定位。"}, nil
		case 3:
			started <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		default:
			return &agent.TurnResult{ThreadID: "t-fast", Answer: "正常完成"}, nil
		}
	}, func(c *config.Config) {
		c.Concurrency.TurnTimeoutSeconds = 1
		c.Concurrency.MaxGlobal = 1
		c.Concurrency.MaxPerGroup = 1
	})

	sendMsg(b, tr, "g-long", "group", "admin1", "lg0", "/init SIT6", "")

	// Part A: Timeout preserves ThreadID without leaking partial answer, then /continue resumes safely.
	mode.Store(1)
	sendMsg(b, tr, "g-long", "group", "u1", "lg1", "查一个很慢的链路", "")
	if got := tr.latest(); !strings.Contains(got, "超时") || !strings.Contains(got, "/continue") || strings.Contains(got, "partial-unconfirmed") {
		t.Fatalf("unexpected timeout reply: %q", got)
	}

	b.cfg.Concurrency.TurnTimeoutSeconds = 30
	mode.Store(2)
	sendMsg(b, tr, "g-long", "group", "u1", "lg2", "/continue", "")
	if got := tr.latest(); !strings.Contains(got, "续接排查完成") {
		t.Fatalf("expected /continue to finish cleanly, got %q", got)
	}
	calls := adp.snapshotCalls()
	if len(calls) != 2 || calls[1].ThreadID != "t-timeout-1" || !calls[1].NoReplay {
		t.Fatalf("expected safe NoReplay continuation on t-timeout-1, got %+v", calls)
	}

	// Part B: /last replays cached answer without invoking agent again.
	sendMsg(b, tr, "g-long", "group", "u1", "lg3", "/last", "")
	if got := tr.latest(); !strings.Contains(got, "续接排查完成") {
		t.Fatalf("/last did not replay answer: %q", got)
	}
	if len(adp.snapshotCalls()) != 2 {
		t.Fatal("/last must not invoke the agent")
	}

	// Part C: /stop kills blocked u1 task and immediately unblocks waiting u2 on the single global slot.
	mode.Store(3)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		sendMsg(b, tr, "g-long", "group", "u1", "lg4", "/long 长耗时任务", "")
	}()
	<-started
	mode.Store(4)
	go func() {
		defer wg.Done()
		sendMsg(b, tr, "g-long", "group", "u2", "lg5", "排队中的任务", "")
	}()
	time.Sleep(50 * time.Millisecond)
	sendMsg(b, tr, "g-long", "group", "u1", "lg6", "/stop", "")
	wg.Wait()

	if snap := b.sched.Stats("g-long"); snap.ActiveGlobal != 0 || snap.QueuedGlobal != 0 {
		t.Fatalf("slot leaked after /stop: %+v", snap)
	}
}

// 5. Active @mention modes (always / detached / never / DM) + Markdown block preservation.
func TestScenarioMentionModesAndMarkdownBlocks(t *testing.T) {
	b, _, tr := newScenarioHarness(t, func(_ context.Context, req agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		return &agent.TurnResult{ThreadID: "t-m", Answer: "### 排查结论\n- 根因明确"}, nil
	})
	sendMsg(b, tr, "g-ment", "group", "admin1", "mt0", "/init", "")

	// always: group reply starts with "<@u1>\n### 排查结论"
	b.cfg.MentionMode = "always"
	sendMsg(b, tr, "g-ment", "group", "u1", "mt1", "查一下", "")
	if got := tr.latest(); !strings.HasPrefix(got, "<@u1>\n### 排查结论") {
		t.Fatalf("mention_mode=always heading mismatch: %q", got)
	}

	// detached: inline reply has NO <@u1>
	b.cfg.MentionMode = "detached"
	sendMsg(b, tr, "g-ment", "group", "u1", "mt2", "再查", "")
	if got := tr.latest(); strings.Contains(got, "<@u1>") {
		t.Fatalf("mention_mode=detached should not mention inline: %q", got)
	}

	// never: no mention
	b.cfg.MentionMode = "never"
	sendMsg(b, tr, "g-ment", "group", "u1", "mt3", "再查2", "")
	if got := tr.latest(); strings.Contains(got, "<@u1>") {
		t.Fatalf("mention_mode=never should not mention: %q", got)
	}

	// Admin DM: NEVER prepends <@admin1> even when mention_mode=always
	b.cfg.MentionMode = "always"
	sendMsg(b, tr, "dm-admin", "single", "admin1", "mt4", "私聊查一下", "")
	if got := tr.latest(); strings.HasPrefix(got, "<@admin1>") {
		t.Fatalf("DM should never prepend @mention: %q", got)
	}
}

// 6. Exhaustive privilege escalation, voice/quote command guard, path traversal, and DM isolation.
func TestScenarioPrivilegeEscalationAndSecurityBoundaries(t *testing.T) {
	b, adp, tr := newScenarioHarness(t, nil)

	// Uninitialized group blocks ordinary member at zero-token layer.
	sendMsg(b, tr, "g-sec", "group", "member1", "sec-uninit", "你好", "")
	if !strings.Contains(tr.latest(), "尚未初始化") || len(adp.snapshotCalls()) != 0 {
		t.Fatalf("uninitialized group did not block member: %q", tr.latest())
	}

	// Admin initializes group.
	sendMsg(b, tr, "g-sec", "group", "admin1", "sec-init", "/init", "")

	// Exhaustive list of admin commands & Chinese slash aliases attempted by ordinary member.
	adminAttempts := []string{
		"/init", "/on", "/off", "/sync", "/context 篡改", "/pin 伪造结论",
		"/agent codex", "/claude", "/codex", "/opencode", "/role pm",
		"/env sit3", "/reload", "/dir reset", "/allow member2", "/deny admin1",
		"/stats", "/project list", "/doc 删除 secret.md", "/faq clear",
		"/reset all", "/reset admin1", "/stop all", "/stop admin1",
		"/开启", "/关闭", "/引擎 codex", "/引擎 claude", "/角色 pm", "/角色 qa", "/角色 dev", "/同步", "/背景 篡改", "/沉淀 伪造结论",
	}
	for i, cmd := range adminAttempts {
		sendMsg(b, tr, "g-sec", "group", "member1", fmt.Sprintf("sec-adm-%d", i), cmd, "")
		reply := tr.latest()
		if !strings.Contains(reply, "仅管理员") && !strings.Contains(reply, "仅可重置自己") && !strings.Contains(reply, "仅可停止自己") {
			t.Fatalf("PRIVILEGE ESCALATION: member1 ran %q and got %q", cmd, reply)
		}
	}
	// Member attempting to archive doc with attachment must also be blocked.
	b.HandleMessage(context.Background(), tr, &wecom.IncomingMessage{
		BotName:  "main",
		ChatID:   "g-sec",
		ChatType: "group",
		UserID:   "member1",
		MsgID:    "sec-doc-up",
		Text:     "/doc",
		Files:    []wecom.MediaAttachment{{Kind: "file", FileName: "evil.md", Data: []byte("bad")}},
		ReplyCtx: wecom.ReplyContext{ReqID: "req-doc-up", ChatID: "g-sec", ChatType: "group", UserID: "member1"},
	})
	if !strings.Contains(tr.latest(), "仅管理员") {
		t.Fatalf("member1 archived doc without admin privilege: %q", tr.latest())
	}

	// Admin sending state-changing commands via voice or quote (except /pin) must be blocked.
	b.HandleMessage(context.Background(), tr, &wecom.IncomingMessage{
		BotName:   "main",
		ChatID:    "g-sec",
		ChatType:  "group",
		UserID:    "admin1",
		MsgID:     "sec-voice",
		Text:      "/off",
		FromVoice: true,
		ReplyCtx:  wecom.ReplyContext{ReqID: "req-voice", ChatID: "g-sec", ChatType: "group", UserID: "admin1"},
	})
	if !strings.Contains(tr.latest(), "不要使用语音") {
		t.Fatalf("voice /off was not blocked: %q", tr.latest())
	}
	sendMsg(b, tr, "g-sec", "group", "admin1", "sec-quote-reload", "/reload", "quoted text")
	if !strings.Contains(tr.latest(), "不要使用语音或引用") {
		t.Fatalf("quoted /reload was not blocked: %q", tr.latest())
	}

	// Path traversal attempt on /doc delete.
	sendMsg(b, tr, "g-sec", "group", "admin1", "sec-trav", "/doc 删除 ../../config.yaml", "")
	if !strings.Contains(tr.latest(), "失败") {
		t.Fatalf("path traversal /doc delete did not fail: %q", tr.latest())
	}

	// Empty allowlist lock: /allow member1 then /deny member1 leaves allowlist=true with 0 users -> member2 STILL blocked!
	sendMsg(b, tr, "g-sec", "group", "admin1", "sec-allow1", "/allow member1", "")
	sendMsg(b, tr, "g-sec", "group", "admin1", "sec-deny1", "/deny member1", "")
	sendMsg(b, tr, "g-sec", "group", "member2", "sec-empty-al", "查问题", "")
	if !strings.Contains(tr.latest(), "未向你开放") || len(adp.snapshotCalls()) != 0 {
		t.Fatalf("empty allowlist failed to block member2: %q", tr.latest())
	}

	// Disabled group blocks ordinary member.
	sendMsg(b, tr, "g-sec", "group", "admin1", "sec-allow-all", "/allow all confirm", "")
	sendMsg(b, tr, "g-sec", "group", "admin1", "sec-off", "/off", "")
	sendMsg(b, tr, "g-sec", "group", "member2", "sec-off-ask", "查问题", "")
	if !strings.Contains(tr.latest(), "已关闭") || len(adp.snapshotCalls()) != 0 {
		t.Fatalf("disabled group failed to block member2: %q", tr.latest())
	}

	// Ordinary DM blocked under dm_policy=admin_only.
	sendMsg(b, tr, "dm-m1", "single", "member1", "sec-dm1", "你好", "")
	if !strings.Contains(tr.latest(), "私聊仅对授权成员开放") || len(adp.snapshotCalls()) != 0 {
		t.Fatalf("ordinary DM not blocked under admin_only: %q", tr.latest())
	}

	// Ordinary DM under dm_policy=open + group_mode=trusted MUST STILL have TrustedGroup=false!
	b.cfg.DMPolicy = "open"
	sendMsg(b, tr, "dm-m1", "single", "member1", "sec-dm2", "查问题", "")
	calls := adp.snapshotCalls()
	if len(calls) != 1 || calls[0].TrustedGroup {
		t.Fatalf("SECURITY VIOLATION: ordinary DM elevated to TrustedGroup: %+v", calls)
	}
}

// 7. High-concurrency chaos stress test: 5 groups x 6 users = 30 goroutines hammering
// real SQLite + real Scheduler + real Workspace + commands + panic recovery simultaneously.
func TestScenarioHighConcurrencyChaosStress(t *testing.T) {
	var panicOnce atomic.Bool
	b, adp, tr := newScenarioHarness(t, func(ctx context.Context, req agent.TurnRequest, emit agent.EventFunc) (*agent.TurnResult, error) {
		if req.PromptInput.Question == "trigger-panic" && panicOnce.CompareAndSwap(false, true) {
			panic("simulated unexpected adapter crash")
		}
		if emit != nil {
			emit(agent.Event{Kind: agent.EventStage, Stage: "🔍 正在检索代码"})
		}
		select {
		case <-time.After(15 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		tid := req.ThreadID
		if tid == "" {
			tid = "tid-" + req.SessionKey
		}
		return &agent.TurnResult{
			ThreadID: tid,
			Answer:   fmt.Sprintf("结论 [%s] %s", req.SessionKey, req.PromptInput.Question),
			Usage:    agent.TokenUsage{InputTokens: 100, OutputTokens: 40},
		}, nil
	}, func(c *config.Config) {
		c.Concurrency.MaxGlobal = 6
		c.Concurrency.MaxPerGroup = 3
		c.Concurrency.RateLimitPerMin = 200
		c.Concurrency.MaxQueuePerUser = 8
	})

	// Init 5 groups first.
	for g := 1; g <= 5; g++ {
		sendMsg(b, tr, fmt.Sprintf("stress-g%d", g), "group", "admin1", fmt.Sprintf("init-%d", g), fmt.Sprintf("/init SIT%d", (g%3)+1), "")
	}

	var wg sync.WaitGroup
	var errCount atomic.Int32
	for g := 1; g <= 5; g++ {
		for u := 1; u <= 6; u++ {
			g, u := g, u
			wg.Add(1)
			go func() {
				defer wg.Done()
				chat := fmt.Sprintf("stress-g%d", g)
				user := fmt.Sprintf("u%d", u)
				for round := 1; round <= 3; round++ {
					msgID := fmt.Sprintf("st-%d-%d-%d", g, u, round)
					switch {
					case g == 1 && u == 1 && round == 1:
						sendMsg(b, tr, chat, "group", user, msgID, "trigger-panic", "")
					case round == 2 && u == 6:
						sendMsg(b, tr, chat, "group", user, msgID, "/status", "")
					case round == 2 && u == 5:
						sendMsg(b, tr, chat, "group", user, msgID, "/stop", "")
					case round == 3 && u == 4:
						sendMsg(b, tr, chat, "group", user, msgID, "/new 换个话题查", "")
					default:
						sendMsg(b, tr, chat, "group", user, msgID, fmt.Sprintf("排查问题 g=%d u=%d r=%d", g, u, round), "")
					}
				}
			}()
		}
	}
	wg.Wait()

	if errCount.Load() != 0 {
		t.Fatalf("unexpected stress errors: %d", errCount.Load())
	}
	if snap := b.sched.Stats(""); snap.ActiveGlobal != 0 || snap.QueuedGlobal != 0 {
		t.Fatalf("scheduler leaked slots after chaos stress: %+v", snap)
	}
	// Verify every executed call belonged strictly to its own (chat, user) session key.
	calls := adp.snapshotCalls()
	if len(calls) < 40 {
		t.Fatalf("expected >=40 completed stress turns, got %d", len(calls))
	}
	for _, c := range calls {
		if c.ThreadID != "" && !strings.HasPrefix(c.ThreadID, "tid-"+c.SessionKey) {
			t.Fatalf("SESSION CORRUPTION under concurrency: sessionKey=%s got foreign threadID=%s", c.SessionKey, c.ThreadID)
		}
	}
	// Verify SQLite stats query works cleanly after high concurrency writes.
	stats, err := b.store.QueryStats(time.Now().Add(-time.Hour))
	if err != nil || stats.TotalRequests < 40 {
		t.Fatalf("SQLite audit integrity check failed: stats=%+v err=%v", stats, err)
	}
}
