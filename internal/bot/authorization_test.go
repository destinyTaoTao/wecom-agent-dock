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
	if checks != 1 || !strings.Contains(tr.latest(), "未配置") {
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
		return &agent.TurnResult{Answer: authFixture, Grant: grant, GrantService: "doc"}, nil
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
	for _, s := range tr.replies {
		if strings.Contains(s, "fixture-agent") || strings.Contains(s, "authorizationList") {
			t.Fatal("grant in chat")
		}
	}
	row, err := b.store.LatestReplyInChat("g")
	if err != nil || row == nil || strings.Contains(row.Answer, "fixture-agent") {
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
	b, _, tr := newScenarioHarness(t, nil, authConfig)
	defer b.grants.reset()
	doc := wecom.ParseCLIAuthorization(strings.Replace(authFixture, "contact", "doc", 1))
	meeting := wecom.ParseCLIAuthorization(strings.Replace(authFixture, "contact", "meeting", 1))
	b.grants.remember("main", "doc", doc)
	b.grants.remember("main", "meeting", meeting)
	b.grants.remember("other", "chat", doc)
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
}
