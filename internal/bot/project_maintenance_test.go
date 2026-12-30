package bot

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/testcli"
)

func TestProjectRemovePreservesWorkspace(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	repo := initTestGitRepo(t, "main", "main")
	runGitCmd(t, repo, "branch", "uat")
	local, other := t.TempDir(), t.TempDir()
	b, a, tr := newScenarioHarness(t, nil, func(c *config.Config) { c.Repos = map[string]string{"orders": repo, "local": local, "other": other} })
	send := chatCommandSender(t, b, tr)
	admin := func(cmd string) string { return send("group", "admin1", cmd) }
	admin("/project list")
	if g, e := b.store.GetGroup("room"); e != nil || g != nil {
		t.Fatalf("read created a group: %+v %v", g, e)
	}
	if s := admin("/init 测试群"); !strings.Contains(s, "初始化完成") {
		t.Fatal(s)
	}
	if s := admin("/init\nprojects: orders@main, orders@uat\nenv: SIT3\nbackground: 测试说明"); !strings.Contains(s, "初始化完成") {
		t.Fatal(s)
	}
	for _, cmd := range []string{"/init\nprojects: orders uat", "/init\nprojects: orders SIT3", "/init\nprojects: orders dev"} {
		if s := admin(cmd); !strings.Contains(s, "未修改") || !strings.Contains(s, "env:") {
			t.Fatalf("ambiguous input %s: %s", cmd, s)
		}
	}
	before := b.ws.ReadContext("room")
	if s := admin("/project remove orders"); !strings.Contains(s, "匹配多个") {
		t.Fatal(s)
	}
	if s := send("group", "member1", "/project clear confirm"); !strings.Contains(s, "管理员") {
		t.Fatal(s)
	}
	if s := admin("/project clear"); !strings.Contains(s, "2 个") {
		t.Fatal(s)
	}
	if s := admin("/project remove orders@main"); !strings.Contains(s, "已移除") {
		t.Fatal(s)
	}
	g, _ := b.store.GetGroup("room")
	if !g.Enabled || g.Branch != "uat" || len(g.Projects) != 0 || g.DefaultEnv != "sit3" || before != b.ws.ReadContext("room") {
		t.Fatalf("%+v", g)
	}
	if _, err := os.Stat(g.WorktreePath); err != nil {
		t.Fatal(err)
	}
	if s := admin("/project clear confirm"); !strings.Contains(s, "默认项目发现") {
		t.Fatal(s)
	}
	if s := admin("/project list"); !strings.Contains(s, "尚未绑定") {
		t.Fatal(s)
	}
	if before != b.ws.ReadContext("room") {
		t.Fatal("lost group notes")
	}
	if s := admin("/init local, other"); !strings.Contains(s, "初始化完成") {
		t.Fatal(s)
	}
	if s := admin("/project add orders@main"); !strings.Contains(s, "已绑定") {
		t.Fatal(s)
	}
	admin("/project remove local")
	g, _ = b.store.GetGroup("room")
	if g.RepoAlias != "other" || g.LastSyncAt == 0 || len(g.Projects) != 1 {
		t.Fatalf("local promotion/sync: %+v", g)
	}
	admin("/project remove orders")
	g, _ = b.store.GetGroup("room")
	if g.RepoAlias != "other" || g.LastSyncAt != 0 || len(g.Projects) != 0 {
		t.Fatalf("remove secondary: %+v", g)
	}
	if got := send("single", "admin1", "/project add orders@main"); !strings.Contains(got, "已绑定") || strings.Contains(got, "/on") {
		t.Fatal(got)
	}
	if len(a.snapshotCalls()) != 0 {
		t.Fatal("ordinary maintenance reached model")
	}
}

func TestOverviewPrivacyAndCount(t *testing.T) {
	b, _, tr := newScenarioHarness(t, nil)
	for _, id := range []string{"~dm~private", "~~dm~escaped", "room", "other", "demo", "alpha", "beta", "gamma"} {
		if err := b.store.UpsertGroup(&store.Group{ChatID: id, Enabled: id != "other", Role: "qa", DefaultEnv: "sit6", RepoOriginPath: filepath.Join("hidden-root", "orders"), RepoAlias: "orders", Allowlist: true, AllowedUsers: []string{"hidden-user"}}); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := store.ReadEnabledGroupCount(filepath.Join(b.cfg.DataDir, "bot.db")); err != nil || n != 6 {
		t.Fatal(n, err)
	}
	send := chatCommandSender(t, b, tr)
	for _, r := range []string{send("group", "admin1", "/groups"), send("single", "user", "/groups")} {
		if strings.Contains(r, "orders") {
			t.Fatal(r)
		}
	}
	res := send("single", "admin1", "/groups")
	next := send("single", "admin1", "/groups 2")
	all := res + next
	for _, k := range []string{"已开启 6", "orders", "白名单 1", "SIT6", groupRef("room"), groupRef("~~dm~escaped"), "下一页 /groups 2"} {
		if !strings.Contains(all, k) {
			t.Errorf("missing %s in %s", k, all)
		}
	}
	for _, k := range []string{groupRef("~dm~private"), "hidden-root", "hidden-user", "~dm~"} {
		if strings.Contains(all, k) {
			t.Error(all)
		}
	}
	if s := send("single", "admin1", "/groups 99999999999999999"); !strings.Contains(s, "页码") {
		t.Error(s)
	}
}

func TestProjectSummaryListAndClear(t *testing.T) {
	b, a, tr, _ := descriptionFixture(t)
	a.answer = `{"aliases":["订单"],"summary":"负责订单查询"}`
	dispatch(b, tr, "notes", "owner", "/project describe order-api")
	if !strings.Contains(tr.latest(), "已保存") {
		t.Fatal(tr.latest())
	}
	dispatch(b, tr, "summary", "owner", "/project describe list")
	if !strings.Contains(tr.latest(), "负责订单查询") || strings.Contains(tr.latest(), "private-parent") {
		t.Fatal(tr.latest())
	}
	dispatch(b, tr, "delete", "owner", "/project describe clear order-api")
	if !strings.Contains(tr.latest(), "已删除") {
		t.Fatal(tr.latest())
	}
	dispatch(b, tr, "empty", "owner", "/project describe list")
	if !strings.Contains(tr.latest(), "暂无") || len(a.drafts) != 1 {
		t.Fatal(tr.latest())
	}
}
