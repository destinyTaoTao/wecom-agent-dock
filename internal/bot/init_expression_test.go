package bot

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/testcli"
)

func TestInitMultiBranchFormsApplyDirectly(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	act := initTestGitRepo(t, "main", "main")
	runGitCmd(t, act, "branch", "release/1.0")
	pay := initTestGitRepo(t, "dev", "dev")
	runGitCmd(t, pay, "branch", "other")
	b, a, tr := newScenarioHarness(t, nil, func(c *config.Config) {
		c.Repos = map[string]string{"act": act, "pay": pay, "alias": act}
	})
	codex := &scenarioAdapter{name: "codex"}
	b.engine.Register(codex)
	seq := 0
	send := func(chat, text string) string {
		seq++
		sendMsg(b, tr, chat, "group", "admin1", fmt.Sprint(seq), text, "")
		return tr.latest()
	}

	const natural = "/init 绑定 act 的 main 和 release/1.0 分支，还有 pay 的 dev 分支，环境 SIT6，角色测试，用 codex"
	sendMsg(b, tr, "natural", "group", "alice", "denied", natural, "")
	if !strings.Contains(tr.latest(), "仅管理员") {
		t.Fatal("a member could initialize the group")
	}
	if g, err := b.store.GetGroup("natural"); err != nil || g != nil {
		t.Fatalf("unauthorized initialization created a group: %+v, %v", g, err)
	}
	if _, err := os.Stat(b.ws.GroupDir("natural")); !os.IsNotExist(err) {
		t.Fatalf("unauthorized initialization created a group directory: %v", err)
	}

	dirs := map[string]bool{}
	for _, tc := range []struct{ chat, text string }{
		{"natural", natural},
		{"template", "/init\nprojects: act@main, act@release/1.0, pay@dev\nenv: SIT6\nrole: qa\nagent: codex"},
		{"direct", "/init act@main, act@release/1.0, pay@dev env SIT6 role qa agent codex"},
	} {
		chat := tc.chat
		if got := send(chat, tc.text); !strings.Contains(got, "初始化完成") {
			t.Fatalf("%s failed: %q", chat, got)
		}
		g, _ := b.store.GetGroup(chat)
		if g == nil || !g.Enabled || g.Agent != "codex" || g.Role != "qa" || g.DefaultEnv != "sit6" || len(projects(g)) != 3 {
			t.Fatalf("bad binding: %+v", g)
		}
		list := send(chat, "/project list")
		ctx := b.ws.ReadContext(chat)
		for i, name := range []string{"act @ main", "act @ release/1.0", "pay @ dev"} {
			p := projects(g)[i]
			if p.Alias+" @ "+p.Branch != name || !strings.Contains(list, name) ||
				!strings.Contains(ctx, "`"+p.Alias+"` @ `"+p.Branch+"`") ||
				dirs[p.Dir] || p.Dir == p.Repo || runGitCmd(t, p.Dir, "rev-parse", "--abbrev-ref", "HEAD") != "HEAD" {
				t.Fatalf("missing or overlapping %s: %+v; %q", name, p, list)
			}
			dirs[p.Dir] = true
		}
	}
	if len(a.snapshotCalls())+len(codex.snapshotCalls()) != 0 {
		t.Fatal("deterministic initialization reached the model")
	}
	if got := send("direct", "/project add pay@other"); !strings.Contains(got, "已绑定") {
		t.Fatalf("adding another secondary branch failed: %q", got)
	}
	want := []string{"act @ main", "act @ release/1.0", "pay @ dev", "pay @ other"}
	if got := send("direct", "/project list"); got != strings.Join(want, "\n") {
		t.Fatalf("unexpected projects: %q", got)
	}
	refs := send("direct", "/sync")
	for _, ref := range want {
		var ok bool
		_, refs, ok = strings.Cut(refs, ref)
		if !ok {
			t.Fatalf("ordered sync missing %s", ref)
		}
	}
	send("direct", "对比这些分支")
	calls := codex.snapshotCalls()
	g, _ := b.store.GetGroup("direct")
	if len(calls) != 1 || calls[0].WorkDir != g.WorktreePath || slices.Contains(calls[0].ExtraDirs, act) || slices.Contains(calls[0].ExtraDirs, pay) {
		t.Fatalf("incorrect access to branch checkout or origin: %q", tr.latest())
	}
	for _, p := range projects(g) {
		if !slices.Contains(calls[0].PromptInput.BranchDirs, p.Alias+"@"+p.Branch+" → "+p.Dir) {
			t.Fatalf("checkout missing from model mapping: %s@%s", p.Alias, p.Branch)
		}
		if strings.Contains(tr.latest(), p.Dir) {
			t.Fatal("private checkout path in public evidence footer")
		}
	}
	for _, p := range g.Projects {
		if !slices.Contains(calls[0].ExtraDirs, p.Dir) {
			t.Fatalf("agent cannot access secondary branch %s@%s", p.Alias, p.Branch)
		}
	}
	for _, cmd := range []string{"/project add act main", "/project add alias release/1.0", "/project add pay@other"} {
		if got := send("direct", cmd); !strings.Contains(got, "重复") {
			t.Fatalf("duplicate accepted: %q", got)
		}
	}
	if now, _ := b.store.GetGroup("direct"); !reflect.DeepEqual(g, now) {
		t.Fatal("duplicate binding changed group state")
	}
}

func TestInitMissingLaterBranchPreservesEarlierSnapshots(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	a := initTestGitRepo(t, "main", "initial")
	p := initTestGitRepo(t, "main", "payments")
	b, _, tr := fixture(t)
	b.cfg.Repos = map[string]string{"orders": a, "pay": p}
	dispatch(b, tr, "original", "owner", "/init orders main")
	g, err := b.store.GetGroup("g")
	if err != nil || g == nil || g.WorktreePath == "" {
		t.Fatalf("initial bind failed: %v %s", err, tr.latest())
	}
	head := runGitCmd(t, g.WorktreePath, "rev-parse", "HEAD")
	runGitCmd(t, a, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "next")
	runGitCmd(t, a, "branch", "next")
	// A local ref cannot satisfy a remote binding when origin lacks the target.
	runGitCmd(t, p, "branch", "local-only")
	runGitCmd(t, p, "remote", "add", "origin", a)
	dispatch(b, tr, "bad", "owner", "/init orders@main, orders@next, pay@local-only")
	if cur := runGitCmd(t, g.WorktreePath, "rev-parse", "HEAD"); cur != head {
		t.Error("an invalid later target advanced the group's previous snapshot")
	}
	if list, err := os.ReadDir(filepath.Dir(g.WorktreePath)); err != nil || len(list) != 1 {
		t.Errorf("new worktrees left after invalid request: count %d, err %v", len(list), err)
	}
	if now, err := b.store.GetGroup("g"); err != nil || !reflect.DeepEqual(g, now) || !strings.Contains(tr.latest(), "local-only") {
		t.Fatalf("wrong binding or reply: %v %s", err, tr.latest())
	}
	dispatch(b, tr, "valid", "owner", "/init orders@main, pay@next")
	if !strings.Contains(tr.latest(), "初始化完成") {
		t.Fatalf("remote-only target rejected: %s", tr.latest())
	}
}

func TestInitRejectsAmbiguityBeforeGitOrGroupChanges(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	b, a, tr := fixture(t)
	repo := t.TempDir()
	b.cfg.Repos = map[string]string{"act": repo, "alias": repo, "pay": t.TempDir()}
	dispatch(b, tr, "init", "owner", "/init act -- SIT6 原始背景")
	dispatch(b, tr, "off", "owner", "/off")
	g, _ := b.store.GetGroup("g")
	background := b.ws.ReadContext("g")
	if g == nil || g.Enabled || g.RepoAlias != "act" || g.DefaultEnv != "sit6" {
		t.Fatal("invalid fixture")
	}
	// Reject ambiguous input before Git and preserve the disabled room.
	t.Setenv("PATH", t.TempDir())
	for i, cmd := range []string{
		"/init 不存在的项目", "/init 旧版背景群", "/init 绑订 act 的 main 分支",
		"/init 绑定 act 的 main 分支，还有 unknown 的 dev 分支", "/init 绑定 act 的 main 分支，环镜 SIT3",
		"/init 绑定 act 的 main 分支，角色测试，角色产品", "/init 绑定 act 的 main 分支 或者 dev 分支",
		"/init 绑定 act 的 main 和 main 分支", "/init 绑定 act 的 main 分支，还有 alias 的 main 分支",
		"/init 绑定 act，alias 的 main 分支", "/init 绑定 act 的 main 和 bad..branch 分支",
		"/init act@main, act@main", "/init act@main, alias@main", "/init act, alias@main",
		"/init act@main, act", "/init act@main, pay@dev env SIT6 env SIT3", "/init act@main role qx",
		"/init act@main, pay@dev env SIT6 rol qa", "/init act@main, pay@dev agent codex extra",
		"/init act@main, pay@", "/init act@main,,pay@dev", "/init act@main pay@dev",
		"/init projects: act, alias", "/init projects: act@main, act@", "/init projects: act@main, pay@bad..branch",
		"/init projects: act\nrole: qa\nrole: dev", "/init projects: act\nrole: ", "/init projects: act\nagnt: codex",
		"/init projects: act\nenv: SIT3\nrol: qa", "/init projects: act\niteration: 文档\n环竟：SIT6",
		"/init act main env SIT6 role qa", "/init act main, pay dev", "/init projects: act@main, pay@bad branch",
		"/project add act main", "/project add alias@other",
	} {
		dispatch(b, tr, fmt.Sprint(i), "owner", cmd)
		now, _ := b.store.GetGroup("g")
		if !reflect.DeepEqual(g, now) || background != b.ws.ReadContext("g") ||
			strings.Contains(tr.latest(), "worktree") || strings.Contains(tr.latest(), "初始化完成") || strings.HasPrefix(tr.latest(), "已绑定") {
			t.Errorf("%q reached Git or changed disabled room: %q", cmd, tr.latest())
		}
	}
	if len(a.calls) != 0 {
		t.Fatal("invalid command triggered a model call")
	}
	if dirs, _ := os.ReadDir(filepath.Join(b.ws.GroupDir("g"), "worktrees")); len(dirs) != 0 {
		t.Fatal("ambiguous input created worktrees")
	}
}

func TestInitNaturalNamesAndTemplateApplyDirectly(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	users := initTestGitRepo(t, "main", "users")
	runGitCmd(t, users, "branch", "feature/v2")
	library := initTestGitRepo(t, "test", "library")
	b, a, tr := fixture(t)
	b.cfg.Repos = map[string]string{"用户服务": users, "App Library": library}
	for i, input := range []string{
		"/init 请帮我绑定用户服务的main、feature/v2分支，还有 App Library 的 test 分支；环境为SIT6，视角：产品，使用 codex。",
		"/init 绑定 用户服务@main，用户服务@feature/v2，App Library@test，环境 SIT6，角色产品，用 codex",
		"/init\nprojects: 用户服务@main, 用户服务@feature/v2, App Library@test\nenv: SIT6\nrole: pm\nagent: codex",
	} {
		chat := fmt.Sprint(i)
		sendMsg(b, &tr.mockTransport, chat, "group", "owner", "init-"+chat, input, "")
		g, err := b.store.GetGroup(chat)
		if err != nil || g == nil || !g.Enabled || g.Role != "pm" || g.Agent != "codex" || g.DefaultEnv != "sit6" || len(projects(g)) != 3 {
			t.Fatalf("initialization failed for %q: %v %q", input, err, tr.latest())
		}
		for j, name := range []string{"用户服务@main", "用户服务@feature/v2", "App Library@test"} {
			p := projects(g)[j]
			if p.Alias+"@"+p.Branch != name || p.Dir == "" || p.Dir == p.Repo {
				t.Errorf("missing checkout %s for %q: %+v", name, input, p)
			}
		}
	}
	if len(a.calls) != 0 {
		t.Fatal("fixed binding grammar invoked the agent")
	}
	spec, ok := parseStructuredInit("项目：\n用户服务 main\n环境：\nSIT6\n角色：\n测试\n引擎：\ncodex\n背景：流程\n注意：核对环境")
	if !ok || spec.invalid != "" || len(spec.projects) != 1 || spec.projects[0].branch != "main" ||
		spec.roleRaw != "测试" || spec.envRaw != "SIT6" || spec.agentRaw != "codex" || spec.background != "流程\n注意：核对环境" {
		t.Fatalf("legacy template with fields on following lines failed: %+v", spec)
	}
}
