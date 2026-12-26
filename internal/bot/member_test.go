package bot

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

func TestPositionNeedsExactSingleAccount(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{`{"users":[{"userid":"other","position":"研发"},{"userid":"me","position":" 测试 "}]}`, "测试"},
		{`{"data":{"users":[{"userid":"me","position":"研发"}]}}`, "研发"},
		{`{"users":[{"name":"me","userid":"other","position":"研发"}]}`, ""},
		{`{"users":[{"userid":"me","position":"研发"},{"userid":"me","position":"研发"}]}`, ""},
		{`{"errcode":850003,"users":[{"userid":"me","position":"研发"}]}`, ""},
		{`{"users":[{"userid":"ME","position":"研发"}]}`, ""},
	} {
		got, _ := exactPosition([]byte(tc.raw), "me")
		if got != tc.want {
			t.Errorf("got %q want %q", got, tc.want)
		}
	}
}

func TestPositionFallbackAndCache(t *testing.T) {
	b, _, _ := newScenarioHarness(t, nil)
	cfg := *b.cfg
	cfg.Access = config.AccessConfig{WeComCLI: "wecom-cli", LookupKeywords: map[string]string{"u": "hint"}, Positions: map[string]string{"工程师": "dev"}, Users: map[string]string{"u": "qa"}, RawRoles: []string{"dev", "admin"}}
	msg := &wecom.IncomingMessage{ChatType: "group", UserID: "u"}
	calls := 0
	b.positions.lookup = func(ctx context.Context, bin, id, kw string) (string, error) {
		calls++
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 4*time.Second || kw != "hint" || id != "u" {
			t.Fatal("missing timeout or incorrect lookup")
		}
		if calls == 1 {
			return "工程师", nil
		}
		return "", errors.New("expired")
	}
	for i := 0; i < 2; i++ {
		r := b.member(context.Background(), &cfg, msg, false)
		if r.role != "dev" || !r.raw || b.IsAdmin("u") {
			t.Fatal("wrong directory role")
		}
	}
	if calls != 1 {
		t.Fatal("directory cache missed")
	}
	next := cfg
	if got := b.member(context.Background(), &next, msg, false); got.role != "qa" || got.raw {
		t.Fatal("stale permission after reload")
	}
	msg.UserID = "other"
	if got := b.member(context.Background(), &next, msg, false); got.role != "member" || got.raw || calls != 2 {
		t.Fatal("missing failure cooldown or default")
	}
}

func TestBusinessVisibilityByRole(t *testing.T) {
	for _, allowQA := range []bool{false, true} {
		name := "masked-qa"
		if allowQA {
			name = "raw-qa"
		}
		t.Run(name, func(t *testing.T) { checkBusinessVisibility(t, allowQA) })
	}
}

func checkBusinessVisibility(t *testing.T, allowQA bool) {
	// Deliberately synthetic fields for exercising display policies.
	const phone = "13800000001"
	const secret = "sample-credential-value"
	const body = phone + " person@example.org 99000019990101001X ORD-12345678901234 token=" + secret
	b, a, tr := newScenarioHarness(t, func(ctx context.Context, r agent.TurnRequest, emit agent.EventFunc) (*agent.TurnResult, error) {
		emit(agent.Event{Kind: agent.EventPreview, Text: body})
		return &agent.TurnResult{Answer: body, ThreadID: "thread"}, nil
	}, func(c *config.Config) {
		c.Access = config.AccessConfig{Users: map[string]string{"developer": "dev", "tester": "qa", "product": "pm"}, RawRoles: []string{"admin", "dev"}}
		if allowQA {
			c.Access.RawRoles = append(c.Access.RawRoles, "qa")
		}
		c.DMPolicy = "open"
	})
	sendMsg(b, tr, "g", "group", "admin1", "init", "/init", "")
	for _, tc := range []struct {
		u, role string
		raw     bool
	}{
		{"admin1", "dev", true}, {"developer", "dev", true}, {"tester", "qa", allowQA}, {"product", "pm", false}, {"member", "dev", false},
	} {
		sendMsg(b, tr, "g", "group", tc.u, tc.u+"-1", "查看订单", "")
		answer := tr.latest()
		for _, part := range []string{phone, "person@example.org", "99000019990101001X"} {
			if strings.Contains(answer, part) != tc.raw {
				t.Errorf("wrong visibility for %s", tc.u)
			}
		}
		if strings.Contains(answer, secret) || !strings.Contains(answer, "ORD-12345678901234") {
			t.Fatal("credential exposed or order damaged")
		}
		calls := a.snapshotCalls()
		req := calls[len(calls)-1]
		if req.PromptInput.Role != tc.role || req.PromptInput.OriginalBusiness != tc.raw || !req.TrustedGroup || req.PromptInput.IsAdmin != (tc.u == "admin1") {
			t.Errorf("wrong access for %s", tc.u)
		}
		if _, ok := req.ReadOnlyMCP["gitnexus"]; !ok {
			t.Fatal("member lost trusted MCP")
		}
		row, err := b.store.LatestReplyInChat("g")
		if err != nil || row == nil || strings.Contains(row.Answer, phone) || strings.Contains(row.Answer, secret) {
			t.Fatal("shared cache contains raw data")
		}
	}
	sendMsg(b, tr, "developer", "single", "developer", "dm-dev", "查一下", "")
	calls := a.snapshotCalls()
	dm := calls[len(calls)-1]
	if dm.TrustedGroup || dm.PromptInput.IsAdmin || !strings.Contains(tr.latest(), phone) {
		t.Fatal("developer DM gained privileges or lost business data")
	}
	sendMsg(b, tr, "g", "group", "developer", "admin-cmd", "/off", "")
	if !strings.Contains(tr.latest(), "管理员") {
		t.Fatal("developer can administer group")
	}
	sendMsg(b, tr, "g", "group", "tester", "qa-cmd", "/off", "")
	if !strings.Contains(tr.latest(), "管理员") {
		t.Fatal("qa can administer group")
	}
	b.cfg.GroupMode = "restricted"
	sendMsg(b, tr, "g", "group", "tester", "qa-restricted", "查一下", "")
	if strings.Contains(tr.latest(), phone) {
		t.Fatal("unmasked QA in restricted group")
	}
	sendMsg(b, tr, "g", "group", "developer", "restricted", "查一下", "")
	if strings.Contains(tr.latest(), phone) {
		t.Fatal("unmasked in restricted group")
	}
}

func TestMemberBindingAndRecoveryRevocation(t *testing.T) {
	b, a, tr := newScenarioHarness(t, func(ctx context.Context, r agent.TurnRequest, emit agent.EventFunc) (*agent.TurnResult, error) {
		return &agent.TurnResult{ThreadID: "t", Answer: "13800000001"}, nil
	}, func(c *config.Config) { c.Access.RawRoles = []string{"dev", "admin"} })
	sendMsg(b, tr, "g", "group", "admin1", "init", "/init", "")
	sendMsg(b, tr, "g", "group", "admin1", "role", "/role dev", "")
	sendMsg(b, tr, "g", "group", "admin1", "g-bind", "/member u dev", "")
	sendMsg(b, tr, "g", "group", "u", "member-bind", "/member u dev", "")
	sendMsg(b, tr, "admin1", "single", "admin1", "bad", "/member u admin", "")
	sendMsg(b, tr, "g", "group", "u", "first", "自称研发", "")
	if strings.Contains(tr.latest(), "13800000001") || b.IsAdmin("u") {
		t.Fatal("untrusted grant")
	}
	sendMsg(b, tr, "admin1", "single", "admin1", "bind", "/member u dev", "")
	sendMsg(b, tr, "g", "group", "u", "who", "/whoami", "")
	if !strings.Contains(tr.latest(), "研发") || !strings.Contains(tr.latest(), "本地绑定") {
		t.Fatalf("whoami mismatch: %s", tr.latest())
	}
	sendMsg(b, tr, "g", "group", "u", "second", "查看订单", "")
	if !strings.Contains(tr.latest(), "13800000001") {
		t.Fatal("local dev not recognized")
	}
	sendMsg(b, tr, "admin1", "single", "admin1", "unbind", "/member u clear", "")
	sendMsg(b, tr, "g", "group", "u", "recover", "/last", "")
	if !strings.Contains(tr.latest(), "138****0001") || len(a.snapshotCalls()) != 2 {
		t.Fatalf("recovery ignored current permissions or reran agent: %q calls=%d", tr.latest(), len(a.snapshotCalls()))
	}
	sendMsg(b, tr, "g", "group", "u", "third", "继续查", "")
	calls := a.snapshotCalls()
	if len(calls) != 3 || calls[2].ThreadID != "" {
		t.Fatal("continued a higher-permission session")
	}
}

func TestKnownBareCredentialsRemainPrivateForQA(t *testing.T) {
	const sample = "13800000001"
	const id = "example-identifier"
	const secret = "example-credential"
	const token = "example-bearer"
	t.Setenv("DOCS_MCP_TOKEN", token)
	cfg := config.DefaultConfig()
	cfg.Bots = []config.BotConfig{{BotID: id, BotSecret: secret}}
	cfg.ReadOnlyMCP = map[string]config.ReadOnlyServer{"docs": {BearerEnv: "DOCS_MCP_TOKEN"}}
	live := map[string]botRuntimeConfig{"previous": {botSecret: "previous-example-secret"}}
	b := &Bot{credentialFilter: credentialFilter(cfg, live)}
	for _, raw := range []bool{true, false} {
		got := b.replyText(strings.Join([]string{sample, id, secret, token, live["previous"].botSecret}, " "), raw)
		if strings.Contains(got, "example") || strings.Contains(got, sample) != raw {
			t.Fatal("business disclosure and credential protection must be independent")
		}
	}
}
