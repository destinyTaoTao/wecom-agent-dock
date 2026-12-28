package wecom

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

type timedFrame struct {
	at       time.Time
	content  string
	finish   bool
	feedback bool
}

type timedTransport struct {
	mu       sync.Mutex
	frames   []timedFrame
	sentMsgs []string
	notify   chan timedFrame
	delay    time.Duration
	pacer    *OutboundPacer
}

func (t *timedTransport) ReplyStreamFrame(_ context.Context, rctx ReplyContext, _ string, content string, finish, attachFeedback bool) error {
	if t.delay > 0 {
		time.Sleep(t.delay)
	}
	if !finish && t.pacer != nil && !t.pacer.TryProgress(rctx.ChatID) {
		return errThrottled
	}
	f := timedFrame{
		at:       time.Now(),
		content:  content,
		finish:   finish,
		feedback: attachFeedback,
	}
	t.mu.Lock()
	t.frames = append(t.frames, f)
	t.mu.Unlock()
	if t.notify != nil {
		select {
		case t.notify <- f:
		default:
		}
	}
	return nil
}

func (t *timedTransport) SendMarkdownConfirmed(_ context.Context, _ ReplyContext, content, _ string) (int, int, error) {
	t.mu.Lock()
	t.sentMsgs = append(t.sentMsgs, content)
	t.mu.Unlock()
	return 1, 1, nil
}

func waitFrame(t *testing.T, ch <-chan timedFrame, timeout time.Duration, label string) timedFrame {
	t.Helper()
	select {
	case f := <-ch:
		return f
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for %s", label)
		return timedFrame{}
	}
}

func TestStreamResponderFirstStageSpacingAndSubsequentThrottle(t *testing.T) {
	tr := &timedTransport{notify: make(chan timedFrame, 16)}
	cfg := StreamConfig{
		StreamWindow:      5 * time.Second,
		StreamGraceWindow: 7 * time.Second,
		StreamDetachGuard: 100 * time.Millisecond,
		ProgressInterval:  5 * time.Second,
		MinUpdateSpacing:  300 * time.Millisecond,
		FirstStageSpacing: 60 * time.Millisecond,
		MaxStreamBytes:    2000,
		EnableFeedback:    true,
	}
	sr := NewStreamResponderWithConfig(context.Background(), tr, ReplyContext{ReqID: "r-fast", ChatID: "c-fast"}, cfg)
	sr.Start("正在排查")
	f1 := waitFrame(t, tr.notify, time.Second, "initial frame")
	if !f1.feedback || f1.finish {
		t.Fatalf("unexpected initial frame: %+v", f1)
	}

	// Multiple rapid updates before the first accelerated flush must NOT push the first flush back to MinUpdateSpacing.
	sr.UpdateStage("🔍 正在检索代码")
	time.Sleep(15 * time.Millisecond)
	sr.UpdateStage("🗄️ 正在查询数据库")

	f2 := waitFrame(t, tr.notify, 220*time.Millisecond, "first accelerated stage frame")
	gap1 := f2.at.Sub(f1.at)
	if gap1 < 40*time.Millisecond || gap1 >= 220*time.Millisecond {
		t.Fatalf("first stage refresh gap=%v, want ~60ms (< MinUpdateSpacing 300ms)", gap1)
	}
	if !strings.Contains(f2.content, "正在查询数据库") {
		t.Fatalf("expected latest stage in accelerated frame, got %q", f2.content)
	}

	// Subsequent stage/preview updates must strictly honor MinUpdateSpacing (300ms).
	sr.UpdateStage("🧪 正在分析日志")
	select {
	case early := <-tr.notify:
		t.Fatalf("second update fired too early after %v: %+v", early.at.Sub(f2.at), early)
	case <-time.After(170 * time.Millisecond):
	}
	sr.UpdatePreview("初步结论：索引未命中导致慢查询")

	f3 := waitFrame(t, tr.notify, 400*time.Millisecond, "throttled third frame")
	gap2 := f3.at.Sub(f2.at)
	if gap2 < 240*time.Millisecond {
		t.Fatalf("subsequent update violated MinUpdateSpacing (300ms): gap=%v", gap2)
	}
	if !strings.Contains(f3.content, "索引未命中") {
		t.Fatalf("expected preview content in third frame, got %q", f3.content)
	}

	inline, err := sr.Finish(context.Background(), "最终排查结论")
	if err != nil || !inline {
		t.Fatalf("Finish failed: inline=%v err=%v", inline, err)
	}
}

func TestStreamResponderFirstPreviewBoostThenThrottle(t *testing.T) {
	tr := &timedTransport{notify: make(chan timedFrame, 16)}
	cfg := StreamConfig{
		StreamWindow:      5 * time.Second,
		StreamGraceWindow: 7 * time.Second,
		StreamDetachGuard: 100 * time.Millisecond,
		ProgressInterval:  5 * time.Second,
		MinUpdateSpacing:  280 * time.Millisecond,
		FirstStageSpacing: 50 * time.Millisecond,
		MaxStreamBytes:    2000,
		EnableFeedback:    true,
	}
	sr := NewStreamResponderWithConfig(context.Background(), tr, ReplyContext{ReqID: "r-prev", ChatID: "c-prev"}, cfg)
	sr.Start("正在思考")
	f1 := waitFrame(t, tr.notify, time.Second, "initial frame")

	sr.UpdatePreview("第一段输出")
	f2 := waitFrame(t, tr.notify, 200*time.Millisecond, "first accelerated preview")
	if gap := f2.at.Sub(f1.at); gap >= 200*time.Millisecond {
		t.Fatalf("expected accelerated first preview (<200ms), got %v", gap)
	}
	if !strings.Contains(f2.content, "第一段输出") {
		t.Fatalf("unexpected first preview content: %q", f2.content)
	}

	sr.UpdatePreview("第一段输出\n第二段输出")
	select {
	case early := <-tr.notify:
		t.Fatalf("second preview fired before MinUpdateSpacing: gap=%v", early.at.Sub(f2.at))
	case <-time.After(150 * time.Millisecond):
	}
	f3 := waitFrame(t, tr.notify, 400*time.Millisecond, "second throttled preview")
	if gap := f3.at.Sub(f2.at); gap < 220*time.Millisecond {
		t.Fatalf("second preview violated MinUpdateSpacing: gap=%v", gap)
	}

	if _, err := sr.Finish(context.Background(), "完整回复"); err != nil {
		t.Fatalf("Finish failed: %v", err)
	}
}

func TestStreamResponderFirstStageFallbackToMinUpdateSpacing(t *testing.T) {
	for _, tc := range []struct {
		name              string
		firstStageSpacing time.Duration
	}{
		{name: "zero_falls_back", firstStageSpacing: 0},
		{name: "negative_falls_back", firstStageSpacing: -time.Second},
		{name: "larger_capped_to_min", firstStageSpacing: 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := &timedTransport{notify: make(chan timedFrame, 8)}
			cfg := StreamConfig{
				StreamWindow:      5 * time.Second,
				StreamGraceWindow: 7 * time.Second,
				StreamDetachGuard: 100 * time.Millisecond,
				ProgressInterval:  5 * time.Second,
				MinUpdateSpacing:  220 * time.Millisecond,
				FirstStageSpacing: tc.firstStageSpacing,
				MaxStreamBytes:    2000,
			}
			sr := NewStreamResponderWithConfig(context.Background(), tr, ReplyContext{ReqID: "r-fb", ChatID: "c-fb"}, cfg)
			sr.Start("初始化")
			f1 := waitFrame(t, tr.notify, time.Second, "initial frame")

			sr.UpdateStage("阶段一")
			select {
			case early := <-tr.notify:
				t.Fatalf("fallback stage fired too early: gap=%v", early.at.Sub(f1.at))
			case <-time.After(120 * time.Millisecond):
			}
			f2 := waitFrame(t, tr.notify, 350*time.Millisecond, "fallback stage frame")
			if gap := f2.at.Sub(f1.at); gap < 170*time.Millisecond || gap > 500*time.Millisecond {
				t.Fatalf("expected fallback spacing ~220ms, got %v", gap)
			}
			if _, err := sr.Finish(context.Background(), "done"); err != nil {
				t.Fatalf("Finish failed: %v", err)
			}
		})
	}
}

func TestStreamResponderRespectsQuotaAndInFlightUpdate(t *testing.T) {
	// 1. Update arriving while frame #1 is in flight must not be lost for ProgressInterval.
	tr := &timedTransport{
		notify: make(chan timedFrame, 16),
		delay:  40 * time.Millisecond,
	}
	cfg := StreamConfig{
		StreamWindow:      5 * time.Second,
		StreamGraceWindow: 7 * time.Second,
		StreamDetachGuard: 100 * time.Millisecond,
		ProgressInterval:  5 * time.Second,
		MinUpdateSpacing:  260 * time.Millisecond,
		FirstStageSpacing: 60 * time.Millisecond,
		MaxStreamBytes:    2000,
	}
	sr := NewStreamResponderWithConfig(context.Background(), tr, ReplyContext{ReqID: "r-inflight", ChatID: "c-inflight"}, cfg)
	doneStart := make(chan struct{})
	go func() {
		sr.Start("正在准备")
		close(doneStart)
	}()
	time.Sleep(15 * time.Millisecond)
	sr.UpdateStage("⚡ 工具已启动")
	<-doneStart

	f1 := waitFrame(t, tr.notify, time.Second, "frame 1")
	f2 := waitFrame(t, tr.notify, 250*time.Millisecond, "in-flight stage refresh")
	if !strings.Contains(f2.content, "工具已启动") {
		t.Fatalf("expected in-flight stage update to be flushed, got %q", f2.content)
	}
	if gap := f2.at.Sub(f1.at); gap >= 250*time.Millisecond {
		t.Fatalf("expected fast flush after in-flight Start, got %v", gap)
	}
	if _, err := sr.Finish(context.Background(), "ok"); err != nil {
		t.Fatalf("Finish failed: %v", err)
	}

	// 2. OutboundPacer still hard-caps progress frames within a custom 20/min budget (15 progress + 5 reserved).
	pacer := NewOutboundPacer(20, 900)
	trQ := &timedTransport{pacer: pacer}
	cfgQ := StreamConfig{
		StreamWindow:      5 * time.Second,
		StreamGraceWindow: 7 * time.Second,
		StreamDetachGuard: 100 * time.Millisecond,
		ProgressInterval:  10 * time.Millisecond,
		MinUpdateSpacing:  10 * time.Millisecond,
		FirstStageSpacing: 5 * time.Millisecond,
		MaxStreamBytes:    2000,
	}
	srQ := NewStreamResponderWithConfig(context.Background(), trQ, ReplyContext{ReqID: "r-quota", ChatID: "quota-room"}, cfgQ)
	srQ.Start("开始")
	for i := 0; i < 25; i++ {
		srQ.UpdateStage("阶段-" + string(rune('A'+i)))
		time.Sleep(12 * time.Millisecond)
	}
	if _, err := srQ.Finish(context.Background(), "最终结果"); err != nil {
		t.Fatalf("Finish failed under quota: %v", err)
	}
	trQ.mu.Lock()
	progressCount := 0
	for _, f := range trQ.frames {
		if !f.finish {
			progressCount++
		}
	}
	trQ.mu.Unlock()
	if progressCount > 15 {
		t.Fatalf("progress frames exceeded 15/min cap: got %d", progressCount)
	}
	// Reserved 5 final slots remain available immediately.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	for i := 0; i < 5; i++ {
		if err := pacer.Wait(ctx, "quota-room"); err != nil {
			t.Fatalf("reserved final slot %d blocked: %v", i, err)
		}
	}
}

func TestStreamResponderDetachAndSealWithFirstStageSpacing(t *testing.T) {
	tr := &timedTransport{notify: make(chan timedFrame, 16)}
	cfg := StreamConfig{
		StreamWindow:      110 * time.Millisecond,
		StreamGraceWindow: 180 * time.Millisecond,
		StreamDetachGuard: 20 * time.Millisecond,
		ProgressInterval:  500 * time.Millisecond,
		MinUpdateSpacing:  300 * time.Millisecond,
		FirstStageSpacing: 35 * time.Millisecond,
		MaxStreamBytes:    1000,
		EnableFeedback:    true,
	}
	sr := NewStreamResponderWithConfig(context.Background(), tr, ReplyContext{ReqID: "r-det", ChatID: "c-det"}, cfg)
	sr.Start("正在排查")
	_ = waitFrame(t, tr.notify, time.Second, "initial frame")

	// First accelerated update fires well before StreamWindow.
	sr.UpdateStage("🔍 读取日志")
	f2 := waitFrame(t, tr.notify, 100*time.Millisecond, "first accelerated update")
	if f2.finish || !strings.Contains(f2.content, "读取日志") {
		t.Fatalf("unexpected second frame: %+v", f2)
	}

	// Second update scheduled beyond StreamWindow must be clamped to seal cleanly at StreamWindow.
	sr.UpdateStage("🗄️ 深度分析")
	seal := waitFrame(t, tr.notify, 300*time.Millisecond, "detach seal frame")
	if !seal.finish || !strings.Contains(seal.content, "已转后台继续处理") {
		t.Fatalf("expected detach seal frame at StreamWindow, got %+v", seal)
	}
	if !sr.Detached() {
		t.Fatal("expected stream to be marked detached after StreamWindow")
	}

	inline, err := sr.Finish(context.Background(), "后台完成结论")
	if err != nil || inline {
		t.Fatalf("expected proactive delivery after detach, got inline=%v err=%v", inline, err)
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.sentMsgs) != 1 || !strings.Contains(tr.sentMsgs[0], "后台完成结论") {
		t.Fatalf("expected proactive message, got %+v", tr.sentMsgs)
	}
}

func TestAdaptiveUpdateSpacingAndDefaultConfig(t *testing.T) {
	if got := AdaptiveUpdateSpacing(0); got != 1500*time.Millisecond {
		t.Fatalf("active=0: got %v, want 1.5s", got)
	}
	if got := AdaptiveUpdateSpacing(1); got != 1500*time.Millisecond {
		t.Fatalf("active=1: got %v, want 1.5s", got)
	}
	if got := AdaptiveUpdateSpacing(2); got != 2500*time.Millisecond {
		t.Fatalf("active=2: got %v, want 2.5s", got)
	}
	if got := AdaptiveUpdateSpacing(3); got != 4*time.Second {
		t.Fatalf("active=3: got %v, want 4s", got)
	}
	if got := AdaptiveUpdateSpacing(8); got != 4*time.Second {
		t.Fatalf("active=8: got %v, want 4s", got)
	}

	def := defaultStreamConfig(0, true)
	if def.FirstStageSpacing != DefaultFirstStageSpacing {
		t.Fatalf("default FirstStageSpacing=%v, want %v", def.FirstStageSpacing, DefaultFirstStageSpacing)
	}
	if def.MinUpdateSpacing != DefaultProgressMinSpacing {
		t.Fatalf("default MinUpdateSpacing=%v, want %v", def.MinUpdateSpacing, DefaultProgressMinSpacing)
	}
}

type lateSealTransport struct {
	timedTransport
	sealBudget time.Duration
}

func (t *lateSealTransport) ReplyStreamFrame(ctx context.Context, r ReplyContext, id, text string, finish, feedback bool) error {
	if finish {
		deadline, _ := ctx.Deadline()
		t.sealBudget = time.Until(deadline)
	}
	return t.timedTransport.ReplyStreamFrame(ctx, r, id, text, finish, feedback)
}

func TestSlowProgressAndLateAnswerLimitSealDelay(t *testing.T) {
	if got := progressLabel("📄 正在读取飞书文档", "", time.Minute+9*time.Second); strings.Count(got, "📄") != 1 || strings.Contains(got, "⏳") || !strings.Contains(got, "1m9s") || !strings.Contains(got, "无需重复") {
		t.Fatal(got)
	}
	tr := &lateSealTransport{}
	cfg := defaultStreamConfig(time.Second, false)
	cfg.MentionPrefix = "<@member> "
	cfg.MentionDetached = true
	s := NewStreamResponderWithConfig(context.Background(), tr, ReplyContext{ChatID: "g"}, cfg)
	s.started = time.Now().Add(-cfg.StreamGraceWindow - time.Minute)
	s.sent = true
	inline, err := s.Finish(context.Background(), "后台结论")
	if err != nil || inline || len(tr.frames) != 1 || tr.sealBudget <= 0 || tr.sealBudget > time.Second || len(tr.sentMsgs) != 1 || !strings.HasPrefix(tr.sentMsgs[0], "<@member> 📌 ") || !strings.Contains(tr.sentMsgs[0], "后台结论") {
		t.Fatalf("late finish: %v %v %+v %+v", inline, err, tr.frames, tr.sentMsgs)
	}
}

func TestStreamResponderGuardsConcurrentTimerDuplicates(t *testing.T) {
	tr := &timedTransport{notify: make(chan timedFrame, 16), delay: 25 * time.Millisecond}
	cfg := StreamConfig{
		StreamWindow:      5 * time.Second,
		StreamGraceWindow: 7 * time.Second,
		StreamDetachGuard: 100 * time.Millisecond,
		ProgressInterval:  5 * time.Second,
		MinUpdateSpacing:  120 * time.Millisecond,
		FirstStageSpacing: 40 * time.Millisecond,
		MaxStreamBytes:    2000,
	}
	sr := NewStreamResponderWithConfig(context.Background(), tr, ReplyContext{ReqID: "r-dup", ChatID: "c-dup"}, cfg)
	sr.Start("初始")
	_ = waitFrame(t, tr.notify, time.Second, "initial frame")

	// Trigger concurrent sendProgressNow invocations right after spacing elapses.
	sr.UpdateStage("阶段一")
	time.Sleep(45 * time.Millisecond)
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sr.sendProgressNow()
		}()
	}
	wg.Wait()
	time.Sleep(30 * time.Millisecond)
	if _, err := sr.Finish(context.Background(), "完成"); err != nil {
		t.Fatalf("Finish failed: %v", err)
	}

	tr.mu.Lock()
	defer tr.mu.Unlock()
	var progress []timedFrame
	for _, f := range tr.frames {
		if !f.finish {
			progress = append(progress, f)
		}
	}
	if len(progress) != 2 {
		t.Fatalf("expected exactly 2 progress frames (initial + one stage), got %d: %+v", len(progress), progress)
	}
}
