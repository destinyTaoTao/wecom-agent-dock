package bot

import (
	"bytes"
	"context"
	"errors"
	"image/png"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

const authFixture = `{"errcode":850003,"help_message":"[授权](https://work.weixin.qq.com/ai/aiHelper/authorizationList?aibotid=fixture-agent&type=contact)"}`

func authConfig(cfg *config.Config) {
	cfg.Access.WeComCLI = "wecom-cli"
	cfg.Access.Positions = map[string]string{"开发": "dev"}
	cfg.Access.RawRoles = []string{"admin", "dev"}
	cfg.DMPolicy = "open"
}

func TestAuthPrivateTextAdminOnly(t *testing.T) {
	b, a, tr := newScenarioHarness(t, nil, authConfig)
	checks := 0
	b.positions.lookup = func(context.Context, string, string, string) (string, error) {
		checks++
		return "", nil
	}
	sendMsg(b, tr, "room", "group", "admin1", "g", "/auth", "")
	sendMsg(b, tr, "usr", "single", "usr", "ordinary", "/授权", "")
	sendMsg(b, tr, "admin1", "single", "admin1", "quote", "/auth", "quoted")
	sendMsg(b, tr, "admin1", "single", "admin1", "url", "/auth https://example.invalid", "")
	for _, m := range []*wecom.IncomingMessage{
		{MsgID: "voice", FromVoice: true},
		{MsgID: "file", Files: []wecom.MediaAttachment{{FileName: "fixture.txt"}}},
	} {
		m.BotName, m.UserID, m.ChatID, m.ChatType, m.Text = "main", "admin1", "admin1", "single", "/auth"
		b.HandleMessage(context.Background(), tr, m)
	}
	if checks != 0 || len(a.snapshotCalls()) != 0 || len(tr.replies) != 6 {
		t.Fatal("untrusted invocation reached CLI or agent")
	}
	sendMsg(b, tr, "admin1", "single", "admin1", "ok", "/auth", "")
	sendMsg(b, tr, "admin1", "single", "admin1", "ok", "/auth", "")
	if checks != 1 || !strings.Contains(tr.latest(), "查询正常") {
		t.Fatal("no-grant behavior or duplicate handling")
	}
	b.cfg.Access.WeComCLI = ""
	sendMsg(b, tr, "admin1", "single", "admin1", "off", "/auth", "")
	if checks != 1 || !strings.Contains(tr.latest(), "未配置") || !strings.Contains(tr.latest(), "管理中心") || !strings.Contains(tr.latest(), "configure") {
		t.Fatal("disabled CLI")
	}
}

func TestAuthContactExpiredWindowAndRecovery(t *testing.T) {
	b, _, tr := newScenarioHarness(t, nil, authConfig)
	var calls atomic.Int32
	b.positions.lookup = func(context.Context, string, string, string) (string, error) {
		if calls.Add(1) <= 2 {
			return "", wecom.ParseCLIAuthorization(authFixture)
		}
		return "开发", nil
	}
	ready := make(chan struct{})
	var windows atomic.Int32
	b.grants.display = func(ctx context.Context, data []byte, shown chan<- bool) {
		windows.Add(1)
		_, err := png.Decode(bytes.NewReader(data))
		shown <- err == nil
		<-ctx.Done()
		close(ready)
	}
	sendMsg(b, tr, "usr", "single", "usr", "expired", "/whoami", "")
	if !strings.Contains(tr.latest(), "/auth contact") || !strings.Contains(tr.latest(), "普通成员") {
		t.Fatal("missing denial or fallback")
	}
	sendMsg(b, tr, "admin1", "single", "admin1", "auth", "/auth", "")
	if !strings.Contains(tr.latest(), "已在") || !strings.Contains(tr.latest(), "二维码") {
		t.Fatal("did not show QR")
	}
	sendMsg(b, tr, "admin1", "single", "admin1", "repeat", "/auth", "")
	if !strings.Contains(tr.latest(), "已有") || calls.Load() != 2 || windows.Load() != 1 {
		t.Fatal("duplicate QR, query or action")
	}
	b.positions.mu.Lock()
	b.positions.retryAfter = time.Time{} // simulate a scan longer than the failure cooldown
	b.positions.mu.Unlock()
	sendMsg(b, tr, "other", "single", "other", "concurrent", "/whoami", "")
	if calls.Load() != 2 || !strings.Contains(tr.latest(), "普通成员") {
		t.Fatal("member lookup invalidated the pending QR or gained access")
	}
	b.grants.reset()
	select {
	case <-ready:
	case <-time.After(2 * time.Second):
		t.Fatal("window not cancelled")
	}
	until := time.Now().Add(time.Second)
	for {
		b.grants.mu.Lock()
		idle := b.grants.cancel == nil
		b.grants.mu.Unlock()
		if idle {
			break
		}
		if time.Now().After(until) {
			t.Fatal("window still busy")
		}
		time.Sleep(time.Millisecond)
	}
	sendMsg(b, tr, "admin1", "single", "admin1", "confirm", "/auth contact", "")
	sendMsg(b, tr, "usr", "single", "usr", "recovered", "/whoami", "")
	if !strings.Contains(tr.latest(), "企微通讯录") || !strings.Contains(tr.latest(), "业务原文") || strings.Contains(tr.latest(), "/auth") {
		t.Fatal("did not clear cached denial")
	}
	for _, r := range tr.replies {
		if strings.Contains(r, "fixture-agent") || strings.Contains(r, "authorizationList") {
			t.Fatal("QR capability leaked")
		}
	}
}

func TestAuthToolResultBoundToBotNoReplay(t *testing.T) {
	grant := wecom.ParseCLIAuthorization(strings.Replace(authFixture, "contact", "doc", 1))
	b, a, tr := newScenarioHarness(t, func(_ context.Context, _ agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		return &agent.TurnResult{Answer: authFixture, Grants: map[string]*wecom.CLIAuthorization{"doc": grant}}, nil
	}, authConfig)
	b.positions.lookup = func(context.Context, string, string, string) (string, error) { return "", nil }
	var shows atomic.Int32
	b.grants.display = func(ctx context.Context, _ []byte, ready chan<- bool) { shows.Add(1); ready <- true; <-ctx.Done() }
	b.grants.verify = func(context.Context, string, *wecom.CLIAuthorization) bool { return false }
	sendMsg(b, tr, "g", "group", "admin1", "init", "/init", "")
	sendMsg(b, tr, "g", "group", "usr", "query", "查文档", "")
	if !strings.Contains(tr.latest(), "权限不足") || !strings.Contains(tr.latest(), "/auth") || shows.Load() != 0 {
		t.Fatal("expected only a notice")
	}
	m := &wecom.IncomingMessage{UserID: "admin1", ChatType: "single", BotName: "other"}
	if s := b.handleAuthorization(context.Background(), m, "", true); !strings.Contains(s, "查询正常") {
		t.Fatal("grant crossed bot")
	}
	sendMsg(b, tr, "admin1", "single", "admin1", "mismatch", "/auth", "")
	if !strings.Contains(tr.latest(), "无法确认") || shows.Load() != 0 {
		t.Fatal("wrong CLI identity")
	}
	b.grants.verify = func(_ context.Context, _ string, g *wecom.CLIAuthorization) bool { return g.ForBot("fixture-agent") }
	sendMsg(b, tr, "admin1", "single", "admin1", "show", "/auth", "")
	if shows.Load() != 1 || !strings.Contains(tr.latest(), "doc") || len(a.snapshotCalls()) != 1 {
		t.Fatal("missing grant or replayed action")
	}
	sendMsg(b, tr, "g", "group", "usr", "last", "/last", "")
	if !strings.Contains(tr.latest(), "重发") || strings.Contains(tr.latest(), "/auth") || len(a.snapshotCalls()) != 1 {
		t.Fatal("recovery replayed a short-lived grant or query")
	}
	for _, s := range tr.replies {
		if strings.Contains(s, "fixture-agent") || strings.Contains(s, "authorizationList") {
			t.Fatal("grant in chat")
		}
	}
	row, err := b.store.LatestReplyInChat("g")
	if err != nil || row == nil || strings.Contains(row.Answer, "fixture-agent") || strings.Contains(row.Answer, "/auth") {
		t.Fatal("leak in shared history")
	}
}

func TestAuthFailureNeverExposesDiagnostic(t *testing.T) {
	b, _, tr := newScenarioHarness(t, nil, authConfig)
	b.positions.lookup = func(context.Context, string, string, string) (string, error) {
		return "", errors.New("private diagnostic")
	}
	sendMsg(b, tr, "admin1", "single", "admin1", "error", "/auth", "")
	if !strings.Contains(tr.latest(), "检查失败") || strings.Contains(tr.latest(), "private") {
		t.Fatal("untrusted diagnostic")
	}
	b.positions.lookup = func(context.Context, string, string, string) (string, error) {
		return "", wecom.ParseCLIAuthorization(authFixture)
	}
	b.grants.display = func(context.Context, []byte, chan<- bool) {}
	sendMsg(b, tr, "admin1", "single", "admin1", "nodisplay", "/auth", "")
	if !strings.Contains(tr.latest(), "无法在本机") {
		t.Fatal("false success without desktop")
	}
}

func TestAuthSelectsPendingServiceAndBot(t *testing.T) {
	doc := wecom.ParseCLIAuthorization(strings.Replace(authFixture, "contact", "doc", 1))
	meeting := wecom.ParseCLIAuthorization(strings.Replace(authFixture, "contact", "meeting", 1))
	b, a, tr := newScenarioHarness(t, func(_ context.Context, _ agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		return &agent.TurnResult{Answer: "查询完成，部分工具缺少授权", Grants: map[string]*wecom.CLIAuthorization{
			"meeting": meeting, "doc": doc, "chat": nil,
		}}, nil
	}, authConfig)
	defer b.grants.reset()
	b.positions.lookup = func(context.Context, string, string, string) (string, error) { return "", nil }
	sendMsg(b, tr, "g", "group", "admin1", "init", "/init", "")
	sendMsg(b, tr, "g", "group", "usr", "query", "查文档和会议", "")
	if s := tr.latest(); !strings.Contains(s, "/auth doc\n/auth meeting") || strings.Count(s, "/auth") != 2 || strings.Contains(s, "fixture-agent") {
		t.Fatal("expected a single notice listing both valid requests")
	}
	sendMsg(b, tr, "g", "group", "usr", "last", "/last", "")
	if s := tr.latest(); !strings.Contains(s, "查询完成") || strings.Contains(s, "/auth") || len(a.snapshotCalls()) != 1 {
		t.Fatal("recovery should contain the answer without any grant prompts")
	}
	b.grants.remember("other", map[string]*wecom.CLIAuthorization{"chat": doc})
	var verified *wecom.CLIAuthorization
	b.grants.verify = func(_ context.Context, _ string, g *wecom.CLIAuthorization) bool {
		verified = g
		return true
	}
	b.grants.display = func(ctx context.Context, _ []byte, ready chan<- bool) { ready <- true; <-ctx.Done() }
	sendMsg(b, tr, "admin1", "single", "admin1", "choose", "/auth", "")
	if verified != nil || !strings.Contains(tr.latest(), "/auth doc") || !strings.Contains(tr.latest(), "/auth meeting") || strings.Contains(tr.latest(), "chat") {
		t.Fatal("ambiguous grant must prompt for a service without opening a window")
	}
	sendMsg(b, tr, "admin1", "single", "admin1", "wrong", "/auth chat", "")
	if verified != nil || !strings.Contains(tr.latest(), "没有") {
		t.Fatal("selected grant from another bot")
	}
	sendMsg(b, tr, "admin1", "single", "admin1", "doc", "/auth doc", "")
	if verified != doc || !strings.Contains(tr.latest(), " doc ") || strings.Contains(tr.latest(), "fixture-agent") {
		t.Fatal("wrong service selected")
	}
	b.grants.mu.Lock()
	defer b.grants.mu.Unlock()
	if k, hint := b.grants.selectService("main", "", false); hint != "" || k.service != "meeting" || b.grants.pending[k].grant != meeting {
		t.Fatal("opening doc should not consume the pending meeting grant")
	}
}

func TestAuthLateTurnDoesNotReplaceNewerService(t *testing.T) {
	g := &grantState{}
	defer g.reset()
	denial := strings.Replace(authFixture, "contact", "doc", 1)
	older := wecom.ParseCLIAuthorization(denial)
	newer := wecom.ParseCLIAuthorization(denial)
	g.remember("main", map[string]*wecom.CLIAuthorization{"doc": newer})
	g.remember("main", map[string]*wecom.CLIAuthorization{"doc": older})
	key := grantKey{"main", "doc"}
	g.forget(key, older)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pending[key].grant != newer {
		t.Fatal("old result or its expiry discarded newer authorization")
	}
}

func TestAuthContactFallbackAndPendingToolRequireSelection(t *testing.T) {
	b, _, _ := newScenarioHarness(t, nil, authConfig)
	defer b.grants.reset()
	doc := wecom.ParseCLIAuthorization(strings.Replace(authFixture, "contact", "doc", 1))
	b.positions.lookup = func(context.Context, string, string, string) (string, error) {
		return "", wecom.ParseCLIAuthorization(authFixture)
	}
	b.positions.role(t.Context(), b.cfg, "reader")
	notice := b.grantNotice(b.cfg, "main", &agent.TurnResult{Grants: map[string]*wecom.CLIAuthorization{"doc": doc}})
	options := "/auth contact\n/auth doc"
	if !strings.Contains(notice, options) {
		t.Fatal("missing contact fallback in tool notice")
	}
	var verified, lookedUp bool
	b.grants.verify = func(context.Context, string, *wecom.CLIAuthorization) bool { verified = true; return false }
	b.positions.lookup = func(context.Context, string, string, string) (string, error) { lookedUp = true; return "", nil }
	msg := &wecom.IncomingMessage{BotName: "main", ChatType: "single", UserID: "admin1"}
	request := func(arg string) string { return b.handleAuthorization(t.Context(), msg, arg, true) }
	if s := request(""); !strings.Contains(s, options) || verified || lookedUp {
		t.Fatal("bare /auth must ask for a service without checking or opening any grant")
	}
	b.grants.remember("main", map[string]*wecom.CLIAuthorization{"contact": wecom.ParseCLIAuthorization(authFixture)})
	if s := request(""); strings.Count(s, "/auth contact") != 1 || verified || lookedUp {
		t.Fatal("contact service was offered more than once")
	}
	if s := request("contact"); !strings.Contains(s, "查询正常") || verified || !lookedUp {
		t.Fatal("explicit directory check did not clear fallback")
	}
	if s := request(""); !verified || !strings.Contains(s, "无法确认") {
		t.Fatal("unambiguous remaining tool was lost")
	}
}

func TestMemberSearchGrantIsScopedAndRecheckedBeforeContactQR(t *testing.T) {
	b, a, tr := newScenarioHarness(t, nil, func(c *config.Config) { c.Access.WeComCLI = "wecom-cli" })
	defer b.grants.reset()
	doc := wecom.ParseCLIAuthorization(strings.Replace(authFixture, "contact", "doc", 1))
	for _, bot := range []string{"main", "other"} {
		b.grants.remember(bot, map[string]*wecom.CLIAuthorization{"doc": doc})
	}
	lookups, verified := 0, 0
	b.grants.verify = func(context.Context, string, *wecom.CLIAuthorization) bool { verified++; return false }
	b.positions.lookup = func(context.Context, string, string, string) (string, error) { lookups++; return "", nil }
	b.positions.search = func(context.Context, string, string) ([]byte, error) {
		return nil, wecom.ParseCLIAuthorization(authFixture)
	}
	sendMsg(b, tr, "admin1", "single", "admin1", "find", "/member find Demo", "")
	msg := &wecom.IncomingMessage{BotName: "main", UserID: "admin1", ChatType: "single"}
	auth := func(arg string) string { return b.handleAuthorization(t.Context(), msg, arg, true) }
	if got := auth(""); !strings.Contains(got, "/auth contact\n/auth doc") || verified != 0 || lookups != 0 {
		t.Fatalf("pending search must not select document automatically: %q", got)
	}
	msg.BotName = "other"
	if got := auth(""); !strings.Contains(got, "无法确认") || verified != 1 {
		t.Fatalf("search grant leaked across bots: %q", got)
	}
	msg.BotName = "main"
	if got := auth("contact"); !strings.Contains(got, "查询正常") || lookups != 1 {
		t.Fatalf("must re-check current contact permission: %q", got)
	}
	if got := auth(""); !strings.Contains(got, "无法确认") || verified != 2 || len(a.snapshotCalls()) != 0 {
		t.Fatalf("resolved search still blocked the pending grant: %q", got)
	}
	sendMsg(b, tr, "admin1", "single", "admin1", "again", "/member find Demo", "")
	b.positions.search = func(context.Context, string, string) ([]byte, error) { return []byte(`{"users":[]}`), nil }
	sendMsg(b, tr, "admin1", "single", "admin1", "success", "/member find Demo", "")
	if got := auth(""); !strings.Contains(got, "无法确认") || verified != 3 {
		t.Fatalf("successful lookup left stale grant: %q", got)
	}
	b.noteSearchGrant(b.config(), msg.BotName, time.Now().Add(-time.Second))
	if got := auth(""); !strings.Contains(got, "无法确认") || verified != 4 {
		t.Fatalf("expired search grant still blocked tool selection: %q", got)
	}
}
