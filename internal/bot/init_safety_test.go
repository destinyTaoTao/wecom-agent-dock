package bot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

func TestInvalidInitDoesNotReplaceExistingGroup(t *testing.T) {
	for _, bad := range []string{"/init\n环境：SIT3、SIT6\n背景：变更", "/init\n环境：SIXZ\n背景：变更", "/init no-such-project main", "/init no-such-project", "/init\n项目：alpha@\n背景：变更", "/init\n项目：@main\n背景：变更", "/init alpha -- SIT1 和 SIT3", "/init\n背景：变更\n环境："} {
		t.Run(bad, func(t *testing.T) {
			b, _, tr := fixture(t)
			b.cfg.Repos["alpha"] = t.TempDir()
			dispatch(b, tr, "init", "owner", "/init alpha -- SIT6 原始背景")
			dispatch(b, tr, "off", "owner", "/off")
			g, _ := b.store.GetGroup("g")
			doc := b.ws.ReadContext("g")
			if g == nil || g.DefaultEnv != "sit6" || g.RepoAlias != "alpha" || g.Enabled {
				t.Fatal("invalid fixture")
			}
			dispatch(b, tr, "bad", "owner", bad)
			now, _ := b.store.GetGroup("g")
			if !reflect.DeepEqual(g, now) || doc != b.ws.ReadContext("g") || strings.Contains(tr.latest(), "初始化完成") {
				t.Fatalf("bad init changed disabled group: %q", tr.latest())
			}
		})
	}
}

func TestWSStopCanInterruptSameSendersGitCommand(t *testing.T) {
	b, _, _ := fixture(t)
	repo, started, connect := setupSlowGitRepo(t)
	connect()
	b.cfg.Repos["alpha"] = repo
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, e := up.Upgrade(w, r, nil)
		if e != nil {
			return
		}
		defer ws.Close()
		var f wecom.Frame
		if ws.ReadJSON(&f) != nil {
			return
		}
		zero := 0
		if ws.WriteJSON(wecom.Frame{Headers: f.Headers, ErrCode: &zero}) != nil {
			return
		}
		send := func(id, text string) {
			body, _ := json.Marshal(map[string]any{"msgid": id, "aibotid": "bot-1", "chatid": "g", "chattype": "group", "create_time": time.Now().Unix(), "from": map[string]string{"userid": "owner"}, "msgtype": "text", "text": map[string]string{"content": "@bot-1 " + text}})
			_ = ws.WriteJSON(wecom.Frame{Cmd: "aibot_msg_callback", Headers: wecom.FrameHeaders{ReqID: id}, Body: body})
		}
		send("init", "/init alpha main")
		select {
		case <-started:
		case <-ctx.Done():
			return
		}
		send("stop", "/stop")
		<-ctx.Done()
	}))
	defer srv.Close()
	replies := make(chan string, 2)
	client := wecom.NewClient(wecom.ClientOptions{Name: "fake", BotID: "bot-1", BotSecret: "fixture", WSURL: "ws" + strings.TrimPrefix(srv.URL, "http"), OnMessage: func(_ *wecom.Client, m *wecom.IncomingMessage) {
		tr := &faultTransport{}
		b.HandleMessage(ctx, tr, m)
		replies <- tr.latest()
	}})
	if err := client.Start(ctx); err != nil {
		cancel()
		t.Fatal(err)
	}
	defer func() { cancel(); client.Stop() }()
	select {
	case <-started:
	case <-time.After(6 * time.Second):
		t.Fatal("Git was not started")
	}
	deadline := time.After(3 * time.Second)
	var got string
	for i := 0; i < 2; i++ {
		select {
		case reply := <-replies:
			got += reply
		case <-deadline:
			t.Fatal("same-sender /stop queued behind the Git operation it must cancel")
		}
	}
	if !strings.Contains(got, "已取消") || !strings.Contains(got, "已请求停止") {
		t.Fatalf("missing cancellation %q", got)
	}
}

func TestRepeatedInitPreservesNotesAndBinding(t *testing.T) {
	b, _, tr := fixture(t)
	b.cfg.Repos["alpha"] = t.TempDir()
	dispatch(b, tr, "base", "owner", "/init alpha -- SIT3")
	dispatch(b, tr, "append", "owner", "/context append 已确认的背景")
	dispatch(b, tr, "off", "owner", "/off")
	content := b.ws.ReadContext("g")
	dispatch(b, tr, "again", "owner", "/init")
	g, err := b.store.GetGroup("g")
	if err != nil || g == nil || !g.Enabled || g.RepoAlias != "alpha" || g.DefaultEnv != "sit3" || b.ws.ReadContext("g") != content {
		t.Fatalf("repeated init lost binding or notes: %v", err)
	}
	dispatch(b, tr, "replace", "owner", "/init 背景：另一个项目")
	g, _ = b.store.GetGroup("g")
	if g.RepoAlias != "" || g.DefaultEnv != "" {
		t.Fatal("new project inherited an old data source")
	}
}

func TestInFlightProjectChangeCannotOverrideLaterAdminAction(t *testing.T) {
	for _, action := range []string{"/off", "/env sit2", "/context append new", "revoke", "reload", "/stop", "/reset all confirm"} {
		t.Run(action, func(t *testing.T) {
			b, _, tr := fixture(t)
			dispatch(b, tr, "first", "owner", "/init")
			msg := &wecom.IncomingMessage{ChatID: "g", UserID: "owner", MsgID: "sync", ChatType: "group"}
			op, err := b.beginProjectSync(t.Context(), msg, b.config())
			if err != nil {
				t.Fatal(err)
			}
			defer op.close()
			switch action {
			case "revoke":
				b.adminMu.Lock()
				delete(b.configAdmins, "owner")
				b.adminMu.Unlock()
			case "reload":
				b.cfgMu.Lock()
				next := *b.cfg
				b.cfg = &next
				b.cfgMu.Unlock()
			default:
				dispatch(b, tr, "next", "owner", action)
			}
			op.room.mu.Lock()
			err = op.verify(b, msg)
			op.room.mu.Unlock()
			if err == nil {
				t.Errorf("accepted stale commit after %s", action)
			}
		})
	}
}

func TestRoleDefaultsAreScopedAndNewPrefix(t *testing.T) {
	b, a, tr := newScenarioHarness(t, nil, func(c *config.Config) { c.DefaultRole = "qa" })
	send := func(chat, cmd, want string) {
		t.Helper()
		sendMsg(b, tr, chat, "group", "admin1", chat+cmd, cmd, "")
		g, err := b.store.GetGroup(chat)
		if err != nil || g == nil || g.Role != want {
			t.Fatalf("%s %s: expected %s, reply %q, err %v", chat, cmd, want, tr.latest(), err)
		}
	}
	send("a", "/init", "qa")
	send("a", "/role dev", "dev")
	send("b", "/init", "qa")
	send("b", "/role pm", "pm")
	send("a", "/role default", "qa")
	send("b", "/role", "pm")
	send("b", "核对订单", "pm")
	if calls := a.snapshotCalls(); len(calls) != 1 || calls[0].PromptInput.Role != "pm" || strings.Contains(calls[0].PromptInput.ContextMD, "- 默认视角：测试（qa）") {
		t.Fatalf("unexpected role or stale context in prompt, calls=%d", len(calls))
	}
	if s, ok := extractInlineReset("/new 付款超时"); !ok || s != "付款超时" {
		t.Fatal("failed to extract new question")
	}
	if _, ok := extractInlineReset("/news"); ok {
		t.Fatal("unexpected prefix match")
	}
}

func TestCopyableInitAndChatSpecificHelp(t *testing.T) {
	txt := formatInitTemplateCard("qa")
	_, code, ok := strings.Cut(txt, "```\n")
	body, _, closed := strings.Cut(code, "\n```")
	cmd, parsed := parseCommand(body)
	spec, structured := parseStructuredInit(cmd.arg)
	if !ok || !closed || !parsed || cmd.name != "/init" || !structured || spec.invalid != "" || len(spec.projects) != 2 || spec.envRaw != "SIT3" || spec.agentRaw != "default" || spec.roleRaw != "qa" {
		t.Fatalf("template cannot be pasted into chat %q", txt)
	}
	b := new(Bot)
	group := b.formatHelp(true, true)
	for _, hint := range []string{"/agent default", "/review show", "/doc save", "/project scan", "/project list", "/project add", "/feedback good", "全群可见"} {
		if !strings.Contains(group, hint) {
			t.Errorf("missing %s", hint)
		}
	}
	dm := b.formatHelp(true, false)
	if strings.Contains(dm, "/grant") || strings.Contains(dm, "/takeover") || !strings.Contains(dm, "/auth contact") {
		t.Fatal("private help does not match available commands")
	}
}
