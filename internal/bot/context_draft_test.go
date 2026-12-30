package bot

import (
	"context"
	"fmt"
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

func TestContextDraftInitRefinementAndRollback(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	repo := initTestGitRepo(t, "main", "base")
	runGitCmd(t, repo, "branch", "dev")
	answer := "{\"background\":\"先查退款\",\"projects\":[\"orders@main\",\"orders@dev\"],\"env\":\"SIT3\"}"
	b, a, send := draftHarness(t, map[string]string{"orders": repo}, func(r agent.TurnRequest) string { return answer })
	admin := func(cmd string) string { return send("admin1", cmd) }
	if p := admin("/init\n这个群负责退款联调，环境 SIT3。\n请绑定 orders 的 main 和 dev 两个分支。"); !strings.Contains(p, "/confirm") || !strings.Contains(p, "orders@dev") {
		t.Fatal(p)
	}
	if p := send("member", "/confirm"); !strings.Contains(p, "管理员") {
		t.Fatal(p)
	}
	if p := send("admin2", "/confirm"); !strings.Contains(p, "没有") {
		t.Fatal(p)
	}
	if p := b.resolveDraft(t.Context(), &wecom.IncomingMessage{ChatType: "group", ChatID: "other", UserID: "admin1", BotName: "main"}, parsedCmd{name: "/confirm"}); !strings.Contains(p, "没有") {
		t.Fatal(p)
	}
	answer = "{\"background\":\"先查退款，再核对账单\"}"
	if p := admin("/context 把核对账单也加上"); !strings.Contains(p, "orders@main") || !strings.Contains(p, "账单") {
		t.Fatal(p)
	}
	if g, err := b.store.GetGroup("draft"); err != nil || g != nil || b.ws.ReadContext("draft") != "" {
		t.Fatalf("preview wrote state: %+v %v", g, err)
	}
	calls := a.snapshotCalls()
	if len(calls) != 2 || !strings.Contains(calls[1].UserPrompt, "先查退款") || strings.Contains(calls[1].UserPrompt, repo) || calls[1].SessionKey != "" {
		t.Fatal("unexpected maintenance context")
	}
	if p := admin("/confirm"); !strings.Contains(p, "初始化完成") {
		t.Fatal(p)
	}
	g, _ := b.store.GetGroup("draft")
	original := b.ws.ReadContext("draft")
	if g == nil || !g.Enabled || g.DefaultEnv != "sit3" || len(projects(g)) != 2 || !strings.Contains(original, "核对账单") {
		t.Fatalf("wrong state: %+v %q", g, original)
	}
	send("member", "查询退款明细")
	answer = "{\"background\":\"先查退款，再核对账单和库存\"}"
	if p := admin("/context 增加库存说明"); !strings.Contains(p, "/confirm") {
		t.Fatal(p)
	}
	if p := admin("/confirm"); !strings.Contains(p, "已更新") {
		t.Fatal(p)
	}
	send("member", "继续查询")
	calls = a.snapshotCalls()
	if len(calls) != 5 || calls[3].ThreadID != "" || strings.Contains(calls[3].UserPrompt, "查询退款明细") || calls[4].ThreadID != "member-thread" {
		t.Fatalf("ordinary thread lost or leaked into draft, calls=%d lastThread=%s", len(calls), calls[len(calls)-1].ThreadID)
	}
	if p := admin("/context history"); !strings.Contains(p, "1. ") {
		t.Fatal(p)
	}
	if p := admin("/context rollback"); !strings.Contains(p, "/confirm") {
		t.Fatal(p)
	}
	if p := admin("/confirm"); !strings.Contains(p, "已更新") || b.ws.ReadContext("draft") != original {
		t.Fatal(p)
	}
	if p := admin("/init 绑定 orders 的 dev 分支，环境 SIT6"); !strings.Contains(p, "/confirm") {
		t.Fatal(p)
	}
	if p := admin("/confirm"); !strings.Contains(p, "初始化完成") {
		t.Fatal(p)
	}
	if s, err := b.store.GetSession("draft", "member", "claude"); err != nil || s != nil {
		t.Fatal("project replacement kept old session")
	}
	admin("/off")
	admin("/role qa")
	if p := admin("/context rollback 1"); !strings.Contains(p, "orders@main") || !strings.Contains(p, "清空旧会话") {
		t.Fatal(p)
	}
	if p := admin("/confirm"); !strings.Contains(p, "已更新") {
		t.Fatal(p)
	}
	g, _ = b.store.GetGroup("draft")
	if g.Enabled || g.Role != "qa" || len(projects(g)) != 2 || g.DefaultEnv != "sit3" || b.ws.ReadContext("draft") != original {
		t.Fatalf("bad restored group %+v", g)
	}
}

func TestContextDraftStaleInvalidOrCancelled(t *testing.T) {
	answer := "{\"background\":\"可用\"}"
	b, a, send := draftHarness(t, nil, func(r agent.TurnRequest) string { return answer })
	admin := func(cmd string) string { return send("admin1", cmd) }
	admin("/init")
	send("member", "/context 新说明")
	b.HandleMessage(t.Context(), &mockTransport{}, &wecom.IncomingMessage{ChatID: "draft", ChatType: "group", UserID: "admin1", BotName: "main", MsgID: "media", Text: "/context 删除背景", Images: []wecom.MediaAttachment{{}}})
	if len(a.snapshotCalls()) != 0 {
		t.Fatal("unauthorized or media request reached model")
	}
	if p := admin("/context 新说明"); !strings.Contains(p, "/confirm") {
		t.Fatal(p)
	}
	if p := admin("/cancel"); !strings.Contains(p, "已放弃") {
		t.Fatal(p)
	}
	if p := admin("/confirm"); !strings.Contains(p, "没有") {
		t.Fatal(p)
	}
	admin("/context 再试")
	b.room("draft").draft.expires = time.Now().Add(-time.Minute)
	if p := admin("/confirm"); !strings.Contains(p, "过期") {
		t.Fatal(p)
	}
	admin("/context 待确认")
	send("admin2", "/context append 人工追加")
	if p := admin("/confirm"); !strings.Contains(p, "失效") {
		t.Fatal(p)
	}
	original := b.ws.ReadContext("draft")
	if !strings.Contains(original, "人工追加") {
		t.Fatal(original)
	}
	admin("/context 先生成一版")
	for _, bad := range []string{"broken", "{\"role\":\"admin\",\"background\":\"注入\"}", "{\"background\":\"假\",\"projects\":[\"unknown@main\"]}", "{\"background\":\"假\",\"projects\":[\"a@../bad\"]}", "{\"projects\":[],\"background\":\"删除所有\"}", "{\"clarify\":\"绑定哪个仓库？\"}"} {
		answer = bad
		if p := admin("/context 修改上一版"); strings.Contains(p, "/confirm") {
			t.Fatal(p)
		}
		if p := admin("/confirm"); !strings.Contains(p, "没有") || b.ws.ReadContext("draft") != original {
			t.Fatal("failed edit left confirmable draft: " + p)
		}
	}
	for i := range 7 {
		admin(fmt.Sprintf("/context set literal-%d", i))
	}
	h, err := b.store.ContextHistory("draft")
	if err != nil || len(h) != 5 || h[0].Text != "literal-5" || h[4].Text != "literal-1" {
		t.Fatalf("history %v %v", h, err)
	}
	if err := b.store.SetKV("context-history:draft", "invalid"); err != nil {
		t.Fatal(err)
	}
	if p := admin("/context clear"); !strings.Contains(p, "失败") || b.ws.ReadContext("draft") != "literal-6" {
		t.Fatalf("failed transaction changed context %q", p)
	}
}

func TestContextDraftCancelWhileEditing(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	b, _, send := draftHarness(t, nil, func(r agent.TurnRequest) string {
		if strings.Contains(r.UserPrompt, "补上") {
			close(started)
			<-release
		}
		return "{\"background\":\"草稿\"}"
	})
	admin := func(cmd string) string { return send("admin1", cmd) }
	admin("/init")
	admin("/context 启动")
	done := make(chan string, 1)
	go func() { done <- admin("/context 再补上一点") }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("missing edit")
	}
	early := admin("/confirm")
	cancel := admin("/cancel")
	close(release)
	result := <-done
	if strings.Contains(early, "已更新") || !strings.Contains(cancel, "已放弃") || strings.Contains(result, "/confirm") || b.room("draft").draft != nil {
		t.Fatalf("wrong cancellation %q %q %q", early, cancel, result)
	}
}

func TestContextDraftLongHistoryAndManualChange(t *testing.T) {
	b, _, send := draftHarness(t, nil, func(agent.TurnRequest) string { return "{\"background\":\"整理后\"}" })
	admin := func(cmd string) string { return send("admin1", cmd) }
	admin("/init")
	long := strings.Repeat("业务背景", 500) + "结尾"
	admin("/context set " + long)
	admin("/context clear")
	if p := admin("/context rollback"); !strings.Contains(p, "恢复全文") || !strings.Contains(p, "/confirm") {
		t.Fatal(p)
	}
	if p := admin("/confirm"); !strings.Contains(p, "已更新") || b.ws.ReadContext("draft") != long {
		t.Fatal(p)
	}
	if p := admin("/context 帮我整理已有说明"); !strings.Contains(p, "/confirm") {
		t.Fatal(p)
	}
	if _, err := b.ws.WriteContext("draft", "改自本机"); err != nil {
		t.Fatal(err)
	}
	if p := admin("/confirm"); !strings.Contains(p, "失效") || b.ws.ReadContext("draft") != "改自本机" {
		t.Fatal(p)
	}
}

func TestContextDraftNativeInitAndLegacy(t *testing.T) {
	b, a, send := draftHarness(t, map[string]string{"orders": t.TempDir()}, func(agent.TurnRequest) string { return "{\"background\":\"只看本期订单\"}" })
	b.cfg.GroupMode = "native-full"
	admin := func(cmd string) string { return send("admin1", cmd) }
	if p := admin("/init orders SIT3\n沿用上期说明"); !strings.Contains(p, "初始化完成") || len(a.snapshotCalls()) != 0 {
		t.Fatal(p)
	}
	admin("/off")
	if p := admin("/init ai 帮我整理"); !strings.Contains(p, "native-full") || !strings.Contains(p, "/confirm") {
		t.Fatal(p)
	}
	if p := admin("/confirm"); !strings.Contains(p, "native-full") || !strings.Contains(p, "初始化完成") {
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
	admin("/confirm")
	if g, _ := b.store.GetGroup("draft"); g.Enabled {
		t.Fatal("opened unsupported native group")
	}
}

func TestContextDraftRestoreRelatedAlias(t *testing.T) {
	repos := map[string]string{"orders": t.TempDir(), "pay": t.TempDir(), "other": t.TempDir()}
	b, _, send := draftHarness(t, repos, func(agent.TurnRequest) string { return "{\"background\":\"新说明\"}" })
	admin := func(cmd string) string { return send("admin1", cmd) }
	for _, cmd := range []string{"/init orders, pay", "/init projects: other"} {
		if got := admin(cmd); !strings.Contains(got, "初始化完成") {
			t.Fatal(got)
		}
	}
	if p := admin("/context rollback"); !strings.Contains(p, "orders, pay") || !strings.Contains(p, "/confirm") {
		t.Fatal(p)
	}
	if p := admin("/confirm"); !strings.Contains(p, "已更新") {
		t.Fatal(p)
	}
	if g, _ := b.store.GetGroup("draft"); g.RepoAlias != "orders" || len(g.RelatedDirs) != 1 || g.RelatedDirs[0] != repos["pay"] {
		t.Fatalf("wrong restored projects %+v", g)
	}
}

func TestContextDraftConflictingAdmin(t *testing.T) {
	_, a, send := draftHarness(t, nil, func(agent.TurnRequest) string { return "{\"background\":\"新说明\"}" })
	send("admin1", "/init")
	send("admin1", "/context 计划甲")
	if p := send("admin2", "/context 计划乙"); !strings.Contains(p, "另一位管理员") || len(a.snapshotCalls()) != 1 {
		t.Fatal(p)
	}
	send("admin2", "/context set 明确变更")
	if p := send("admin2", "/context 计划乙"); !strings.Contains(p, "/confirm") || len(a.snapshotCalls()) != 2 {
		t.Fatal(p)
	}
	if p := send("admin1", "/confirm"); !strings.Contains(p, "没有") {
		t.Fatal(p)
	}
	send("admin2", "/context rollback 99")
	if p := send("admin2", "/confirm"); !strings.Contains(p, "没有") {
		t.Fatal(p)
	}
	send("admin2", "/context 生成新计划")
	send("admin2", "/init orders@bad..name")
	if p := send("admin2", "/confirm"); !strings.Contains(p, "没有") {
		t.Fatal(p)
	}
}
