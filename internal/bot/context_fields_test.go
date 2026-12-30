package bot

import (
	"strings"
	"testing"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/testcli"
)

func TestStructuredContextLifecycle(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	const link = "https://demo.feishu.cn/docx/ExampleDoc01#part1"
	answer := `{"background":"处理超时","requirements":"单笔只退一次","iteration":"R42","docs":["` + link + `"],"env":"SIT7"}`
	b, a, send := draftHarness(t, nil, func(agent.TurnRequest) string { return answer })
	admin := func(cmd string) string { return send("admin1", cmd) }
	if p := admin("/init ai 迭代 R42，环境 SIT7，单笔只能退款一次，超时处理参见 " + link); !strings.Contains(p, "初始化完成") {
		t.Fatal(p)
	}
	initial := b.ws.ReadContext("draft")
	check := func(s string, terms ...string) {
		t.Helper()
		for _, w := range terms {
			if !strings.Contains(s, w) {
				t.Fatalf("missing %q in %q", w, s)
			}
		}
	}
	for _, s := range []string{initial, admin("/context"), admin("/context show")} {
		check(s, "R42", "迭代需求", "单笔只退一次", "飞书文档", link, "SIT7")
	}
	member := func() agent.TurnRequest {
		t.Helper()
		send("member", "退款规则是什么？")
		calls := a.snapshotCalls()
		return calls[len(calls)-1]
	}
	check(member().UserPrompt, link, "R42")
	answer = `{"background":"处理超时并检查回调"}`
	pureEdit := admin("/context 补充回调核查")
	check(pureEdit, "已更新", "保留原会话")
	if strings.Contains(pureEdit, "/continue") {
		t.Fatalf("background edit warned about stopping tasks: %s", pureEdit)
	}
	changed := member()
	check(changed.UserPrompt, "updated_group_workspace", link, "检查回调", "单笔只退一次")
	if changed.ThreadID == "" || strings.Contains(member().UserPrompt, link) {
		t.Fatal("expected reuse and a single refresh")
	}
	answer = `{"env":"SIT3","docs":[]}`
	check(admin("/context 把默认环境改成 sit3"), "SIT3", "/last", "/continue")
	switched := member()
	if switched.ThreadID != "member-thread" || strings.Contains(switched.UserPrompt, "SIT7") {
		t.Fatal("stale environment or lost thread")
	}
	check(switched.UserPrompt, "updated_group_workspace", "SIT3", link, "检查回调")
	if next := member(); next.ThreadID != switched.ThreadID || strings.Contains(next.UserPrompt, "group_workspace") {
		t.Fatal("environment refresh should occur only once")
	}
	check(admin("/context rollback"), "SIT7", "/last", "/continue")
	restored := member()
	check(restored.UserPrompt, "updated_group_workspace", "SIT7", link)
	if restored.ThreadID != switched.ThreadID || strings.Contains(restored.UserPrompt, "SIT3") {
		t.Fatal("rollback must refresh the existing thread")
	}
	check(admin("/env SIT8"), "SIT8")
	answer = `{"requirements":"再次核对金额"}`
	check(admin("/context 需求改成再次核对金额"), "已更新")
	for _, s := range []string{admin("/context show"), member().UserPrompt} {
		check(s, "SIT8", link)
		if strings.Contains(s, "SIT7") {
			t.Fatal("stale environment in header")
		}
	}
	check(admin("/env clear"), "清空")
	check(admin("/context 补充金额核对"), "已更新")
	check(admin("/context show"), "SIT7")
	answer = `{"background":"仅检查回调"}`
	check(admin("/context 环境改成 sit3"), "SIT3", "保留原会话")
	check(admin("/context show"), "SIT3", "再次核对金额", link)
	const second = "https://demo.feishu.cn/wiki/ExampleDoc02"
	answer = `{"docs":["` + second + `"],"env":"SIT7"}`
	check(admin("/context 默认环境改为 SIT7，追加飞书文档 "+second), "SIT7")
	check(admin("/context show"), link, second)
	answer = `{"iteration":"","requirements":"订单去重"}`
	check(admin("/context 清除迭代号，同时把需求改为订单去重"), "订单去重")
	if s := admin("/context show"); strings.Contains(s, "R42") {
		t.Fatal(s)
	}
}

func TestContextMetadataDoesNotGrantRoutes(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	b, _, send := draftHarness(t, nil, func(agent.TurnRequest) string { return `{"iteration":"https://demo.feishu.cn/docx/Invented"}` })
	for _, metadata := range []string{"docs: https://sit3.feishu.cn/docx/ExampleDoc01", "requirements: 兼容性检查\n对比 SIT3 的超时规则"} {
		if p := send("admin1", "/init\n"+metadata); !strings.Contains(p, "初始化完成") {
			t.Fatal(p)
		}
		if env := groupEnvironmentHint(b.config(), b.ws.ReadContext("draft"), ""); env != "" {
			t.Fatalf("metadata selected %q", env)
		}
	}
	send("admin1", "/context set "+strings.Repeat("https://example.invalid/ ", 101))
	if p := send("admin1", "/context 更新迭代号"); !strings.Contains(p, "未保存") {
		t.Fatal(p)
	}
}

func TestContextProjectAddUsesCurrentBindings(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	repo := initTestGitRepo(t, "main", "base")
	runGitCmd(t, repo, "branch", "release")
	b, a, send := draftHarness(t, map[string]string{"orders": repo}, nil)
	admin := func(q string) string { return send("admin1", q) }
	if p := admin("/init orders main SIT3 退款联调说明"); !strings.Contains(p, "初始化完成") {
		t.Fatal(p)
	}
	send("member", "核对退款状态")
	if p := admin("/project add orders release"); !strings.Contains(p, "已绑定") {
		t.Fatal(p)
	}
	if s, err := b.store.GetSession("draft", "member", "claude"); err != nil || s == nil || s.ThreadID != "member-thread" {
		t.Fatal("explicit addition lost the previous session")
	}
	send("member", "对比退款流程")
	send("member", "还有呢")
	calls := a.snapshotCalls()
	if len(calls) != 3 || calls[1].ThreadID != "member-thread" || len(calls[1].ExtraDirs) != 1 ||
		!strings.Contains(calls[1].UserPrompt, "<updated_group_workspace>") || !strings.Contains(calls[1].UserPrompt, calls[1].ExtraDirs[0]) ||
		calls[2].ThreadID != "member-thread" || strings.Contains(calls[2].UserPrompt, "group_workspace") {
		t.Fatal("expected new branch directory once on the original thread")
	}
	for _, s := range []string{admin("/context show"), admin("/status"), a.snapshotCalls()[1].PromptInput.ContextMD} {
		if !strings.Contains(s, "main") || !strings.Contains(s, "release") || !strings.Contains(s, "退款联调说明") {
			t.Fatal(s)
		}
	}
}

func TestContextTemplateLinksAndSource(t *testing.T) {
	testcli.Isolate(t, t.TempDir())
	const link = "https://demo.feishu.cn/wiki/Example01"
	answer := `{"background":"现有说明","docs":["https://demo.feishu.cn/wiki/Fabricated"]}`
	b, _, send := draftHarness(t, nil, func(agent.TurnRequest) string { return answer })
	admin := func(s string) string { return send("admin1", s) }
	if p := admin("/init\niteration: R42\nrequirements: 订单去重\n核对金额\ndocs: " + link + "\n" + link + "\nbackground: 退款"); !strings.Contains(p, "初始化完成") {
		t.Fatal(p)
	}
	before := b.ws.ReadContext("draft")
	if strings.Count(before, link) != 1 || !strings.Contains(before, "核对金额") {
		t.Fatal(before)
	}
	for _, q := range []string{"/context 增加说明", "/init\ndocs: https://demo.feishu.cn.evil.invalid/docx/Example123", "/init\ndocs: " + link + "?token=bogus"} {
		if p := admin(q); strings.Contains(p, "已更新") || strings.Contains(p, "初始化完成") || before != b.ws.ReadContext("draft") {
			t.Fatalf("invalid link accepted %s", p)
		}
	}
	answer = `{"background":"见 https://demo.feishu.cn/wiki/Fabricated"}`
	if p := admin("/context 增加说明"); !strings.Contains(p, "未保存") {
		t.Fatal(p)
	}
	answer = `{"background":"退款","docs":[],"requirements":"核对到账金额"}`
	if p := admin("/context 移除飞书链接，需求改成核对到账金额"); !strings.Contains(p, "已更新") || strings.Contains(b.ws.ReadContext("draft"), link) {
		t.Fatal(p)
	}
	if p := admin("/context rollback"); !strings.Contains(p, "已恢复") || before != b.ws.ReadContext("draft") {
		t.Fatal(p)
	}
}
