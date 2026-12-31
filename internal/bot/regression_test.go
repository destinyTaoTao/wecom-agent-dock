package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/workspace"
)

func TestRevokingLastMemberAndRoleRefresh(t *testing.T) {
	b, a, tr := fixture(t)
	send := func(id, user, text string) { dispatch(b, tr, id, user, text) }
	send("1", "owner", "/init")
	send("2", "owner", "/allow a")
	send("3", "b", "first")
	if len(a.calls) != 0 {
		t.Fatal("invalid setup")
	}
	send("4", "owner", "/deny a")
	send("5", "b", "second")

	if len(a.calls) > 0 {
		t.Error("access expanded")
	}
	send("6", "owner", "/allow all confirm")
	send("7", "c", "first")
	send("8", "owner", "/role qa")
	send("9", "c", "second")
	r := a.calls[len(a.calls)-1]

	if r.ThreadID == "" || !strings.Contains(r.UserPrompt, "QA") {
		t.Error("new role missing from Codex stdin")
	}
}

type pendingAdapter struct {
	fakeAdapter
	active, release chan struct{}
}

func (p *pendingAdapter) RunOneShot(ctx context.Context, r agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
	close(p.active)
	select {
	case <-p.release:
		return &agent.TurnResult{ThreadID: "old", Answer: "old project"}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestChangeDirCancelsOldTurn(t *testing.T) {
	b, _, tr := fixture(t)
	b.cfg.Repos = map[string]string{"other": t.TempDir()}
	st := b.store
	p := &pendingAdapter{fakeAdapter: fakeAdapter{name: "codex"}, active: make(chan struct{}), release: make(chan struct{})}
	b.engine.Register(p)
	send := func(id, user, text string) { dispatch(b, tr, id, user, text) }
	send("1", "owner", "/init")
	done := make(chan struct{})
	go func() { defer close(done); send("2", "member", "first") }()
	select {
	case <-p.active:
	case <-time.After(3 * time.Second):
		t.Fatal("turn not started")
	}
	send("3", "owner", "/dir other")
	close(p.release)
	<-done
	g, e := st.GetGroup("g")
	if e != nil || g.RepoAlias != "other" {
		t.Fatal("invalid setup")
	}
	s, e := st.GetSession("g", "member", "codex")
	if e != nil {
		t.Fatal(e)
	}
	if s != nil && s.ThreadID == "old" {
		t.Errorf("thread restored after dir change, last reply=%q", tr.latest())
	}
}

type faultTransport struct {
	mockTransport
	reject  bool
	started chan struct{}
	once    sync.Once
}

func (m *faultTransport) ReplyStreamFrame(ctx context.Context, r wecom.ReplyContext, id, text string, final, feedback bool) error {
	if !final && m.started != nil {
		m.once.Do(func() { close(m.started) })
	}
	if final && m.reject {
		return errors.New("ACK lost")
	}
	return m.mockTransport.ReplyStreamFrame(ctx, r, id, text, final, feedback)
}

func fixture(t *testing.T) (*Bot, *fakeAdapter, *faultTransport) {
	t.Helper()
	d := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.DataDir = d
	cfg.ProjectRoot = d
	cfg.Admins = []string{"owner"}
	cfg.Concurrency.RateLimitPerMin = 100
	st, e := store.Open(filepath.Join(d, "bot.db"))
	if e != nil {
		t.Fatal(e)
	}
	eng := agent.NewEngine(cfg.Agents, agent.PoolOptions{})
	a := &fakeAdapter{name: "codex"}
	eng.Register(a)
	b, e := New(cfg, st, workspace.NewManager(d, "x"), eng)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { b.Stop(); st.Close() })
	return b, a, &faultTransport{}
}

func dispatch(b *Bot, tr wecom.Transport, id, user, text string, imgs ...wecom.MediaAttachment) {
	b.HandleMessage(context.Background(), tr, &wecom.IncomingMessage{ChatID: "g", ChatType: "group", UserID: user, MsgID: id, Text: text, Images: imgs, ReplyCtx: wecom.ReplyContext{ReqID: id, ChatID: "g"}})
}

func TestCachedRecoveryNoReplayAndReset(t *testing.T) {
	b, a, tr := fixture(t)
	dispatch(b, tr, "1", "owner", "/init")
	tr.reject = true
	dispatch(b, tr, "2", "member", "first")
	tr.reject = false
	if r, _ := b.store.LatestReplyInChat("g"); r != nil {
		t.Fatal("unconfirmed answer in group QA")
	}
	dispatch(b, tr, "3", "other", "/last")
	if strings.Contains(tr.latest(), "OrderService") {
		t.Fatal("cross-user recovery")
	}
	dispatch(b, tr, "4", "member", "/continue")
	if len(a.calls) != 1 || !strings.Contains(tr.latest(), "OrderService") {
		t.Fatal("replay or missing cache", tr.latest())
	}
	dispatch(b, tr, "5", "member", "/continue")
	if len(a.calls) != 2 || a.calls[1].ThreadID == "" || !a.calls[1].NoReplay {
		t.Fatal("continuation lost original thread")
	}
	dispatch(b, tr, "6", "member", "/reset")
	dispatch(b, tr, "7", "member", "/last")
	dispatch(b, tr, "8", "member", "/continue")
	if len(a.calls) != 2 || strings.Contains(tr.latest(), "OrderService") {
		t.Fatal("reset retained previous state")
	}
}

func TestAttachmentTextCoalesce(t *testing.T) {
	b, a, tr := fixture(t)
	b.cfg.Concurrency.MergeWindowMS = 1500
	dispatch(b, tr, "1", "owner", "/init")
	tr.started = make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		dispatch(b, tr, "2", "member", "", wecom.MediaAttachment{FileName: "a.png", Data: []byte("fake")})
	}()
	select {
	case <-tr.started:
	case <-time.After(3 * time.Second):
		t.Fatal("no initial progress")
	}
	dispatch(b, tr, "3", "member", "explain")
	<-done
	if len(a.calls) != 1 || len(a.calls[0].ImagePaths) != 1 || a.calls[0].PromptInput.Question != "explain" {
		t.Fatal("attachment and followup not grouped")
	}
}

func TestProjectsEndToEnd(t *testing.T) {
	b, a, tr := fixture(t)
	for _, name := range []string{"alpha", "beta"} {
		dir := t.TempDir()
		b.cfg.Repos[name] = dir
		for _, args := range [][]string{{"init", "-b", "main"}, {"-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", name}} {
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			if err := cmd.Run(); err != nil {
				t.Fatal(err)
			}
		}
	}
	dispatch(b, tr, "1", "owner", "/init alpha main")
	dispatch(b, tr, "2", "owner", "/项目 添加 beta main")
	dispatch(b, tr, "3", "owner", "/项目 列表")
	if !strings.Contains(tr.latest(), "alpha") || !strings.Contains(tr.latest(), "beta") {
		t.Fatal(tr.latest())
	}
	dispatch(b, tr, "4", "owner", "/项目 同步")
	if !strings.Contains(tr.latest(), "同步完成") {
		t.Fatal(tr.latest())
	}
	dispatch(b, tr, "5", "member", "verify")
	if len(a.calls) != 1 || len(a.calls[0].ExtraDirs) != 1 || !strings.Contains(tr.latest(), "beta @ main") || !strings.Contains(a.calls[0].UserPrompt, "alpha @ main") {
		t.Fatal(tr.latest())
	}
}

func TestConcurrentAdminUpdates(t *testing.T) {
	b, _, tr := fixture(t)
	dispatch(b, tr, "1", "owner", "/init")
	var wg sync.WaitGroup
	for i, cmd := range []string{"/off", "/pin answer", "/role qa", "/context append extra", "/deny member"} {
		wg.Add(1)
		go func() { defer wg.Done(); dispatch(b, tr, fmt.Sprint(i+2), "owner", cmd) }()
	}
	wg.Wait()
	g, e := b.store.GetGroup("g")
	if e != nil || g == nil || g.Enabled || g.Role != "qa" || len(g.BlockedUsers) != 1 {
		t.Fatal("concurrent update lost", g, e)
	}
}

// Exercise subscription, ordered admission, authorization, actual HTTP download,
// duplicate suppression, same-user follow-up and ACKs without any real chat or model.
func TestGatewayLoopback(t *testing.T) {
	b, a, _ := fixture(t)
	b.cfg.Concurrency.MergeWindowMS = 0
	var requests atomic.Int32
	media := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Write([]byte("fake png"))
	}))
	defer media.Close()
	results := make(chan error, 1)
	var up websocket.Upgrader
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, e := up.Upgrade(w, r, nil)
		if e != nil {
			results <- e
			return
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(7 * time.Second))
		var f wecom.Frame
		if e = conn.ReadJSON(&f); e != nil {
			results <- e
			return
		}
		zero := 0
		ack := func() error { return conn.WriteJSON(wecom.Frame{Headers: f.Headers, ErrCode: &zero}) }
		if e = ack(); e != nil {
			results <- e
			return
		}
		send := func(id, user, text string) error {
			v := map[string]any{"msgid": id, "chattype": "group", "chatid": "room", "from": map[string]string{"userid": user}, "msgtype": "text", "text": map[string]string{"content": text}}
			if text == "" {
				v["msgtype"] = "image"
				v["image"] = map[string]string{"url": media.URL}
			}
			raw, _ := json.Marshal(v)
			return conn.WriteJSON(wecom.Frame{Cmd: "aibot_msg_callback", Headers: wecom.FrameHeaders{ReqID: id}, Body: raw})
		}
		receive := func(want string) error {
			for {
				if e := conn.ReadJSON(&f); e != nil {
					return e
				}
				var msg struct {
					Stream struct {
						Finish  bool
						Content string
					}
				}
				if e := json.Unmarshal(f.Body, &msg); e != nil {
					return e
				}
				if e := ack(); e != nil {
					return e
				}
				if msg.Stream.Finish {
					if f.Headers.ReqID != want {
						return fmt.Errorf("final frame order %s want %s", f.Headers.ReqID, want)
					}
					return nil
				}
			}
		}
		for _, item := range [][3]string{{"unauthorized", "member", ""}, {"init", "owner", "/init"}} {
			if e = send(item[0], item[1], item[2]); e == nil {
				e = receive(item[0])
			}
			if e != nil {
				results <- e
				return
			}
		}
		for _, id := range []string{"first", "first", "second"} {
			text := ""
			if id == "second" {
				text = "followup"
			}
			if e = send(id, "member", text); e != nil {
				results <- e
				return
			}
		}
		if e = receive("first"); e == nil {
			e = receive("second")
		}
		results <- e
		_ = conn.ReadJSON(&f)
	}))
	defer server.Close()
	b.cfg.Bots = []config.BotConfig{{Name: "main", WSURL: "ws" + strings.TrimPrefix(server.URL, "http"), BotID: "fake", BotSecret: "fixture"}}
	if e := b.Start(context.Background()); e != nil {
		t.Fatal(e)
	}
	defer b.Stop()
	select {
	case e := <-results:
		if e != nil {
			t.Fatal(e)
		}
	case <-time.After(9 * time.Second):
		t.Fatal("gateway timeout")
	}
	// The peer has written the final ACK, but the client may still be processing it.
	deadline := time.Now().Add(3 * time.Second)
	for {
		stats, err := b.store.QueryStats(time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		last, err := b.store.LatestReplyInChat("room")
		if err != nil {
			t.Fatal(err)
		}
		if stats.SuccessCount == 2 && stats.ErrorCount == 0 && last != nil && last.Question == "followup" {
			break
		}
		if stats.ErrorCount != 0 || time.Now().After(deadline) {
			t.Fatalf("final ACK not committed: successes=%d errors=%d last=%+v", stats.SuccessCount, stats.ErrorCount, last)
		}
		time.Sleep(5 * time.Millisecond)
	}
	b.Stop()
	if requests.Load() != 1 || len(a.calls) != 2 || len(a.calls[0].ImagePaths) != 1 || a.calls[1].ThreadID == "" {
		t.Fatal("unexpected gateway behavior", requests.Load(), len(a.calls))
	}
}

type interruptedAdapter struct{ fakeAdapter }

func (a *interruptedAdapter) RunOneShot(ctx context.Context, r agent.TurnRequest, emit agent.EventFunc) (*agent.TurnResult, error) {
	if r.ThreadID == "" {
		return &agent.TurnResult{ThreadID: "partial", Answer: "not complete"}, errors.New("disconnected")
	}
	return a.fakeAdapter.RunOneShot(ctx, r, emit)
}

func TestExplicitContinuationAfterInterruptedFirstTurn(t *testing.T) {
	b, _, tr := fixture(t)
	a := &interruptedAdapter{fakeAdapter{name: "codex"}}
	b.engine.Register(a)
	dispatch(b, tr, "1", "owner", "/init")
	dispatch(b, tr, "2", "user", "question")
	if strings.Contains(tr.latest(), "not complete") || !strings.Contains(tr.latest(), "/continue") {
		t.Fatal(tr.latest())
	}
	dispatch(b, tr, "3", "user", "/continue")
	if len(a.calls) != 1 || a.calls[0].ThreadID != "partial" || !a.calls[0].NoReplay {
		t.Fatal("manual continuation started a new turn")
	}
}

func TestRestrictedSkillIndex(t *testing.T) {
	b, a, tr := fixture(t)
	b.cfg.ReadOnlySkills = map[string]string{"demo-data-query": "SIT 数据查询"}
	dispatch(b, tr, "1", "owner", "/init")
	dispatch(b, tr, "2", "owner", "查数据")
	if len(a.calls) != 1 {
		t.Fatal("turn missing")
	}
	r := a.calls[0]
	if !strings.Contains(r.UserPrompt, "demo-data-query") || !strings.Contains(r.UserPrompt, "SKILL.md") || len(r.SkillDirs) == 0 || filepath.Base(r.SkillDirs[0]) != "demo-data-query" {
		t.Fatal("restricted skill not mounted")
	}
	for _, d := range r.ExtraDirs {
		if filepath.Base(d) == "demo-data-query" {
			t.Fatal("skill directory should be kept separate from business ExtraDirs")
		}
	}
}

// Exercise the real Claude workspace contract without starting a model.
type localClaudeProbe struct{ fakeAdapter }

func (a *localClaudeProbe) Capabilities() agent.Capabilities {
	return agent.NewClaudeAdapter(config.ClaudeConfig{}).Capabilities()
}
func TestUnboundGroupAvoidsImplicitRootScans(t *testing.T) {
	b, _, tr := fixture(t)
	root := t.TempDir()
	project := filepath.Join(root, "orders")
	if err := os.Mkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	b.cfg.ProjectRoot = root
	b.cfg.Repos = map[string]string{"orders": project}
	a := &localClaudeProbe{fakeAdapter{name: "codex", nativeSys: true}}
	b.engine.Register(a)
	dispatch(b, tr, "1", "owner", "/init")
	dispatch(b, tr, "2", "member", "查下奖励")
	if len(a.calls) != 1 {
		t.Fatal("missing first turn")
	}
	r := a.calls[0]
	if r.WorkDir != r.GroupDir || !slices.Equal(r.ExtraDirs, []string{project}) || !strings.Contains(r.UserPrompt, "orders") || !strings.Contains(r.UserPrompt, root) {
		t.Fatal("implicit search still starts in project root or explicit access lost")
	}
	dispatch(b, tr, "3", "owner", "/dir orders")
	dispatch(b, tr, "4", "member", "查下奖励")
	if len(a.calls) != 2 || a.calls[1].WorkDir != project || slices.Contains(a.calls[1].ExtraDirs, root) {
		t.Fatal("bound project scope changed")
	}
}

type budgetProbe struct {
	fakeAdapter
	started   chan struct{}
	release   chan struct{}
	remaining time.Duration
}

func (p *budgetProbe) RunOneShot(ctx context.Context, r agent.TurnRequest, emit agent.EventFunc) (*agent.TurnResult, error) {
	if r.PromptInput.Question == "first" {
		close(p.started)
		select {
		case <-p.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	} else {
		deadline, _ := ctx.Deadline()
		p.remaining = time.Until(deadline)
	}
	return p.fakeAdapter.RunOneShot(ctx, r, emit)
}

func TestQueuedQuestionGetsItsOwnExecutionBudget(t *testing.T) {
	b, _, tr := fixture(t)
	b.cfg.Concurrency.TurnTimeoutSeconds = 5
	p := &budgetProbe{fakeAdapter: fakeAdapter{name: "codex"}, started: make(chan struct{}), release: make(chan struct{})}
	b.engine.Register(p)
	dispatch(b, tr, "1", "owner", "/init")
	first, second := make(chan struct{}), make(chan struct{})
	go func() { defer close(first); dispatch(b, tr, "2", "member", "first") }()
	select {
	case <-p.started:
	case <-time.After(2 * time.Second):
		t.Fatal("first did not start")
	}
	tr2 := &faultTransport{started: make(chan struct{})}
	go func() { defer close(second); dispatch(b, tr2, "3", "member", "next") }()
	select {
	case <-tr2.started:
	case <-time.After(2 * time.Second):
		close(p.release)
		t.Fatal("second not admitted")
	}
	time.Sleep(600 * time.Millisecond)
	close(p.release)
	<-first
	<-second
	if p.remaining < 4600*time.Millisecond {
		t.Fatalf("queue time consumed execution budget: %s", p.remaining)
	}
}

func TestHotFollowupLoadsCurrentSkillOnly(t *testing.T) {
	b, a, tr := fixture(t)
	b.cfg.ReadOnlySkills = map[string]string{"demo-data-query": "表结构", "demo-business-analysis": "业务"}
	b.cfg.ReadOnlySkillTriggers = map[string][]string{"demo-data-query": {"sit+哪些表"}, "demo-business-analysis": {"团队+gitnexus"}}
	for name := range b.cfg.ReadOnlySkills {
		dir := filepath.Join(b.cfg.DataDir, "skills", name)
		if e := os.MkdirAll(dir, 0700); e != nil {
			t.Fatal(e)
		}
		if e := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("verified-content-"+name), 0600); e != nil {
			t.Fatal(e)
		}
	}
	dispatch(b, tr, "1", "owner", "/init")
	for i, q := range []string{"你好", "看看 SIT6 的 activity 库有哪些表", "使用团队 GitNexus，分析商品业务的下单流程", "谢谢"} {
		dispatch(b, tr, fmt.Sprint(i+2), "member", q)
		r := a.calls[i]
		if i > 0 && r.ThreadID == "" {
			t.Fatal("lost thread")
		}
		if strings.Contains(r.UserPrompt, "verified-content-demo-data-query") != (i == 1) || strings.Contains(r.UserPrompt, "verified-content-demo-business-analysis") != (i == 2) {
			t.Fatalf("wrong skill at turn %d", i+1)
		}
	}
}

type concurrentWorktreeAdapter struct {
	fakeAdapter
	firstStarted chan struct{}
	releaseFirst chan struct{}
	once         sync.Once
}

func (c *concurrentWorktreeAdapter) RunOneShot(ctx context.Context, r agent.TurnRequest, emit agent.EventFunc) (*agent.TurnResult, error) {
	if r.PromptInput.Question == "first-holder" {
		c.once.Do(func() { close(c.firstStarted) })
		select {
		case <-c.releaseFirst:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return c.fakeAdapter.RunOneShot(ctx, r, emit)
}

func TestAutoTTLSyncSkipsRefreshDuringConcurrentTurn(t *testing.T) {
	b, _, tr := fixture(t)
	repo := t.TempDir()
	b.cfg.Repos["alpha"] = repo
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "initial"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
	}

	p := &concurrentWorktreeAdapter{
		fakeAdapter:  fakeAdapter{name: "codex"},
		firstStarted: make(chan struct{}),
		releaseFirst: make(chan struct{}),
	}
	b.engine.Register(p)
	dispatch(b, tr, "1", "owner", "/init alpha main")

	// Start User A so room.code.RLock() is held.
	trA := &faultTransport{}
	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		dispatch(b, trA, "2", "alice", "first-holder")
	}()
	select {
	case <-p.firstStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("first turn did not start")
	}

	// Expire TTL while alice still holds RLock, then dispatch bob concurrently.
	if err := b.store.UpdateGroupLastSync("g", time.Now().Add(-10*time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	trB := &faultTransport{}
	dispatch(b, trB, "3", "bob", "concurrent-question")
	close(p.releaseFirst)
	<-doneA

	if !strings.Contains(trB.latest(), "OrderService") {
		t.Fatalf("concurrent turn failed on expired TTL sync: %q", trB.latest())
	}
	if !strings.Contains(trA.latest(), "OrderService") {
		t.Fatalf("first turn failed: %q", trA.latest())
	}
}

func TestAttachmentDoesNotBustWarmSessionFingerprint(t *testing.T) {
	b, a, tr := fixture(t)
	b.cfg.Concurrency.MergeWindowMS = 0
	dispatch(b, tr, "1", "owner", "/init")
	dispatch(b, tr, "2", "member", "看图排查", wecom.MediaAttachment{FileName: "err.png", Data: []byte("fake")})
	dispatch(b, tr, "3", "member", "继续解释原因")

	if len(a.calls) != 2 {
		t.Fatalf("expected 2 calls, got %d", len(a.calls))
	}
	cl := agent.NewClaudeAdapter(config.ClaudeConfig{})
	fp1 := cl.SessionFingerprint(a.calls[0])
	fp2 := cl.SessionFingerprint(a.calls[1])
	if fp1 != fp2 {
		t.Fatalf("attachment changed warm-session fingerprint: %s vs %s (extra1=%v extra2=%v)", fp1, fp2, a.calls[0].ExtraDirs, a.calls[1].ExtraDirs)
	}
	for _, d := range a.calls[0].ExtraDirs {
		if strings.Contains(d, string(filepath.Separator)+"tmp"+string(filepath.Separator)) {
			t.Fatalf("per-message tmp dir leaked into ExtraDirs: %q", d)
		}
	}
}

func TestScopedReadOnlyMCPAndCustomSkillTriggers(t *testing.T) {
	b, a, tr := fixture(t)
	b.cfg.ReadOnlyMCP = map[string]config.ReadOnlyServer{
		"gitnexus":     {URL: "http://127.0.0.1:4173/mcp", Tools: []string{"query"}},
		"toolbox-sit3": {URL: "http://127.0.0.1:19083/mcp", Tools: []string{"redis-get"}, Scopes: []string{"sit3"}},
		"toolbox-sit6": {URL: "http://127.0.0.1:19085/mcp", Tools: []string{"redis-get"}, Scopes: []string{"sit6", "开发环境"}},
	}
	b.cfg.ReadOnlySkills = map[string]string{"custom-audit": "自定义审计"}
	b.cfg.ReadOnlySkillTriggers = map[string][]string{"custom-audit": {"资金+核对", "对账单"}}
	skillDir := filepath.Join(b.cfg.DataDir, "skills", "custom-audit")
	if err := os.MkdirAll(skillDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("custom-audit-body"), 0600); err != nil {
		t.Fatal(err)
	}

	dispatch(b, tr, "1", "owner", "/init")
	dispatch(b, tr, "2", "owner", "/context set 环境：SIT3 联调")
	dispatch(b, tr, "3", "member", "帮我做一下资金异常核对")
	dispatch(b, tr, "4", "member", "顺便对比下 SIT6 的缓存")

	if len(a.calls) != 2 {
		t.Fatalf("expected 2 calls, got %d", len(a.calls))
	}
	c1, c2 := a.calls[0], a.calls[1]
	if _, ok := c1.ReadOnlyMCP["gitnexus"]; !ok {
		t.Fatal("unscoped gitnexus missing")
	}
	if _, ok := c1.ReadOnlyMCP["toolbox-sit3"]; !ok {
		t.Fatal("context-scoped toolbox-sit3 missing")
	}
	if _, ok := c1.ReadOnlyMCP["toolbox-sit6"]; ok {
		t.Fatal("unrelated toolbox-sit6 should not be mounted")
	}
	if !strings.Contains(c1.UserPrompt, "custom-audit-body") {
		t.Fatal("custom skill trigger did not inject skill")
	}
	if _, ok := c2.ReadOnlyMCP["toolbox-sit6"]; !ok {
		t.Fatal("question-scoped toolbox-sit6 missing")
	}
	if c2.ThreadID == "" {
		t.Fatal("changing scoped MCP should still preserve thread continuity")
	}
}

func TestInlineResetAndChineseShortcuts(t *testing.T) {
	b, a, tr := fixture(t)
	dispatch(b, tr, "1", "owner", "/init")
	dispatch(b, tr, "2", "member", "第一个问题")
	if len(a.calls) != 1 || a.calls[0].ThreadID != "" {
		t.Fatalf("expected initial fresh turn, got %+v", a.calls)
	}
	dispatch(b, tr, "3", "member", "追问一句")
	if len(a.calls) != 2 || a.calls[1].ThreadID == "" {
		t.Fatalf("expected resumed turn, got %+v", a.calls)
	}
	// One-step explicit slash inline reset: clears session and runs the question immediately.
	dispatch(b, tr, "4", "member", "/新问题 商品下单报错了")
	if len(a.calls) != 3 || a.calls[2].ThreadID != "" || a.calls[2].PromptInput.Question != "商品下单报错了" {
		t.Fatalf("inline reset failed: %+v", a.calls[2])
	}
	// Chinese slash role shortcuts (admin only)
	dispatch(b, tr, "5", "owner", "/角色 pm")
	if !strings.Contains(tr.latest(), "`pm`") {
		t.Fatalf("expected pm role switch, got %q", tr.latest())
	}
	dispatch(b, tr, "6", "owner", "/角色 qa")
	if !strings.Contains(tr.latest(), "`qa`") {
		t.Fatalf("expected qa role switch, got %q", tr.latest())
	}
	// Both versions of group status are visible to the entire room. Require
	// an explicit administrator directory query to display the local path.
	dispatch(b, tr, "7", "member", "/状态")
	if strings.Contains(tr.latest(), b.cfg.ProjectRoot) {
		t.Fatalf("member status leaked local host path: %q", tr.latest())
	}
	dispatch(b, tr, "8", "owner", "/状态")
	if strings.Contains(tr.latest(), b.cfg.ProjectRoot) || !strings.Contains(tr.latest(), groupRef("g")) {
		t.Fatalf("admin group status must use a display reference, got %q", tr.latest())
	}
	dispatch(b, tr, "9", "owner", "/dir")
	if !strings.Contains(tr.latest(), b.cfg.ProjectRoot) {
		t.Fatalf("explicit admin directory query missing workdir: %q", tr.latest())
	}
}

func TestDocArchiveListDelete(t *testing.T) {
	b, _, tr := fixture(t)
	dispatch(b, tr, "1", "owner", "/init")

	// Member cannot archive docs
	b.HandleMessage(context.Background(), tr, &wecom.IncomingMessage{
		ChatID: "g", ChatType: "group", UserID: "member", MsgID: "2", Text: "/存文档",
		Files:    []wecom.MediaAttachment{{Kind: "file", FileName: "prd.md", Data: []byte("# PRD")}},
		ReplyCtx: wecom.ReplyContext{ReqID: "2", ChatID: "g"},
	})
	if !strings.Contains(tr.latest(), "仅管理员") {
		t.Fatalf("non-admin allowed to archive doc: %q", tr.latest())
	}

	// Admin archives a quoted/attached file into docs/
	b.HandleMessage(context.Background(), tr, &wecom.IncomingMessage{
		ChatID: "g", ChatType: "group", UserID: "owner", MsgID: "3", Text: "/存文档", HasQuote: true,
		Files:    []wecom.MediaAttachment{{Kind: "file", FileName: "prd.md", Data: []byte("# PRD v1"), FromQuote: true}},
		ReplyCtx: wecom.ReplyContext{ReqID: "3", ChatID: "g"},
	})
	if !strings.Contains(tr.latest(), "已归档") || !strings.Contains(tr.latest(), "prd.md") {
		t.Fatalf("doc archive failed: %q", tr.latest())
	}

	// Authorized member can list docs
	dispatch(b, tr, "4", "member", "/doc")
	if !strings.Contains(tr.latest(), "prd.md") {
		t.Fatalf("member /doc list missing prd.md: %q", tr.latest())
	}

	// Admin deletes doc
	dispatch(b, tr, "5", "owner", "/doc 删除 prd.md")
	if !strings.Contains(tr.latest(), "已删除") {
		t.Fatalf("admin /doc delete failed: %q", tr.latest())
	}
	dispatch(b, tr, "6", "member", "/doc")
	if strings.Contains(tr.latest(), "prd.md") {
		t.Fatalf("deleted doc still listed: %q", tr.latest())
	}
}

func TestTrustedGroupModeWiring(t *testing.T) {
	b, a, tr := fixture(t)
	b.cfg.GroupMode = "trusted"
	dispatch(b, tr, "1", "owner", "/init")
	dispatch(b, tr, "2", "member", "查下 SIT6 日志")
	if len(a.calls) != 1 || !a.calls[0].TrustedGroup || !a.calls[0].PromptInput.TrustedGroup {
		t.Fatalf("expected TrustedGroup=true for authorized group member, got %+v", a.calls)
	}
	if !strings.Contains(a.calls[0].SystemPrompt, "公司内部可信群") {
		t.Fatalf("expected trusted group prompt guidance: %s", a.calls[0].SystemPrompt)
	}
}

// P2-04: A queued turn whose queue wait exceeds QueueTimeoutSeconds must exit the
// queue and notify the user immediately even while the preceding turn is still running.
func TestQueueTimeoutExitsWhilePrecedingTurnStillRunning(t *testing.T) {
	aStarted := make(chan struct{})
	aRelease := make(chan struct{})
	bStarted := make(chan struct{})
	bRelease := make(chan struct{})
	var bRemaining time.Duration

	b, adp, tr := newScenarioHarness(t, func(ctx context.Context, req agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		switch req.PromptInput.Question {
		case "task-A":
			close(aStarted)
			select {
			case <-aRelease:
				return &agent.TurnResult{ThreadID: "t-a", Answer: "A完成"}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		case "task-B":
			if d, ok := ctx.Deadline(); ok {
				bRemaining = time.Until(d)
			}
			close(bStarted)
			select {
			case <-bRelease:
				return &agent.TurnResult{ThreadID: "t-b", Answer: "B完成"}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		default:
			return &agent.TurnResult{ThreadID: "t-other", Answer: "unexpected:" + req.PromptInput.Question}, nil
		}
	}, func(c *config.Config) {
		c.Concurrency.MaxGlobal = 1
		c.Concurrency.MaxPerGroup = 1
		c.Concurrency.QueueTimeoutSeconds = 1
		c.Concurrency.TurnTimeoutSeconds = 3
	})

	sendMsg(b, tr, "g-qt", "group", "admin1", "qt-init", "/init", "")

	trA, trB, trC := &mockTransport{}, &mockTransport{}, &mockTransport{}
	aDone, bDone, cDone := make(chan struct{}), make(chan struct{}), make(chan struct{})

	go func() { defer close(aDone); sendMsg(b, trA, "g-qt", "group", "alice", "qt-a", "task-A", "") }()
	select {
	case <-aStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("task A did not start")
	}

	go func() { defer close(bDone); sendMsg(b, trB, "g-qt", "group", "bob", "qt-b", "task-B", "") }()
	waitQueued := func(want int) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for b.sched.Stats("g-qt").QueuedGlobal < want && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if got := b.sched.Stats("g-qt").QueuedGlobal; got < want {
			t.Fatalf("expected QueuedGlobal>=%d, got %d", want, got)
		}
	}
	waitQueued(1)

	go func() { defer close(cDone); sendMsg(b, trC, "g-qt", "group", "carol", "qt-c", "/long task-C", "") }()
	waitQueued(2)

	// Release A around 450ms so B gets the slot with plenty of queue margin,
	// giving B a fresh 3s execution budget while the /long request's 1s
	// queue deadline (~1000ms wall clock) MUST fire while B is still actively running!
	time.Sleep(450 * time.Millisecond)
	close(aRelease)
	select {
	case <-bStarted:
	case <-time.After(2 * time.Second):
		close(bRelease)
		t.Fatal("task B did not start after A completed")
	}

	// C MUST exit its queue on 1s timeout BEFORE B finishes or times out!
	select {
	case <-cDone:
	case <-time.After(2200 * time.Millisecond):
		close(bRelease)
		<-aDone
		<-bDone
		t.Fatal("P2-04 reproduced: queued task C stayed stuck in queue while task B was still running")
	}
	select {
	case <-bDone:
		t.Fatal("P2-04 reproduced: task B already exited before queued task C timed out")
	default:
	}

	if snap := b.sched.Stats("g-qt"); snap.QueuedGlobal != 0 {
		close(bRelease)
		t.Fatalf("expected C removed from queue while B runs, got %+v", snap)
	}
	trC.mu.Lock()
	cRepliesBeforeRelease := len(trC.replies)
	cLatest := ""
	if cRepliesBeforeRelease > 0 {
		cLatest = trC.replies[cRepliesBeforeRelease-1]
	}
	trC.mu.Unlock()
	if cRepliesBeforeRelease != 1 || !strings.Contains(cLatest, "排队等待超时") {
		close(bRelease)
		t.Fatalf("expected single queue-timeout reply for C, count=%d latest=%q", cRepliesBeforeRelease, cLatest)
	}

	// Now let B finish within its own execution budget.
	close(bRelease)
	<-aDone
	<-bDone

	if bRemaining < 2700*time.Millisecond {
		t.Fatalf("task B execution budget was eaten by queue wait: %v", bRemaining)
	}
	if calls := adp.snapshotCalls(); len(calls) != 2 {
		t.Fatalf("expected exactly 2 model calls (A and B only, never C), got %d", len(calls))
	}
	trC.mu.Lock()
	cRepliesAfter := len(trC.replies)
	trC.mu.Unlock()
	if cRepliesAfter != 1 {
		t.Fatalf("C received duplicate final replies after B completed: %d", cRepliesAfter)
	}
	if !strings.Contains(trB.latest(), "B完成") {
		t.Fatalf("expected B to complete normally, got %q", trB.latest())
	}
	if snap := b.sched.Stats("g-qt"); snap.ActiveGlobal != 0 || snap.QueuedGlobal != 0 {
		t.Fatalf("scheduler slot/queue leaked: %+v", snap)
	}
	stats, err := b.store.QueryStats(time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if stats.SuccessCount != 2 || stats.TimeoutCount != 1 {
		t.Fatalf("expected 2 ok + 1 timeout in audit_logs, got ok=%d timeout=%d err=%d", stats.SuccessCount, stats.TimeoutCount, stats.ErrorCount)
	}
}
