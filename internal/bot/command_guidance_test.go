package bot

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/testcli"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

func TestMistypedManagementCommandsDoNotApplyOrInvokeAgent(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	b, a, tr := newScenarioHarness(t, nil, func(c *config.Config) { c.GroupMode = "native-full" })
	send := chatCommandSender(t, b, tr)
	admin := func(text string) string { return send("group", "admin1", text) }
	for _, text := range []string{"/on alice", "/ON 怎么用", "／开启　alice", "/init help", "/allow remove", "/allow help"} {
		if got := admin(text); !strings.Contains(got, "/") {
			t.Fatalf("%q returned %q", text, got)
		}
		if g, err := b.store.GetGroup("room"); err != nil || g != nil {
			t.Fatalf("%q created a group", text)
		}
	}
	admin("/init")
	admin("original")
	before, _ := b.store.GetGroup("room")
	for _, tc := range []struct{ input, want string }{
		{"/off help", "/off"}, {"／关闭 现在", "/off"}, {"/sync help", "/sync"}, {"/reload help", "/reload"},
		{"/context help", "/context history"}, {"/reset help", "/help"}, {"/status?", "/status"}, {"/statsu", "/status"}, {"/modle demo", "/model"},
		{"/models", "/model list"}, {"／projects", "/project list"}, {"/clear", "/reset"}, {"/stat", "/status"}, {"/unbind", "/project remove"}, {"/efffort", "/effort"},
	} {
		if got := admin(tc.input); !strings.Contains(got, tc.want) || strings.Contains(got, "demo") {
			t.Errorf("%s returned %s", tc.input, got)
		}
	}
	if g, err := b.store.GetGroup("room"); err != nil || !reflect.DeepEqual(g, before) {
		t.Fatalf("command changed room: %v, %v", g, err)
	}
	if got := admin("/last"); !strings.Contains(got, "ok:original") || len(a.snapshotCalls()) != 1 {
		t.Fatal(got)
	}
	for _, text := range []string{"/api/v1/orders", "/etc/hosts", "/news 标题", "/my-skill 123", "/custom 说明", "/new:hello"} {
		if _, matched := parseCommand(text); matched {
			t.Fatalf("non-command %q intercepted", text)
		}
	}
}

func TestMentionAndAccessSummary(t *testing.T) {
	b, a, tr := newScenarioHarness(t, nil)
	send := chatCommandSender(t, b, tr)
	admin := func(text string) string { return send("group", "admin1", text) }
	ping := func(id, who, want string) {
		t.Helper()
		m := &wecom.IncomingMessage{ChatType: "group", ChatID: "room", MsgID: id, UserID: who, BotName: "main", RawText: "@bot", MentionOnly: true,
			ReplyCtx: wecom.ReplyContext{ChatID: "room", ChatType: "group", UserID: who, ReqID: id}}
		b.HandleMessage(t.Context(), tr, m)
		if got := tr.latest(); !strings.Contains(got, want) {
			t.Fatalf("mention: %s", got)
		}
	}
	ping("m1", "admin1", "/allow")
	ping("m2", "alice", "/init")
	if g, err := b.store.GetGroup("room"); err != nil || g != nil {
		t.Fatal("mention created a group")
	}
	admin("/allow alice")
	admin("/deny blocked-user")
	admin("/init")
	ping("m3", "alice", "/help")
	ping("m4", "bob", "/whoami")
	if got := send("group", "alice", "/whoami"); !strings.Contains(got, "本群提问：可提问") || !strings.Contains(got, "私聊提问：仅管理员") {
		t.Fatal(got)
	}
	if got := send("group", "bob", "/whoami"); !strings.Contains(got, "联系管理员") || strings.Contains(got, "alice") {
		t.Fatal(got)
	}
	if got := send("single", "alice", "/whoami"); !strings.Contains(got, "私聊提问：仅管理员") || strings.Contains(got, "本群提问") {
		t.Fatal(got)
	}
	g, err := b.store.GetGroup("room")
	if err != nil || g == nil {
		t.Fatal(err)
	}
	g.RepoOriginPath = filepath.Join(t.TempDir(), "secret-path", "orders")
	g.Projects = []store.Project{{Repo: "source", Alias: "payments", Branch: "feature/one", Dir: "worktree"}}
	g.LastSyncAt = time.Now().Unix()
	if err := b.store.UpsertGroup(g); err != nil {
		t.Fatal(err)
	}
	got := admin("/status")
	for _, needle := range []string{"白名单模式（1 人）", "黑名单 1 人", groupRef("room"), "orders", "payments@feature/one", time.Unix(g.LastSyncAt, 0).Format("01-02 15:04:05")} {
		if !strings.Contains(got, needle) {
			t.Errorf("status missing %q: %s", needle, got)
		}
	}
	for _, private := range []string{"blocked-user", "alice", "secret-path", "工作目录"} {
		if strings.Contains(got, private) {
			t.Errorf("status leaked %q: %s", private, got)
		}
	}
	for _, cmd := range []string{"/allow remove", "/allow remove alice bob", "/allow remove @nobody", "/allow remove unknown"} {
		admin(cmd)
	}
	if after, _ := b.store.GetGroup("room"); !reflect.DeepEqual(after, g) {
		t.Fatalf("malformed remove changed room %v, %v", after, g)
	}
	admin("/allow remove alice")
	after, _ := b.store.GetGroup("room")
	if !after.Allowlist || len(after.AllowedUsers) != 0 || !reflect.DeepEqual(after.BlockedUsers, []string{"blocked-user"}) || b.allowGroupMember(after, "bob") {
		t.Fatal(after)
	}
	if got := admin("/status"); !strings.Contains(got, "当前仅管理员可提问") {
		t.Fatal(got)
	}
	admin("/allow id:remove")
	admin("/allow remove id:remove")
	if got := admin("/allow list"); !strings.Contains(got, "白名单（0）") || len(a.snapshotCalls()) != 0 {
		t.Fatal(got)
	}
}

func TestFAQNumberedMaintenanceAndConfirmation(t *testing.T) {
	b, a, tr := newScenarioHarness(t, nil)
	send := chatCommandSender(t, b, tr)
	admin := func(text string) string { return send("group", "admin1", text) }
	admin("/init")
	for i := 1; i <= 11; i++ {
		admin(fmt.Sprintf("/pin 结论-%02d\n## 子标题\n正文", i))
	}
	if got := admin("/faq list"); !strings.Contains(got, "1. 结论-01") || !strings.Contains(got, "/faq list 2") || strings.Contains(got, "结论-11") {
		t.Fatal(got)
	}
	if got := send("group", "alice", "/faq list 2"); !strings.Contains(got, "11. 结论-11") || strings.Contains(got, "/faq delete") {
		t.Fatal(got)
	}
	before := b.ws.ReadFAQ("room")
	for _, text := range []string{"/faq delete 0", "/faq delete 12", "/faq delete 2 more", "/faq clear", "/faq clear wrong", "/faq clear confirm extra"} {
		admin(text)
	}
	for i, text := range []string{"/faq delete 2", "/faq clear confirm"} {
		if got := send("group", "alice", text); !strings.Contains(got, "仅管理员") {
			t.Fatal(got)
		}
		sendMsg(b, tr, "room", "group", "admin1", fmt.Sprintf("quoted-%d", i), text, "quoted")
		if !strings.Contains(tr.latest(), "直接发送文字") {
			t.Fatal(tr.latest())
		}
	}
	if got := admin("/faq clear"); !strings.Contains(got, "/faq clear confirm") || before != b.ws.ReadFAQ("room") {
		t.Fatal(got)
	}
	if got := admin("/faq delete 2"); !strings.Contains(got, "已删除") {
		t.Fatal(got)
	}
	if got := admin("/faq list"); !strings.Contains(got, "2. 结论-03") || strings.Contains(got, "结论-02") {
		t.Fatal(got)
	}
	if g, _ := b.store.GetGroup("room"); g.ContextHash != b.ws.ContextHash("room") {
		t.Fatal("stale FAQ hash")
	}
	if got := admin("/faq clear confirm"); !strings.Contains(got, "已清空") || strings.Contains(b.ws.ReadFAQ("room"), "结论-") || len(a.snapshotCalls()) != 0 {
		t.Fatal(got)
	}
}
