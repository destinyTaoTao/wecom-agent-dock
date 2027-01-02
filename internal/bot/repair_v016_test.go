package bot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/testcli"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/workspace"
)

type blockingDraftAdapter struct {
	*scenarioAdapter
	mu        sync.Mutex
	onDraft   func(ctx context.Context, req agent.TurnRequest) (*agent.TurnResult, error)
	draftHits atomic.Int32
}

func (a *blockingDraftAdapter) Capabilities() agent.Capabilities {
	c := a.scenarioAdapter.Capabilities()
	c.SupportsDraft = true
	return c
}

func (a *blockingDraftAdapter) setDraftHandler(fn func(ctx context.Context, req agent.TurnRequest) (*agent.TurnResult, error)) {
	a.mu.Lock()
	a.onDraft = fn
	a.mu.Unlock()
}

func (a *blockingDraftAdapter) RunOneShot(ctx context.Context, req agent.TurnRequest, emit agent.EventFunc) (*agent.TurnResult, error) {
	if strings.Contains(req.SystemPrompt, "仅执行文本整理") || strings.Contains(req.UserPrompt, "仅执行文本整理") {
		a.draftHits.Add(1)
		a.mu.Lock()
		fn := a.onDraft
		a.mu.Unlock()
		if fn != nil {
			return fn(ctx, req)
		}
		return &agent.TurnResult{
			Answer: "提炼后的紧凑排查摘要：需核对幂等键与状态流转（OrderService.java:88）。",
			Model:  "claude-haiku-draft",
			Usage:  agent.TokenUsage{InputTokens: 310, OutputTokens: 64},
		}, nil
	}
	return a.scenarioAdapter.RunOneShot(ctx, req, emit)
}

func TestPinCancelInFlightQueuedStopAllAndOtherUserIsolation(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	longBody := "### 长篇排查报告\n" + strings.Repeat("订单退款状态机在高并发回调下出现锁等待，", 35) + "定位在 RefundService.java:209。"

	var turnGateMu sync.Mutex
	var turnHook func(ctx context.Context, req agent.TurnRequest) (*agent.TurnResult, error)

	b, baseAdp, tr := newScenarioHarness(t, func(ctx context.Context, req agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		turnGateMu.Lock()
		fn := turnHook
		turnGateMu.Unlock()
		if fn != nil {
			return fn(ctx, req)
		}
		return &agent.TurnResult{ThreadID: "t-1", Answer: longBody}, nil
	})
	da := &blockingDraftAdapter{scenarioAdapter: baseAdp}
	b.engine.Register(da)

	send := chatCommandSender(t, b, tr)
	send("group", "admin1", "/init\nenv: SIT3")
	send("group", "admin1", "/pin 初始第 1 条基线结论")

	send("group", "alice", "请给我一份退款长篇排查报告")
	reply, err := b.store.LatestReplyInChat("room")
	if err != nil || reply == nil {
		t.Fatalf("missing delivered reply: %v", err)
	}
	code := reply.StreamID[:10]
	b.HandleFeedback(&wecom.FeedbackEvent{MsgID: "fb-pin-cancel", StreamID: reply.StreamID, ChatID: "room", Voter: "alice", Rating: 1})

	assertBaselineUnchanged := func(step string, baseFAQ, baseHash string) {
		t.Helper()
		curFAQ := b.ws.ReadFAQ("room")
		g, err := b.store.GetGroup("room")
		if err != nil || g == nil {
			t.Fatalf("%s: load group failed: %v", step, err)
		}
		if curFAQ != baseFAQ || workspace.CountFAQ(curFAQ) != 1 || g.ContextHash != baseHash || len(workspace.PinnedReviewCodes(curFAQ)) != 0 {
			t.Fatalf("%s: cancelled pin mutated FAQ or ContextHash!\ncount=%d codes=%v\nhash=%q want %q\nfaq=%s",
				step, workspace.CountFAQ(curFAQ), workspace.PinnedReviewCodes(curFAQ), g.ContextHash, baseHash, curFAQ)
		}
	}

	baseFAQ := b.ws.ReadFAQ("room")
	gBase, _ := b.store.GetGroup("room")
	baseHash := gBase.ContextHash

	// 1. /pin in-flight cancel via /stop -> must NOT write fallback original text!
	entered1 := make(chan struct{})
	da.setDraftHandler(func(ctx context.Context, _ agent.TurnRequest) (*agent.TurnResult, error) {
		close(entered1)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	var pinReply1 string
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		trLocal := &mockTransport{}
		sendMsg(b, trLocal, "room", "group", "admin1", "pin-inflight-1", "/pin", reply.Answer)
		pinReply1 = trLocal.latest()
	}()
	<-entered1
	stopOut1 := send("group", "admin1", "/stop")
	<-done1
	if !strings.Contains(stopOut1, "已请求停止") || pinReply1 != faqCancelledReply {
		t.Fatalf("in-flight /pin cancel mismatch: stop=%q pin=%q", stopOut1, pinReply1)
	}
	assertBaselineUnchanged("pin-inflight-stop", baseFAQ, baseHash)

	// 2. /review pin <code> in-flight cancel via /stop -> must NOT write!
	entered2 := make(chan struct{})
	da.setDraftHandler(func(ctx context.Context, _ agent.TurnRequest) (*agent.TurnResult, error) {
		close(entered2)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	var revReply2 string
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		trLocal := &mockTransport{}
		sendMsg(b, trLocal, "room", "group", "admin1", "rev-inflight-2", "/review pin "+code, "")
		revReply2 = trLocal.latest()
	}()
	<-entered2
	send("group", "admin1", "/stop")
	<-done2
	if revReply2 != faqCancelledReply {
		t.Fatalf("in-flight /review pin cancel mismatch: %q", revReply2)
	}
	assertBaselineUnchanged("review-pin-inflight-stop", baseFAQ, baseHash)

	// 3. /stop all cancels in-flight /pin without writing!
	entered3 := make(chan struct{})
	da.setDraftHandler(func(ctx context.Context, _ agent.TurnRequest) (*agent.TurnResult, error) {
		close(entered3)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	var pinReply3 string
	done3 := make(chan struct{})
	go func() {
		defer close(done3)
		trLocal := &mockTransport{}
		sendMsg(b, trLocal, "room", "group", "admin1", "pin-stopall-3", "/pin", "")
		pinReply3 = trLocal.latest()
	}()
	<-entered3
	send("group", "admin1", "/stop all")
	<-done3
	if pinReply3 != faqCancelledReply {
		t.Fatalf("/stop all /pin cancel mismatch: %q", pinReply3)
	}
	assertBaselineUnchanged("pin-stop-all", baseFAQ, baseHash)

	// 4. Queued cancel for BOTH /pin and /review pin (admin1 holds active per-user turn while command queues).
	for _, cmdText := range []string{"/pin", "/review pin " + code} {
		turnEntered := make(chan struct{})
		turnGateMu.Lock()
		turnHook = func(ctx context.Context, _ agent.TurnRequest) (*agent.TurnResult, error) {
			close(turnEntered)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		turnGateMu.Unlock()

		draftBefore := da.draftHits.Load()
		da.setDraftHandler(func(ctx context.Context, _ agent.TurnRequest) (*agent.TurnResult, error) {
			t.Errorf("queued draft for %q unexpectedly started", cmdText)
			return nil, ctx.Err()
		})

		turnDone := make(chan struct{})
		go func() {
			defer close(turnDone)
			sendMsg(b, &mockTransport{}, "room", "group", "admin1", "hold-"+cmdText, "慢查询占住本人并发槽", "")
		}()
		<-turnEntered

		var cmdReply string
		cmdDone := make(chan struct{})
		go func() {
			defer close(cmdDone)
			trLocal := &mockTransport{}
			sendMsg(b, trLocal, "room", "group", "admin1", "queued-"+cmdText, cmdText, "")
			cmdReply = trLocal.latest()
		}()
		deadline := time.Now().Add(2 * time.Second)
		for b.sched.Stats("room").QueuedInChat < 1 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if b.sched.Stats("room").QueuedInChat < 1 {
			t.Fatalf("expected %q to queue behind admin1's active turn", cmdText)
		}
		send("group", "admin1", "/stop")
		<-cmdDone
		<-turnDone

		turnGateMu.Lock()
		turnHook = nil
		turnGateMu.Unlock()

		if da.draftHits.Load() != draftBefore || cmdReply != faqCancelledReply {
			t.Fatalf("queued %q cancel mismatch: hits=%d->%d reply=%q", cmdText, draftBefore, da.draftHits.Load(), cmdReply)
		}
		assertBaselineUnchanged("queued-"+cmdText, baseFAQ, baseHash)
	}

	for i, cmd := range []string{"/pin", "/review pin " + code} {
		da.setDraftHandler(nil)
		stop := []string{"/stop", "/stop all"}[i]
		b.pinPreCommitHook = func() {
			if out := send("group", "admin1", stop); !strings.Contains(out, "已请求停止") {
				t.Errorf("%s before commit: %s", stop, out)
			}
		}
		trPin := &mockTransport{}
		sendMsg(b, trPin, "room", "group", "admin1", "late-"+cmd, cmd, "")
		b.pinPreCommitHook = nil
		if trPin.latest() != faqCancelledReply {
			t.Fatalf("%s after summary: %s", cmd, trPin.latest())
		}
		assertBaselineUnchanged(cmd, baseFAQ, baseHash)
	}

	// 5. Stopping OTHER user's task (alice /stop) must NOT harm admin1's in-flight /pin!
	enteredOther := make(chan struct{})
	releaseOther := make(chan struct{})
	da.setDraftHandler(func(ctx context.Context, _ agent.TurnRequest) (*agent.TurnResult, error) {
		close(enteredOther)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-releaseOther:
			return &agent.TurnResult{
				Answer: "退款锁竞争确认结论：按单号分段加锁（RefundService.java:209）。",
				Model:  "claude-haiku-draft",
				Usage:  agent.TokenUsage{InputTokens: 200, OutputTokens: 45},
			}, nil
		}
	})
	var pinOKReply string
	doneOther := make(chan struct{})
	go func() {
		defer close(doneOther)
		trLocal := &mockTransport{}
		sendMsg(b, trLocal, "room", "group", "admin1", "pin-other-user-stop", "/pin", "")
		pinOKReply = trLocal.latest()
	}()
	<-enteredOther
	send("group", "alice", "/stop")
	close(releaseOther)
	<-doneOther
	if !strings.Contains(pinOKReply, "已收录为 FAQ #2") || workspace.CountFAQ(b.ws.ReadFAQ("room")) != 2 {
		t.Fatalf("alice /stop harmed admin1 /pin: reply=%q count=%d", pinOKReply, workspace.CountFAQ(b.ws.ReadFAQ("room")))
	}
	// Late /stop after commit must not delete FAQ #2, and subsequent QA turn still executes cleanly.
	send("group", "admin1", "/stop")
	if workspace.CountFAQ(b.ws.ReadFAQ("room")) != 2 {
		t.Fatal("post-commit /stop deleted committed FAQ")
	}

	// 6. Ordinary model error (non-canceled) falls back to saving original text and informs admin.
	send("group", "bob", "请再出一份新的长回答")
	da.setDraftHandler(func(context.Context, agent.TurnRequest) (*agent.TurnResult, error) {
		return nil, errors.New("upstream 503 overloaded")
	})
	fallbackOut := send("group", "admin1", "/pin")
	if !strings.Contains(fallbackOut, "已收录为 FAQ #3") || !strings.Contains(fallbackOut, "回退保存原文") || workspace.CountFAQ(b.ws.ReadFAQ("room")) != 3 {
		t.Fatalf("expected ordinary draft failure to fall back to original text: %q", fallbackOut)
	}
	if snap := b.sched.Stats("room"); snap.ActiveInChat != 0 || snap.QueuedInChat != 0 {
		t.Fatalf("scheduler slot leaked: %+v", snap)
	}
}

func TestPinWorkspaceSwitchDuringAndAfterSummary(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	repoA := initTestGitRepo(t, "main", "init-a")
	repoB := initTestGitRepo(t, "main", "init-b")

	sit3Long := "SIT3专用规则：" + strings.Repeat("仅在 SIT3 测试网关开启灰度白名单校验，", 36) + "详见 GatewayFilter.java:77。"
	b, baseAdp, tr := newScenarioHarness(t, func(_ context.Context, _ agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		return &agent.TurnResult{ThreadID: "t-ws", Answer: sit3Long}, nil
	}, func(c *config.Config) {
		c.Repos = map[string]string{"orders": repoA, "billing": repoB}
	})
	da := &blockingDraftAdapter{scenarioAdapter: baseAdp}
	b.engine.Register(da)

	cfgPath := filepath.Join(t.TempDir(), "cfg.yaml")
	b.SetConfigPath(cfgPath)
	writeCfg := func(admins []string) {
		t.Helper()
		cp := *b.config()
		cp.Admins = admins
		raw, err := yaml.Marshal(&cp)
		if err != nil || os.WriteFile(cfgPath, raw, 0600) != nil {
			t.Fatal("failed to write test config")
		}
		if _, err := b.ReloadConfig(); err != nil {
			t.Fatal(err)
		}
	}
	writeCfg([]string{"admin1", "admin2"})

	send := chatCommandSender(t, b, tr)
	send("group", "admin1", "/init\nprojects: orders@main\nenv: SIT3")

	freshSIT3Reply := func(tag string) *store.RecentReply {
		t.Helper()
		send("group", "alice", "请问 "+tag+" 对应的规则是什么")
		r, err := b.store.LatestReplyInChat("room")
		if err != nil || r == nil {
			t.Fatalf("missing SIT3 reply for %s: %v", tag, err)
		}
		b.HandleFeedback(&wecom.FeedbackEvent{MsgID: "like-" + tag, StreamID: r.StreamID, ChatID: "room", Voter: "alice", Rating: 1})
		return r
	}

	// 1. Switch SIT3 -> SIT6 DURING summary (/pin) -> rejected, 0 FAQ written, env remains SIT6!
	r1 := freshSIT3Reply("case1")
	entered1 := make(chan struct{})
	da.setDraftHandler(func(ctx context.Context, _ agent.TurnRequest) (*agent.TurnResult, error) {
		close(entered1)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	var out1 string
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		trLocal := &mockTransport{}
		sendMsg(b, trLocal, "room", "group", "admin1", "ws-during-1", "/pin", r1.Answer)
		out1 = trLocal.latest()
	}()
	<-entered1
	send("group", "admin1", "/env SIT6")
	<-done1
	if out1 != faqWorkspaceChanged || workspace.CountFAQ(b.ws.ReadFAQ("room")) != 0 {
		t.Fatalf("expected workspace-changed abort during summary, got %q (faq=%q)", out1, b.ws.ReadFAQ("room"))
	}
	if g, _ := b.store.GetGroup("room"); g == nil || g.DefaultEnv != "sit6" {
		t.Fatalf("expected new env sit6 preserved, got %+v", g)
	}
	// Right after switching to SIT6, bare /pin must NOT find the archived SIT3 reply!
	if bareAfterSwitch := send("group", "admin1", "/pin"); !strings.Contains(bareAfterSwitch, "未找到可沉淀的回复") {
		t.Fatalf("bare /pin after env switch picked up archived reply: %q", bareAfterSwitch)
	}

	// 2. Switch AFTER summary completes, BEFORE commit:
	//    Covers SIT3->SIT6, SIT3->SIT6->SIT3, project change, /off close group, and /review pin!
	da.setDraftHandler(nil) // succeeds immediately with compact summary
	transitions := []struct {
		name      string
		useReview bool
		mutate    func(r *store.RecentReply)
		restore   func()
		wantSub   string
	}{
		{
			name:    "after_summary_sit3_to_sit6",
			mutate:  func(*store.RecentReply) { send("group", "admin1", "/env SIT6") },
			restore: func() { send("group", "admin1", "/env SIT3") },
			wantSub: faqWorkspaceChanged,
		},
		{
			name: "after_summary_sit3_to_sit6_back_to_sit3",
			mutate: func(*store.RecentReply) {
				send("group", "admin1", "/env SIT6")
				send("group", "admin1", "/env SIT3")
			},
			wantSub: faqWorkspaceChanged,
		},
		{
			name:    "after_summary_project_add",
			mutate:  func(*store.RecentReply) { send("group", "admin1", "/project add billing@main") },
			restore: func() { send("group", "admin1", "/project remove billing@main") },
			wantSub: faqWorkspaceChanged,
		},
		{
			name:    "after_summary_group_off",
			mutate:  func(*store.RecentReply) { send("group", "admin1", "/off") },
			restore: func() { send("group", "admin1", "/on") },
			wantSub: faqWorkspaceChanged,
		},
		{
			name:      "review_pin_after_summary_env_switch",
			useReview: true,
			mutate:    func(*store.RecentReply) { send("group", "admin1", "/env SIT6") },
			restore:   func() { send("group", "admin1", "/env SIT3") },
			wantSub:   faqWorkspaceChanged,
		},
		{
			name:      "review_pin_new_dislike_during_summary",
			useReview: true,
			mutate: func(r *store.RecentReply) {
				b.HandleFeedback(&wecom.FeedbackEvent{MsgID: "dislike-" + r.StreamID, StreamID: r.StreamID, ChatID: "room", Voter: "bob", Rating: 2})
			},
			wantSub: "待核实",
		},
		{
			name:      "review_pin_like_cleared_during_summary",
			useReview: true,
			mutate: func(r *store.RecentReply) {
				b.HandleFeedback(&wecom.FeedbackEvent{MsgID: "clear-" + r.StreamID, StreamID: r.StreamID, ChatID: "room", Voter: "alice", Rating: 3})
			},
			wantSub: "未找到本群唯一有效的复盘记录",
		},
		{
			name:    "admin_revoked_before_commit",
			mutate:  func(*store.RecentReply) { writeCfg([]string{"admin2"}) },
			restore: func() { writeCfg([]string{"admin1", "admin2"}) },
			wantSub: "权限已变更",
		},
	}

	send("group", "admin1", "/env SIT3")
	for _, tc := range transitions {
		r := freshSIT3Reply(tc.name)
		var once sync.Once
		b.pinPreCommitHook = func() {
			once.Do(func() { tc.mutate(r) })
		}
		cmd := "/pin"
		quote := r.Answer
		if tc.useReview {
			cmd = "/review pin " + r.StreamID[:10]
			quote = ""
		}
		trLocal := &mockTransport{}
		sendMsg(b, trLocal, "room", "group", "admin1", "msg-"+tc.name, cmd, quote)
		b.pinPreCommitHook = nil
		got := trLocal.latest()
		if !strings.Contains(got, tc.wantSub) || workspace.CountFAQ(b.ws.ReadFAQ("room")) != 0 {
			t.Fatalf("%s: got %q (want %q), faq=%q", tc.name, got, tc.wantSub, b.ws.ReadFAQ("room"))
		}
		if tc.restore != nil {
			tc.restore()
		}
	}

	// 3. With no concurrent workspace switch, /pin commits cleanly with consistent snapshot + env tags.
	rOK := freshSIT3Reply("consistent-ok")
	okOut := send("group", "admin1", "/review pin "+rOK.StreamID[:10])
	if !strings.Contains(okOut, "已收录为 FAQ #1") || !strings.Contains(okOut, "收录时默认环境：SIT3") || !strings.Contains(okOut, "收录时快照：orders@main(") {
		t.Fatalf("expected clean commit receipt with snapshot & env, got:\n%s", okOut)
	}
	faqEntry1 := send("group", "alice", "/faq 1")
	if !strings.Contains(faqEntry1, "收录时快照") || !strings.Contains(faqEntry1, "环境：SIT3") {
		t.Fatalf("FAQ #1 missing snapshot provenance or env:\n%s", faqEntry1)
	}
}

func TestSpokenStopGuardClosedGroupAndQuoteSafety(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	entered := make(chan struct{})
	release := make(chan struct{})
	var modelCalls atomic.Int32
	b, _, tr := newScenarioHarness(t, func(ctx context.Context, req agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		modelCalls.Add(1)
		if req.PromptInput.Question == "阻塞排查任务" {
			close(entered)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
				return &agent.TurnResult{ThreadID: "t-run", Answer: "done"}, nil
			}
		}
		return &agent.TurnResult{ThreadID: "t-ord", Answer: "normal:" + req.PromptInput.Question}, nil
	})
	send := chatCommandSender(t, b, tr)

	// 1. Uninitialized / closed group receiving "开启" or "开启？" must remain unenabled!
	send("group", "admin1", "开启")
	send("group", "admin1", "开启？")
	if g, _ := b.store.GetGroup("room"); g != nil && g.Enabled {
		t.Fatalf("bare 开启/开启？ unexpectedly enabled group: %+v", g)
	}

	// Initialize group, then check quoted management commands never execute.
	send("group", "admin1", "/init")
	gInit, _ := b.store.GetGroup("room")
	trQuote := &mockTransport{}
	b.HandleMessage(t.Context(), trQuote, &wecom.IncomingMessage{
		BotName: "main", ChatID: "room", ChatType: "group", UserID: "admin1", MsgID: "q-off-1",
		Text: "/off", HasQuote: true, QuoteText: "同事消息",
		ReplyCtx: wecom.ReplyContext{ReqID: "q-off-1", ChatID: "room", ChatType: "group", UserID: "admin1"},
	})
	sendMsg(b, trQuote, "room", "group", "admin1", "q-off-2", "这句话什么意思", "/off")
	if gNow, _ := b.store.GetGroup("room"); gNow == nil || !gNow.Enabled || gNow.Epoch != gInit.Epoch {
		t.Fatalf("quoted /off mutated group state: %+v", gNow)
	}

	// 2. Old-user guard: standalone "停" or "取消" while user has active task replies fast with 0 model calls and does NOT stop the task!
	turnDone := make(chan struct{})
	trTurn := &mockTransport{}
	go func() {
		defer close(turnDone)
		sendMsg(b, trTurn, "room", "group", "alice", "alice-slow", "阻塞排查任务", "")
	}()
	<-entered
	callsAtStart := modelCalls.Load()

	for _, word := range []string{"停", " 取消 "} {
		got := send("group", "alice", word)
		if got != "任务仍在运行，请单独发 /stop 停止。" {
			t.Fatalf("expected stop hint for %q, got %q", word, got)
		}
	}
	if modelCalls.Load() != callsAtStart || !b.sched.HasUserTask("room", "alice") {
		t.Fatalf("bare 停/取消 invoked model or stopped alice's running task! calls=%d->%d hasTask=%v",
			callsAtStart, modelCalls.Load(), b.sched.HasUserTask("room", "alice"))
	}

	// Explicit /stop actually cancels alice's running task.
	stopReply := send("group", "alice", "/stop")
	<-turnDone
	if !strings.Contains(stopReply, "已请求停止") || !strings.Contains(trTurn.latest(), "已停止") {
		t.Fatalf("explicit /stop failed: stopReply=%q turn=%q", stopReply, trTurn.latest())
	}

	// 3. P2-04: 11 FAQs pagination + empty /faq list guidance.
	if emptyList := send("group", "alice", "/faq list"); !strings.Contains(emptyList, "暂无已收录的 FAQ") {
		t.Fatalf("unexpected empty /faq list: %q", emptyList)
	}
	for i := 1; i <= 11; i++ {
		send("group", "admin1", fmt.Sprintf("/pin 第 %02d 条业务规则结论", i))
	}
	p1 := send("group", "alice", "/faq list")
	if !strings.Contains(p1, "共 11 条") || !strings.Contains(p1, "10. 第 10 条") || strings.Contains(p1, "11. 第 11 条") || !strings.Contains(p1, "下一页 `/faq list 2`") {
		t.Fatalf("/faq list page 1 mismatch:\n%s", p1)
	}
	p2 := send("group", "alice", "/faq list 2")
	if !strings.Contains(p2, "11. 第 11 条") {
		t.Fatalf("/faq list page 2 mismatch:\n%s", p2)
	}
	if item11 := send("group", "alice", "/faq 11"); !strings.Contains(item11, "FAQ #11") || !strings.Contains(item11, "第 11 条") {
		t.Fatalf("/faq 11 mismatch:\n%s", item11)
	}
}

func TestFAQReviewDeductionZeroTokenDedupStatsAndPartialQuote(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	longTemplate := func(idx int) string {
		return fmt.Sprintf("结论_%d：", idx) + strings.Repeat("库存预占与优惠券核销必须在同一分布式事务边界内校验，", 26) + fmt.Sprintf("详见 StockService.java:%d。", 100+idx)
	}
	twoParaAnswer := "该场景涉及优惠券支付限额需要排查。\n\n第二段是重要的例外条件，只有满足资格才能使用。"

	var seq atomic.Int32
	b, baseAdp, tr := newScenarioHarness(t, func(_ context.Context, req agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		if strings.Contains(req.PromptInput.Question, "两段式") {
			return &agent.TurnResult{
				ThreadID: "t-2p",
				Answer:   twoParaAnswer,
				Usage:    agent.TokenUsage{InputTokens: 100, OutputTokens: 30},
			}, nil
		}
		if strings.Contains(req.PromptInput.Question, "共享段落") {
			n := seq.Add(1)
			return &agent.TurnResult{
				ThreadID: fmt.Sprintf("t-sh-%d", n),
				Answer:   fmt.Sprintf("前置说明_%d。\n\n请统一检查下游网关 504 超时阈值配置。", n),
			}, nil
		}
		n := int(seq.Add(1))
		return &agent.TurnResult{
			ThreadID: fmt.Sprintf("t-%d", n),
			Answer:   longTemplate(n),
			Usage:    agent.TokenUsage{InputTokens: 0, OutputTokens: 0},
		}, nil
	}, func(c *config.Config) {
		c.Admins = []string{"admin1", "admin2"}
		c.Bots[0].AllowFrom = []string{"admin1", "admin2", "alice", "bob"}
	})
	da := &blockingDraftAdapter{scenarioAdapter: baseAdp}
	b.engine.Register(da)

	send := chatCommandSender(t, b, tr)
	send("group", "admin1", "/init\nenv: SIT3")

	// 1. P2-01 & P2-02: Create 4 liked long answers.
	var codes []string
	for i := 1; i <= 4; i++ {
		send("group", "alice", fmt.Sprintf("长问题排查_%d", i))
		r, err := b.store.LatestReplyInChat("room")
		if err != nil || r == nil {
			t.Fatal(err)
		}
		codes = append(codes, r.StreamID[:10])
		b.HandleFeedback(&wecom.FeedbackEvent{
			MsgID: fmt.Sprintf("fb-p2-%d", i), StreamID: r.StreamID, ChatID: "room", Voter: "alice", Rating: 1,
		})
	}
	// Manual /pin without review code must NOT reduce PendingPositiveReviewCount (still 4).
	send("group", "admin1", "/pin 手工补充的通用说明")
	if st := send("group", "admin1", "/status"); !strings.Contains(st, "待复盘好评 4 条") {
		t.Fatalf("expected 4 pending positive reviews after manual pin, got:\n%s", st)
	}

	// Pin top 3 (codes[3], codes[2], codes[1]) -> 4th entry (codes[0]) automatically promotes into /review!
	for _, c := range []string{codes[3], codes[2], codes[1]} {
		out := send("group", "admin1", "/review pin "+c)
		if !strings.Contains(out, "已收录为 FAQ #") {
			t.Fatalf("expected /review pin %s to succeed, got %q", c, out)
		}
	}
	if da.draftHits.Load() != 3 {
		t.Fatalf("expected 3 draft calls for 3 long pins, got %d", da.draftHits.Load())
	}
	revList := send("group", "admin1", "/review")
	if !strings.Contains(revList, codes[0]) || strings.Contains(revList, codes[3]) {
		t.Fatalf("expected 4th entry %s promoted and pinned %s excluded:\n%s", codes[0], codes[3], revList)
	}
	// /review show on pinned codes[3] still works and marks 已收录!
	if showPinned := send("group", "admin1", "/review show "+codes[3]); !strings.Contains(showPinned, "已收录") {
		t.Fatalf("/review show missing 已收录 badge:\n%s", showPinned)
	}
	// Duplicate /review pin invokes DraftTurn ZERO additional times!
	if dupOut := send("group", "admin1", "/review pin "+codes[3]); dupOut != faqAlreadyPinned || da.draftHits.Load() != 3 {
		t.Fatalf("duplicate /review pin invoked model or wrong reply: hits=%d reply=%q", da.draftHits.Load(), dupOut)
	}

	// Concurrent dual-admin /review pin on remaining codes[0] writes at most once, then both /status and /groups reminders disappear!
	var wg sync.WaitGroup
	wg.Add(2)
	for idx, adm := range []string{"admin1", "admin2"} {
		go func(i int, user string) {
			defer wg.Done()
			sendMsg(b, &mockTransport{}, "room", "group", user, fmt.Sprintf("dual-%d", i), "/review pin "+codes[0], "")
		}(idx, adm)
	}
	wg.Wait()
	if workspace.CountFAQ(b.ws.ReadFAQ("room")) != 5 {
		t.Fatalf("expected exact 5 FAQs (1 manual + 4 unique codes) after dual-admin pin, got %d", workspace.CountFAQ(b.ws.ReadFAQ("room")))
	}
	if stAfter := send("group", "admin1", "/status"); strings.Contains(stAfter, "待复盘好评") {
		t.Fatalf("expected pending review reminder gone from /status:\n%s", stAfter)
	}
	if grpAfter := send("single", "admin1", "/groups"); strings.Contains(grpAfter, "待复盘好评") {
		t.Fatalf("expected pending review reminder gone from /groups:\n%s", grpAfter)
	}

	// /stats shows Draft command tokens separately without inflating QA request count.
	statsOut := send("group", "admin1", "/stats")
	if !strings.Contains(statsOut, "排查总数：4") || !strings.Contains(statsOut, "问答 Token 消耗：输入 0 / 输出 0") || !strings.Contains(statsOut, "整理命令 Token：输入 ") {
		t.Fatalf("/stats missing separate QA vs Draft token display:\n%s", statsOut)
	}

	// Deleting FAQ #5 restores its pending positive review reminder!
	send("group", "admin1", "/faq delete 5")
	if stRestored := send("group", "admin1", "/status"); !strings.Contains(stRestored, "待复盘好评 1 条") {
		t.Fatalf("expected deleting FAQ to restore pending review count:\n%s", stRestored)
	}

	// 2. P2-03: Partial quote does NOT occupy full answer's review code; full answer can still be pinned!
	send("group", "bob", "请给出两段式优惠券限额结论")
	twoReply, err := b.store.LatestReplyInChat("room")
	if err != nil || twoReply == nil {
		t.Fatal(err)
	}
	twoCode := twoReply.StreamID[:10]
	b.HandleFeedback(&wecom.FeedbackEvent{MsgID: "fb-2p", StreamID: twoReply.StreamID, ChatID: "room", Voter: "bob", Rating: 1})

	sendMsg(b, tr, "room", "group", "admin1", "pin-partial", "/pin", "该场景涉及优惠券支付限额需要排查。")
	partialOut := tr.latest()
	if !strings.Contains(partialOut, "仅收录所引用的片段") || !strings.Contains(partialOut, "引用完整回答发送 /pin") || strings.Contains(partialOut, "/review pin") {
		t.Fatalf("partial quote /pin missing clear snippet notice:\n%s", partialOut)
	}
	// Now /review pin <twoCode> MUST succeed and preserve the second paragraph!
	fullOut := send("group", "admin1", "/review pin "+twoCode)
	if !strings.Contains(fullOut, "已收录为 FAQ #") {
		t.Fatalf("expected full /review pin after partial quote to succeed, got:\n%s", fullOut)
	}
	lastFAQNum := workspace.CountFAQ(b.ws.ReadFAQ("room"))
	fullEntry := send("group", "alice", fmt.Sprintf("/faq %d", lastFAQNum))
	if !strings.Contains(fullEntry, "第二段是重要的例外条件") {
		t.Fatalf("full pinned FAQ missing second paragraph restriction:\n%s", fullEntry)
	}

	// Ambiguous shared paragraph across 2 replies & truncated stored reply never bind any review code.
	send("group", "alice", "共享段落问题一")
	send("group", "bob", "共享段落问题二")
	codesBeforeAmb := len(workspace.PinnedReviewCodes(b.ws.ReadFAQ("room")))
	sendMsg(b, tr, "room", "group", "admin1", "pin-ambig", "/pin", "请统一检查下游网关 504 超时阈值配置。")
	if len(workspace.PinnedReviewCodes(b.ws.ReadFAQ("room"))) != codesBeforeAmb {
		t.Fatal("ambiguous shared paragraph unexpectedly bound a review code")
	}

	if err := b.store.SaveRecentReply(&store.RecentReply{
		StreamID: "dddddeeeee12345", ChatID: "room", UserID: "alice", Agent: "claude",
		Question: "超长截断问题", Answer: "已被截断的历史答案开头段落內容核对…", CreatedAt: time.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	sendMsg(b, tr, "room", "group", "admin1", "pin-trunc", "/pin", "已被截断的历史答案开头段落內容核对…")
	if !strings.Contains(tr.latest(), "已截断") || len(workspace.PinnedReviewCodes(b.ws.ReadFAQ("room"))) != codesBeforeAmb {
		t.Fatalf("truncated reply quote bound review code or missed warning: %q", tr.latest())
	}
}

type streamFrameCaptureTransport struct {
	mockTransport
	frames chan string
}

func (s *streamFrameCaptureTransport) ReplyStreamFrame(ctx context.Context, rctx wecom.ReplyContext, streamID, content string, finish, feedback bool) error {
	if !finish && s.frames != nil {
		select {
		case s.frames <- content:
		default:
		}
	}
	return s.mockTransport.ReplyStreamFrame(ctx, rctx, streamID, content, finish, feedback)
}

func TestQueueReasonMessagesAndLayeredHelp(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	b, _, tr := newScenarioHarness(t, func(ctx context.Context, _ agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		entered <- struct{}{}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
			return &agent.TurnResult{ThreadID: "t-q", Answer: "ok"}, nil
		}
	}, func(c *config.Config) {
		c.Concurrency.MaxGlobal = 1
		c.Concurrency.MaxPerGroup = 1
		c.DMPolicy = "open"
	})
	send := chatCommandSender(t, b, tr)

	// 1. UX-04: Layered /help across uninitialized group, paused group, enabled group, member DM, and admin DM.
	admUninitHelp := send("group", "admin1", "/help")
	if !strings.Contains(admUninitHelp, "/allow") || !strings.Contains(admUninitHelp, "/init") {
		t.Fatalf("uninitialized admin /help missing /allow or /init:\n%s", admUninitHelp)
	}
	send("group", "admin1", "/init")
	send("group", "admin1", "/off")
	admPausedHelp := send("group", "admin1", "/help")
	if !strings.Contains(admPausedHelp, "/on") || strings.Contains(admPausedHelp, "发 `/init` 开群") {
		t.Fatalf("paused admin /help should guide /on without inducing re-init:\n%s", admPausedHelp)
	}
	send("group", "admin1", "/on")
	admActiveHelp := send("group", "admin1", "/help")
	for _, want := range []string{"/status", "/project list", "/review", "/help all"} {
		if !strings.Contains(admActiveHelp, want) {
			t.Fatalf("enabled admin /help missing %q:\n%s", want, admActiveHelp)
		}
	}
	memGroupHelp := send("group", "alice", "/help")
	for _, want := range []string{"@我", "/new 你的问题", "/stop", "/status", "/help all"} {
		if !strings.Contains(memGroupHelp, want) {
			t.Fatalf("member group /help missing %q:\n%s", want, memGroupHelp)
		}
	}
	memDMHelp := send("single", "alice", "/help")
	if strings.Contains(memDMHelp, "@我") || !strings.Contains(memDMHelp, "/new 你的问题") || !strings.Contains(memDMHelp, "/help all") {
		t.Fatalf("member DM /help mismatch:\n%s", memDMHelp)
	}
	memAllHelp := send("group", "alice", "/帮助 全部")
	for _, want := range []string{"/last", "/continue", "/long 你的问题", "/faq list", "/doc", "/whoami"} {
		if !strings.Contains(memAllHelp, want) {
			t.Fatalf("member /帮助 全部 missing %q:\n%s", want, memAllHelp)
		}
	}
	admDMHelp := send("single", "admin1", "/help")
	for _, want := range []string{"/groups", "/whoami", "/member", "目标群"} {
		if !strings.Contains(admDMHelp, want) {
			t.Fatalf("admin DM /help missing %q:\n%s", want, admDMHelp)
		}
	}

	// 2. UX-03: Distinct queue messages for same-user follow-up vs cross-user capacity wait.
	tr1 := &mockTransport{}
	trSame := &streamFrameCaptureTransport{frames: make(chan string, 4)}
	trOther := &streamFrameCaptureTransport{frames: make(chan string, 4)}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sendMsg(b, tr1, "room", "group", "alice", "q-1", "第一条慢问题", "")
	}()
	<-entered

	wg.Add(2)
	go func() {
		defer wg.Done()
		b.HandleMessage(t.Context(), trSame, &wecom.IncomingMessage{
			BotName: "main", ChatID: "room", ChatType: "group", UserID: "alice", MsgID: "q-same", Text: "同人追问第二条",
			ReplyCtx: wecom.ReplyContext{ReqID: "q-same", ChatID: "room", ChatType: "group", UserID: "alice"},
		})
	}()
	go func() {
		defer wg.Done()
		b.HandleMessage(t.Context(), trOther, &wecom.IncomingMessage{
			BotName: "main", ChatID: "room", ChatType: "group", UserID: "bob", MsgID: "q-other", Text: "跨人等待并发名额",
			ReplyCtx: wecom.ReplyContext{ReqID: "q-other", ChatID: "room", ChatType: "group", UserID: "bob"},
		})
	}()

	var sameStart, otherStart string
	select {
	case sameStart = <-trSame.frames:
	case <-time.After(2 * time.Second):
		close(release)
		wg.Wait()
		t.Fatal("timed out waiting for same-user queue stream frame")
	}
	select {
	case otherStart = <-trOther.frames:
	case <-time.After(2 * time.Second):
		close(release)
		wg.Wait()
		t.Fatal("timed out waiting for cross-user queue stream frame")
	}
	if !strings.Contains(sameStart, "你的上一条问题还在处理，这条会按顺序继续。发 /stop 可停止你在本群的任务。") {
		close(release)
		wg.Wait()
		t.Fatalf("same-user queue prompt mismatch: %q", sameStart)
	}
	if !strings.Contains(otherStart, "当前任务较多，已为你排队。轮到你时会自动处理，发 /stop 可取消。") {
		close(release)
		wg.Wait()
		t.Fatalf("cross-user capacity queue prompt mismatch: %q", otherStart)
	}
	close(release)
	wg.Wait()
}

func TestPinRawAndMaskedQuoteMatchSameReview(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	body := "订单通知发往 qa@example.com 后退信，请核查地址是否正确。" + strings.Repeat("只有满足资格才能申请。", 63)
	b, a, tr := newScenarioHarness(t, func(context.Context, agent.TurnRequest, agent.EventFunc) (*agent.TurnResult, error) {
		return &agent.TurnResult{ThreadID: "th", Answer: body}, nil
	}, func(c *config.Config) { c.GroupMode = "trusted"; c.Access.RawRoles = []string{"admin"} })
	d := &blockingDraftAdapter{scenarioAdapter: a}
	b.engine.Register(d)
	send := chatCommandSender(t, b, tr)
	send("group", "admin1", "/init")
	got := send("group", "admin1", "订单通知为何失败")
	r, err := b.store.LatestReplyInChat("room")
	if err != nil || r == nil || !strings.Contains(got, "qa@example.com") || strings.Contains(r.Answer, "qa@example.com") {
		t.Fatal("expected a masked history and original delivered answer")
	}
	send("group", "admin1", "/feedback good")
	sendMsg(b, tr, "room", "group", "admin1", "raw-quote", "/pin", got)
	if out := send("group", "admin1", "/review pin "+r.StreamID[:10]); out != faqAlreadyPinned || workspace.CountFAQ(b.ws.ReadFAQ("room")) != 1 || d.draftHits.Load() != 1 {
		t.Fatalf("duplicate: %s, calls %d", out, d.draftHits.Load())
	}
}
