package bot

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

type projectDescriptionAdapter struct {
	fakeAdapter
	drafts  []agent.TurnRequest
	answer  string
	onDraft func()
}

func (a *projectDescriptionAdapter) Capabilities() agent.Capabilities {
	caps := a.fakeAdapter.Capabilities()
	caps.SupportsDraft = true
	return caps
}
func (a *projectDescriptionAdapter) RunOneShot(ctx context.Context, req agent.TurnRequest, emit agent.EventFunc) (*agent.TurnResult, error) {
	if strings.Contains(req.SystemPrompt, describeInstructions) || strings.Contains(req.SystemPrompt, contextInstructions) {
		a.drafts = append(a.drafts, req)
		if a.onDraft != nil {
			a.onDraft()
		}
		return &agent.TurnResult{Answer: a.answer}, nil
	}
	return a.fakeAdapter.RunOneShot(ctx, req, emit)
}

func TestAmbiguousBusinessAliasCannotAutomaticallyBind(t *testing.T) {
	b, a, tr, _ := descriptionFixture(t)
	for _, alias := range []string{"order-api", "billing"} {
		dispatch(b, tr, "describe-"+alias, "owner", "/project describe "+alias)
		dispatch(b, tr, "approve-"+alias, "owner", "/project describe confirm")
		if !strings.Contains(tr.latest(), "已保存") {
			t.Fatal(tr.latest())
		}
	}
	a.answer = `{"background":"跟进退款","projects":["order-api"]}`
	dispatch(b, tr, "ambiguous", "owner", "/init ai 绑定订单")
	if g, _ := b.store.GetGroup("g"); g.RepoAlias != "" || !strings.Contains(tr.latest(), "未保存") {
		t.Fatalf("ambiguous business alias selected a repository: %s", tr.latest())
	}
}

func TestApprovedAliasHelpsDirectInitWithoutGrantingAccess(t *testing.T) {
	b, a, tr, repo := descriptionFixture(t)
	dispatch(b, tr, "describe", "owner", "/project describe order-api")
	dispatch(b, tr, "approve", "owner", "/project describe confirm")
	a.answer = "{\"background\":\"跟进退款\",\"projects\":[\"order-api\"]}"
	dispatch(b, tr, "init", "owner", "/init 本群负责退款，绑定订单项目")
	if len(a.drafts) != 2 || !strings.Contains(a.drafts[1].UserPrompt, "order-api · 别名 订单") || strings.Contains(a.drafts[1].UserPrompt, repo) || !strings.Contains(tr.latest(), "初始化完成") {
		t.Fatalf("missing safe hint: %s", tr.latest())
	}
	if g, _ := b.store.GetGroup("g"); g.RepoAlias != "order-api" || g.RepoOriginPath != repo {
		t.Fatalf("explicitly requested alias not resolved to repository: %+v", g)
	}
	before := b.ws.ReadContext("g")
	a.answer = "{\"background\":\"跟进退款和库存\",\"projects\":[\"billing\"]}"
	dispatch(b, tr, "unexpected", "owner", "/context 增加库存说明")
	if g, _ := b.store.GetGroup("g"); g.RepoAlias != "order-api" || b.ws.ReadContext("g") != before {
		t.Fatal("a background edit silently replaced the project with an unrequested repository")
	}
	b.cfg.Repos = map[string]string{"order-api": t.TempDir()}
	a.answer = `{"background":"另一份说明","projects":["order-api"]}`
	dispatch(b, tr, "alias-conflict", "owner", "/init ai 绑定订单")
	if g, _ := b.store.GetGroup("g"); g.RepoOriginPath != repo {
		t.Fatal("a business alias pointed to the wrong checkout")
	}
	dispatch(b, tr, "other-init", "owner", "/init billing")
	dispatch(b, tr, "conflict-unbound", "owner", "/init ai 绑定订单")
	if g, _ := b.store.GetGroup("g"); g.RepoAlias != "billing" {
		t.Fatal("a configured alias shadowed the intended checkout")
	}
}

func descriptionFixture(t *testing.T) (*Bot, *projectDescriptionAdapter, *faultTransport, string) {
	t.Helper()
	b, _, tr := fixture(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b.cfg.ProjectRoot = root
	repo := filepath.Join(root, "private-parent", "order-api")
	for _, p := range []string{repo, filepath.Join(root, "billing")} {
		if err := os.MkdirAll(filepath.Join(p, ".git"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for path, body := range map[string]string{
		"README.md":                     "# 订单接口\n## password demo\n## https://example.test\n正文不应进入模型\n",
		"private.go":                    "# 源码内容",
		filepath.Join(".git", "config"): "[remote \"origin\"]\nurl = https://example.test/team/test.git\n",
	} {
		if err := os.WriteFile(filepath.Join(repo, path), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	a := &projectDescriptionAdapter{fakeAdapter: fakeAdapter{name: "codex"}, answer: "{\"aliases\":[\"订单\",\"billing\"],\"summary\":\"负责订单查询\",\"related\":[\"仓储\"]}"}
	b.engine.Register(a)
	dispatch(b, tr, "start", "owner", "/init")
	return b, a, tr, repo
}

func TestProjectDescriptionApprovalAndSearch(t *testing.T) {
	b, a, tr, repo := descriptionFixture(t)
	dispatch(b, tr, "member", "member", "/project describe order-api")
	dispatch(b, tr, "sensitive", "owner", "/project describe order-api token=mock")
	if len(a.drafts) != 0 {
		t.Fatal("member or sensitive input reached model")
	}
	dispatch(b, tr, "proposal", "owner", "/project describe order-api 对接仓储")
	if len(a.drafts) != 1 || !strings.Contains(tr.latest(), "/project describe confirm") {
		t.Fatalf("no draft: %s", tr.latest())
	}
	r := a.drafts[0]
	if !strings.Contains(r.UserPrompt, "订单接口") || !strings.Contains(r.UserPrompt, "对接仓储") || r.ThreadID != "" || len(r.ExtraDirs) != 0 {
		t.Fatal("missing isolated, single-repo metadata")
	}
	for _, bad := range []string{"private-parent", "example.test", "password", "源码内容", "正文不应进入模型"} {
		if strings.Contains(r.UserPrompt, bad) {
			t.Fatalf("private input included %s", bad)
		}
	}
	dispatch(b, tr, "probe", "owner", "/project search 订单")
	if strings.Contains(tr.latest(), "order-api") {
		t.Fatal("draft visible before confirmation")
	}
	msg := &wecom.IncomingMessage{ChatID: "another", UserID: "owner"}
	if text := b.handleProjectDescription(t.Context(), msg, "confirm"); strings.Contains(text, "已保存") {
		t.Fatal("cross-chat approval")
	}
	dispatch(b, tr, "approve", "owner", "/project describe confirm")
	dispatch(b, tr, "rescan", "owner", "/project scan")
	dispatch(b, tr, "search", "owner", "/project search 订单")
	if !strings.Contains(tr.latest(), "order-api") || !strings.Contains(tr.latest(), "负责订单查询") || strings.Contains(tr.latest(), "private-parent") {
		t.Fatalf("wrong search: %s", tr.latest())
	}
	if _, err := b.resolveProject(b.cfg, "订单"); err == nil {
		t.Fatal("hint became a binding")
	}
	if path, err := b.resolveProject(b.cfg, "billing"); err != nil || path != filepath.Join(b.cfg.ProjectRoot, "billing") {
		t.Fatal("hint shadowed real alias")
	}
	dispatch(b, tr, "question", "member", "请查订单问题")
	if len(a.calls) != 1 || !strings.Contains(a.calls[0].UserPrompt, "负责订单查询") || !slices.Contains(a.calls[0].ExtraDirs, repo) {
		t.Fatalf("no matching hints: %s", tr.latest())
	}
	dispatch(b, tr, "other", "member", "重新解释群背景")
	if len(a.calls) != 2 || len(a.calls[1].PromptInput.ProjectSummaries) != 0 || !slices.Equal(a.calls[0].ExtraDirs, a.calls[1].ExtraDirs) {
		t.Fatal("hints affected permissions or unrelated questions")
	}
	a.answer = "{\"aliases\":[\"接单\"],\"summary\":\"负责接单查询\"}"
	dispatch(b, tr, "correct", "owner", "/project describe order-api 改为接单")
	if len(a.drafts) != 2 || !strings.Contains(a.drafts[1].UserPrompt, "负责订单查询") {
		t.Fatal("correction lost previous summary")
	}
	dispatch(b, tr, "accept", "owner", "/project describe confirm")
	dispatch(b, tr, "corrected", "member", "接单进度")
	if len(a.calls) != 3 || !strings.Contains(a.calls[2].UserPrompt, "负责接单查询") || len(a.drafts) != 2 {
		t.Fatal("updated hint missing or extra drafts generated")
	}
	dispatch(b, tr, "bind", "owner", "/init billing")
	dispatch(b, tr, "bound", "member", "接单进度")
	if len(a.calls) != 4 || len(a.calls[3].PromptInput.ProjectSummaries) != 0 || slices.Contains(a.calls[3].ExtraDirs, repo) {
		t.Fatal("bound group received unrelated hints")
	}
	if err := os.WriteFile(filepath.Join(repo, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.test/replacement.git\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dispatch(b, tr, "refresh", "owner", "/project scan")
	dispatch(b, tr, "oldhint", "owner", "/project search 接单")
	if strings.Contains(tr.latest(), "order-api") || len(a.drafts) != 2 {
		t.Fatal("scan generated a draft or reused the previous checkout's description")
	}
}

func TestProjectDescriptionUsesCurrentOriginBeforeNextScan(t *testing.T) {
	b, a, tr, repo := descriptionFixture(t)
	dispatch(b, tr, "first", "owner", "/project describe order-api")
	dispatch(b, tr, "approve", "owner", "/project describe confirm")
	if err := os.WriteFile(filepath.Join(repo, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.test/other.git\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dispatch(b, tr, "old", "owner", "/project search 订单")
	if strings.Contains(tr.latest(), "order-api") {
		t.Error("search used a stale origin")
	}
	dispatch(b, tr, "ask", "member", "请查订单问题")
	if len(a.calls) != 1 || len(a.calls[0].PromptInput.ProjectSummaries) != 0 {
		t.Error("question used the previous checkout's summary")
	}
	a.answer = `{"aliases":["物流"],"summary":"负责物流查询"}`
	dispatch(b, tr, "replacement", "owner", "/project describe order-api")
	if len(a.drafts) != 2 || strings.Contains(a.drafts[1].UserPrompt, "负责订单查询") {
		t.Fatal("replacement inherited previous summary")
	}
	dispatch(b, tr, "confirm", "owner", "/project describe confirm")
	dispatch(b, tr, "new", "owner", "/project search 物流")
	if !strings.Contains(tr.latest(), "负责物流查询") {
		t.Error("newly confirmed summary missing from search")
	}
	dispatch(b, tr, "second", "member", "查物流处理")
	if len(a.calls) != 2 || !strings.Contains(a.calls[1].UserPrompt, "负责物流查询") {
		t.Fatal("newly confirmed summary missing from prompt")
	}
}

func TestProjectDescriptionFailedReplacementInvalidatesPendingApproval(t *testing.T) {
	b, a, tr, _ := descriptionFixture(t)
	dispatch(b, tr, "first", "owner", "/project describe order-api")
	var during string
	a.onDraft = func() {
		dispatch(b, tr, "early", "owner", "/project describe confirm")
		during = tr.latest()
	}
	a.answer = "invalid"
	dispatch(b, tr, "replacement", "owner", "/project describe order-api 更正")
	dispatch(b, tr, "confirm", "owner", "/project describe confirm")
	if !strings.Contains(during, "没有可确认") || !strings.Contains(tr.latest(), "没有可确认") {
		t.Fatal("old approval remained available during or after the failed replacement")
	}
	if raw, err := b.store.GetKV(descriptionKey); err != nil || raw != "" || len(a.drafts) != 2 {
		t.Fatal("failed correction left the old draft confirmable")
	}
}

func TestProjectDescriptionRejectsInvalidAndStale(t *testing.T) {
	b, a, tr, repo := descriptionFixture(t)
	const ask = "/project describe order-api"
	dispatch(b, tr, "draft", "owner", ask)
	dispatch(b, tr, "cancel", "owner", "/project describe cancel")
	dispatch(b, tr, "confirm", "owner", "/project describe confirm")
	dispatch(b, tr, "expiry", "owner", ask)
	for _, d := range b.projectIndex.drafts {
		d.expires = time.Now().Add(-time.Minute)
	}
	dispatch(b, tr, "late", "owner", "/project describe confirm")
	dispatch(b, tr, "stale", "owner", ask)
	if err := os.WriteFile(filepath.Join(repo, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.test/other.git\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dispatch(b, tr, "staleconfirm", "owner", "/project describe confirm")
	a.answer = "{\"aliases\":[\"../secret\"],\"summary\":\"数据\"}"
	dispatch(b, tr, "bad", "owner", ask)
	dispatch(b, tr, "invalid", "owner", "/project describe confirm")
	if raw, err := b.store.GetKV(descriptionKey); err != nil || raw != "" || len(a.drafts) != 4 {
		t.Fatal("invalid confirmation or unexpected agent calls")
	}
	if err := os.Remove(filepath.Join(repo, "README.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(repo, "private.go"), filepath.Join(repo, "README.md")); err == nil {
		if lines := projectHeadings([]string{b.cfg.ProjectRoot}, repo); len(lines) != 0 {
			t.Fatal("read symlink")
		}
	}
}
