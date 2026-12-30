package bot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/workspace"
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

func TestNativeBareCredentialsWithoutGatewayMCP(t *testing.T) {
	t.Setenv("GARDEN_MCP_TOKEN", "fixture-lilac-session")
	t.Setenv("SAMPLE_PASSWORD", "fixture-orchid-pass")
	t.Setenv("SAMPLE_API_KEY", "fixture-sage-provider")
	t.Setenv("SAMPLE_TOKEN_URL", "visible-token-endpoint")
	cfg := config.DefaultConfig()
	cfg.GroupMode = "native-full"
	cfg.ReadOnlyMCP = nil
	cfg.Agents.Codex.Env = map[string]string{"test_access_key": "fixture-iris-access"}
	cfg.Agents.Claude.Env = map[string]string{"TEST_CLIENT_SECRET": "fixture-rose-client", "TEST_GROUP": "visible-garden"}
	b := &Bot{credentialFilter: credentialFilter(cfg, nil)}
	for _, raw := range []bool{true, false} {
		got := b.replyText("fixture-lilac-session fixture-orchid-pass fixture-sage-provider fixture-iris-access fixture-rose-client visible-token-endpoint visible-garden", raw)
		if strings.Contains(got, "fixture-") || strings.Count(got, "[REDACTED]") != 5 || !strings.HasSuffix(got, "visible-token-endpoint visible-garden") {
			t.Error("standalone secrets should be hidden without removing ordinary configuration values")
		}
	}
	if os.Getenv("GARDEN_MCP_TOKEN") != "fixture-lilac-session" || cfg.Agents.Codex.Env["test_access_key"] != "fixture-iris-access" {
		t.Error("redaction modified a tool's environment")
	}
}

type warmTestSession struct {
	key       string
	threadID  string
	fp        string
	alive     atomic.Bool
	closed    atomic.Bool
	closeOnce sync.Once
	closedCh  chan struct{}
	onTurn    func(ctx context.Context, s *warmTestSession) (*agent.TurnResult, error)
}

func (s *warmTestSession) SendTurn(ctx context.Context, _ agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
	if s.onTurn != nil {
		return s.onTurn(ctx, s)
	}
	return &agent.TurnResult{ThreadID: s.threadID, Answer: "ok:" + s.key}, nil
}

func (s *warmTestSession) Fingerprint() string { return s.fp }
func (s *warmTestSession) ThreadID() string    { return s.threadID }
func (s *warmTestSession) Alive() bool         { return s.alive.Load() }
func (s *warmTestSession) Close() error {
	s.alive.Store(false)
	s.closed.Store(true)
	s.closeOnce.Do(func() { close(s.closedCh) })
	return nil
}

type warmTestAdapter struct {
	name     string
	mu       sync.Mutex
	seq      int
	sessions map[string][]*warmTestSession
	onTurn   func(ctx context.Context, s *warmTestSession) (*agent.TurnResult, error)
}

func (a *warmTestAdapter) Name() string        { return a.name }
func (a *warmTestAdapter) DisplayName() string { return strings.ToUpper(a.name) }
func (a *warmTestAdapter) Capabilities() agent.Capabilities {
	return agent.Capabilities{
		NativeSystemPrompt:   true,
		PersistentSession:    true,
		SupportsWorkspaceMCP: true,
		SupportsScopedMCP:    true,
		SupportsTrustedGroup: true,
	}
}
func (a *warmTestAdapter) Check(_ context.Context) agent.CheckStatus {
	return agent.CheckStatus{Name: a.name, Available: true, Version: "test"}
}
func (a *warmTestAdapter) RunOneShot(_ context.Context, req agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
	return &agent.TurnResult{ThreadID: "oneshot-" + req.SessionKey, Answer: "oneshot:" + req.SessionKey}, nil
}
func (a *warmTestAdapter) SessionFingerprint(req agent.TurnRequest) string {
	return req.SessionKey + "|" + req.WorkDir
}
func (a *warmTestAdapter) OpenSession(_ context.Context, req agent.TurnRequest) (agent.PersistentSession, error) {
	a.mu.Lock()
	a.seq++
	tid := fmt.Sprintf("tid-%d", a.seq)
	s := &warmTestSession{
		key:      req.SessionKey,
		threadID: tid,
		fp:       a.SessionFingerprint(req),
		closedCh: make(chan struct{}),
		onTurn:   a.onTurn,
	}
	s.alive.Store(true)
	if a.sessions == nil {
		a.sessions = make(map[string][]*warmTestSession)
	}
	a.sessions[req.SessionKey] = append(a.sessions[req.SessionKey], s)
	a.mu.Unlock()
	return s, nil
}
func (a *warmTestAdapter) latestSession(key string) *warmTestSession {
	a.mu.Lock()
	defer a.mu.Unlock()
	list := a.sessions[key]
	if len(list) == 0 {
		return nil
	}
	return list[len(list)-1]
}
func (a *warmTestAdapter) sessionCount(key string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.sessions[key])
}

func TestPrivilegeChangeEvictsWarmGroupSessions(t *testing.T) {
	t.Run("member-role-change-evicts-group-warm-sessions", func(t *testing.T) {
		tmp := t.TempDir()
		cfg := config.DefaultConfig()
		cfg.DataDir = tmp
		cfg.ProjectRoot = tmp
		cfg.Admins = []string{"admin1"}
		cfg.GroupMode = "trusted"
		cfg.DefaultAgent = "claude"
		cfg.Bots = []config.BotConfig{{Name: "main", BotID: "b1", BotSecret: "s1", DefaultAgent: "claude"}}
		cfg.Concurrency.MaxGlobal = 4
		cfg.Concurrency.MaxPerGroup = 3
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
		sendMsg(b, tr, "g1", "group", "admin1", "init-g1", "/init", "")
		sendMsg(b, tr, "g2", "group", "admin1", "init-g2", "/init", "")

		// Warm up group sessions for alice across two groups and bob in g1.
		sendMsg(b, tr, "g1", "group", "alice", "a-g1-1", "排查问题1", "")
		sendMsg(b, tr, "g2", "group", "alice", "a-g2-1", "排查问题2", "")
		sendMsg(b, tr, "g1", "group", "bob", "b-g1-1", "排查问题3", "")

		sAliceG1 := adp.latestSession("g1:alice:claude")
		sAliceG2 := adp.latestSession("g2:alice:claude")
		sBobG1 := adp.latestSession("g1:bob:claude")
		if sAliceG1 == nil || sAliceG2 == nil || sBobG1 == nil {
			t.Fatalf("expected all three warm sessions to be opened")
		}
		if stats := eng.PoolStats(); stats.Current != 3 {
			t.Fatalf("expected 3 warm sessions before /member, got %+v", stats)
		}

		// Updating alice's role must evict all of alice's group warm sessions while preserving bob's.
		sendMsg(b, tr, "admin1", "single", "admin1", "bind-alice", "/member alice dev", "")
		if !strings.Contains(tr.latest(), "本地后备角色已更新") {
			t.Fatalf("unexpected /member reply: %q", tr.latest())
		}
		if !sAliceG1.closed.Load() || !sAliceG2.closed.Load() {
			t.Fatalf("expected alice warm group sessions to be evicted on /member, closed=(%v, %v)", sAliceG1.closed.Load(), sAliceG2.closed.Load())
		}
		if sBobG1.closed.Load() {
			t.Fatal("bob's warm group session should not be evicted when updating alice")
		}
		if stats := eng.PoolStats(); stats.Current != 1 {
			t.Fatalf("expected only bob's warm session to remain, got %+v", stats)
		}

		// Bob still hits his warm session; alice must open a brand-new warm session.
		sendMsg(b, tr, "g1", "group", "bob", "b-g1-2", "继续查", "")
		if adp.sessionCount("g1:bob:claude") != 1 || eng.PoolStats().Hits != 1 {
			t.Fatalf("expected bob to reuse warm session, opens=%d stats=%+v", adp.sessionCount("g1:bob:claude"), eng.PoolStats())
		}
		sendMsg(b, tr, "g1", "group", "alice", "a-g1-2", "重新查", "")
		if adp.sessionCount("g1:alice:claude") != 2 {
			t.Fatalf("expected alice to open a new warm session after role change, opens=%d", adp.sessionCount("g1:alice:claude"))
		}

		// Clearing alice's role also evicts her new group warm session.
		sAliceG1Next := adp.latestSession("g1:alice:claude")
		sendMsg(b, tr, "admin1", "single", "admin1", "clear-alice", "/member alice clear", "")
		if !sAliceG1Next.closed.Load() || sBobG1.closed.Load() {
			t.Fatalf("expected /member clear to evict only alice's group warm session")
		}
	})

	t.Run("reload-revoke-admin-evicts-group-warm-sessions", func(t *testing.T) {
		tmp := t.TempDir()
		dataDir := filepath.Join(tmp, "data")
		cfgPath := filepath.Join(tmp, "config.yaml")

		writeCfg := func(admins string) {
			t.Helper()
			body := fmt.Sprintf(`data_dir: %q
project_root: %q
admins: %s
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
`, filepath.ToSlash(dataDir), filepath.ToSlash(tmp), admins)
			if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		writeCfg(`["admin1", "admin2"]`)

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

		admin2InFlight := make(chan struct{})
		admin1InFlight := make(chan struct{})
		releaseAdmin1 := make(chan struct{})
		var a2Once, a1Once sync.Once

		adp := &warmTestAdapter{
			name: "claude",
			onTurn: func(ctx context.Context, s *warmTestSession) (*agent.TurnResult, error) {
				switch s.key {
				case "g2:admin2:claude":
					// Wait specifically for Close() (triggered by EvictUserAllChats) rather than ctx.Done()
					// to prove ReloadConfig actively evicts the revoked admin's group warm session.
					a2Once.Do(func() { close(admin2InFlight) })
					select {
					case <-s.closedCh:
						return nil, context.Canceled
					case <-time.After(5 * time.Second):
						return nil, errors.New("revoked admin group warm session was not evicted")
					}
				case "g1:admin1:claude":
					a1Once.Do(func() { close(admin1InFlight) })
					select {
					case <-releaseAdmin1:
						return &agent.TurnResult{ThreadID: s.threadID, Answer: "admin1-ok"}, nil
					case <-s.closedCh:
						return nil, context.Canceled
					case <-time.After(5 * time.Second):
						return nil, errors.New("admin1 turn timed out")
					}
				default:
					return &agent.TurnResult{ThreadID: s.threadID, Answer: "ok:" + s.key}, nil
				}
			},
		}
		eng.Register(adp)

		b, err := New(cfg, st, workspace.NewManager(cfg.DataDir, cfg.AdminDisplayName), eng)
		if err != nil {
			t.Fatal(err)
		}
		defer b.Stop()
		b.SetConfigPath(cfgPath)

		tr := &mockTransport{}
		sendMsg(b, tr, "g1", "group", "admin1", "r-init-g1", "/init", "")
		sendMsg(b, tr, "g2", "group", "admin1", "r-init-g2", "/init", "")

		// admin2 completes a turn in g1 (idle group warm session) and starts an active turn in g2.
		sendMsg(b, tr, "g1", "group", "admin2", "r-a2-g1", "查日志", "")
		sAdmin2Idle := adp.latestSession("g1:admin2:claude")
		if sAdmin2Idle == nil || sAdmin2Idle.closed.Load() {
			t.Fatal("expected idle group warm session for admin2 in g1")
		}

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			sendMsg(b, &mockTransport{}, "g2", "group", "admin2", "r-a2-g2", "长时间排查", "")
		}()
		go func() {
			defer wg.Done()
			sendMsg(b, &mockTransport{}, "g1", "group", "admin1", "r-a1-g1", "管理员排查", "")
		}()

		select {
		case <-admin2InFlight:
		case <-time.After(5 * time.Second):
			t.Fatal("admin2 in-flight turn in g2 did not start")
		}
		select {
		case <-admin1InFlight:
		case <-time.After(5 * time.Second):
			t.Fatal("admin1 in-flight turn in g1 did not start")
		}

		sAdmin2Active := adp.latestSession("g2:admin2:claude")
		sAdmin1Active := adp.latestSession("g1:admin1:claude")

		// Revoke admin2 via config reload.
		writeCfg(`["admin1"]`)
		if _, err := b.ReloadConfig(); err != nil {
			t.Fatalf("ReloadConfig failed: %v", err)
		}

		if !sAdmin2Idle.closed.Load() {
			t.Fatal("revoked admin2 idle group warm session in g1 was not closed")
		}
		if !sAdmin2Active.closed.Load() {
			t.Fatal("revoked admin2 active group warm session in g2 was not closed by EvictUserAllChats")
		}
		if sAdmin1Active.closed.Load() {
			t.Fatal("retained admin1 active warm session should not be force-closed during ReloadConfig")
		}

		close(releaseAdmin1)
		wg.Wait()
	})
}
