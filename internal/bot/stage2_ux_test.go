package bot

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/testcli"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

type welcomeCaptureTransport struct {
	mockTransport
	wmu      sync.Mutex
	welcomes []string
}

func (w *welcomeCaptureTransport) ReplyWelcomeText(_ context.Context, _ wecom.ReplyContext, content string) error {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	w.welcomes = append(w.welcomes, content)
	return nil
}

func (w *welcomeCaptureTransport) latestWelcome() string {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	if len(w.welcomes) == 0 {
		return ""
	}
	return w.welcomes[len(w.welcomes)-1]
}

func (w *welcomeCaptureTransport) welcomeCount() int {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	return len(w.welcomes)
}

func TestEnterChatZeroTokenWelcome(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	// 1. Pairing window: must guide /pair <6位码> and NEVER reveal the pair code itself.
	bPair, adpPair, _ := newScenarioHarness(t, nil, func(c *config.Config) {
		c.Admins = nil
		c.Bots = []config.BotConfig{{Name: "main", BotID: "b1", BotSecret: "s1", AllowFrom: []string{"emp_admin", "emp_user"}}}
	})
	bPair.pairNotify = func(string) {}
	bPair.startPairing()
	secretCode := bPair.PairCode()
	if len(secretCode) != 6 {
		t.Fatalf("expected active 6-digit pair code, got %q", secretCode)
	}
	wtr := &welcomeCaptureTransport{}

	// Group enter_chat and disallowed user must be ignored.
	bPair.HandleEnterChat(t.Context(), wtr, &wecom.EnterChatEvent{
		BotName: "main", ChatType: "group", ChatID: "room", UserID: "emp_admin",
		ReplyCtx: wecom.ReplyContext{ReqID: "w-grp", ChatType: "group", ChatID: "room", UserID: "emp_admin"},
	})
	bPair.HandleEnterChat(t.Context(), wtr, &wecom.EnterChatEvent{
		BotName: "main", ChatType: "single", ChatID: "outsider", UserID: "outsider",
		ReplyCtx: wecom.ReplyContext{ReqID: "w-out", ChatType: "single", ChatID: "outsider", UserID: "outsider"},
	})
	if wtr.welcomeCount() != 0 {
		t.Fatalf("expected 0 welcomes for group/outsider, got %d", wtr.welcomeCount())
	}

	bPair.HandleEnterChat(t.Context(), wtr, &wecom.EnterChatEvent{
		BotName: "main", ChatType: "single", ChatID: "emp_admin", UserID: "emp_admin",
		ReplyCtx: wecom.ReplyContext{ReqID: "w-pair", ChatType: "single", ChatID: "emp_admin", UserID: "emp_admin"},
	})
	gotPair := wtr.latestWelcome()
	if !strings.Contains(gotPair, "/pair") || strings.Contains(gotPair, secretCode) {
		t.Fatalf("pairing welcome must guide /pair without leaking code %q: %q", secretCode, gotPair)
	}
	if len(adpPair.snapshotCalls()) != 0 {
		t.Fatal("enter_chat unexpectedly invoked model")
	}

	// 2. Configured admin + ordinary member (DM closed vs DM open).
	b, adp, _ := newScenarioHarness(t, nil, func(c *config.Config) {
		c.DMPolicy = "admin_only"
	})
	b.HandleEnterChat(t.Context(), wtr, &wecom.EnterChatEvent{
		BotName: "main", ChatType: "single", ChatID: "admin1", UserID: "admin1",
		ReplyCtx: wecom.ReplyContext{ReqID: "w-adm", ChatType: "single", ChatID: "admin1", UserID: "admin1"},
	})
	if got := wtr.latestWelcome(); !strings.Contains(got, "/groups") || !strings.Contains(got, "/status") {
		t.Fatalf("admin welcome missing /groups or /status: %q", got)
	}

	b.HandleEnterChat(t.Context(), wtr, &wecom.EnterChatEvent{
		BotName: "main", ChatType: "single", ChatID: "pm_zhangsan_01", UserID: "pm_zhangsan_01",
		ReplyCtx: wecom.ReplyContext{ReqID: "w-mem-closed", ChatType: "single", ChatID: "pm_zhangsan_01", UserID: "pm_zhangsan_01"},
	})
	if got := wtr.latestWelcome(); !strings.Contains(got, "pm_zhangsan_01") || !strings.Contains(got, "未开放") || !strings.Contains(got, "@我") {
		t.Fatalf("closed-DM member welcome missing UserID or group guidance: %q", got)
	}

	b.cfgMu.Lock()
	b.cfg.DMPolicy = "open"
	b.cfgMu.Unlock()
	b.HandleEnterChat(t.Context(), wtr, &wecom.EnterChatEvent{
		BotName: "main", ChatType: "single", ChatID: "qa_lisi_02", UserID: "qa_lisi_02",
		ReplyCtx: wecom.ReplyContext{ReqID: "w-mem-open", ChatType: "single", ChatID: "qa_lisi_02", UserID: "qa_lisi_02"},
	})
	if got := wtr.latestWelcome(); !strings.Contains(got, "qa_lisi_02") || !strings.Contains(got, "直接在此私聊") {
		t.Fatalf("open-DM member welcome missing UserID or direct DM hint: %q", got)
	}
	if len(adp.snapshotCalls()) != 0 {
		t.Fatal("enter_chat unexpectedly invoked model")
	}
}

func TestMentionContextCardAndInitExample(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	secretRepoDir := filepath.Join(t.TempDir(), "private-host-dir", "orders")
	if err := os.MkdirAll(secretRepoDir, 0700); err != nil {
		t.Fatal(err)
	}
	b, adp, tr := newScenarioHarness(t, nil, func(c *config.Config) {
		c.Repos = map[string]string{"orders": secretRepoDir}
	})
	send := chatCommandSender(t, b, tr)
	initReply := send("group", "admin1", "/init\nprojects: orders\nenv: SIT3\nrole: qa\nbackground: 优惠券联调")
	if !strings.Contains(initReply, "初始化完成") || !strings.Contains(initReply, "提问示例") || !strings.Contains(initReply, "SIT3") {
		t.Fatalf("/init completion card missing member example: %q", initReply)
	}
	send("group", "admin1", "/pin 领券接口幂等规则")
	b.HandleMessage(t.Context(), tr, &wecom.IncomingMessage{
		BotName: "main", ChatID: "room", ChatType: "group", UserID: "admin1", MsgID: "doc-1", Text: "/doc",
		Files:    []wecom.MediaAttachment{{Kind: "file", FileName: "spec.md", Data: []byte("# Spec")}},
		ReplyCtx: wecom.ReplyContext{ReqID: "doc-1", ChatID: "room", ChatType: "group", UserID: "admin1"},
	})

	b.HandleMessage(t.Context(), tr, &wecom.IncomingMessage{
		BotName: "main", ChatID: "room", ChatType: "group", UserID: "alice", MsgID: "m-card-1",
		RawText: "@bot", MentionOnly: true,
		ReplyCtx: wecom.ReplyContext{ReqID: "m-card-1", ChatID: "room", ChatType: "group", UserID: "alice"},
	})
	card := tr.latest()
	for _, want := range []string{
		"我在。直接 @我 提问，追问也一样。",
		"当前项目：orders",
		"默认环境：SIT3",
		"群资料：1 条已知结论，1 份文档",
		"校验规则",
		"/help",
	} {
		if !strings.Contains(card, want) {
			t.Errorf("mention context card missing %q:\n%s", want, card)
		}
	}
	for _, unwanted := range []string{"private-host-dir", "换话题", "零命令口令"} {
		if strings.Contains(card, unwanted) {
			t.Fatalf("mention context card contained unwanted %q:\n%s", unwanted, card)
		}
	}

	// Unauthorized member must NEVER see bound projects or FAQ/doc counts on empty @.
	send("group", "admin1", "/deny bob")
	b.HandleMessage(t.Context(), tr, &wecom.IncomingMessage{
		BotName: "main", ChatID: "room", ChatType: "group", UserID: "bob", MsgID: "m-card-denied",
		RawText: "@bot", MentionOnly: true,
		ReplyCtx: wecom.ReplyContext{ReqID: "m-card-denied", ChatID: "room", ChatType: "group", UserID: "bob"},
	})
	deniedCard := tr.latest()
	if strings.Contains(deniedCard, "orders") || strings.Contains(deniedCard, "已知结论") || !strings.Contains(deniedCard, "/whoami") {
		t.Fatalf("unauthorized empty @ leaked group info or missed /whoami:\n%s", deniedCard)
	}

	// Unset default env + PM perspective updates card dynamically without putting SIT3 into config line.
	send("group", "admin1", "/env clear")
	send("group", "admin1", "/role pm")
	b.HandleMessage(t.Context(), tr, &wecom.IncomingMessage{
		BotName: "main", ChatID: "room", ChatType: "group", UserID: "alice", MsgID: "m-card-2",
		RawText: "@bot", MentionOnly: true,
		ReplyCtx: wecom.ReplyContext{ReqID: "m-card-2", ChatID: "room", ChatType: "group", UserID: "alice"},
	})
	card2 := tr.latest()
	if !strings.Contains(card2, "默认环境：提问时请写明环境") || strings.Contains(card2, "SIT3") || !strings.Contains(card2, "业务规则") {
		t.Fatalf("updated PM/no-env mention card mismatch:\n%s", card2)
	}
	if len(adp.snapshotCalls()) != 0 {
		t.Fatal("mention card or zero-token setup invoked model")
	}
}

type customAliasAdapter struct {
	fakeAdapter
	aliases []string
}

func (a *customAliasAdapter) Aliases() []string { return a.aliases }

func TestSpokenZeroSlashPunctuationNonAdminGuidanceAndDynamicAliases(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	b, adp, tr := newScenarioHarness(t, nil)
	qwen := &customAliasAdapter{
		fakeAdapter: fakeAdapter{name: "qwen", display: "Qwen Code", nativeSys: true},
		aliases:     []string{"qw", "qwen-code"},
	}
	b.engine.Register(qwen)

	send := chatCommandSender(t, b, tr)
	send("group", "admin1", "/init")
	send("group", "admin1", "/pin 退款接口幂等校验说明")

	// 1. Explicit slash commands (including Chinese slash aliases and full-width ／) work at zero model cost.
	explicitChecks := []struct {
		input string
		want  string
	}{
		{"/status", "群默认视角：`dev`（研发）"},
		{"/状态", "默认环境：未固定"},
		{"/help", "/new 你的问题"},
		{"/帮助 全部", "/faq list"},
		{"/faq", "退款接口幂等校验说明"},
		{"/faq list", "1. 退款接口幂等校验说明"},
		{"/doc", "尚未归档"},
		{"/文档", "尚未归档"},
		{"/whoami", "身份信息"},
		{"／我是谁", "UserID：alice"},
	}
	for _, tc := range explicitChecks {
		got := send("group", "alice", tc.input)
		if !strings.Contains(got, tc.want) {
			t.Fatalf("explicit command %q expected %q, got:\n%s", tc.input, tc.want, got)
		}
	}
	if len(adp.snapshotCalls()) != 0 {
		t.Fatalf("explicit read-only commands unexpectedly invoked model %d times", len(adp.snapshotCalls()))
	}

	// 2. Non-admin hitting mistyped suggestions or inspect-class admin commands gets actionable slash alternatives.
	for _, input := range []string{"/projects", "/models", "/agents", "/unbind", "/context", "/context show", "/project list", "/env", "/model", "/agent"} {
		got := send("group", "alice", input)
		if !strings.Contains(got, "仅管理员可用") || !strings.Contains(got, "/status") || !strings.Contains(got, "/faq list") || strings.Contains(got, "发“状态”") {
			t.Fatalf("non-admin %q missing clean slash guidance:\n%s", input, got)
		}
	}
	if len(adp.snapshotCalls()) != 0 {
		t.Fatal("non-admin management command guidance invoked model")
	}

	// 3. Explicit slash topic resets work, while bare spoken phrases never trigger control actions or lose original session.
	send("group", "alice", "第一轮问题")
	if calls := adp.snapshotCalls(); len(calls) != 1 || calls[0].ThreadID != "" {
		t.Fatalf("expected 1 fresh turn, got %d", len(calls))
	}
	if got := send("group", "alice", "/last"); !strings.Contains(got, "ok:第一轮问题") || len(adp.snapshotCalls()) != 1 {
		t.Fatalf("/last failed to replay cached answer at zero token cost: %q", got)
	}
	gBefore, err := b.store.GetGroup("room")
	if err != nil || gBefore == nil || !gBefore.Enabled {
		t.Fatalf("expected enabled group before spoken inputs: %+v %v", gBefore, err)
	}
	epochBefore := gBefore.Epoch

	// Admin sending bare "关闭", "关闭？", "关闭?", "关闭？！" or "/off？", "/stop？" must NOT toggle group or bump Epoch!
	for _, q := range []string{"/off？", "/stop？", "/off?!"} {
		got := send("group", "admin1", q)
		if !strings.Contains(got, "未执行指令") {
			t.Fatalf("punctuated slash %q should only suggest, got %q", q, got)
		}
	}
	prevAdminCalls := len(adp.snapshotCalls())
	for _, spokenAdmin := range []string{"关闭", "关闭？", "关闭?", "关闭？！", "拉代码", "测试视角", "切Claude"} {
		send("group", "admin1", spokenAdmin)
	}
	if len(adp.snapshotCalls()) != prevAdminCalls+7 {
		t.Fatalf("expected admin bare spoken inputs to go to ordinary dialogue, got %d -> %d calls", prevAdminCalls, len(adp.snapshotCalls()))
	}
	gAfter, err := b.store.GetGroup("room")
	if err != nil || gAfter == nil || !gAfter.Enabled || gAfter.Epoch != epochBefore || gAfter.Role != gBefore.Role {
		t.Fatalf("spoken inputs mutated group state: before=%+v after=%+v", gBefore, gAfter)
	}

	// Member sending bare spoken phrases keeps the original ThreadID (never resets, replays, or outputs FAQ).
	baseCalls := len(adp.snapshotCalls())
	for i, spokenMember := range []string{
		"看FAQ", "已知结论", "上一条", "继续", "重来", "重来？", "取消？", "换话题：查库存", "换个话题：查优惠券", "另起话题！",
	} {
		got := send("group", "alice", spokenMember)
		calls := adp.snapshotCalls()
		if len(calls) != baseCalls+i+1 {
			t.Fatalf("bare phrase %q was intercepted as a command instead of normal turn: reply=%q", spokenMember, got)
		}
		last := calls[len(calls)-1]
		if last.ThreadID == "" {
			t.Fatalf("bare phrase %q unexpectedly lost alice's active session thread!", spokenMember)
		}
	}

	// Explicit "/new 查库存" and "/新问题：查结算" start fresh threads, and "/new" resets only caller.
	for _, phrase := range []struct{ raw, wantQ string }{
		{"/new 查库存", "查库存"},
		{"/新问题：查结算", "查结算"},
	} {
		beforeN := len(adp.snapshotCalls())
		send("group", "alice", phrase.raw)
		calls := adp.snapshotCalls()
		last := calls[len(calls)-1]
		if len(calls) != beforeN+1 || last.ThreadID != "" || last.PromptInput.Question != phrase.wantQ {
			t.Fatalf("%q did not trigger explicit inline reset: thread=%q q=%q", phrase.raw, last.ThreadID, last.PromptInput.Question)
		}
	}
	beforeResetCalls := len(adp.snapshotCalls())
	if got := send("group", "alice", "/new"); !strings.Contains(got, "已清空") || len(adp.snapshotCalls()) != beforeResetCalls {
		t.Fatalf("standalone /new did not reset session: %q", got)
	}

	// 4. Dynamic Engine.Aliases() slash shortcuts (/qwen, /qw) work, while bare "切..." is NOT a command.
	for _, cmdText := range []string{"/qw", "/qwen-code", "/qwen"} {
		parsed, ok := b.parseCommand(cmdText)
		if !ok || parsed.name != "/agent" || parsed.arg != "qwen" {
			t.Fatalf("dynamic slash alias %q parsed as (%+v, %v), want (/agent qwen)", cmdText, parsed, ok)
		}
	}
	for _, builtinAlias := range []struct{ raw, want string }{
		{"/cc", "claude"},
		{"/oc", "opencode"},
		{"/gpt", "codex"},
	} {
		parsed, ok := b.parseCommand(builtinAlias.raw)
		if !ok || parsed.name != "/agent" || parsed.arg != builtinAlias.want {
			t.Fatalf("builtin adapter slash alias %q parsed as (%+v, %v), want (/agent %s)", builtinAlias.raw, parsed, ok, builtinAlias.want)
		}
	}
	for _, bareSwitch := range []string{"切qw", "切qwen-code", "切cc！", "切Claude"} {
		if parsed, ok := b.parseCommand(bareSwitch); ok {
			t.Fatalf("bare switch %q must not parse as command, got %+v", bareSwitch, parsed)
		}
	}
}

type draftCapableAdapter struct {
	*scenarioAdapter
	mu        sync.Mutex
	draftReqs []agent.TurnRequest
	draftAns  string
	draftErr  error
}

func (d *draftCapableAdapter) Capabilities() agent.Capabilities {
	c := d.scenarioAdapter.Capabilities()
	c.SupportsDraft = true
	return c
}

func (d *draftCapableAdapter) RunOneShot(ctx context.Context, req agent.TurnRequest, emit agent.EventFunc) (*agent.TurnResult, error) {
	if strings.Contains(req.SystemPrompt, "仅执行文本整理") || strings.Contains(req.UserPrompt, "仅执行文本整理") {
		d.mu.Lock()
		d.draftReqs = append(d.draftReqs, req)
		ans, err := d.draftAns, d.draftErr
		d.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return &agent.TurnResult{
			Answer: ans,
			Model:  "claude-haiku-draft",
			Usage:  agent.TokenUsage{InputTokens: 310, OutputTokens: 64, CachedTokens: 120},
		}, nil
	}
	return d.scenarioAdapter.RunOneShot(ctx, req, emit)
}

func (d *draftCapableAdapter) draftCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.draftReqs)
}

func TestFAQPointReadQuotePinBackfillLongSummarizationAndDraftAudit(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	repo := initTestGitRepo(t, "main", "init")

	longAnswer := "### 详细排查报告\n" + strings.Repeat("订单支付回调在网关层遇到幂等锁竞争，", 36) + "最终根因在 PaymentCallbackService.java:142。"
	b, baseAdp, tr := newScenarioHarness(t, func(_ context.Context, req agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		if strings.Contains(req.PromptInput.Question, "长回答") {
			return &agent.TurnResult{
				ThreadID: "t-long",
				Answer:   longAnswer,
				Model:    "claude-sonnet-4",
				Usage:    agent.TokenUsage{InputTokens: 800, OutputTokens: 400, CachedTokens: 500},
			}, nil
		}
		return &agent.TurnResult{
			ThreadID: "t-short",
			Answer:   "订单 ORD-7701 因优惠券已过期被拒绝（CouponValidator.java:55）。",
			Model:    "claude-sonnet-4",
			Usage:    agent.TokenUsage{InputTokens: 200, OutputTokens: 50, CachedTokens: 90},
		}, nil
	}, func(c *config.Config) {
		c.Repos = map[string]string{"orders": repo}
	})
	da := &draftCapableAdapter{
		scenarioAdapter: baseAdp,
		draftAns:        "支付回调并发到达时幂等锁竞争导致超时，需按单号串行化处理（依据：PaymentCallbackService.java:142）。",
	}
	b.engine.Register(da)

	send := chatCommandSender(t, b, tr)
	if initOut := send("group", "admin1", "/init\nprojects: orders@main\nenv: SIT3"); !strings.Contains(initOut, "初始化完成") {
		t.Fatalf("/init failed: %q", initOut)
	}

	// 1. Short answer quoted /pin: backfills Question + ReviewCode + Snapshot/Env, ZERO Draft calls!
	send("group", "alice", "查一下 ORD-7701 为什么下单失败")
	firstReply, err := b.store.LatestReplyInChat("room")
	if err != nil || firstReply == nil {
		t.Fatalf("missing latest reply: %v", err)
	}
	code1 := firstReply.StreamID[:10]
	quotedShort := "<@alice> 📌 tag1 · 订单 ORD-7701 因优惠券已过期被拒绝（CouponValidator.java:55）。\n\n> ⏱ 1.2s · Claude Code"
	sendMsg(b, tr, "room", "group", "admin1", "pin-quote-1", "/pin", quotedShort)
	if !strings.Contains(tr.latest(), "FAQ.md") {
		t.Fatalf("quote /pin failed: %q", tr.latest())
	}
	if da.draftCount() != 0 {
		t.Fatalf("short answer /pin must not invoke DraftTurn, got %d", da.draftCount())
	}

	// /faq list shows backfilled original question; /faq 1 and /faq show 1 return full entry with snapshot + env.
	if list := send("group", "alice", "/faq list"); !strings.Contains(list, "1. 查一下 ORD-7701 为什么下单失败") {
		t.Fatalf("/faq list missing backfilled question:\n%s", list)
	}
	for _, cmd := range []string{"/faq 1", "/faq show 1"} {
		entry := send("group", "alice", cmd)
		if !strings.Contains(entry, "FAQ #1") || !strings.Contains(entry, "orders@main(") || !strings.Contains(entry, "环境：SIT3") || !strings.Contains(entry, "CouponValidator.java:55") {
			t.Fatalf("%s missing metadata or body:\n%s", cmd, entry)
		}
	}
	if bad := send("group", "alice", "/faq 9"); !strings.Contains(bad, "不存在") {
		t.Fatalf("out-of-range /faq 9 mismatch: %q", bad)
	}

	// /feedback good + /review pin <code1> deduplicates against quote-pinned ReviewCode!
	b.HandleFeedback(&wecom.FeedbackEvent{MsgID: "fb-1", StreamID: firstReply.StreamID, ChatID: "room", Voter: "alice", Rating: 1})
	if dup := send("group", "admin1", "/review pin "+code1); !strings.Contains(dup, "未重复") {
		t.Fatalf("expected deduplication against quote-pinned reply, got %q", dup)
	}

	// 2. >600-rune answer triggers isolated DraftTurn summarization AND writes DraftTurn metrics to command audit_logs!
	send("group", "bob", "帮我出一份长回答排查支付回调锁竞争")
	if pinLong := send("group", "admin1", "/pin"); !strings.Contains(pinLong, "紧凑摘要") {
		t.Fatalf("expected >600-rune /pin to summarize, got %q", pinLong)
	}
	if da.draftCount() != 1 {
		t.Fatalf("expected 1 DraftTurn call for >600-rune /pin, got %d", da.draftCount())
	}
	entry2 := send("group", "alice", "/faq 2")
	if !strings.Contains(entry2, "PaymentCallbackService.java:142") || strings.Contains(entry2, "详细排查报告") {
		t.Fatalf("FAQ #2 did not store compact summary:\n%s", entry2)
	}

	// 3. Verify command audit_logs captured DraftTurn telemetry AND turn audit_logs captured CachedTokens.
	db, err := sql.Open("sqlite", filepath.Join(b.cfg.DataDir, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var cmdAgent, cmdModel, cmdDetailsRaw string
	var cmdDur, cmdIn, cmdOut int64
	if err := db.QueryRow(`SELECT agent, model, duration_ms, input_tokens, output_tokens, details FROM audit_logs WHERE status='command' AND prompt='/pin' AND input_tokens > 0`).
		Scan(&cmdAgent, &cmdModel, &cmdDur, &cmdIn, &cmdOut, &cmdDetailsRaw); err != nil {
		t.Fatalf("missing DraftTurn audit telemetry on /pin command: %v", err)
	}
	var cmdDetails store.AuditDetails
	if err := json.Unmarshal([]byte(cmdDetailsRaw), &cmdDetails); err != nil {
		t.Fatal(err)
	}
	if cmdAgent != "claude" || cmdModel != "claude-haiku-draft" || cmdDur <= 0 || cmdIn != 310 || cmdOut != 64 || cmdDetails.CachedTokens != 120 {
		t.Fatalf("unexpected DraftTurn audit telemetry: agent=%q model=%q dur=%d in=%d out=%d details=%+v",
			cmdAgent, cmdModel, cmdDur, cmdIn, cmdOut, cmdDetails)
	}

	var turnDetailsRaw string
	if err := db.QueryRow(`SELECT details FROM audit_logs WHERE status='ok' ORDER BY id DESC LIMIT 1`).Scan(&turnDetailsRaw); err != nil {
		t.Fatal(err)
	}
	var turnDetails store.AuditDetails
	if err := json.Unmarshal([]byte(turnDetailsRaw), &turnDetails); err != nil || turnDetails.CachedTokens != 500 {
		t.Fatalf("expected turn audit details.cached_tokens=500, got %+v (err=%v)", turnDetails, err)
	}
}

func TestOpenCodeUnboundDiscovery24hRelayGroupsSummaryAndStatusObservability(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	root := t.TempDir()
	billingRepo := filepath.Join(root, "billing-service")
	if err := os.MkdirAll(billingRepo, 0700); err != nil {
		t.Fatal(err)
	}
	runGitCmd(t, billingRepo, "init", "-b", "main")
	runGitCmd(t, billingRepo, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "init")

	b, _, tr := newScenarioHarness(t, nil, func(c *config.Config) {
		c.ProjectRoot = root
		c.DefaultAgent = "opencode"
		c.Bots[0].DefaultAgent = "opencode"
	})
	oc := &scenarioAdapter{
		name: "opencode",
		fn: func(_ context.Context, req agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
			return &agent.TurnResult{ThreadID: "oc-1", Answer: "已查看 billing-service"}, nil
		},
	}
	b.engine.Register(oc)
	if _, _, err := ScanProjects(t.Context(), b.config(), b.store); err != nil {
		t.Fatal(err)
	}

	send := chatCommandSender(t, b, tr)
	send("group", "admin1", "/init\niteration: 2026Q2 账单核销专项 13800138000\nbackground: 核对账单结算规则")
	send("group", "alice", "帮我看下 billing-service 的账单状态机")

	calls := oc.snapshotCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 opencode call, got %d", len(calls))
	}
	foundDir := false
	for _, d := range calls[0].ExtraDirs {
		if samePath(d, billingRepo) {
			foundDir = true
			break
		}
	}
	if !foundDir || !strings.Contains(strings.Join(calls[0].PromptInput.ProjectNames, ","), "billing-service") {
		t.Fatalf("opencode unbound group missed workspace project discovery: extraDirs=%v names=%v",
			calls[0].ExtraDirs, calls[0].PromptInput.ProjectNames)
	}

	// 24h cross-user business ID handoff (e.g. 6 hours ago > old 30m limit, while quote window stays 30m).
	sixHoursAgo := time.Now().Add(-6 * time.Hour).Unix()
	if err := b.store.SaveRecentReply(&store.RecentReply{
		StreamID:  "abcdef1234567890",
		ChatID:    "room",
		UserID:    "qa_user",
		Agent:     "opencode",
		Question:  "测试提单 BILL-20269988 结算金额少 1 分钱",
		Answer:    "BILL-20269988 在 RoundingUtil.java:33 使用了向下取整。",
		CreatedAt: sixHoursAgo,
	}); err != nil {
		t.Fatal(err)
	}
	if rel := b.findRelatedGroupQA("room", "dev_user", "跟进看下 BILL-20269988 怎么修", ""); !strings.Contains(rel, "RoundingUtil.java:33") {
		t.Fatalf("expected 24h business ID handoff to match 6h-old reply, got %q", rel)
	}
	if relQuoteOld := b.findRelatedGroupQA("room", "dev_user", "这行代码在哪", "使用向下取整"); relQuoteOld != "" {
		t.Fatalf("expected quote-only match older than 30m to stay out of tight quote window, got %q", relQuoteOld)
	}

	// Positive feedback pending review reminder + >4KB FAQ warning in /status and /groups brief summary.
	b.HandleFeedback(&wecom.FeedbackEvent{
		MsgID: "like-1", StreamID: "abcdef1234567890", ChatID: "room", Voter: "qa_user", Rating: 1,
	})
	for i := 0; i < 12; i++ {
		if _, err := b.ws.AppendFAQ("room", "历史问题", strings.Repeat("高价值业务规则沉淀内容。", 35), "管理员"); err != nil {
			t.Fatal(err)
		}
	}
	admStatus := send("group", "admin1", "/status")
	if !strings.Contains(admStatus, "待复盘好评 1 条") || !strings.Contains(admStatus, "4KB") {
		t.Fatalf("admin /status missing pending positive review or 4KB FAQ warning:\n%s", admStatus)
	}
	groupsOut := send("single", "admin1", "/groups")
	if !strings.Contains(groupsOut, "2026Q2 账单核销专项") || strings.Contains(groupsOut, "13800138000") || !strings.Contains(groupsOut, "待复盘好评 1 条") {
		t.Fatalf("/groups missing sanitized iteration summary or pending review hint:\n%s", groupsOut)
	}

	// StatusSnapshot 5s stats_7d cache + degraded / bot_diagnostics + P2 details.
	now := time.Now()
	b.pairNow = func() time.Time { return now }
	b.onConnectionStatus("main", "reconnecting", nil)
	snap1 := b.StatusSnapshot()
	st1, ok := snap1["stats_7d"].(*store.StatsSummary)
	if !ok || st1 == nil {
		t.Fatalf("missing stats_7d in snapshot: %#v", snap1["stats_7d"])
	}
	diags, _ := snap1["bot_diagnostics"].(map[string]string)
	if diags["main"] == "" {
		t.Fatalf("expected bot_diagnostics for main, got %#v", diags)
	}
	// Insert another audit row within the 5s cache window -> cached count stays unchanged until >5s.
	b.recordAudit(&store.AuditLog{
		BotName: "main", ChatID: "room", UserID: "alice", MsgID: "extra-ok",
		Agent: "opencode", Status: "ok", CreatedAt: now.Unix(),
	})
	stCached := b.StatusSnapshot()["stats_7d"].(*store.StatsSummary)
	if stCached.TotalRequests != st1.TotalRequests {
		t.Fatalf("expected 5s cached stats_7d (%d), got uncached (%d)", st1.TotalRequests, stCached.TotalRequests)
	}
	now = now.Add(6 * time.Second)
	stRefreshed := b.StatusSnapshot()["stats_7d"].(*store.StatsSummary)
	if stRefreshed.TotalRequests != st1.TotalRequests+1 {
		t.Fatalf("expected refreshed stats_7d (%d) after 6s, got %d", st1.TotalRequests+1, stRefreshed.TotalRequests)
	}

	// Case-insensitive /project clear CONFIRM + commandStage checks.
	b.cfg.Repos = map[string]string{"billing": billingRepo}
	send("group", "admin1", "/init billing")
	if clearOut := send("group", "admin1", "/project clear CONFIRM"); !strings.Contains(clearOut, "已移除项目绑定") {
		t.Fatalf("case-insensitive /project clear CONFIRM failed: %q", clearOut)
	}
	if stage := commandStageForMessage(nil, parsedCmd{name: "/context", arg: "show"}); stage != "" {
		t.Fatalf("/context show must not emit progress stage, got %q", stage)
	}
	if stage := commandStageForMessage(&wecom.IncomingMessage{ChatType: "single"}, parsedCmd{name: "/auth"}); stage == "" {
		t.Fatal("/auth in admin DM should have progress stage")
	}
	if stage := commandStageForMessage(&wecom.IncomingMessage{Files: []wecom.MediaAttachment{{FileName: "a.md"}}}, parsedCmd{name: "/doc", arg: "save spec"}); stage == "" {
		t.Fatal("attachment /doc save should have progress stage")
	}
}

func TestTryPruneWaitContextDraftAuditAndBindingNormalization(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	repo := initTestGitRepo(t, "main", "base")

	b, baseAdp, tr := newScenarioHarness(t, nil, func(c *config.Config) {
		c.Repos = map[string]string{"orders": repo}
	})
	da := &draftCapableAdapter{
		scenarioAdapter: baseAdp,
		draftAns:        `{"background":"核对退款幂等与账单对账"}`,
	}
	b.engine.Register(da)
	send := chatCommandSender(t, b, tr)
	send("group", "admin1", "/init\nprojects: orders@main")

	// 1. /context natural-language DraftTurn records Agent/Model/Tokens/Duration into command audit_logs.
	if out := send("group", "admin1", "/context 补充账单对账要求"); !strings.Contains(out, "已更新") {
		t.Fatalf("/context natural language failed: %q", out)
	}
	db, err := sql.Open("sqlite", filepath.Join(b.cfg.DataDir, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var ag, mdl, detRaw string
	var dur, inTok, outTok int64
	if err := db.QueryRow(`SELECT agent, model, duration_ms, input_tokens, output_tokens, details FROM audit_logs WHERE status='command' AND prompt='/context' AND input_tokens > 0`).
		Scan(&ag, &mdl, &dur, &inTok, &outTok, &detRaw); err != nil {
		t.Fatalf("missing /context DraftTurn audit row: %v", err)
	}
	var det store.AuditDetails
	if err := json.Unmarshal([]byte(detRaw), &det); err != nil || ag != "claude" || mdl != "claude-haiku-draft" || dur <= 0 || inTok != 310 || outTok != 64 || det.CachedTokens != 120 {
		t.Fatalf("unexpected /context DraftTurn audit row: ag=%q mdl=%q dur=%d in=%d out=%d det=%+v", ag, mdl, dur, inTok, outTok, det)
	}

	// 2. tryPruneUnusedWorktrees waits briefly (up to 2s) for an exiting reader to release room.code.
	g, err := b.store.GetGroup("room")
	if err != nil || g == nil || g.WorktreePath == "" {
		t.Fatalf("missing bound worktree: %+v %v", g, err)
	}
	oldWT := g.WorktreePath
	room := b.room("room")
	room.code.RLock()
	go func() {
		time.Sleep(120 * time.Millisecond)
		room.code.RUnlock()
	}()
	if out := send("group", "admin1", "/project clear confirm"); !strings.Contains(out, "已移除") {
		t.Fatalf("/project clear confirm failed: %q", out)
	}
	if _, statErr := os.Stat(oldWT); !os.IsNotExist(statErr) {
		t.Fatalf("expected unused worktree %s to be pruned after reader released lock, statErr=%v", oldWT, statErr)
	}

	// 3. bindingNames normalizes path-like aliases everywhere (/groups, /status, mention card).
	norm := bindingNames([]store.Project{
		{Alias: `C:\private-host\orders-api`, Branch: "release/1.0"},
		{Alias: "", Repo: "/srv/private-root/payment-core"},
	})
	if strings.Join(norm, ",") != "orders-api@release/1.0,payment-core" {
		t.Fatalf("bindingNames failed to normalize path aliases: %#v", norm)
	}
}
