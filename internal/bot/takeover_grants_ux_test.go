package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/workspace"
)

type recordingTransport struct {
	mu       sync.Mutex
	progress []string
	finals   []string
}

func (r *recordingTransport) ReplyStreamFrame(_ context.Context, _ wecom.ReplyContext, _, content string, finish, _ bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if finish {
		r.finals = append(r.finals, content)
	} else {
		r.progress = append(r.progress, content)
	}
	return nil
}

func (r *recordingTransport) SendMarkdownConfirmed(_ context.Context, _ wecom.ReplyContext, content, _ string) (int, int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.finals = append(r.finals, content)
	return 1, 1, nil
}

func (r *recordingTransport) latestFinal() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.finals) == 0 {
		return ""
	}
	return r.finals[len(r.finals)-1]
}

func (r *recordingTransport) snapshotProgress() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.progress)
}

func initTestGitRepo(t *testing.T, branch, msg string) string {
	t.Helper()
	dir := t.TempDir()
	runGitCmd(t, dir, "init", "-b", branch)
	runGitCmd(t, dir, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", msg)
	return dir
}

func runGitCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func createFakeLocalSkill(t *testing.T, homeDir, name string) {
	t.Helper()
	dir := filepath.Join(homeDir, ".agents", "skills", name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("# "+name+"\nTest skill"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func setTestHomeDir(t *testing.T, homeDir string) {
	t.Helper()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
}

func timedSessionKey(t *testing.T, b *Bot, user string) string {
	t.Helper()
	window := b.takeoverWindow("g1", user)
	if window == nil || window.id == "" {
		t.Fatal("missing active authorization window")
	}
	return "g1:" + user + ":claude@" + window.id + ":exec"
}

func TestAdminExecAndTakeoverSecurityRedlines(t *testing.T) {
	const (
		fakeAnthropicKey = "sk-ant-test-secret-9876543210"
		fakeAuthToken    = "auth-tok-secret-abcdef123456"
		fakeOpenAIKey    = "sk-openai-test-secret-55556666"
	)
	t.Setenv("ANTHROPIC_API_KEY", fakeAnthropicKey)
	t.Setenv("ANTHROPIC_AUTH_TOKEN", fakeAuthToken)
	t.Setenv("OPENAI_API_KEY", fakeOpenAIKey)

	repoDir := initTestGitRepo(t, "main", "initial")

	var mu sync.Mutex
	var reqs []agent.TurnRequest
	b, _, _ := newScenarioHarness(t, func(_ context.Context, req agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		mu.Lock()
		reqs = append(reqs, req)
		mu.Unlock()
		tid := req.ThreadID
		if tid == "" {
			tid = "tid-" + req.SessionKey
		}
		ans := fmt.Sprintf("执行完成 key1=%s key2=%s key3=%s raw=%s",
			fakeAnthropicKey, fakeAuthToken, fakeOpenAIKey, "botsecret-top-secret-value")
		return &agent.TurnResult{ThreadID: tid, Answer: ans, Model: "claude-test"}, nil
	}, func(c *config.Config) {
		c.Bots[0].BotSecret = "botsecret-top-secret-value"
		c.Repos = map[string]string{"alpha": repoDir}
		c.AdminGroupTakeover = false
		c.AdminTakeoverMaxMinutes = 15
	})

	tr := &recordingTransport{}
	sendRaw := func(msg *wecom.IncomingMessage) string {
		if msg.BotName == "" {
			msg.BotName = "main"
		}
		if msg.ReplyCtx.ReqID == "" {
			msg.ReplyCtx = wecom.ReplyContext{ReqID: "req-" + msg.MsgID, ChatID: msg.ChatID, ChatType: msg.ChatType, UserID: msg.UserID}
		}
		b.HandleMessage(context.Background(), tr, msg)
		return tr.latestFinal()
	}

	// Setup group bound to detached worktree and seed a public Q&A + docs + FAQ.
	if got := sendRaw(&wecom.IncomingMessage{ChatID: "g1", ChatType: "group", UserID: "admin1", MsgID: "i1", Text: "/init alpha main SIT6 联调群"}); !strings.Contains(got, "初始化完成") {
		t.Fatalf("init failed: %q", got)
	}
	sendRaw(&wecom.IncomingMessage{
		ChatID: "g1", ChatType: "group", UserID: "admin1", MsgID: "i2", Text: "/doc",
		Files: []wecom.MediaAttachment{{Kind: "file", FileName: "spec.md", Data: []byte("# Spec")}},
	})
	sendRaw(&wecom.IncomingMessage{ChatID: "g1", ChatType: "group", UserID: "admin1", MsgID: "i3", Text: "/pin 结论A"})
	// Seed recent_replies with a normal member turn containing ORDER-7777.
	sendRaw(&wecom.IncomingMessage{ChatID: "g1", ChatType: "group", UserID: "alice", MsgID: "m-seed", Text: "查 ORDER-7777"})

	// 1. Default admin_group_takeover=false rejects both /exec and /takeover with clear notice.
	for i, text := range []string{"/exec 检查环境", "/执行 检查环境", "/takeover", "/接管 5"} {
		got := sendRaw(&wecom.IncomingMessage{ChatID: "g1", ChatType: "group", UserID: "admin1", MsgID: fmt.Sprintf("off-%d", i), Text: text})
		if !strings.Contains(got, "admin_group_takeover") {
			t.Fatalf("expected config disabled notice for %q, got %q", text, got)
		}
	}

	// Enable admin_group_takeover.
	b.cfgMu.Lock()
	b.cfg.AdminGroupTakeover = true
	b.cfgMu.Unlock()

	// 2. Ordinary member NEVER allowed to invoke /exec or /takeover.
	for i, text := range []string{"/exec ls", "/执行 ls", "/takeover", "/takeover status", "/takeover off", "/接管 5"} {
		got := sendRaw(&wecom.IncomingMessage{ChatID: "g1", ChatType: "group", UserID: "alice", MsgID: fmt.Sprintf("nonadm-%d", i), Text: text})
		if !strings.Contains(got, "仅管理员") {
			t.Fatalf("ordinary member bypassed admin guard on %q: %q", text, got)
		}
	}

	// 3. Direct text only: reject voice, quote, and media on /exec and /takeover.
	for i, m := range []*wecom.IncomingMessage{
		{ChatID: "g1", ChatType: "group", UserID: "admin1", MsgID: "vq-1", Text: "/exec 检查", FromVoice: true},
		{ChatID: "g1", ChatType: "group", UserID: "admin1", MsgID: "vq-2", Text: "/exec 检查", HasQuote: true, QuoteText: "quoted"},
		{ChatID: "g1", ChatType: "group", UserID: "admin1", MsgID: "vq-3", Text: "/exec 检查", Files: []wecom.MediaAttachment{{Kind: "file", FileName: "a.txt", Data: []byte("x")}}},
		{ChatID: "g1", ChatType: "group", UserID: "admin1", MsgID: "vq-4", Text: "/takeover 5", FromVoice: true},
		{ChatID: "g1", ChatType: "group", UserID: "admin1", MsgID: "vq-5", Text: "/takeover 5", HasQuote: true, QuoteText: "quoted"},
	} {
		got := sendRaw(m)
		if !strings.Contains(got, "语音") && !strings.Contains(got, "引用") {
			t.Fatalf("case %d did not reject voice/quote/media: %q", i, got)
		}
	}

	// 4. Admin DM politely rejects /exec and /takeover.
	if got := sendRaw(&wecom.IncomingMessage{ChatID: "dm-a", ChatType: "single", UserID: "admin1", MsgID: "dm-exec", Text: "/exec hi"}); !strings.Contains(got, "私聊") {
		t.Fatalf("expected DM notice for /exec, got %q", got)
	}
	if got := sendRaw(&wecom.IncomingMessage{ChatID: "dm-a", ChatType: "single", UserID: "admin1", MsgID: "dm-to", Text: "/takeover"}); !strings.Contains(got, "群聊") {
		t.Fatalf("expected DM notice for /takeover, got %q", got)
	}

	// 5. Valid one-shot /exec:
	//    - Hold room.code.Lock() during /exec to prove elevated turns NEVER touch or lock room.code / shared worktree!
	gBefore, err := b.store.GetGroup("g1")
	if err != nil || gBefore == nil || gBefore.WorktreePath == "" {
		t.Fatalf("expected bound worktree, got %+v err=%v", gBefore, err)
	}
	room := b.room("g1")
	room.code.Lock()
	trExec := &recordingTransport{}
	b.HandleMessage(context.Background(), trExec, &wecom.IncomingMessage{
		BotName:  "main",
		ChatID:   "g1",
		ChatType: "group",
		UserID:   "admin1",
		MsgID:    "exec-ok-1",
		Text:     "/执行 帮我处理 ORDER-7777 的配置",
		ReplyCtx: wecom.ReplyContext{ReqID: "req-exec-ok-1", ChatID: "g1", ChatType: "group", UserID: "admin1"},
	})
	room.code.Unlock()

	mu.Lock()
	execReq := reqs[len(reqs)-1]
	mu.Unlock()

	if !execReq.AdminElevated || !execReq.PromptInput.AdminElevated {
		t.Fatalf("expected AdminElevated=true on /exec, got %+v", execReq)
	}
	if execReq.TrustedGroup || execReq.PromptInput.TrustedGroup {
		t.Fatalf("elevated turn should not be marked TrustedGroup")
	}
	if execReq.SessionKey != "g1:admin1:claude:exec" {
		t.Fatalf("expected isolated :exec session key, got %q", execReq.SessionKey)
	}
	absOrigin, _ := filepath.Abs(repoDir)
	absWT, _ := filepath.Abs(gBefore.WorktreePath)
	if !samePath(execReq.WorkDir, absOrigin) || samePath(execReq.WorkDir, absWT) {
		t.Fatalf("elevated WorkDir must use RepoOriginPath (%q) and NEVER detached WorktreePath (%q), got %q", absOrigin, absWT, execReq.WorkDir)
	}
	if execReq.PromptInput.RelatedGroupQA != "" {
		t.Fatalf("elevated turn must NEVER inject relatedGroupQA, got %q", execReq.PromptInput.RelatedGroupQA)
	}
	if !slices.Contains(execReq.PromptInput.DocNames, "spec.md") || !strings.Contains(execReq.PromptInput.FAQMD, "结论A") {
		t.Fatalf("elevated turn should still carry GroupDir/DocNames/FAQMD: docs=%v", execReq.PromptInput.DocNames)
	}

	// Verify first stage progress AND final footer carry 🛡️ [管理员接管模式], and ALL secrets redacted!
	prog := trExec.snapshotProgress()
	if len(prog) == 0 || !strings.Contains(prog[0], "🛡️ [管理员接管模式]") {
		t.Fatalf("first progress frame missing takeover badge: %v", prog)
	}
	finalExec := trExec.latestFinal()
	if !strings.Contains(finalExec, "🛡️ [管理员接管模式]") {
		t.Fatalf("final reply missing takeover footer badge: %q", finalExec)
	}
	for _, secret := range []string{fakeAnthropicKey, fakeAuthToken, fakeOpenAIKey, "botsecret-top-secret-value"} {
		if strings.Contains(finalExec, secret) {
			t.Fatalf("CREDENTIAL LEAK in elevated reply: %q leaked %q", finalExec, secret)
		}
	}

	// Verify isolated SQLite session row (agent="claude:exec"), audit_logs (agent="claude:exec"), and NOT written to recent_replies!
	execSess, err := b.store.GetSession("g1", "admin1", "claude:exec")
	if err != nil || execSess == nil || execSess.ThreadID == "" {
		t.Fatalf("expected isolated :exec session persisted in sqlite, got %+v err=%v", execSess, err)
	}
	normSess, _ := b.store.GetSession("g1", "admin1", "claude")
	if normSess != nil {
		t.Fatalf("normal session should remain untouched by /exec, got %+v", normSess)
	}
	latestPub, _ := b.store.LatestReplyInChat("g1")
	if latestPub == nil || latestPub.UserID != "alice" {
		t.Fatalf("elevated reply must NEVER overwrite recent_replies, got %+v", latestPub)
	}
	stats, err := b.store.QueryStats(time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	foundExecAudit := false
	for _, ag := range stats.ByAgent {
		if ag.Agent == "claude:exec" && ag.SuccessCount == 1 {
			foundExecAudit = true
		}
	}
	if !foundExecAudit {
		t.Fatalf("expected audit_logs entry with agent='claude:exec', got %+v", stats.ByAgent)
	}

	// 6. Zero residual elevation after one-shot /exec: next normal message by admin1 in g1 is scoped!
	sendRaw(&wecom.IncomingMessage{ChatID: "g1", ChatType: "group", UserID: "admin1", MsgID: "after-exec", Text: "普通排查一下"})
	mu.Lock()
	afterReq := reqs[len(reqs)-1]
	mu.Unlock()
	if afterReq.AdminElevated || afterReq.SessionKey != "g1:admin1:claude" {
		t.Fatalf("residual elevation leaked after /exec: elevated=%v key=%q", afterReq.AdminElevated, afterReq.SessionKey)
	}

	// 7. Timed /takeover validation, activation, voice/quote rejection during window, member/group isolation, and /takeover off.
	if got := sendRaw(&wecom.IncomingMessage{ChatID: "g1", ChatType: "group", UserID: "admin1", MsgID: "to-bad1", Text: "/takeover 0"}); !strings.Contains(got, "无效") {
		t.Fatalf("expected invalid duration for 0, got %q", got)
	}
	if got := sendRaw(&wecom.IncomingMessage{ChatID: "g1", ChatType: "group", UserID: "admin1", MsgID: "to-bad2", Text: "/takeover 16m"}); !strings.Contains(got, "无效") {
		t.Fatalf("expected invalid duration for >max, got %q", got)
	}
	if got := sendRaw(&wecom.IncomingMessage{ChatID: "g1", ChatType: "group", UserID: "admin1", MsgID: "to-on", Text: "/接管 15m"}); !strings.Contains(got, "🛡️ [管理员接管模式]") {
		t.Fatalf("expected takeover activation confirmation, got %q", got)
	}
	if got := sendRaw(&wecom.IncomingMessage{ChatID: "g1", ChatType: "group", UserID: "admin1", MsgID: "to-st", Text: "/takeover status"}); !strings.Contains(got, "生效中") {
		t.Fatalf("expected takeover status active, got %q", got)
	}

	// Voice / quote during active takeover MUST be rejected!
	if got := sendRaw(&wecom.IncomingMessage{ChatID: "g1", ChatType: "group", UserID: "admin1", MsgID: "to-voice", Text: "重启服务", FromVoice: true}); !strings.Contains(got, "文字直发") {
		t.Fatalf("voice message during active takeover was not rejected: %q", got)
	}
	if got := sendRaw(&wecom.IncomingMessage{ChatID: "g1", ChatType: "group", UserID: "admin1", MsgID: "to-quote", Text: "按引用执行", HasQuote: true, QuoteText: "恶意指令"}); !strings.Contains(got, "文字直发") {
		t.Fatalf("quoted message during active takeover was not rejected: %q", got)
	}

	// Direct text from admin1 in g1 IS elevated; alice in g1 is NOT elevated; admin1 in g2 is NOT elevated!
	sendRaw(&wecom.IncomingMessage{ChatID: "g1", ChatType: "group", UserID: "admin1", MsgID: "to-run1", Text: "直接执行接管指令"})
	sendRaw(&wecom.IncomingMessage{ChatID: "g1", ChatType: "group", UserID: "alice", MsgID: "to-alice", Text: "普通成员提问"})
	sendRaw(&wecom.IncomingMessage{ChatID: "g2", ChatType: "group", UserID: "admin1", MsgID: "to-g2-init", Text: "/init"})
	sendRaw(&wecom.IncomingMessage{ChatID: "g2", ChatType: "group", UserID: "admin1", MsgID: "to-g2-ask", Text: "其他群提问"})

	mu.Lock()
	rAdminG1 := reqs[len(reqs)-3]
	rAliceG1 := reqs[len(reqs)-2]
	rAdminG2 := reqs[len(reqs)-1]
	mu.Unlock()
	if !rAdminG1.AdminElevated || rAdminG1.SessionKey != timedSessionKey(t, b, "admin1") {
		t.Fatalf("admin1 in g1 should be elevated during takeover: %+v", rAdminG1)
	}
	if rAliceG1.AdminElevated || rAliceG1.SessionKey != "g1:alice:claude" {
		t.Fatalf("alice in g1 must NEVER be elevated: %+v", rAliceG1)
	}
	if rAdminG2.AdminElevated || rAdminG2.SessionKey != "g2:admin1:claude" {
		t.Fatalf("admin1 in g2 must NOT inherit g1 takeover: %+v", rAdminG2)
	}

	// Footer still marks takeover even when ShowFooter=false.
	off := false
	b.cfgMu.Lock()
	b.cfg.ShowFooter = &off
	b.cfgMu.Unlock()
	gotNoFooter := sendRaw(&wecom.IncomingMessage{ChatID: "g1", ChatType: "group", UserID: "admin1", MsgID: "to-run2", Text: "再执行一次"})
	if !strings.Contains(gotNoFooter, "🛡️ [管理员接管模式]") {
		t.Fatalf("expected takeover badge even when show_footer=false, got %q", gotNoFooter)
	}

	// /takeover off exits cleanly.
	if got := sendRaw(&wecom.IncomingMessage{ChatID: "g1", ChatType: "group", UserID: "admin1", MsgID: "to-off", Text: "/takeover off"}); !strings.Contains(got, "已退出") {
		t.Fatalf("expected takeover off reply, got %q", got)
	}
	if b.isTakeoverActive("g1", "admin1") {
		t.Fatal("takeover remained active after /takeover off")
	}
}

func TestTakeoverExpiryOffAndReloadEvictWarmExecSessions(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	cfgPath := filepath.Join(tmp, "config.yaml")

	writeCfg := func(takeover bool, admins string) {
		t.Helper()
		body := fmt.Sprintf(`data_dir: %q
project_root: %q
admins: %s
admin_group_takeover: %v
admin_takeover_max_minutes: 15
default_agent: "claude"
group_mode: "trusted"
bots:
  - name: "main"
    bot_id: "b1"
    bot_secret: "s1"
    default_agent: "claude"
concurrency:
  max_global: 4
  max_per_group: 3
  max_warm_sessions: 4
  warm_idle_minutes: 5
`, filepath.ToSlash(dataDir), filepath.ToSlash(tmp), admins, takeover)
		if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeCfg(true, `["admin1", "admin2"]`)

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(tmp, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	eng := agent.NewEngine(cfg.Agents, agent.PoolOptions{MaxSessions: 4, IdleTTL: 5 * time.Minute})
	defer eng.Close()
	adp := &warmTestAdapter{name: "claude"}
	eng.Register(adp)

	b, err := New(cfg, st, workspace.NewManager(cfg.DataDir, cfg.AdminDisplayName), eng)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Stop()
	b.SetConfigPath(cfgPath)

	tr := &mockTransport{}
	sendMsg(b, tr, "g1", "group", "admin1", "init-g1", "/init", "")

	// 1. Timer expiry automatically clears takeover and evicts :exec warm session.
	b.activateTakeover("g1", "admin1", 120*time.Millisecond)
	sendMsg(b, tr, "g1", "group", "admin1", "exp-1", "高权操作1", "")
	sExp := adp.latestSession(timedSessionKey(t, b, "admin1"))
	if sExp == nil || sExp.closed.Load() {
		t.Fatal("expected live :exec warm session")
	}
	deadline := time.Now().Add(2 * time.Second)
	for !sExp.closed.Load() && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if !sExp.closed.Load() || b.isTakeoverActive("g1", "admin1") {
		t.Fatalf("takeover expiry timer did not clear/evict :exec session: closed=%v active=%v", sExp.closed.Load(), b.isTakeoverActive("g1", "admin1"))
	}

	// 2. /off clears takeover and evicts :exec warm session.
	sendMsg(b, tr, "g1", "group", "admin1", "to-on2", "/takeover 5", "")
	sendMsg(b, tr, "g1", "group", "admin1", "off-run", "高权操作2", "")
	sOff := adp.latestSession(timedSessionKey(t, b, "admin1"))
	sendMsg(b, tr, "g1", "group", "admin1", "cmd-off", "/off", "")
	if !sOff.closed.Load() || b.isTakeoverActive("g1", "admin1") {
		t.Fatalf("/off did not clear takeover and evict :exec session: closed=%v active=%v", sOff.closed.Load(), b.isTakeoverActive("g1", "admin1"))
	}

	// 3. /reload revoking admin2 clears admin2's takeover and evicts admin2's :exec warm session.
	sendMsg(b, tr, "g1", "group", "admin1", "cmd-on", "/on", "")
	sendMsg(b, tr, "g1", "group", "admin2", "a2-to", "/takeover 10", "")
	sendMsg(b, tr, "g1", "group", "admin2", "a2-run", "admin2高权", "")
	sA2 := adp.latestSession(timedSessionKey(t, b, "admin2"))
	if sA2 == nil || sA2.closed.Load() {
		t.Fatal("expected admin2 :exec warm session")
	}
	writeCfg(true, `["admin1"]`)
	if _, err := b.ReloadConfig(); err != nil {
		t.Fatalf("reload revoke admin2 failed: %v", err)
	}
	if !sA2.closed.Load() || b.isTakeoverActive("g1", "admin2") {
		t.Fatalf("revoking admin2 via reload did not clear/evict :exec session: closed=%v active=%v", sA2.closed.Load(), b.isTakeoverActive("g1", "admin2"))
	}

	// 4. /reload turning off admin_group_takeover clears admin1's takeover and evicts :exec warm session.
	sendMsg(b, tr, "g1", "group", "admin1", "a1-to", "/takeover 10", "")
	sendMsg(b, tr, "g1", "group", "admin1", "a1-run", "admin1高权", "")
	sA1 := adp.latestSession(timedSessionKey(t, b, "admin1"))
	writeCfg(false, `["admin1"]`)
	if _, err := b.ReloadConfig(); err != nil {
		t.Fatalf("reload disable takeover failed: %v", err)
	}
	if !sA1.closed.Load() || b.isTakeoverActive("g1", "admin1") {
		t.Fatalf("disabling admin_group_takeover via reload did not clear/evict :exec session: closed=%v active=%v", sA1.closed.Load(), b.isTakeoverActive("g1", "admin1"))
	}
}

func TestSkillGrantsIsolationExpiryRevokeAndPersistence(t *testing.T) {
	homeDir := t.TempDir()
	setTestHomeDir(t, homeDir)
	createFakeLocalSkill(t, homeDir, "ops-api-test")
	createFakeLocalSkill(t, homeDir, "ops-deploy")
	createFakeLocalSkill(t, homeDir, "priv-secret-op")
	createFakeLocalSkill(t, homeDir, "desk-browser")

	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.DataDir = tmp
	cfg.ProjectRoot = tmp
	cfg.Admins = []string{"admin1"}
	cfg.GroupMode = "trusted"
	cfg.DefaultAgent = "claude"
	cfg.TrustedSkillExcludePrefixes = []string{"desk-"}
	cfg.PrivilegedSkills = []string{"priv-*"}
	cfg.DelegableSkills = []string{"ops-*", "priv-secret-op", "desk-browser"} // exclude & privileged must STILL win!
	cfg.Bots = []config.BotConfig{{Name: "main", BotID: "b1", BotSecret: "s1", DefaultAgent: "claude"}}
	cfg.Concurrency.RateLimitPerMin = 100
	cfg.ApplyDefaults()

	st, err := store.Open(filepath.Join(tmp, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	wsMgr := workspace.NewManager(tmp, "负责人")
	eng := agent.NewEngine(cfg.Agents, agent.PoolOptions{MaxSessions: 4, IdleTTL: 5 * time.Minute})
	defer eng.Close()

	var callsMu sync.Mutex
	var recordedReqs []agent.TurnRequest
	adp := &warmTestAdapter{name: "claude"}
	// Wrap via a scenario adapter for capturing TurnRequests in first half, and warmTestAdapter in second half.
	capAdp := &scenarioAdapter{
		name: "claude",
		fn: func(_ context.Context, req agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
			callsMu.Lock()
			recordedReqs = append(recordedReqs, req)
			callsMu.Unlock()
			tid := req.ThreadID
			if tid == "" {
				tid = "tid-" + req.SessionKey + "-" + fmt.Sprint(len(recordedReqs))
			}
			return &agent.TurnResult{ThreadID: tid, Answer: "ok"}, nil
		},
	}
	eng.Register(capAdp)

	b, err := New(cfg, st, wsMgr, eng)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Stop()

	tr := &mockTransport{}
	sendMsg(b, tr, "g1", "group", "admin1", "sg-init1", "/init", "")
	sendMsg(b, tr, "g2", "group", "admin1", "sg-init2", "/init", "")

	// 1. Non-admin blocked on /grant, /revoke, /grants.
	for i, cmd := range []string{"/grant ops-api-test", "/授权技能 ops-api-test", "/revoke ops-api-test", "/grants", "/技能授权"} {
		sendMsg(b, tr, "g1", "group", "alice", fmt.Sprintf("sg-na-%d", i), cmd, "")
		if !strings.Contains(tr.latest(), "仅管理员") {
			t.Fatalf("non-admin allowed %q: %q", cmd, tr.latest())
		}
	}

	// 2. Voice & quote rejected on /grant and /revoke.
	b.HandleMessage(context.Background(), tr, &wecom.IncomingMessage{
		BotName: "main", ChatID: "g1", ChatType: "group", UserID: "admin1", MsgID: "sg-v1", Text: "/grant ops-api-test", FromVoice: true,
		ReplyCtx: wecom.ReplyContext{ReqID: "sg-v1", ChatID: "g1"},
	})
	if !strings.Contains(tr.latest(), "不要使用语音") {
		t.Fatalf("voice /grant not blocked: %q", tr.latest())
	}
	sendMsg(b, tr, "g1", "group", "admin1", "sg-q1", "/revoke ops-api-test", "quoted")
	if !strings.Contains(tr.latest(), "不要使用语音、引用或附件") {
		t.Fatalf("quoted /revoke not blocked: %q", tr.latest())
	}

	// 3. Policy & local existence rejections.
	for i, tc := range []struct {
		cmd  string
		want string
	}{
		{"/grant desk-browser 30m", "永久排除"},
		{"/grant priv-secret-op 30m", "特权技能"},
		{"/grant unknown-skill 30m", "delegable_skills"},
		{"/grant ops-not-installed 30m", "未找到"},
		{"/grant ops-api-test 8d", "1m"},
		{"/grant ops-api-test 30s", "1m"},
	} {
		sendMsg(b, tr, "g1", "group", "admin1", fmt.Sprintf("sg-rej-%d", i), tc.cmd, "")
		if !strings.Contains(tr.latest(), tc.want) {
			t.Fatalf("case %q expected %q, got %q", tc.cmd, tc.want, tr.latest())
		}
	}

	// 4. Per-user grant in g1: ONLY alice in g1 gets ops-api-test (not bob in g1, not alice in g2).
	sendMsg(b, tr, "g1", "group", "admin1", "sg-g1-alice", "/授权技能 ops-api-test 2h @alice", "")
	if !strings.Contains(tr.latest(), "已委派技能") || !strings.Contains(tr.latest(), "alice") {
		t.Fatalf("user grant failed: %q", tr.latest())
	}

	sendMsg(b, tr, "g1", "group", "alice", "sg-t1", "跑一下测试", "")
	sendMsg(b, tr, "g1", "group", "bob", "sg-t2", "我也问一下", "")
	sendMsg(b, tr, "g2", "group", "alice", "sg-t3", "另一个群问", "")

	callsMu.Lock()
	rAliceG1 := recordedReqs[0]
	rBobG1 := recordedReqs[1]
	rAliceG2 := recordedReqs[2]
	callsMu.Unlock()

	if !slices.Equal(rAliceG1.GrantedSkills, []string{"ops-api-test"}) || !slices.Equal(rAliceG1.PromptInput.GrantedSkills, []string{"ops-api-test"}) {
		t.Fatalf("alice in g1 missing granted skill: %+v", rAliceG1.GrantedSkills)
	}
	if !slices.Equal(rAliceG1.PrivilegedSkills, cfg.PrivilegedSkills) || !slices.Equal(rAliceG1.DelegableSkills, cfg.DelegableSkills) {
		t.Fatalf("skill tier lists not passed into TurnRequest")
	}
	if len(rBobG1.GrantedSkills) != 0 {
		t.Fatalf("PER-USER LEAK: bob in g1 received alice's grant: %v", rBobG1.GrantedSkills)
	}
	if len(rAliceG2.GrantedSkills) != 0 {
		t.Fatalf("CROSS-GROUP LEAK: alice in g2 received g1's grant: %v", rAliceG2.GrantedSkills)
	}

	// 5. Group-wide grant in g1: both alice and bob in g1 get ops-deploy; /grants lists both.
	sendMsg(b, tr, "g1", "group", "admin1", "sg-g1-all", "/grant ops-deploy on", "")
	if !strings.Contains(tr.latest(), "全群成员") {
		t.Fatalf("group grant failed: %q", tr.latest())
	}
	sendMsg(b, tr, "g1", "group", "admin1", "sg-list", "/技能授权", "")
	if !strings.Contains(tr.latest(), "ops-api-test") || !strings.Contains(tr.latest(), "ops-deploy") {
		t.Fatalf("/grants output incomplete: %q", tr.latest())
	}
	// Notice alice's previous thread MUST rotate (fresh ThreadID=="") because boundary changed with new GrantedSkills!
	sendMsg(b, tr, "g1", "group", "alice", "sg-t4", "继续查", "")
	sendMsg(b, tr, "g1", "group", "bob", "sg-t5", "继续查", "")
	callsMu.Lock()
	rAliceG1After := recordedReqs[3]
	rBobG1After := recordedReqs[4]
	callsMu.Unlock()
	if !slices.Equal(rAliceG1After.GrantedSkills, []string{"ops-api-test", "ops-deploy"}) {
		t.Fatalf("alice expected sorted [ops-api-test ops-deploy], got %v", rAliceG1After.GrantedSkills)
	}
	if rAliceG1After.ThreadID != "" {
		t.Fatalf("boundary should rotate session when GrantedSkills changes, got reused ThreadID %q", rAliceG1After.ThreadID)
	}
	if !slices.Equal(rBobG1After.GrantedSkills, []string{"ops-deploy"}) {
		t.Fatalf("bob expected [ops-deploy], got %v", rBobG1After.GrantedSkills)
	}

	// 6. Revoking a personal grant leaves other users and the group generation unchanged.
	gPre, _ := st.GetGroup("g1")
	sendMsg(b, tr, "g1", "group", "admin1", "sg-rev1", "/撤销技能 ops-api-test @alice", "")
	if !strings.Contains(tr.latest(), "已撤销") {
		t.Fatalf("revoke failed: %q", tr.latest())
	}
	gPost, _ := st.GetGroup("g1")
	if gPost.Epoch != gPre.Epoch {
		t.Fatalf("personal /revoke invalidated the group, before=%d after=%d", gPre.Epoch, gPost.Epoch)
	}
	sendMsg(b, tr, "g1", "group", "alice", "sg-t6", "查一下", "")
	callsMu.Lock()
	rAliceAfterRev := recordedReqs[5]
	callsMu.Unlock()
	if !slices.Equal(rAliceAfterRev.GrantedSkills, []string{"ops-deploy"}) {
		t.Fatalf("alice should only have ops-deploy after user revoke, got %v", rAliceAfterRev.GrantedSkills)
	}

	// 7. Passive check: removing ops-deploy from cfg.DelegableSkills immediately strips it on next turn!
	b.cfgMu.Lock()
	b.cfg.DelegableSkills = []string{"ops-api-test"}
	b.cfgMu.Unlock()
	sendMsg(b, tr, "g1", "group", "bob", "sg-t7", "还能用吗", "")
	callsMu.Lock()
	rBobAfterCfg := recordedReqs[6]
	callsMu.Unlock()
	if len(rBobAfterCfg.GrantedSkills) != 0 {
		t.Fatalf("passive delegable_skills re-check failed: %v", rBobAfterCfg.GrantedSkills)
	}

	// 8. Persistence across restart + startup timer auto-evicts warm session on expiry!
	b.cfgMu.Lock()
	b.cfg.DelegableSkills = []string{"ops-*"}
	b.cfgMu.Unlock()
	// Expiry is stored in whole seconds. Leave at least one full second to
	// start the second bot and assert the warm session before the timer fires.
	expSoon := time.Now().Unix() + 2
	rawSoon, _ := json.Marshal([]skillGrant{
		{Skill: "ops-api-test", UserID: "alice", ExpiresAt: expSoon, GrantedBy: "admin1", GrantedAt: time.Now().Unix()},
		{Skill: "ops-deploy", UserID: "bob", ExpiresAt: time.Now().Add(-10 * time.Second).Unix(), GrantedBy: "admin1", GrantedAt: time.Now().Add(-time.Minute).Unix()},
	})
	if err := st.SetKV(skillGrantKey("g1"), string(rawSoon)); err != nil {
		t.Fatal(err)
	}

	eng2 := agent.NewEngine(cfg.Agents, agent.PoolOptions{MaxSessions: 4, IdleTTL: 5 * time.Minute})
	defer eng2.Close()
	eng2.Register(adp)
	b2, err := New(cfg, st, wsMgr, eng2)
	if err != nil {
		t.Fatal(err)
	}
	defer b2.Stop()

	// Expired bob grant must be pruned on startup; alice's grant active until expiry.
	if got := b2.effectiveGrantedSkills(cfg, "g1", "bob"); len(got) != 0 {
		t.Fatalf("expired grant survived startup load: %v", got)
	}
	sendMsg(b2, tr, "g1", "group", "alice", "sg-warm-1", "热会话查", "")
	sAlice := adp.latestSession("g1:alice:claude")
	if sAlice == nil || sAlice.closed.Load() {
		t.Fatal("expected warm session for alice before grant expiry")
	}

	deadline := time.Now().Add(3 * time.Second)
	for !sAlice.closed.Load() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !sAlice.closed.Load() {
		t.Fatal("startup-armed expiry timer did not evict alice's warm session when skill grant expired")
	}
	if got := b2.effectiveGrantedSkills(cfg, "g1", "alice"); len(got) != 0 {
		t.Fatalf("expired alice grant still active after timer fired: %v", got)
	}
}

func TestAdminDMNativeMCPAndTrustedDropEnvVarsAndCredentialFilter(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-env-12345678")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "anth-auth-token-99999999")
	t.Setenv("OPENAI_API_KEY", "sk-openai-env-87654321")

	b, adp, tr := newScenarioHarness(t, nil, func(c *config.Config) {
		c.TrustedDropEnvVars = []string{"CORP_SECRET_A", "CORP_SECRET_B"}
		c.Agents.Claude.AdminInjectReadOnlyMCP = false
	})
	codexAdp := &scenarioAdapter{name: "codex"}
	b.engine.Register(codexAdp)

	sendMsg(b, tr, "g1", "group", "admin1", "dm-init", "/init", "")

	// 1. Group scoped turn drops TrustedDropEnvVars.
	sendMsg(b, tr, "g1", "group", "alice", "dm-g1", "查日志", "")
	// 2. Claude Admin DM with AdminInjectReadOnlyMCP=false does NOT inject ReadOnlyMCP and does NOT drop TrustedDropEnvVars.
	sendMsg(b, tr, "dm-a", "single", "admin1", "dm-a1", "私聊排查", "")
	// 3. Claude Admin DM with AdminInjectReadOnlyMCP=true opts in to ReadOnlyMCP.
	b.cfgMu.Lock()
	b.cfg.Agents.Claude.AdminInjectReadOnlyMCP = true
	b.cfgMu.Unlock()
	sendMsg(b, tr, "dm-a", "single", "admin1", "dm-a2", "私聊排查2", "")
	// 4. Codex Admin DM NEVER auto-injects ReadOnlyMCP even when Claude option is true.
	sendMsg(b, tr, "dm-c", "single", "admin1", "dm-c0", "/codex", "")
	sendMsg(b, tr, "dm-c", "single", "admin1", "dm-c1", "codex私聊", "")

	clCalls := adp.snapshotCalls()
	if len(clCalls) != 3 {
		t.Fatalf("expected 3 claude calls, got %d", len(clCalls))
	}
	if !slices.Contains(clCalls[0].DropEnvVars, "CORP_SECRET_A") || !slices.Contains(clCalls[0].DropEnvVars, "CORP_SECRET_B") {
		t.Fatalf("scoped group turn missing TrustedDropEnvVars: %v", clCalls[0].DropEnvVars)
	}
	if len(clCalls[1].ReadOnlyMCP) != 0 || len(clCalls[1].DropEnvVars) != 0 {
		t.Fatalf("Claude admin DM should keep native MCP & env by default: mcp=%+v drop=%v", clCalls[1].ReadOnlyMCP, clCalls[1].DropEnvVars)
	}
	if len(clCalls[2].ReadOnlyMCP) != 3 {
		t.Fatalf("Claude admin DM with AdminInjectReadOnlyMCP=true should mount ReadOnlyMCP, got %+v", clCalls[2].ReadOnlyMCP)
	}
	cxCalls := codexAdp.snapshotCalls()
	if len(cxCalls) != 1 || len(cxCalls[0].ReadOnlyMCP) != 0 {
		t.Fatalf("Codex admin DM should never inject ReadOnlyMCP: %+v", cxCalls)
	}

	// 5. credentialFilter redacts all 3 model API keys from outbound text.
	redacted := b.replyText("a=sk-ant-env-12345678 b=anth-auth-token-99999999 c=sk-openai-env-87654321", true)
	for _, secret := range []string{"sk-ant-env-12345678", "anth-auth-token-99999999", "sk-openai-env-87654321"} {
		if strings.Contains(redacted, secret) {
			t.Fatalf("credentialFilter failed to redact %q: %q", secret, redacted)
		}
	}
}

func TestGitRefsChangePreservesWarmPoolAndSetsContextChanged(t *testing.T) {
	tmp := t.TempDir()
	repo := initTestGitRepo(t, "main", "commit-v1")

	cfg := config.DefaultConfig()
	cfg.DataDir = tmp
	cfg.ProjectRoot = tmp
	cfg.Admins = []string{"admin1"}
	cfg.GroupMode = "trusted"
	cfg.DefaultAgent = "claude"
	cfg.Repos = map[string]string{"alpha": repo}
	cfg.Bots = []config.BotConfig{{Name: "main", BotID: "b1", BotSecret: "s1", DefaultAgent: "claude"}}
	cfg.Concurrency.RateLimitPerMin = 100
	cfg.ApplyDefaults()

	st, err := store.Open(filepath.Join(tmp, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	wsMgr := workspace.NewManager(tmp, "负责人")
	eng := agent.NewEngine(cfg.Agents, agent.PoolOptions{MaxSessions: 4, IdleTTL: 5 * time.Minute})
	defer eng.Close()

	var promptsMu sync.Mutex
	var prompts []string
	var ctxChangedFlags []bool
	var docNamesSeen [][]string
	adp := &warmTestAdapter{name: "claude"}
	// Custom persistent adapter capturing each UserPrompt / PromptInput.
	recAdp := &warmPromptRecorderAdapter{
		warmTestAdapter: adp,
		onOpen: func(req agent.TurnRequest) {
			promptsMu.Lock()
			prompts = append(prompts, req.UserPrompt)
			ctxChangedFlags = append(ctxChangedFlags, req.PromptInput.ContextChanged)
			docNamesSeen = append(docNamesSeen, slices.Clone(req.PromptInput.DocNames))
			promptsMu.Unlock()
		},
		onTurn: func(prompt string) {
			promptsMu.Lock()
			prompts = append(prompts, prompt)
			promptsMu.Unlock()
		},
	}
	eng.Register(recAdp)

	b, err := New(cfg, st, wsMgr, eng)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Stop()

	tr := &mockTransport{}
	sendMsg(b, tr, "g1", "group", "admin1", "rf-init", "/init alpha main", "")

	// Turn 1: cold start opens warm session.
	sendMsg(b, tr, "g1", "group", "alice", "rf-1", "第一轮查代码", "")
	s1 := adp.latestSession("g1:alice:claude")
	if s1 == nil || eng.PoolStats().Misses != 1 || eng.PoolStats().Hits != 0 {
		t.Fatalf("expected 1 miss / 0 hits after turn 1, got %+v", eng.PoolStats())
	}

	// Push a new commit to repo and /sync!
	runGitCmd(t, repo, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "commit-v2")
	newShort := runGitCmd(t, repo, "rev-parse", "--short", "HEAD")
	sendMsg(b, tr, "g1", "group", "admin1", "rf-sync", "/sync", "")
	if !strings.Contains(tr.latest(), newShort) {
		t.Fatalf("expected /sync to pick up new commit %s, got %q", newShort, tr.latest())
	}

	// Turn 2: refs changed -> MUST reuse warm session (Hit=1, same session NOT closed) AND inject <updated_group_workspace> with new commit!
	sendMsg(b, tr, "g1", "group", "alice", "rf-2", "第二轮查新提交", "")
	if s1.closed.Load() || adp.sessionCount("g1:alice:claude") != 1 || eng.PoolStats().Hits != 1 {
		t.Fatalf("git refs change evicted warm session! closed=%v opens=%d stats=%+v",
			s1.closed.Load(), adp.sessionCount("g1:alice:claude"), eng.PoolStats())
	}
	promptsMu.Lock()
	turn2Prompt := prompts[len(prompts)-1]
	promptsMu.Unlock()
	if !strings.Contains(turn2Prompt, "<updated_group_workspace>") || !strings.Contains(turn2Prompt, newShort) {
		t.Fatalf("turn 2 after refs change missing updated_group_workspace with %s:\n%s", newShort, turn2Prompt)
	}

	// Turn 3: no change -> warm hit with lean prompt (no <updated_group_workspace>).
	sendMsg(b, tr, "g1", "group", "alice", "rf-3", "第三轮追问", "")
	if eng.PoolStats().Hits != 2 {
		t.Fatalf("expected 2 warm hits, got %+v", eng.PoolStats())
	}
	promptsMu.Lock()
	turn3Prompt := prompts[len(prompts)-1]
	promptsMu.Unlock()
	if strings.Contains(turn3Prompt, "<updated_group_workspace>") {
		t.Fatalf("turn 3 without changes should not re-inject workspace:\n%s", turn3Prompt)
	}

	// Turn 4: archive a doc via /doc -> warm hit preserved AND <updated_group_workspace> carries DocNames!
	b.HandleMessage(context.Background(), tr, &wecom.IncomingMessage{
		BotName: "main", ChatID: "g1", ChatType: "group", UserID: "admin1", MsgID: "rf-doc", Text: "/doc",
		Files:    []wecom.MediaAttachment{{Kind: "file", FileName: "api-v2.md", Data: []byte("# API v2")}},
		ReplyCtx: wecom.ReplyContext{ReqID: "rf-doc", ChatID: "g1"},
	})
	sendMsg(b, tr, "g1", "group", "alice", "rf-4", "看下新文档", "")
	if eng.PoolStats().Hits != 3 {
		t.Fatalf("archiving doc evicted warm session, stats=%+v", eng.PoolStats())
	}
	promptsMu.Lock()
	turn4Prompt := prompts[len(prompts)-1]
	promptsMu.Unlock()
	if !strings.Contains(turn4Prompt, "<updated_group_workspace>") || !strings.Contains(turn4Prompt, "api-v2.md") {
		t.Fatalf("turn 4 after /doc missing api-v2.md in updated_group_workspace:\n%s", turn4Prompt)
	}
}

type warmPromptRecorderAdapter struct {
	*warmTestAdapter
	onOpen func(req agent.TurnRequest)
	onTurn func(prompt string)
}

func (w *warmPromptRecorderAdapter) OpenSession(ctx context.Context, req agent.TurnRequest) (agent.PersistentSession, error) {
	if w.onOpen != nil {
		w.onOpen(req)
	}
	s, err := w.warmTestAdapter.OpenSession(ctx, req)
	if err != nil {
		return nil, err
	}
	return &promptCaptureSession{PersistentSession: s, onTurn: w.onTurn}, nil
}

type promptCaptureSession struct {
	agent.PersistentSession
	onTurn func(prompt string)
}

func (p *promptCaptureSession) SendTurn(ctx context.Context, req agent.TurnRequest, emit agent.EventFunc) (*agent.TurnResult, error) {
	if p.onTurn != nil {
		p.onTurn(req.UserPrompt)
	}
	return p.PersistentSession.SendTurn(ctx, req, emit)
}

func TestStructuredMultilineInitTemplateStatusHelpAndParallelSync(t *testing.T) {
	homeDir := t.TempDir()
	setTestHomeDir(t, homeDir)
	createFakeLocalSkill(t, homeDir, "ops-api-test")

	repoA := initTestGitRepo(t, "main", "alpha-init")
	repoB := initTestGitRepo(t, "dev", "beta-init")
	repoC := t.TempDir()

	b, _, tr := newScenarioHarness(t, nil, func(c *config.Config) {
		c.Repos = map[string]string{
			"alpha": repoA,
			"beta":  repoB,
			"gamma": repoC,
		}
		c.DelegableSkills = []string{"ops-*"}
		c.AdminGroupTakeover = true
	})

	// 1. /init 模板 outputs copyable structured card (admin only).
	sendMsg(b, tr, "g1", "group", "alice", "tpl-na", "/init 模板", "")
	if !strings.Contains(tr.latest(), "仅管理员") {
		t.Fatalf("non-admin should not access /init 模板: %q", tr.latest())
	}
	sendMsg(b, tr, "g1", "group", "admin1", "tpl-ok", "/init 模板", "")
	if !strings.Contains(tr.latest(), "projects:") || !strings.Contains(tr.latest(), "env:") || !strings.Contains(tr.latest(), "iteration:") {
		t.Fatalf("unexpected /init 模板 output: %q", tr.latest())
	}

	// 2. Structured multi-line /init with multiple repos@branch + unbranched repo + env + iteration + role + agent + multiline background.
	structured := `/init
项目：alpha@main，beta@dev、gamma
环境：SIT3（活动联调）
迭代：2026Q1 领券大促
视角：qa
引擎：claude claude-sonnet-4
背景：负责领券与核销接口联调
重点关注库存扣减与幂等校验`
	sendMsg(b, tr, "g1", "group", "admin1", "s-init", structured, "")
	reply := tr.latest()
	if !strings.Contains(reply, "初始化完成") || !strings.Contains(reply, "alpha") || !strings.Contains(reply, "beta") || !strings.Contains(reply, "SIT3") || !strings.Contains(reply, "2026Q1 领券大促") {
		t.Fatalf("structured /init reply incomplete: %q", reply)
	}

	g, err := b.store.GetGroup("g1")
	if err != nil || g == nil {
		t.Fatalf("load group failed: %v", err)
	}
	if !g.Enabled || g.RepoAlias != "alpha" || g.Branch != "main" || g.WorktreePath == "" {
		t.Fatalf("primary project not bound properly: %+v", g)
	}
	if len(g.Projects) != 1 || g.Projects[0].Alias != "beta" || g.Projects[0].Branch != "dev" {
		t.Fatalf("secondary branched project not bound: %+v", g.Projects)
	}
	if len(g.RelatedDirs) != 1 || !samePath(g.RelatedDirs[0], repoC) {
		t.Fatalf("unbranched project not added to RelatedDirs: %+v", g.RelatedDirs)
	}
	if g.DefaultEnv != "sit3" || g.Role != "qa" || g.Agent != "claude" || g.Model != "claude-sonnet-4" {
		t.Fatalf("structured fields not saved: env=%q role=%q agent=%q model=%q", g.DefaultEnv, g.Role, g.Agent, g.Model)
	}
	ctxMD := b.ws.ReadContext("g1")
	for _, want := range []string{"`alpha` @ `main`", "`beta` @ `dev`", "2026Q1 领券大促", "SIT3（活动联调）", "测试（qa）", "重点关注库存扣减与幂等校验"} {
		if !strings.Contains(ctxMD, want) {
			t.Fatalf("rendered CONTEXT.md missing %q:\n%s", want, ctxMD)
		}
	}

	// 3. Multi-repo parallel /sync preserves display order (alpha before beta).
	runGitCmd(t, repoA, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "alpha-v2")
	runGitCmd(t, repoB, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "beta-v2")
	sendMsg(b, tr, "g1", "group", "admin1", "s-sync", "/sync", "")
	syncReply := tr.latest()
	idxA := strings.Index(syncReply, "alpha @ main")
	idxB := strings.Index(syncReply, "beta @ dev")
	if idxA < 0 || idxB < 0 || idxA >= idxB {
		t.Fatalf("parallel multi-repo sync lost order or content: %q", syncReply)
	}

	// 4. Legacy single-line /init remains 100% compatible.
	sendMsg(b, tr, "g-leg", "group", "admin1", "leg-1", "/init alpha -- SIT6 旧式单行", "")
	if gLeg, _ := b.store.GetGroup("g-leg"); gLeg == nil || !gLeg.Enabled || gLeg.RepoAlias != "alpha" || gLeg.DefaultEnv != "sit6" {
		t.Fatalf("legacy single-line /init regressed: %+v", gLeg)
	}

	// 5. Upgraded /status (docs count, FAQ count, skill grants summary, takeover status, admin DM permission mode) & /help.
	b.HandleMessage(context.Background(), tr, &wecom.IncomingMessage{
		BotName: "main", ChatID: "g1", ChatType: "group", UserID: "admin1", MsgID: "st-doc", Text: "/doc",
		Files:    []wecom.MediaAttachment{{Kind: "file", FileName: "prd.md", Data: []byte("# PRD")}},
		ReplyCtx: wecom.ReplyContext{ReqID: "st-doc", ChatID: "g1"},
	})
	sendMsg(b, tr, "g1", "group", "admin1", "st-pin1", "/pin 结论一", "")
	sendMsg(b, tr, "g1", "group", "admin1", "st-pin2", "/pin 结论二", "")
	sendMsg(b, tr, "g1", "group", "admin1", "st-grant", "/grant ops-api-test 1h", "")
	sendMsg(b, tr, "g1", "group", "admin1", "st-to", "/takeover 10", "")

	sendMsg(b, tr, "g1", "group", "admin1", "st-admin", "/status", "")
	admStatus := tr.latest()
	for _, want := range []string{"归档文档 1 份", "FAQ 2 条", "ops-api-test", "管理员接管：🛡️ 生效中"} {
		if !strings.Contains(admStatus, want) {
			t.Fatalf("admin group /status missing %q:\n%s", want, admStatus)
		}
	}

	sendMsg(b, tr, "g1", "group", "alice", "st-mem", "/status", "")
	memStatus := tr.latest()
	if !strings.Contains(memStatus, "归档文档 1 份") || !strings.Contains(memStatus, "FAQ 2 条") || !strings.Contains(memStatus, "ops-api-test") {
		t.Fatalf("member group /status missing knowledge/grant summary:\n%s", memStatus)
	}
	if strings.Contains(memStatus, "管理员接管") {
		t.Fatalf("member /status should not expose admin takeover state:\n%s", memStatus)
	}

	sendMsg(b, tr, "dm-admin", "single", "admin1", "st-dm", "/status", "")
	dmStatus := tr.latest()
	if !strings.Contains(dmStatus, "私聊权限模式") || !strings.Contains(dmStatus, "dontAsk") {
		t.Fatalf("admin DM /status missing permission mode hint:\n%s", dmStatus)
	}

	// /help layered output: admin sees new commands, member does not.
	sendMsg(b, tr, "g1", "group", "admin1", "hp-adm", "/help", "")
	short := tr.latest()
	if !strings.Contains(short, "/help all") || !strings.Contains(short, "/project list") || !strings.Contains(short, "/review") || strings.Contains(short, "/exec") {
		t.Fatal(short)
	}
	sendMsg(b, tr, "g1", "group", "admin1", "hp-all", "/help all", "")
	admHelp := tr.latest()
	for _, want := range []string{"/init template", "/project list", "/project add", "/role default", "/exec", "/takeover", "/grant", "/revoke", "/grants"} {
		if !strings.Contains(admHelp, want) {
			t.Fatalf("admin /help missing %q:\n%s", want, admHelp)
		}
	}
	sendMsg(b, tr, "g1", "group", "admin1", "hp-cn", "/帮助 全部", "")
	if tr.latest() != admHelp {
		t.Fatal("Chinese and English help disagree")
	}
	sendMsg(b, tr, "g1", "group", "alice", "hp-mem", "/help", "")
	memHelp := tr.latest()
	sendMsg(b, tr, "g1", "group", "alice", "hp-mem-all", "/help all", "")
	memAllHelp := tr.latest()
	if strings.Contains(memHelp, "/long") || !strings.Contains(memAllHelp, "/long") || !strings.Contains(memAllHelp, "/faq list") {
		t.Fatalf("member quick vs full help layering mismatch:\nshort=%s\nfull=%s", memHelp, memAllHelp)
	}
	for _, forbid := range []string{"/exec", "/takeover", "/grant", "/revoke"} {
		if strings.Contains(memHelp, forbid) || strings.Contains(memAllHelp, forbid) {
			t.Fatalf("member /help leaked admin command %q:\nshort=%s\nfull=%s", forbid, memHelp, memAllHelp)
		}
	}
}

func TestReloadDisablingTakeoverCancelsInFlightElevatedTurns(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	cfgPath := filepath.Join(tmp, "config.yaml")

	writeCfg := func(takeover bool) {
		t.Helper()
		body := fmt.Sprintf(`data_dir: %q
project_root: %q
admins: ["admin1"]
admin_group_takeover: %v
admin_takeover_max_minutes: 15
default_agent: "codex"
group_mode: "trusted"
bots:
  - name: "main"
    bot_id: "b1"
    bot_secret: "s1"
    default_agent: "codex"
concurrency:
  max_global: 4
  max_per_group: 3
  max_warm_sessions: 4
  warm_idle_minutes: 5
`, filepath.ToSlash(dataDir), filepath.ToSlash(tmp), takeover)
		if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeCfg(true)

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(tmp, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	eng := agent.NewEngine(cfg.Agents, agent.PoolOptions{MaxSessions: 4, IdleTTL: 5 * time.Minute})
	defer eng.Close()

	execStarted := make(chan struct{})
	takeoverStarted := make(chan struct{})
	normalStarted := make(chan struct{})
	releaseNormal := make(chan struct{})
	var execOnce, takeoverOnce, normalOnce sync.Once

	// One-shot codex adapter proves cancellation reaches the scheduler/turnCtx even without a warm session!
	codexAdp := &scenarioAdapter{
		name: "codex",
		fn: func(ctx context.Context, req agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
			switch req.PromptInput.Question {
			case "long-oneshot-exec":
				execOnce.Do(func() { close(execStarted) })
				<-ctx.Done()
				return nil, ctx.Err()
			case "long-takeover-turn":
				takeoverOnce.Do(func() { close(takeoverStarted) })
				<-ctx.Done()
				return nil, ctx.Err()
			case "unrelated-normal-turn":
				normalOnce.Do(func() { close(normalStarted) })
				select {
				case <-releaseNormal:
					return &agent.TurnResult{ThreadID: "t-norm", Answer: "normal-ok"}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			default:
				return &agent.TurnResult{ThreadID: "t-def", Answer: "ok"}, nil
			}
		},
	}
	eng.Register(codexAdp)

	b, err := New(cfg, st, workspace.NewManager(cfg.DataDir, cfg.AdminDisplayName), eng)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Stop()
	b.SetConfigPath(cfgPath)

	tr := &mockTransport{}
	sendMsg(b, tr, "g1", "group", "admin1", "rl-init1", "/init", "")
	sendMsg(b, tr, "g2", "group", "admin1", "rl-init2", "/init", "")
	sendMsg(b, tr, "g2", "group", "admin1", "rl-to2", "/takeover 10", "")

	trExec := &mockTransport{}
	trTakeover := &mockTransport{}
	trNormal := &mockTransport{}
	execDone := make(chan struct{})
	takeoverDone := make(chan struct{})
	normalDone := make(chan struct{})

	go func() {
		defer close(execDone)
		sendMsg(b, trExec, "g1", "group", "admin1", "rl-exec", "/exec long-oneshot-exec", "")
	}()
	go func() {
		defer close(takeoverDone)
		sendMsg(b, trTakeover, "g2", "group", "admin1", "rl-takeover", "long-takeover-turn", "")
	}()
	go func() {
		defer close(normalDone)
		sendMsg(b, trNormal, "g1", "group", "alice", "rl-normal", "unrelated-normal-turn", "")
	}()

	for name, ch := range map[string]chan struct{}{"exec": execStarted, "takeover": takeoverStarted, "normal": normalStarted} {
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
			t.Fatalf("%s turn did not start", name)
		}
	}

	// Disabling admin_group_takeover via /reload must immediately cancel BOTH in-flight elevated turns
	// while leaving alice's unrelated normal turn running!
	writeCfg(false)
	if _, err := b.ReloadConfig(); err != nil {
		t.Fatalf("ReloadConfig failed: %v", err)
	}

	for name, ch := range map[string]chan struct{}{"exec": execDone, "takeover": takeoverDone} {
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
			t.Fatalf("in-flight %s turn was NOT cancelled promptly by ReloadConfig(admin_group_takeover=false)", name)
		}
	}
	select {
	case <-normalDone:
		t.Fatal("unrelated normal turn should NOT have been cancelled by disabling admin_group_takeover")
	default:
	}

	close(releaseNormal)
	select {
	case <-normalDone:
	case <-time.After(3 * time.Second):
		t.Fatal("unrelated normal turn did not complete")
	}
	if !strings.Contains(trNormal.latest(), "normal-ok") {
		t.Fatalf("unrelated normal turn failed: %q", trNormal.latest())
	}
	if strings.Contains(trExec.latest(), "ok") || strings.Contains(trTakeover.latest(), "ok") {
		t.Fatalf("cancelled elevated turns should not report success: exec=%q takeover=%q", trExec.latest(), trTakeover.latest())
	}
}

func TestOneShotExecEvictsWarmProcessImmediatelyAndTakeoverRetainsUntilOff(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.DataDir = tmp
	cfg.ProjectRoot = tmp
	cfg.Admins = []string{"admin1"}
	cfg.AdminGroupTakeover = true
	cfg.GroupMode = "trusted"
	cfg.DefaultAgent = "claude"
	cfg.Bots = []config.BotConfig{{Name: "main", BotID: "b1", BotSecret: "s1", DefaultAgent: "claude"}}
	cfg.Concurrency.RateLimitPerMin = 100
	cfg.ApplyDefaults()

	st, err := store.Open(filepath.Join(tmp, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	eng := agent.NewEngine(cfg.Agents, agent.PoolOptions{MaxSessions: 4, IdleTTL: 5 * time.Minute})
	defer eng.Close()
	adp := &warmTestAdapter{name: "claude"}
	eng.Register(adp)

	b, err := New(cfg, st, workspace.NewManager(tmp, "负责人"), eng)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Stop()

	tr := &mockTransport{}
	sendMsg(b, tr, "g1", "group", "admin1", "oz-init", "/init", "")

	// 1. One-shot /exec without active /takeover must close and evict its :exec warm session on exit (zero residual).
	sendMsg(b, tr, "g1", "group", "admin1", "oz-exec", "/exec 一次性高权检查", "")
	sExec := adp.latestSession("g1:admin1:claude:exec")
	if sExec == nil {
		t.Fatal("expected :exec session to have been opened")
	}
	if !sExec.closed.Load() {
		t.Fatal("one-shot /exec left privileged :exec warm process alive in pool after completion")
	}
	if ps := eng.PoolStats(); ps.Current != 0 {
		t.Fatalf("expected 0 residual warm sessions after one-shot /exec, got %+v", ps)
	}

	// 2. Active /takeover window DOES reuse :exec warm session across turns, then evicts on /takeover off.
	sendMsg(b, tr, "g1", "group", "admin1", "oz-to-on", "/takeover 5", "")
	sendMsg(b, tr, "g1", "group", "admin1", "oz-to-1", "接管第一轮", "")
	sTakeover := adp.latestSession(timedSessionKey(t, b, "admin1"))
	if sTakeover == nil || sTakeover.closed.Load() {
		t.Fatal("expected :exec warm session to stay alive during active /takeover")
	}
	sendMsg(b, tr, "g1", "group", "admin1", "oz-to-exec", "/exec 独立检查", "")
	independent := adp.latestSession("g1:admin1:claude:exec")
	if independent == nil || independent == sExec || !independent.closed.Load() || sTakeover.closed.Load() {
		t.Fatal("closing an independent command changed the active window process")
	}
	sendMsg(b, tr, "g1", "group", "admin1", "oz-to-2", "接管第二轮", "")
	if eng.PoolStats().Hits != 1 || sTakeover.closed.Load() {
		t.Fatalf("expected warm hit during active /takeover, hits=%d closed=%v", eng.PoolStats().Hits, sTakeover.closed.Load())
	}
	sendMsg(b, tr, "g1", "group", "admin1", "oz-to-off", "/takeover off", "")
	if !sTakeover.closed.Load() || eng.PoolStats().Current != 0 {
		t.Fatalf("/takeover off did not evict :exec warm session: closed=%v stats=%+v", sTakeover.closed.Load(), eng.PoolStats())
	}
}

func TestMediaAttachmentsWithTakeoverGrantRevokeRejectedAtZeroTokenLayer(t *testing.T) {
	homeDir := t.TempDir()
	setTestHomeDir(t, homeDir)
	createFakeLocalSkill(t, homeDir, "ops-api-test")

	b, adp, tr := newScenarioHarness(t, nil, func(c *config.Config) {
		c.AdminGroupTakeover = true
		c.DelegableSkills = []string{"ops-*"}
	})
	sendMsg(b, tr, "g1", "group", "admin1", "ma-init", "/init", "")

	img := []wecom.MediaAttachment{{Kind: "image", FileName: "screen.png", Data: []byte("fake-png")}}
	for i, tc := range []struct {
		user string
		text string
		want string
	}{
		{"admin1", "/takeover 10", "附件"},
		{"admin1", "/接管 5", "附件"},
		{"admin1", "/grant ops-api-test 30m", "附件"},
		{"admin1", "/授权技能 ops-api-test 30m", "附件"},
		{"admin1", "/revoke ops-api-test", "附件"},
		{"admin1", "/撤销技能 ops-api-test", "附件"},
		{"alice", "/takeover 10", "仅管理员"},
		{"alice", "/grant ops-api-test 30m", "仅管理员"},
		{"alice", "/revoke ops-api-test", "仅管理员"},
	} {
		b.HandleMessage(context.Background(), tr, &wecom.IncomingMessage{
			BotName:  "main",
			ChatID:   "g1",
			ChatType: "group",
			UserID:   tc.user,
			MsgID:    fmt.Sprintf("ma-%d", i),
			Text:     tc.text,
			Images:   img,
			ReplyCtx: wecom.ReplyContext{ReqID: fmt.Sprintf("req-ma-%d", i), ChatID: "g1", ChatType: "group", UserID: tc.user},
		})
		if !strings.Contains(tr.latest(), tc.want) {
			t.Fatalf("case (%s, %q) expected %q, got %q", tc.user, tc.text, tc.want, tr.latest())
		}
	}

	if calls := adp.snapshotCalls(); len(calls) != 0 {
		t.Fatalf("media-attached admin commands bypassed zero-token command interceptor and invoked LLM: %d calls", len(calls))
	}
	if b.isTakeoverActive("g1", "admin1") {
		t.Fatal("media-attached /takeover unexpectedly activated takeover")
	}
	if got := b.effectiveChatGrants(b.config(), "g1"); len(got) != 0 {
		t.Fatalf("media-attached /grant unexpectedly created grants: %+v", got)
	}
}
