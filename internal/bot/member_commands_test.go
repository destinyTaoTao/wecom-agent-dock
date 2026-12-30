package bot

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

func TestGroupAccessTargetsAndConfirmation(t *testing.T) {
	b, a, tr := newScenarioHarness(t, nil)
	n := 0
	send := func(chat, user, cmd string) string {
		n++
		sendMsg(b, tr, chat, "group", user, fmt.Sprint(n), cmd, "")
		return tr.latest()
	}
	admin := func(cmd string) string { return send("room", "admin1", cmd) }
	check := func(got string, wants ...string) {
		t.Helper()
		for _, want := range wants {
			if !strings.Contains(got, want) {
				t.Fatalf("missing %q in %q", want, got)
			}
		}
	}
	check(admin("/allow list"), "未初始化")
	if g, err := b.store.GetGroup("room"); g != nil || err != nil {
		t.Fatalf("reading access created a group: %v %v", g, err)
	}
	admin("/init")
	send("other", "alice", "/whoami")
	original, _ := b.store.GetGroup("room")
	for _, cmd := range []string{"/allow @张三", "/deny ＠张三", "/allow @alice", "/allow @all", "/allow alice bob", "/deny <@alice>", "/allow 张三"} {
		check(admin(cmd), "/whoami")
	}
	check(admin("/allow admin1"), "管理员")
	check(admin("/allow list"), "开放", "白名单", "黑名单")
	if g, err := b.store.GetGroup("room"); err != nil || !reflect.DeepEqual(g, original) {
		t.Fatalf("list or invalid target changed access: %#v %v", g, err)
	}
	send("room", "alice", "/whoami")
	check(admin("/allow @alice"), "白名单", "名单外")
	check(admin("/allow bob"), "bob")
	check(admin("/deny @alice"), "alice")
	check(admin("/allow list"), "白名单", "bob", "黑名单", "alice")
	check(send("room", "alice", "/allow list"), "仅管理员")
	before, _ := b.store.GetGroup("room")
	check(admin("/allow all"), "黑名单", "/allow all confirm")
	check(admin("/allow all typo"), "/whoami")
	after, _ := b.store.GetGroup("room")
	if !reflect.DeepEqual(before, after) || b.allowGroupMember(after, "alice") || !b.allowGroupMember(after, "bob") {
		t.Fatalf("unconfirmed reset changed permissions: %#v", after)
	}
	check(admin("/allow all confirm"), "已清空")
	g, _ := b.store.GetGroup("room")
	if g.Allowlist || len(g.AllowedUsers)+len(g.BlockedUsers) != 0 || !b.allowGroupMember(g, "alice") {
		t.Fatal("explicit reset failed")
	}
	check(admin("/allow id:list"), "list")
	check(admin("/allow id:all"), "all")
	g, _ = b.store.GetGroup("room")
	if !g.Allowlist || !b.allowGroupMember(g, "list") || !b.allowGroupMember(g, "all") {
		t.Fatal("literal IDs conflicted with commands")
	}
	check(admin("/allow all"), "白名单", "/allow all confirm")
	if after, _ := b.store.GetGroup("room"); !reflect.DeepEqual(g, after) {
		t.Fatal("unconfirmed reset cleared a whitelist without a blacklist")
	}
	check(admin("/allow all confirm"), "已清空")
	check(admin("/allow all"), "无需清空")
	if len(a.snapshotCalls()) != 0 {
		t.Fatal("membership commands invoked model")
	}
}

func TestGrantAndRoleRequireMemberIDs(t *testing.T) {
	home := t.TempDir()
	setTestHomeDir(t, home)
	createFakeLocalSkill(t, home, "lookup")
	b, _, tr := newScenarioHarness(t, nil, func(c *config.Config) { c.DelegableSkills = []string{"lookup"} })
	n := 0
	send := func(cmd string) string {
		n++
		chat, kind := "room", "group"
		if strings.HasPrefix(cmd, "/member") {
			chat, kind = "admin1", "single"
		}
		sendMsg(b, tr, chat, kind, "admin1", fmt.Sprint(n), cmd, "")
		return tr.latest()
	}
	send("/init")
	for _, cmd := range []string{"/grant lookup @alice", "/grant lookup 30m @张三", "/grant lookup 30m ＠张三", "/grant lookup 30m 张三", "/member @alice qa", "/member 张三 qa"} {
		if got := send(cmd); !strings.Contains(got, "/whoami") {
			t.Fatalf("%q missed UserID guidance: %s", cmd, got)
		}
	}
	if grants := b.effectiveChatGrants(b.config(), "room"); len(grants) != 0 {
		t.Fatalf("invalid target granted access: %#v", grants)
	}
	for _, cmd := range []string{"/grant lookup 30m alice", "/grant lookup id:bob", "/grant lookup 30m", "/grant lookup 30m 001234"} {
		if got := send(cmd); !strings.Contains(got, "已委派") {
			t.Fatalf("valid grant %q failed: %s", cmd, got)
		}
	}
	if got := send("/revoke lookup @张三"); !strings.Contains(got, "/whoami") {
		t.Fatalf("nickname not rejected: %s", got)
	}
	if got := send("/revoke lookup @alice"); !strings.Contains(got, "已撤销") {
		t.Fatalf("revoke by exact existing ID failed: %s", got)
	}
	grants := b.effectiveChatGrants(b.config(), "room")
	if len(grants) != 3 || grants[0].UserID != "" || grants[1].UserID != "001234" || grants[2].UserID != "bob" {
		t.Fatalf("personal revoke affected the wrong grants: %#v", grants)
	}
	if got := send("/member id:alice qa"); !strings.Contains(got, "后备角色已更新") {
		t.Fatalf("explicit UserID failed: %s", got)
	}
	if role, err := b.store.GetKV(memberKey("alice")); err != nil || role != "qa" {
		t.Fatalf("wrong member role: %q %v", role, err)
	}
}
