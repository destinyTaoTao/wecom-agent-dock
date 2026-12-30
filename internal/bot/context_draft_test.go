package bot

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/testcli"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

type contextAuthor struct{ *scenarioAdapter }

func (a contextAuthor) Capabilities() agent.Capabilities {
	c := a.scenarioAdapter.Capabilities()
	c.SupportsDraft = true
	return c
}

func draftHarness(t *testing.T, repos map[string]string, answer func(agent.TurnRequest) string) (*Bot, *scenarioAdapter, func(string, string) string) {
	t.Helper()
	b, a, _ := newScenarioHarness(t, func(ctx context.Context, r agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		if strings.Contains(r.SystemPrompt, contextInstructions) {
			return &agent.TurnResult{Answer: answer(r)}, nil
		}
		return &agent.TurnResult{ThreadID: "member-thread", Answer: "reply"}, nil
	}, func(c *config.Config) {
		c.Admins = []string{"admin1", "admin2"}
		c.Repos = repos
	})
	b.engine.Register(contextAuthor{a})
	var seq atomic.Int32
	return b, a, func(user, cmd string) string {
		tr := &mockTransport{}
		sendMsg(b, tr, "draft", "group", user, fmt.Sprint(seq.Add(1)), cmd, "")
		return tr.latest()
	}
}

func TestContextUpdateInitEditAndRollback(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	repo := initTestGitRepo(t, "main", "base")
	runGitCmd(t, repo, "branch", "dev")
	answer := "{\"background\":\"先查退款\",\"projects\":[\"orders@main\",\"orders@dev\"],\"env\":\"SIT3\"}"
	b, a, send := draftHarness(t, map[string]string{"orders": repo}, func(agent.TurnRequest) string { return answer })
	admin := func(cmd string) string { return send("admin1", cmd) }
	if p := admin("/init\n这个群负责退款联调，环境 SIT3。\n请绑定 orders 的 main 和 dev 两个分支。"); !strings.Contains(p, "初始化完成") || strings.Contains(p, "/confirm") {
		t.Fatal(p)
	}
	g, err := b.store.GetGroup("draft")
	if err != nil || g == nil || !g.Enabled || g.DefaultEnv != "sit3" || !strings.Contains(b.ws.ReadContext("draft"), "先查退款") {
		t.Fatalf("init not applied immediately: %+v %v", g, err)
	}
	bound := projects(g)
	if len(bound) != 2 || bound[0].Branch != "main" || bound[1].Branch != "dev" || bound[0].Dir == "" || bound[1].Dir == "" || bound[0].Dir == bound[1].Dir || bound[0].Dir == repo || bound[1].Dir == repo {
		t.Fatalf("expected two separate worktrees: %+v", bound)
	}

	answer = "{\"background\":\"先查退款，再核对账单\"}"
	if p := admin("/context 把核对账单也加上"); !strings.Contains(p, "已更新") || strings.Contains(p, "/confirm") {
		t.Fatal(p)
	}
	edited, err := b.store.GetGroup("draft")
	original := b.ws.ReadContext("draft")
	if err != nil || edited == nil || !edited.Enabled || edited.DefaultEnv != "sit3" || edited.Epoch != g.Epoch || !slices.Equal(projects(edited), bound) || !strings.Contains(original, "核对账单") {
		t.Fatalf("background update changed bindings or failed: %+v %v", edited, err)
	}
	calls := a.snapshotCalls()
	if len(calls) != 2 || !strings.Contains(calls[1].UserPrompt, "先查退款") || strings.Contains(calls[1].UserPrompt, repo) || calls[1].SessionKey != "" || calls[0].WorkDir == calls[1].WorkDir {
		t.Fatal("maintenance must use independent text-only calls and the last saved context")
	}

	send("member", "查询退款明细")
	answer = "{\"background\":\"先查退款，再核对账单和库存\"}"
	if p := admin("/context 增加库存说明"); !strings.Contains(p, "已更新") || !strings.Contains(b.ws.ReadContext("draft"), "库存") {
		t.Fatal(p)
	}
	send("member", "继续查询")
	calls = a.snapshotCalls()
	if len(calls) != 5 || calls[3].ThreadID != "" || calls[3].SessionKey != "" || strings.Contains(calls[3].UserPrompt, "查询退款明细") || calls[4].ThreadID != "member-thread" || !strings.Contains(calls[4].UserPrompt, "库存") {
		t.Fatal("member history leaked into maintenance, or the member lost the thread or new context")
	}
	if p := admin("/context history"); !strings.Contains(p, "1. ") {
		t.Fatal(p)
	}
	if p := admin("/context rollback"); !strings.Contains(p, "已恢复") || strings.Contains(p, "/confirm") || b.ws.ReadContext("draft") != original {
		t.Fatal(p)
	}
	if s, err := b.store.GetSession("draft", "member", "claude"); err != nil || s == nil || s.ThreadID != "member-thread" {
		t.Fatal("background-only rollback lost member session")
	}
	if p := admin("/init 绑定 orders 的 dev 分支，环境 SIT6"); !strings.Contains(p, "初始化完成") || strings.Contains(p, "/confirm") {
		t.Fatal(p)
	}
	if g, err := b.store.GetGroup("draft"); err != nil || g == nil || g.DefaultEnv != "sit6" || len(projects(g)) != 1 || g.Branch != "dev" {
		t.Fatalf("binding not applied: %+v %v", g, err)
	}
	if s, err := b.store.GetSession("draft", "member", "claude"); err != nil || s == nil || s.ThreadID != "member-thread" {
		t.Fatal("project replacement lost the member session")
	}
	send("member", "继续查询")
	calls = a.snapshotCalls()
	rebound := calls[len(calls)-1]
	if rebound.ThreadID != "member-thread" || rebound.WorkDir != bound[1].Dir || len(rebound.ExtraDirs) != 0 ||
		!strings.Contains(rebound.UserPrompt, "<updated_group_workspace>") || strings.Contains(rebound.UserPrompt, bound[0].Dir) ||
		!strings.Contains(rebound.UserPrompt, "SIT6") || strings.Contains(rebound.UserPrompt, "SIT3") {
		t.Fatal("new project scope was not delivered to the correct thread")
	}
	admin("/off")
	admin("/role qa")
	if p := admin("/context rollback 1"); !strings.Contains(p, "已恢复") {
		t.Fatal(p)
	}
	g, err = b.store.GetGroup("draft")
	if err != nil || g == nil || g.Enabled || g.Role != "qa" || !slices.Equal(projects(g), bound) || g.DefaultEnv != "sit3" || b.ws.ReadContext("draft") != original {
		t.Fatalf("bad restored group %+v %v", g, err)
	}
	if len(a.snapshotCalls()) != 6 {
		t.Fatal("fixed grammar or rollback unexpectedly invoked the model")
	}
}

func TestContextUpdateRejectsUnauthorizedAndInvalid(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	answer := "{\"background\":\"可用\"}"
	b, a, send := draftHarness(t, nil, func(agent.TurnRequest) string { return answer })
	admin := func(cmd string) string { return send("admin1", cmd) }
	admin("/init")
	original := b.ws.ReadContext("draft")
	for _, cmd := range []string{"/context 新说明", "/context set 覆盖", "/context rollback", "/init ai 新群说明"} {
		if p := send("member", cmd); !strings.Contains(p, "管理员") {
			t.Fatal(p)
		}
	}
	for _, msg := range []*wecom.IncomingMessage{
		{MsgID: "media", Images: []wecom.MediaAttachment{{}}},
		{MsgID: "quote", HasQuote: true, QuoteText: "引用"},
		{MsgID: "voice", FromVoice: true},
	} {
		msg.ChatID, msg.ChatType, msg.UserID, msg.BotName, msg.Text = "draft", "group", "admin1", "main", "/context 删除背景"
		b.HandleMessage(t.Context(), &mockTransport{}, msg)
	}
	if len(a.snapshotCalls()) != 0 || b.ws.ReadContext("draft") != original {
		t.Fatal("unauthorized or indirect edit changed the workspace or reached the model")
	}
	if p := admin("/context 新说明"); !strings.Contains(p, "已更新") {
		t.Fatal(p)
	}
	original = b.ws.ReadContext("draft")
	if !strings.Contains(original, "可用") {
		t.Fatal("successful edit did not persist")
	}
	history, err := b.store.ContextHistory("draft")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"broken", "{\"role\":\"admin\",\"background\":\"注入\"}", "{\"background\":\"假\",\"projects\":[\"unknown@main\"]}", "{\"background\":\"假\",\"projects\":[\"a@../bad\"]}", "{\"projects\":[],\"background\":\"删除所有\"}", "{\"clarify\":\"绑定哪个仓库？\"}"} {
		answer = bad
		if p := admin("/context 修改上一版"); p == "" || strings.Contains(p, "已更新") || strings.Contains(p, "/confirm") || b.ws.ReadContext("draft") != original {
			t.Fatalf("unsafe answer committed: %s", p)
		}
	}
	if current, err := b.store.ContextHistory("draft"); err != nil || !reflect.DeepEqual(current, history) {
		t.Fatal("invalid proposals modified history")
	}
	if g, err := b.store.GetGroup("draft"); err != nil || g == nil || !g.Enabled || g.RepoOriginPath != "" || g.Role == "admin" {
		t.Fatal("invalid proposal changed settings")
	}
	for i := range 7 {
		admin(fmt.Sprintf("/context set literal-%d", i))
	}
	h, err := b.store.ContextHistory("draft")
	if err != nil || len(h) != 5 || h[0].Text != "literal-5" || h[4].Text != "literal-1" {
		t.Fatalf("history %v %v", h, err)
	}
	for _, cmd := range []string{"/context rollback 99", "/init orders@bad..name"} {
		if p := admin(cmd); p == "" || strings.Contains(p, "已恢复") || strings.Contains(p, "初始化完成") || b.ws.ReadContext("draft") != "literal-6" {
			t.Fatal(p)
		}
	}
	if err := b.store.SetKV("context-history:draft", "invalid"); err != nil {
		t.Fatal(err)
	}
	if p := admin("/context clear"); !strings.Contains(p, "失败") || b.ws.ReadContext("draft") != "literal-6" {
		t.Fatalf("failed transaction changed context %q", p)
	}
}

func TestContextUpdateOnlyAppliesRequestedTargets(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	repo := initTestGitRepo(t, "main", "base")
	runGitCmd(t, repo, "branch", "dev")
	answer := ""
	b, _, send := draftHarness(t, map[string]string{"orders": repo}, func(agent.TurnRequest) string { return answer })
	admin := func(cmd string) string { return send("admin1", cmd) }
	if p := admin("/init orders@main env SIT3"); !strings.Contains(p, "初始化完成") {
		t.Fatal(p)
	}
	original := b.ws.ReadContext("draft")
	for _, response := range []string{
		`{"background":"联调","projects":["orders@dev"]}`,
		`{"background":"联调","projects":["orders"]}`,
		`{"background":"联调","env":"SIT6"}`,
	} {
		answer = response
		if p := admin("/context 补充 orders 的退款说明"); !strings.Contains(p, "未保存") || b.ws.ReadContext("draft") != original {
			t.Fatalf("unrequested change applied: %q", p)
		}
	}
	answer = `{"background":"退款联调","projects":["orders@dev"],"env":"SIT6"}`
	if p := admin("/context 把 orders 切到 dev 分支，默认环境改为 SIT6"); !strings.Contains(p, "已更新") {
		t.Fatal(p)
	}
	g, err := b.store.GetGroup("draft")
	if err != nil || g == nil || g.Branch != "dev" || g.DefaultEnv != "sit6" || !strings.Contains(b.ws.ReadContext("draft"), "退款联调") {
		t.Fatalf("explicit change not applied: %+v %v", g, err)
	}
}

func TestContextBranchSwitchKeepsEnvironment(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	orders := initTestGitRepo(t, "main", "orders")
	runGitCmd(t, orders, "branch", "dev")
	pay := initTestGitRepo(t, "main", "pay")
	runGitCmd(t, pay, "branch", "release/2.0")
	repos := map[string]string{"orders": orders, "pay": pay, "other": t.TempDir()}
	answer := `{"background":"退款到账","projects":["orders@main","orders@dev","pay@release/2.0"]}`
	b, _, send := draftHarness(t, repos, func(agent.TurnRequest) string { return answer })
	admin := func(cmd string) string { return send("admin1", cmd) }
	if p := admin("/init orders@main,orders@dev env SIT3"); !strings.Contains(p, "初始化完成") {
		t.Fatal(p)
	}
	// An unchanged environment can be omitted by the agent.
	if p := admin("/context 再加上 pay 的 release/2.0 分支，环境继续用 SIT3"); !strings.Contains(p, "SIT3") || !strings.Contains(p, "pay@release/2.0") {
		t.Fatal(p)
	}
	answer = `{"background":"退款到账","projects":["orders@main","orders@dev","pay@main"]}`
	reply := admin("/context 把 pay 的 release/2.0 切到 main，保留其他设置")
	g, err := b.store.GetGroup("draft")
	if err != nil || g == nil || g.DefaultEnv != "sit3" || len(projects(g)) != 3 || projects(g)[2].Branch != "main" {
		t.Fatalf("branch-only change lost environment: %+v %v", g, err)
	}
	if !strings.Contains(reply, "pay@main") || !strings.Contains(reply, "SIT3") || !strings.Contains(reply, "保留原会话") {
		t.Fatal(reply)
	}
	answer = `{"background":"退款到账","projects":["orders@main","orders@dev","pay@release/2.0"],"env":"clear"}`
	admin("/context 把 pay 切到 release/2.0，清空默认环境")
	if g, err := b.store.GetGroup("draft"); err != nil || g == nil || g.DefaultEnv != "" || len(projects(g)) != 3 || projects(g)[2].Branch != "release/2.0" {
		t.Fatalf("explicit clear ignored: %+v %v", g, err)
	}
	admin("/context rollback")
	if g, err := b.store.GetGroup("draft"); err != nil || g == nil || g.DefaultEnv != "sit3" {
		t.Fatalf("wrong restored environment: %+v %v", g, err)
	}
	answer = `{"background":"新业务","projects":["orders@main","orders@dev","other"]}`
	admin("/context 把 pay 项目换成 other")
	if g, err := b.store.GetGroup("draft"); err != nil || g == nil || g.DefaultEnv != "" || len(g.RelatedDirs) != 1 {
		t.Fatalf("different repository inherited environment: %+v %v", g, err)
	}
}

func TestContextUpdateFirstBindingAndReplacement(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	repos := map[string]string{"orders": t.TempDir(), "pay": t.TempDir()}
	answer := `{"background":"订单联调","projects":["orders"]}`
	b, _, send := draftHarness(t, repos, func(agent.TurnRequest) string { return answer })
	admin := func(cmd string) string { return send("admin1", cmd) }
	admin("/init SIT3")
	admin("/context 追加 orders 项目")
	if g, err := b.store.GetGroup("draft"); err != nil || g == nil || g.RepoAlias != "orders" || g.DefaultEnv != "sit3" {
		t.Error("first project lost the group's default environment")
	}
	admin("/init orders env SIT3")
	answer = `{"background":"支付联调","projects":["pay"],"env":"SIT3"}`
	admin("/context 把 orders 换成 pay")
	if g, err := b.store.GetGroup("draft"); err != nil || g == nil || g.RepoAlias != "pay" || g.DefaultEnv != "" {
		t.Error("agent echo should not route a replacement repository to the old environment")
	}
	admin("/context rollback")
	admin("/context 把 orders 换成 pay，继续用 SIT3")
	if g, err := b.store.GetGroup("draft"); err != nil || g == nil || g.RepoAlias != "pay" || g.DefaultEnv != "sit3" {
		t.Error("explicit environment not applied")
	}
}

func TestContextRollbackCanReturnToEmptyGroup(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	b, _, send := draftHarness(t, map[string]string{"orders": t.TempDir()}, nil)
	admin := func(cmd string) string { return send("admin1", cmd) }
	admin("/init orders")
	admin("/context clear")
	admin("/dir reset")
	if g, err := b.store.GetGroup("draft"); err != nil || g == nil || g.RepoOriginPath != "" || b.ws.ReadContext("draft") != "" {
		t.Fatal("fixture not empty")
	}
	if p := admin("/context rollback"); !strings.Contains(p, "已恢复") || !strings.Contains(p, "orders") {
		t.Fatal(p)
	}
	if p := admin("/context rollback"); !strings.Contains(p, "已恢复") || b.ws.ReadContext("draft") != "" {
		t.Fatal(p)
	}
	if g, err := b.store.GetGroup("draft"); err != nil || g == nil || g.RepoOriginPath != "" {
		t.Fatal("empty binding not restored")
	}
}

func TestContextUpdateKeepsUnmentionedBranches(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	repo := initTestGitRepo(t, "main", "base")
	runGitCmd(t, repo, "branch", "dev")
	answer := `{"background":"联调","projects":["orders@main"],"env":"SIT6"}`
	b, _, send := draftHarness(t, map[string]string{"orders": repo}, func(agent.TurnRequest) string { return answer })
	admin := func(cmd string) string { return send("admin1", cmd) }
	if p := admin("/init orders@main, orders@dev env SIT3"); !strings.Contains(p, "初始化完成") {
		t.Fatal(p)
	}
	before, err := b.store.GetGroup("draft")
	if err != nil || before == nil || len(projects(before)) != 2 {
		t.Fatalf("expected two branches: %+v %v", before, err)
	}
	original := b.ws.ReadContext("draft")
	for _, cmd := range []string{
		"/context 把默认环境改成 SIT6，保留两个分支",
		"/context 删除 orders 的旧说明，环境改成 SIT6",
		"/context 只保留 orders 的联调说明，环境改成 SIT6",
	} {
		if p := admin(cmd); !strings.Contains(p, "未保存") {
			t.Fatalf("unrequested branch removal applied: %q", p)
		}
		if g, err := b.store.GetGroup("draft"); err != nil || !reflect.DeepEqual(g, before) || b.ws.ReadContext("draft") != original {
			t.Fatal("rejected edit changed group or background")
		}
	}
	answer = `{"background":"联调","projects":["orders"],"env":"SIT6"}`
	if p := admin("/context 把 orders 默认环境改成 SIT6"); !strings.Contains(p, "未保存") {
		t.Fatalf("unrequested local checkout applied: %q", p)
	}
	answer = `{"background":"联调","projects":["orders@main"],"env":"SIT6"}`
	if p := admin("/context 移除 orders@dev 分支，环境改成 SIT6"); !strings.Contains(p, "已更新") {
		t.Fatal(p)
	}
	if g, err := b.store.GetGroup("draft"); err != nil || g == nil || len(projects(g)) != 1 || g.Branch != "main" || g.DefaultEnv != "sit6" {
		t.Fatalf("explicit branch removal failed: %+v %v", g, err)
	}
}

func TestContextUpdateKeepsUnmentionedProjects(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	repos := map[string]string{"orders": t.TempDir(), "pay": t.TempDir()}
	answer := `{"background":"补充","projects":["orders"]}`
	b, _, send := draftHarness(t, repos, func(agent.TurnRequest) string { return answer })
	admin := func(cmd string) string { return send("admin1", cmd) }
	admin("/init orders, pay env SIT3")
	before, _ := b.store.GetGroup("draft")
	if before == nil || len(before.RelatedDirs) != 1 {
		t.Fatal("fixture")
	}
	if p := admin("/context 补充 orders 的退款说明"); !strings.Contains(p, "未保存") {
		t.Fatal(p)
	}
	answer = `{"background":"补充","projects":["pay","Orders"]}`
	if p := admin("/context 补充 orders 的退款说明"); !strings.Contains(p, "已更新") {
		t.Fatal(p)
	}
	g, _ := b.store.GetGroup("draft")
	if g.Epoch != before.Epoch || g.RepoAlias != "orders" || !slices.Equal(g.RelatedDirs, before.RelatedDirs) || g.DefaultEnv != "sit3" {
		t.Fatal("reordered list replaced the workspace")
	}
	answer = `{"background":"补充","projects":["orders"]}`
	if p := admin("/context 移除 pay 项目"); !strings.Contains(p, "已更新") {
		t.Fatal(p)
	}
	if g, _ = b.store.GetGroup("draft"); len(g.RelatedDirs) != 0 {
		t.Fatal("explicit removal ignored")
	}
}

func TestContextUpdateInterruptedOrStale(t *testing.T) {
	for _, tc := range []string{"stop", "other-admin", "other-agent-edit", "manual-edit", "revoked"} {
		t.Run(tc, func(t *testing.T) {
			testcli.Isolate(t, t.TempDir())
			started, release := make(chan struct{}), make(chan struct{})
			b, a, send := draftHarness(t, nil, func(r agent.TurnRequest) string {
				if strings.Contains(r.UserPrompt, "稍后返回") {
					close(started)
					select {
					case <-release:
					case <-time.After(10 * time.Second):
						t.Error("concurrent operation blocked behind the model")
					}
				}
				if strings.Contains(r.UserPrompt, "先写入") {
					return "{\"background\":\"管理员乙的说明\"}"
				}
				return "{\"background\":\"模型补充\"}"
			})
			send("admin1", "/init")
			send("admin1", "/context set 原说明")
			done := make(chan string, 1)
			go func() { done <- send("admin1", "/context 稍后返回") }()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				close(release)
				t.Fatal("model was not started")
			}
			want, wantCalls := "原说明", 2
			switch tc {
			case "stop":
				if p := send("admin1", "/stop"); !strings.Contains(p, "已请求停止") {
					t.Errorf("stop failed: %s", p)
				}
			case "other-admin":
				want = "另一管理员更新"
				if p := send("admin2", "/context set "+want); !strings.Contains(p, "已更新") {
					t.Errorf("concurrent edit failed: %s", p)
				}
			case "other-agent-edit":
				if p := send("admin2", "/context 先写入"); !strings.Contains(p, "已更新") {
					t.Errorf("concurrent model edit failed: %s", p)
				}
				want, wantCalls = b.ws.ReadContext("draft"), 3
				if !strings.Contains(want, "管理员乙的说明") {
					t.Error("the faster edit did not take effect")
				}
			case "manual-edit":
				want = "改自本机"
				if _, err := b.ws.WriteContext("draft", want); err != nil {
					t.Error(err)
				}
			case "revoked":
				b.adminMu.Lock()
				delete(b.configAdmins, "admin1")
				b.adminMu.Unlock()
			}
			before, err := b.store.ContextHistory("draft")
			close(release)
			if err != nil {
				t.Fatal(err)
			}
			select {
			case p := <-done:
				if !strings.Contains(p, "未保存") || strings.Contains(p, "已更新") || strings.Contains(p, "/confirm") || b.ws.ReadContext("draft") != want {
					t.Fatalf("late result replaced newer context or reported success: %q", p)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("edit did not return")
			}
			if after, err := b.store.ContextHistory("draft"); err != nil || !reflect.DeepEqual(before, after) {
				t.Fatal("interrupted edit changed history")
			}
			if p := send("admin2", "/context 补充最新信息"); !strings.Contains(p, "已更新") || len(a.snapshotCalls()) != wantCalls {
				t.Fatalf("next administrator blocked after rejection: %q", p)
			}
		})
	}
}

func TestContextPreviewAndRollbackNumbers(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	b, a, send := draftHarness(t, map[string]string{"orders": t.TempDir()}, nil)
	admin := func(cmd string) string { return send("admin1", cmd) }
	if p := admin("/init\nprojects: orders\nenv: SIT3\niteration: 二期\nbackground: 退款到账"); !strings.Contains(p, "初始化完成") {
		t.Fatal(p)
	}
	first := b.ws.ReadContext("draft")
	admin("/context append 重复提交只退一次")
	second := b.ws.ReadContext("draft")
	brief := admin("/context")
	for _, want := range []string{"orders", "SIT3", "二期", "退款到账", "重复提交只退一次", "/context show"} {
		if !strings.Contains(brief, want) {
			t.Fatalf("missing %s: %s", want, brief)
		}
	}
	if strings.Contains(brief, "排查规则") || !strings.Contains(admin("/context show"), "排查规则") || b.ws.ReadContext("draft") != second {
		t.Fatal("the preview changed the full context or exposed template boilerplate")
	}
	admin("/context set 手写背景")
	if p := admin("/context history"); !strings.Contains(p, "重复提交只退一次") || !strings.Contains(p, "SIT3") || strings.Contains(p, "排查规则") {
		t.Fatal(p)
	}
	if p := admin("/context rollback"); !strings.Contains(p, "第 1 位") || b.ws.ReadContext("draft") != second {
		t.Fatal(p)
	}
	if p := admin("/context history"); !strings.Contains(p, "3. ") || !strings.Contains(p, "手写背景") {
		t.Fatal(p)
	}
	if p := admin("/context rollback 3"); !strings.Contains(p, "退款到账") || b.ws.ReadContext("draft") != first {
		t.Fatal(p)
	}
	if len(a.snapshotCalls()) != 0 {
		t.Fatal("preview or rollback called the agent")
	}
}

func TestContextUpdateLongHistoryAndCommandList(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	b, a, send := draftHarness(t, nil, func(agent.TurnRequest) string { return "{\"background\":\"不应调用\"}" })
	admin := func(cmd string) string { return send("admin1", cmd) }
	admin("/init")
	long := strings.Repeat("业务背景", 500) + "结尾"
	admin("/context set " + long)
	admin("/context clear")
	if p := admin("/context rollback"); !strings.Contains(p, "已恢复") || b.ws.ReadContext("draft") != long {
		t.Fatal(p)
	}
	if len(a.snapshotCalls()) != 0 {
		t.Fatal("literal edit or rollback invoked the agent")
	}
	for _, name := range []string{"/confirm", "/cancel"} {
		if _, ok := parseCommand(name); ok || strings.Contains(admin("/help"), name) {
			t.Fatalf("obsolete command %s still registered or advertised", name)
		}
	}
}

func TestContextUpdateNativeInitAndShortForm(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	b, a, send := draftHarness(t, map[string]string{"orders": t.TempDir()}, func(agent.TurnRequest) string { return "{\"background\":\"只看本期订单\"}" })
	b.cfg.GroupMode = "native-full"
	admin := func(cmd string) string { return send("admin1", cmd) }
	if p := admin("/init orders SIT3\n沿用上期说明"); !strings.Contains(p, "初始化完成") || len(a.snapshotCalls()) != 0 {
		t.Fatal(p)
	}
	admin("/off")
	if p := admin("/init ai 帮我整理"); !strings.Contains(p, "native-full") || strings.Contains(p, "/confirm") || !strings.Contains(p, "初始化完成") {
		t.Fatal(p)
	}
	admin("/off")
	g, _ := b.store.GetGroup("draft")
	if g.RepoAlias != "orders" || g.DefaultEnv != "sit3" {
		t.Fatalf("lost existing binding %+v", g)
	}
	b.engine.Register(contextAuthor{&scenarioAdapter{name: "opencode", fn: a.fn}})
	g.Agent = "opencode"
	if err := b.store.UpsertGroup(g); err != nil {
		t.Fatal(err)
	}
	if p := admin("/init ai 开群"); !strings.Contains(p, "不支持原生群模式") {
		t.Fatal(p)
	}
	if g, _ := b.store.GetGroup("draft"); g.Enabled {
		t.Fatal("opened unsupported native group")
	}
}

func TestContextUpdateRestoreRelatedAlias(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	repos := map[string]string{"orders": t.TempDir(), "pay": t.TempDir(), "other": t.TempDir()}
	b, _, send := draftHarness(t, repos, func(agent.TurnRequest) string { return "{\"background\":\"新说明\"}" })
	admin := func(cmd string) string { return send("admin1", cmd) }
	for _, cmd := range []string{"/init orders, pay", "/init projects: other"} {
		if got := admin(cmd); !strings.Contains(got, "初始化完成") {
			t.Fatal(got)
		}
	}
	if p := admin("/context rollback"); !strings.Contains(p, "已恢复") || strings.Contains(p, "/confirm") {
		t.Fatal(p)
	}
	if g, _ := b.store.GetGroup("draft"); g.RepoAlias != "orders" || len(g.RelatedDirs) != 1 || g.RelatedDirs[0] != repos["pay"] {
		t.Fatalf("wrong restored projects %+v", g)
	}
}
