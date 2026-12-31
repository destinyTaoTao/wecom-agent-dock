package bot

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/testcli"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
	"gopkg.in/yaml.v3"
)

func chatCommandSender(t *testing.T, b *Bot, tr *mockTransport) func(string, string, string) string {
	t.Helper()
	n := 0
	return func(kind, user, text string) string {
		n++
		chat := "room"
		if kind == "single" {
			chat = user
		}
		sendMsg(b, tr, chat, kind, user, fmt.Sprintf("chat-%d", n), text, "")
		return tr.latest()
	}
}

func TestChatNewQuestionAndExplicitReset(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	b, a, tr := newScenarioHarness(t, nil)
	send := chatCommandSender(t, b, tr)
	admin := func(text string) string { return send("group", "admin1", text) }
	admin("/init")
	send("group", "alice", "original")
	admin("baseline")
	check := func(want bool) {
		t.Helper()
		s, err := b.store.GetSession("room", "alice", "claude")
		if err != nil || (s != nil) != want {
			t.Fatalf("alice session present=%v, want %v, err=%v", s != nil, want, err)
		}
	}
	for _, tc := range []struct{ text, question string }{
		{"/新问题 alice", "alice"}, {"/新问题 all", "all"}, {"／NEW　新话题", "新话题"}, {"/新问题：订单", "订单"},
	} {
		n := len(a.snapshotCalls())
		admin(tc.text)
		check(true)
		calls := a.snapshotCalls()
		if len(calls) != n+1 || calls[n].ThreadID != "" || calls[n].PromptInput.Question != tc.question {
			t.Fatalf("%q did not start a personal question", tc.text)
		}
	}
	for _, cmd := range []string{"/new", "／新问题"} {
		admin("other")
		n := len(a.snapshotCalls())
		admin(cmd)
		check(true)
		s, err := b.store.GetSession("room", "admin1", "claude")
		if err != nil || s != nil || len(a.snapshotCalls()) != n {
			t.Errorf("empty %q did not reset only the caller", cmd)
		}
	}
	if got := admin("/reset all"); !strings.Contains(got, "/reset all confirm") {
		t.Fatalf("reset lacks confirmation: %s", got)
	}
	admin("/reset all typo")
	send("group", "alice", "/reset all confirm")
	check(true)
	admin("/reset all confirm")
	check(false)
}

func TestChatRecoveryParsing(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	b, a, tr := newScenarioHarness(t, nil)
	send := chatCommandSender(t, b, tr)
	send("group", "admin1", "/init")
	ask := func(text string) string { return send("group", "alice", text) }
	ask("original")
	for _, cmd := range []string{"／last", "/LAST", "/last"} {
		if got := ask(cmd); !strings.Contains(got, "ok:original") || len(a.snapshotCalls()) != 1 {
			t.Fatalf("%s did not recover the cached reply: %s", cmd, got)
		}
	}
	for _, cmd := range []string{"／CONTINUE", "/last more", "/continue extra"} {
		send("group", "bob", cmd)
		if len(a.snapshotCalls()) != 1 {
			t.Fatalf("%s invoked the model without a prior thread", cmd)
		}
	}
	for i, cmd := range []string{"/last", "／CONTINUE", "/agent", "/model", "/effort"} {
		for j, msg := range []wecom.IncomingMessage{
			{FromVoice: true}, {HasQuote: true, QuoteText: "quoted"},
			{Files: []wecom.MediaAttachment{{FileName: "example.txt"}}},
		} {
			msg.Text, msg.BotName, msg.ChatID, msg.ChatType, msg.UserID = cmd, "main", "room", "group", "admin1"
			msg.MsgID = fmt.Sprintf("unexpected-%d-%d", i, j)
			msg.ReplyCtx = wecom.ReplyContext{ReqID: msg.MsgID, ChatID: "room", ChatType: "group", UserID: "admin1"}
			b.HandleMessage(t.Context(), tr, &msg)
			if got := tr.latest(); !strings.Contains(got, "文字") || len(a.snapshotCalls()) != 1 {
				t.Fatalf("%q was not rejected for input %d: %s", cmd, j, got)
			}
		}
	}
	ask("／CONTINUE")
	if calls := a.snapshotCalls(); len(calls) != 2 || !calls[1].NoReplay || calls[1].ThreadID == "" {
		t.Fatal("normalized continuation did not resume the original thread")
	}
	for _, text := range []string{"/tmp/example.txt 请解释路径", "/news 最新记录", "/last-step 排查"} {
		n := len(a.snapshotCalls())
		ask(text)
		if calls := a.snapshotCalls(); len(calls) != n+1 || calls[n].PromptInput.Question != text {
			t.Fatalf("ordinary question %q was intercepted", text)
		}
	}
}

func TestChatContextAndHelpMatchAccess(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	b, a, tr := newScenarioHarness(t, nil)
	send := chatCommandSender(t, b, tr)
	for _, cmd := range []string{"/init", "/on", "/off", "/context history", "/context rollback", "/context set change"} {
		if got := send("single", "admin1", cmd); !strings.Contains(got, "目标群") {
			t.Errorf("%s: misleading reply in private: %s", cmd, got)
		}
	}
	if g, err := b.store.GetGroup("admin1"); err != nil || g != nil || b.ws.ReadContext("admin1") != "" {
		t.Fatal("private command wrote group state")
	}
	if got := send("single", "alice", "/help"); !strings.Contains(got, "/whoami") || strings.Contains(got, "/long") {
		t.Fatal(got)
	}
	if got := send("group", "alice", "/help"); !strings.Contains(got, "/init") || strings.Contains(got, "/long") {
		t.Fatal(got)
	}
	send("group", "admin1", "/init")
	if got := send("group", "alice", "/help"); !strings.Contains(got, "/new 你的问题") || !strings.Contains(got, "/stop") || !strings.Contains(got, "/status") || !strings.Contains(got, "/help all") || strings.Contains(got, "/long") {
		t.Fatalf("expected compact member quick help without /long, got:\n%s", got)
	}
	if got := send("group", "alice", "/help all"); !strings.Contains(got, "/long") || !strings.Contains(got, "/faq list") || strings.Contains(got, "/unblock") {
		t.Fatalf("expected expanded member /help all, got:\n%s", got)
	}
	send("group", "admin1", "/deny alice")
	if got := send("group", "alice", "/help"); strings.Contains(got, "/long") || !strings.Contains(got, "管理员") {
		t.Fatal(got)
	}
	if got := send("group", "admin1", "/help all"); !strings.Contains(got, "/unblock") || !strings.Contains(got, "/agent list") || !strings.Contains(got, "/model") || !strings.Contains(got, "/effort") {
		t.Fatal(got)
	}
	if len(a.snapshotCalls()) != 0 {
		t.Fatal("help or invalid context commands invoked agent")
	}
}

func TestChatAuthHelpTracksConfiguration(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	for _, cli := range []string{"", "fake-wecom-cli"} {
		b, a, tr := newScenarioHarness(t, nil, func(cfg *config.Config) { cfg.Access.WeComCLI = cli })
		send := chatCommandSender(t, b, tr)
		for _, cmd := range []string{"/help", "/help all"} {
			got := send("single", "admin1", cmd)
			if strings.Contains(got, "/auth <服务>") != (cli != "") || strings.Contains(got, "configure") != (cli == "") ||
				!strings.Contains(got, "/agent list") || strings.Contains(got, "/unblock") || len(a.snapshotCalls()) != 0 {
				t.Fatalf("misleading private help for %q: %s", cli, got)
			}
		}
	}
}

func TestChatStatusMatchesPersonalPerspectiveAndPermissions(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	b, a, tr := newScenarioHarness(t, nil, func(c *config.Config) { c.GroupMode = "native-full" })
	send := chatCommandSender(t, b, tr)
	send("group", "admin1", "/init\n视角：dev\n背景："+strings.Repeat("核对退款流程。", 120))
	send("single", "admin1", "/member alice qa")
	got := send("group", "alice", "/status")
	if !strings.Contains(got, "群默认视角：`dev`") || !strings.Contains(got, "你的当前视角：`qa`") ||
		!strings.Contains(got, "截断") || strings.Contains(got, "/context show") {
		t.Errorf("incorrect member status: %s", got)
	}
	if got := send("group", "admin1", "/status"); !strings.Contains(got, "/context show") || !strings.Contains(got, "你的当前视角：`dev`") {
		t.Errorf("incorrect admin status: %s", got)
	}
	send("group", "alice", "核对订单")
	if calls := a.snapshotCalls(); len(calls) != 1 || calls[0].PromptInput.Role != "qa" {
		t.Fatal("member status differs from prompt")
	}
}

func TestChatRestoreGuidanceReflectsFinalAdmission(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	b, _, tr := newScenarioHarness(t, nil, func(c *config.Config) {
		c.Bots[0].AllowFrom = []string{"admin1", "alice", "bob", "all", "list"}
	})
	send := chatCommandSender(t, b, tr)
	admin := func(text string) string { return send("group", "admin1", text) }
	admin("/init")
	check := func(cmd, want string) {
		t.Helper()
		if reply := admin(cmd); !strings.Contains(reply, want) {
			t.Errorf("%s should say %q: %s", cmd, want, reply)
		}
	}
	check("/deny alice", "/unblock alice")
	check("/unblock alice", "现在可以提问")
	check("/unblock other", "allow_from")
	admin("/allow alice")
	admin("/allow bob")
	check("/deny alice", "/allow alice")
	check("/deny alice", "/allow alice")
	check("/unblock alice", "仍不能提问")
	check("/unblock alice", "/allow alice")
	if got := send("group", "alice", "测试"); !strings.Contains(got, "未向你开放") {
		t.Fatal(got)
	}
	check("/deny id:all", "/allow id:all")
	check("/deny id:list", "/allow id:list")
	admin("/off")
	check("/unblock alice", "/allow alice")
	admin("/allow all confirm")
	check("/unblock alice", "/on")
}

func TestChatUnblockAndOpeningScope(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	b, _, tr := newScenarioHarness(t, nil, func(c *config.Config) {
		c.Bots[0].AllowFrom = []string{"admin1", "alice", "bob"}
	})
	send := chatCommandSender(t, b, tr)
	admin := func(text string) string { return send("group", "admin1", text) }
	check := func(alice, bob, limited bool) {
		t.Helper()
		g, err := b.store.GetGroup("room")
		if err != nil || g == nil || b.allowGroupMember(g, "alice") != alice || b.allowGroupMember(g, "bob") != bob || g.Allowlist != limited {
			t.Fatalf("unexpected access after %q", tr.latest())
		}
	}
	if got := admin("/init"); !strings.Contains(got, "机器人准入") {
		t.Error(got)
	}
	admin("/deny alice")
	check(false, true, false)
	admin("/unblock alice")
	check(true, true, false)
	if got := admin("/allow other"); !strings.Contains(got, "allow_from") {
		t.Error(got)
	}
	check(true, true, false)
	admin("/allow alice")
	check(true, false, true)
	admin("/deny alice")
	check(false, false, true)
	admin("/unblock alice")
	check(false, false, true)
	admin("/off")
	for _, cmd := range []string{"/on", "/init"} {
		if got := admin(cmd); !strings.Contains(got, "白名单") || !strings.Contains(got, "/allow") || strings.Contains(got, "成员现在可直接") {
			t.Errorf("%s: misleading open notice: %s", cmd, got)
		}
	}
	check(false, false, true)
}

func TestChatBotAccessAppliesToAdminsAndActiveTurns(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	started, done := make(chan struct{}), make(chan struct{})
	b, a, tr := newScenarioHarness(t, func(ctx context.Context, req agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		if req.PromptInput.Question != "slow" {
			t.Error("unauthorized question reached agent")
			return &agent.TurnResult{Answer: "unexpected"}, nil
		}
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	cfg := *b.config()
	cfg.Bots = append([]config.BotConfig(nil), cfg.Bots...)
	path := filepath.Join(t.TempDir(), "config.yaml")
	b.SetConfigPath(path)
	reload := func(users ...string) {
		t.Helper()
		cfg.Bots[0].AllowFrom = users
		raw, err := yaml.Marshal(&cfg)
		if err != nil || os.WriteFile(path, raw, 0600) != nil {
			t.Fatal("config fixture failed")
		}
		if _, err := b.ReloadConfig(); err != nil {
			t.Fatal(err)
		}
	}
	// Normalize the fixture before starting the turn so that the second
	// reload changes only allow_from, never an unrelated execution policy.
	reload("admin1", "alice")
	send := chatCommandSender(t, b, tr)
	send("group", "admin1", "/init")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		defer close(done)
		b.HandleMessage(ctx, &mockTransport{}, &wecom.IncomingMessage{
			BotName: "main", ChatID: "room", ChatType: "group", UserID: "admin1", MsgID: "active", Text: "slow",
			ReplyCtx: wecom.ReplyContext{ReqID: "req-active", ChatID: "room", ChatType: "group", UserID: "admin1"},
		})
	}()
	select {
	case <-started:
	case <-time.After(4 * time.Second):
		t.Fatal("admin request did not start")
	}
	reload("alice")
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		cancel()
		<-done
		t.Fatal("bot access revocation did not cancel admin turn")
	}
	for _, kind := range []string{"group", "single"} {
		for _, text := range []string{"/off", "/reload", "/whoami", "new question"} {
			if got := send(kind, "admin1", text); !strings.Contains(got, "机器人未向") {
				t.Fatalf("denied administrator reached %q: %s", text, got)
			}
		}
	}
	msg := &wecom.IncomingMessage{ChatID: "room", ChatType: "group", BotName: "main", UserID: "admin1"}
	if _, err := b.reloadConfig(msg.UserID, msg.BotName); err == nil {
		t.Fatal("stale reload ignored bot access change")
	}
	if got := b.handleCommand(t.Context(), msg, parsedCmd{name: "/off"}, true); !strings.Contains(got, "权限") {
		t.Fatal("admitted command ignored bot access change")
	}
	if g, _ := b.store.GetGroup("room"); g == nil || !g.Enabled || !b.IsAdmin("admin1") || len(a.snapshotCalls()) != 1 {
		t.Fatal("bot access change should preserve group state and account role")
	}
}
