package bot

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
	_ "modernc.org/sqlite"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

// 只构造用于脱敏测试的 PEM 边界，正文使用占位字符。
const (
	fixturePEMStart  = "-----BEGIN "
	fixtureRSAHeader = fixturePEMStart + "RSA PRIVATE KEY-----"
)

func TestRoutingContinuation(t *testing.T) {
	b, a, tr := fixture(t)
	b.cfg.ReadOnlyMCP = map[string]config.ReadOnlyServer{"toolbox-sit6": {URL: "https://example.invalid", Tools: []string{"activity-list-tables"}, Scopes: []string{"sit6"}}}
	b.cfg.GroupMode = "trusted"
	b.cfg.ReadOnlyMCP["toolbox-sit3"] = config.ReadOnlyServer{Scopes: []string{"sit3"}, Tools: []string{"activity-list-tables"}}
	b.cfg.ReadOnlySkills = map[string]string{"demo-data-query": "数据查询"}
	b.cfg.ReadOnlySkillTriggers = map[string][]string{"demo-data-query": {"sit+哪些表"}}
	dir := filepath.Join(b.cfg.DataDir, "skills", "demo-data-query")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("read-only query"), 0600); err != nil {
		t.Fatal(err)
	}
	dispatch(b, tr, "1", "owner", "/init")
	dispatch(b, tr, "2", "member", "查 SIT6 有哪些表")
	dispatch(b, tr, "3", "member", "/continue")
	if len(a.calls) != 2 {
		t.Fatal("unexpected calls")
	}
	x, y := a.calls[0], a.calls[1]
	cl := agent.NewClaudeAdapter(config.ClaudeConfig{})
	t.Logf("mcp: %d -> %d, resumed=%t, fingerprint_equal=%t", len(x.ReadOnlyMCP), len(y.ReadOnlyMCP), y.ThreadID != "", cl.SessionFingerprint(x) == cl.SessionFingerprint(y))
	if y.ThreadID == "" || x.PromptInput.CurrentSkill == "" || x.PromptInput.CurrentSkill != y.PromptInput.CurrentSkill || cl.SessionFingerprint(x) != cl.SessionFingerprint(y) {
		t.Error("continuation changed route")
	}
	// In group_mode=trusted, all authorized group members receive TrustedGroup=true.
	if !x.TrustedGroup || !y.TrustedGroup {
		t.Error("authorized member in trusted group missing TrustedGroup")
	}
	dispatch(b, tr, "4", "member", "再查一下具体数据")
	dispatch(b, tr, "5", "member", "切到 SIT3 查")
	dispatch(b, tr, "6", "owner", "查询")
	if len(a.calls) != 5 || len(a.calls[2].ReadOnlyMCP) != 1 || len(a.calls[3].ReadOnlyMCP) != 1 || a.calls[3].ReadOnlyMCP["toolbox-sit3"].Tools == nil || len(a.calls[4].ReadOnlyMCP) != 0 || !a.calls[4].TrustedGroup {
		t.Error("wrong follow-up/switch or user isolation")
	}
	if len(x.ReadOnlyMCP) != 1 || len(y.ReadOnlyMCP) != 1 {
		t.Error("missing environment after continuation")
	}
}

func TestRoutingDoc(t *testing.T) {
	b, _, tr := fixture(t)
	dispatch(b, tr, "1", "owner", "/init")
	f := []wecom.MediaAttachment{}
	for _, x := range []string{"one", "two", "three"} {
		f = append(f, wecom.MediaAttachment{Kind: "file", FileName: "test.md", Data: []byte(x)})
	}

	saved, e := b.ws.SaveDocs("g", "", nil, f)
	if e != nil {
		t.Fatal(e)
	}
	rows, e := b.ws.ListDocs("g")
	if e != nil {
		t.Fatal(e)
	}
	for i, n := range saved {
		data, err := os.ReadFile(filepath.Join(b.ws.GroupDir("g"), "docs", n))
		if err != nil || string(data) != string(f[i].Data) {
			t.Error("document content changed", i)
		}
	}
	if len(rows) != 3 {
		t.Error("document overwrite")
	}
}

func TestRoutingReset(t *testing.T) {
	b, a, tr := fixture(t)
	dispatch(b, tr, "1", "owner", "/init")
	dispatch(b, tr, "2", "member", "查询")
	if err := b.store.SaveRecovery("g", "member", "codex", store.Recovery{Answer: "old", Pending: true, Scope: "access"}); err != nil {
		t.Fatal(err)
	}
	dispatch(b, tr, "3", "member", "/新问题 继续")
	if rec, err := b.store.Recovery("g", "member", "codex"); err != nil || rec.Answer == "old" {
		t.Fatal("stale recovery survived reset")
	}
	if len(a.calls) != 2 || a.calls[1].ThreadID != "" || a.calls[1].NoReplay {
		t.Error("reset continued prior thread")
	}
}

func TestRoutingDM(t *testing.T) {
	b, a, tr := fixture(t)
	b.cfg.GroupMode = "trusted"
	b.cfg.DMPolicy = "allowlist"
	b.cfg.AllowedDMUsers = []string{"member"}
	b.HandleMessage(context.Background(), tr, &wecom.IncomingMessage{ChatID: "dm", ChatType: "single", UserID: "member", MsgID: "dm-1", Text: "hello", ReplyCtx: wecom.ReplyContext{ReqID: "a", ChatID: "dm"}})
	if len(a.calls) != 1 {
		t.Fatal("not dispatched")
	}
	if a.calls[0].TrustedGroup {
		t.Error("ordinary DM was marked trusted group")
	}
	if r := a.calls[0]; r.WorkDir != r.GroupDir || len(r.ExtraDirs) != 0 || r.PromptInput.ProjectRoot != "" || len(r.PromptInput.ProjectNames) != 0 {
		t.Error("ordinary DM inherited unbound group project discovery")
	}
}

func TestRouteDoesNotRestoreRemovedAccess(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ReadOnlyMCP = map[string]config.ReadOnlyServer{
		"sit6": {Scopes: []string{"sit6"}}, "sit3": {Scopes: []string{"sit3"}}, "general": {},
	}
	prev := turnRoute{Servers: []string{"sit6", "removed"}, Skill: "disabled"}
	for _, tc := range []struct{ text, expect string }{
		{"继续", "sit6"}, {"订单表呢？", "sit6"}, {"查一下用户表", "sit6"}, {"切到 SIT3", "sit3"}, {"再查 SIT6", "sit6"},
	} {
		got, name := selectRoute(cfg, "SIT3", tc.text, prev, "", false)
		if _, ok := got[tc.expect]; !ok || len(got) != 2 || name != "" {
			t.Fatal("wrong selection", tc.text)
		}
	}
}

func TestEnvCommandAndAdminDMMCPAndReload(t *testing.T) {
	b, a, tr := fixture(t)
	b.cfg.GroupMode = "trusted"
	b.cfg.ReadOnlyMCP = map[string]config.ReadOnlyServer{
		"toolbox-sit3": {URL: "http://127.0.0.1:19083/mcp", Scopes: []string{"sit3"}, Tools: []string{"activity-list-tables"}},
		"toolbox-sit6": {URL: "http://127.0.0.1:19085/mcp", Scopes: []string{"sit6", "dev"}, Tools: []string{"activity-list-tables"}},
		"gitnexus":     {URL: "http://127.0.0.1:4173/api/mcp", Tools: []string{"query"}},
	}
	dispatch(b, tr, "1", "owner", "/init")
	dispatch(b, tr, "2", "owner", "/env sit6")
	dispatch(b, tr, "3", "member", "帮我查下订单表")
	if len(a.calls) != 1 {
		t.Fatalf("expected 1 turn call, got %d", len(a.calls))
	}
	if _, ok := a.calls[0].ReadOnlyMCP["toolbox-sit6"]; !ok {
		t.Fatalf("expected default env sit6 to mount toolbox-sit6, got %+v", a.calls[0].ReadOnlyMCP)
	}
	if _, ok := a.calls[0].ReadOnlyMCP["toolbox-sit3"]; ok {
		t.Fatalf("did not expect toolbox-sit3 when default env is sit6")
	}

	// Admin DM defaults to native host MCP without auto-injecting read_only_mcp.
	b.HandleMessage(context.Background(), tr, &wecom.IncomingMessage{
		ChatID: "dm-owner", ChatType: "single", UserID: "owner", MsgID: "dm-owner-1", Text: "帮我查下表",
		ReplyCtx: wecom.ReplyContext{ReqID: "dm1", ChatID: "dm-owner"},
	})
	if len(a.calls) != 2 || len(a.calls[1].ReadOnlyMCP) != 0 {
		t.Fatalf("expected admin DM not to auto-inject ReadOnlyMCP by default, got %+v", a.calls)
	}

	// Verify /reload updates config atomically without dropping the bot.
	cfgFile := filepath.Join(t.TempDir(), "config.yaml")
	yamlBody := `
data_dir: "` + filepath.ToSlash(b.cfg.DataDir) + `"
group_mode: "trusted"
default_agent: "claude"
admins: ["owner"]
bots:
  - name: "b"
    bot_id: "id-1"
    bot_secret: "sec-1"
    default_agent: "claude"
agents:
  claude:
    model: "deepseek-v4.1-flash[1m]"
    effort: "max"
  codex:
    model: "gpt-6.2-sol"
    effort: "medium"
`
	if err := os.WriteFile(cfgFile, []byte(yamlBody), 0600); err != nil {
		t.Fatal(err)
	}
	b.SetConfigPath(cfgFile)
	reply, err := b.ReloadConfig()
	if err != nil {
		t.Fatalf("ReloadConfig failed: %v", err)
	}
	if !strings.Contains(reply, "deepseek-v4.1-flash[1m]") || !strings.Contains(reply, "gpt-6.2-sol") {
		t.Fatalf("unexpected reload summary: %s", reply)
	}
	if b.config().Agents.Codex.Model != "gpt-6.2-sol" || b.config().Agents.Claude.Effort != "max" {
		t.Fatalf("config not updated after reload: %+v", b.config().Agents)
	}
}

func TestTrustedGroupDropEnvVarsCoversUnselectedAndZeroMCP(t *testing.T) {
	b, a, tr := fixture(t)
	b.cfg.GroupMode = "trusted"
	b.cfg.ReadOnlyMCP = map[string]config.ReadOnlyServer{
		"sit3srv": {URL: "http://127.0.0.1:19083/mcp", Scopes: []string{"sit3"}, Tools: []string{"t1"}, BearerEnv: "SIT3SRV_MCP_TOKEN"},
		"sit6srv": {URL: "http://127.0.0.1:19085/mcp", Scopes: []string{"sit6"}, Tools: []string{"t1"}, BearerEnv: "SIT6SRV_API_TOKEN"},
	}
	dispatch(b, tr, "p101-init", "owner", "/init")
	// Turn 1: zero MCP selected (neither sit3 nor sit6 mentioned).
	dispatch(b, tr, "p101-q1", "member", "帮我看下代码结构")
	// Turn 2: only sit6 selected; sit3 unselected.
	dispatch(b, tr, "p101-q2", "member", "查一下 SIT6 的表")
	// Turn 3: admin DM must NOT drop MCP bearer env vars.
	b.HandleMessage(context.Background(), tr, &wecom.IncomingMessage{
		ChatID: "dm-owner", ChatType: "single", UserID: "owner", MsgID: "p101-dm", Text: "查一下表",
		ReplyCtx: wecom.ReplyContext{ReqID: "p101-dm", ChatID: "dm-owner"},
	})
	if len(a.calls) != 3 {
		t.Fatalf("expected 3 calls, got %d", len(a.calls))
	}
	for i, label := range []string{"zero-MCP group turn", "sit6-only group turn"} {
		joined := strings.Join(a.calls[i].DropEnvVars, ",")
		if !strings.Contains(joined, "SIT3SRV_MCP_TOKEN") || !strings.Contains(joined, "SIT6SRV_API_TOKEN") {
			t.Fatalf("%s missing configured MCP bearer drop vars: %v", label, a.calls[i].DropEnvVars)
		}
	}
	if len(a.calls[0].ReadOnlyMCP) != 0 {
		t.Fatalf("expected zero mounted MCP on turn 1, got %+v", a.calls[0].ReadOnlyMCP)
	}
	if len(a.calls[1].ReadOnlyMCP) != 1 || a.calls[1].ReadOnlyMCP["sit6srv"].Tools == nil {
		t.Fatalf("expected only sit6srv mounted on turn 2, got %+v", a.calls[1].ReadOnlyMCP)
	}
	if len(a.calls[2].DropEnvVars) != 0 {
		t.Fatalf("admin DM should not drop MCP bearer vars, got %v", a.calls[2].DropEnvVars)
	}
}

func TestReloadRevokesConfigAdminPreservesPairedAdminAndCancelsQueuedDM(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	var seenUsers []string

	b, adp, tr := newScenarioHarness(t, func(ctx context.Context, req agent.TurnRequest, _ agent.EventFunc) (*agent.TurnResult, error) {
		mu.Lock()
		seenUsers = append(seenUsers, req.SessionKey)
		mu.Unlock()
		if req.PromptInput.Question == "hold-slot" {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return &agent.TurnResult{ThreadID: "t-" + req.SessionKey, Answer: "ok"}, nil
	}, func(c *config.Config) {
		c.Admins = []string{"admin1"}
		c.DMPolicy = "admin_only"
		c.GroupMode = "trusted"
		c.Concurrency.MaxGlobal = 1
		c.Concurrency.MaxPerGroup = 1
		c.Bots = []config.BotConfig{{Name: "main", BotID: "b1", BotSecret: "s1", DefaultAgent: "claude"}}
	})

	// Seed an independent paired admin directly in SQLite kv_state.
	if err := b.store.SetKV("paired_admins", `["paired1"]`); err != nil {
		t.Fatal(err)
	}
	// Reload once with admin1 still present so paired1 is loaded into runtime too.
	cfgFile := filepath.Join(t.TempDir(), "config.yaml")
	writeCfg := func(adminsYAML string) {
		body := "data_dir: \"" + filepath.ToSlash(b.cfg.DataDir) + "\"\n" +
			"project_root: \"" + filepath.ToSlash(b.cfg.ProjectRoot) + "\"\n" +
			"dm_policy: \"admin_only\"\n" +
			"group_mode: \"trusted\"\n" +
			"default_agent: \"claude\"\n" +
			"concurrency:\n  max_global: 1\n  max_per_group: 1\n" +
			"admins: " + adminsYAML + "\n" +
			"bots:\n  - name: \"main\"\n    bot_id: \"b1\"\n    bot_secret: \"s1\"\n    default_agent: \"claude\"\n"
		if err := os.WriteFile(cfgFile, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeCfg(`["admin1"]`)
	b.SetConfigPath(cfgFile)
	if _, err := b.ReloadConfig(); err != nil {
		t.Fatalf("initial reload failed: %v", err)
	}
	if !b.IsAdmin("admin1") || !b.IsAdmin("paired1") {
		t.Fatalf("expected admin1 and paired1 to be admins before revocation")
	}

	// Init group so a member can hold the single global slot while admin1 queues a DM.
	sendMsg(b, tr, "g-rel", "group", "admin1", "rel-init", "/init", "")

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		sendMsg(b, tr, "g-rel", "group", "member1", "rel-hold", "hold-slot", "")
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("holder turn did not start")
	}

	// Queue an admin1 DM while the single slot is held by member1.
	dmDone := make(chan struct{})
	go func() {
		defer close(dmDone)
		sendMsg(b, tr, "admin1", "single", "admin1", "rel-dm-queued", "高权限私聊请求", "")
	}()
	deadline := time.Now().Add(2 * time.Second)
	for b.sched.Stats("").QueuedGlobal < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if b.sched.Stats("").QueuedGlobal < 1 {
		close(release)
		t.Fatal("admin1 DM was not queued")
	}

	// Revoke admin1, add admin2 via reload; paired1 must remain admin.
	writeCfg(`["admin2"]`)
	if _, err := b.ReloadConfig(); err != nil {
		close(release)
		t.Fatalf("revocation reload failed: %v", err)
	}
	if b.IsAdmin("admin1") {
		close(release)
		t.Fatal("P1-02 reproduced: revoked config admin1 remained admin after ReloadConfig")
	}
	if !b.IsAdmin("admin2") || !b.IsAdmin("paired1") {
		close(release)
		t.Fatalf("expected admin2 and paired1 to be admins after reload (admin2=%v paired1=%v)", b.IsAdmin("admin2"), b.IsAdmin("paired1"))
	}

	close(release)
	wg.Wait()
	<-dmDone

	// The queued DM from revoked admin1 must NOT have invoked the agent.
	for _, c := range adp.snapshotCalls() {
		if c.PromptInput.Question == "高权限私聊请求" {
			t.Fatal("P1-02 reproduced: queued DM from revoked admin1 still invoked agent")
		}
	}

	// Invalid config reload must fail and keep admin2 + paired1 intact.
	if err := os.WriteFile(cfgFile, []byte("bots: []\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ReloadConfig(); err == nil {
		t.Fatal("expected invalid config reload to fail")
	}
	if !b.IsAdmin("admin2") || !b.IsAdmin("paired1") || b.IsAdmin("admin1") {
		t.Fatal("invalid reload corrupted admin state")
	}

	// Still-authorized trusted ordinary member can continue using the group normally.
	sendMsg(b, tr, "g-rel", "group", "member1", "rel-member-ok", "正常群排查", "")
	calls := adp.snapshotCalls()
	last := calls[len(calls)-1]
	if last.PromptInput.Question != "正常群排查" || !last.TrustedGroup {
		t.Fatalf("trusted member broken after reload: %+v", last)
	}
}

func TestReloadBotAllowlistRenameDeleteAndUnknownConnection(t *testing.T) {
	b, adp, tr := newScenarioHarness(t, nil, func(c *config.Config) {
		c.Admins = []string{"admin1"}
		c.GroupMode = "trusted"
		c.Bots = []config.BotConfig{{
			Name:         "main",
			BotID:        "b1",
			BotSecret:    "s1",
			DefaultAgent: "claude",
			AllowFrom:    []string{"admin1", "member"},
		}}
	})
	sendMsg(b, tr, "g-bot", "group", "admin1", "rb-init", "/init", "")
	if !strings.Contains(tr.latest(), "初始化完成") {
		t.Fatal("allowed admin should be able to initialize the group")
	}

	if !b.allowBotUser("main", "member") || b.allowBotUser("main", "other") {
		t.Fatal("initial allow_from check failed")
	}
	if b.allowBotUser("unknown-conn", "other") {
		t.Fatal("P1-02 reproduced: unknown bot connection name was allowed")
	}

	cfgFile := filepath.Join(t.TempDir(), "config.yaml")
	writeBotCfg := func(botsYAML string) {
		body := "data_dir: \"" + filepath.ToSlash(b.cfg.DataDir) + "\"\n" +
			"project_root: \"" + filepath.ToSlash(b.cfg.ProjectRoot) + "\"\n" +
			"group_mode: \"trusted\"\n" +
			"default_agent: \"claude\"\n" +
			"admins: [\"admin1\"]\n" +
			"bots:\n" + botsYAML
		if err := os.WriteFile(cfgFile, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	b.SetConfigPath(cfgFile)

	// 1. Same connection name & bot_id: updated allow_from takes effect immediately.
	writeBotCfg("  - name: \"main\"\n    bot_id: \"b1\"\n    bot_secret: \"s1\"\n    default_agent: \"claude\"\n    allow_from: [\"member2\"]\n")
	if _, err := b.ReloadConfig(); err != nil {
		t.Fatalf("allowlist update reload failed: %v", err)
	}
	if b.allowBotUser("main", "admin1") || b.allowBotUser("main", "member") || !b.allowBotUser("main", "member2") {
		t.Fatal("updated allow_from did not apply to matching live connection")
	}

	// 2. Rename bot to "renamed": live connection still reports name "main" and MUST keep its allow_from restriction.
	writeBotCfg("  - name: \"renamed\"\n    bot_id: \"b1\"\n    bot_secret: \"s1\"\n    default_agent: \"claude\"\n    allow_from: [\"member2\"]\n")
	summary, err := b.ReloadConfig()
	if err != nil {
		t.Fatalf("rename reload failed: %v", err)
	}
	if b.allowBotUser("main", "other") {
		t.Fatal("P1-02 reproduced: renamed bot widened access for still-running connection 'main'")
	}
	if !b.allowBotUser("main", "member2") {
		t.Fatal("still-running connection 'main' lost its existing allowed user after rename")
	}
	if !strings.Contains(summary, "重启") {
		t.Fatalf("expected restart hint when bot list/name changes, got %q", summary)
	}
	// Verify inbound message from "other" on live connection "main" is blocked without calling agent.
	sendMsg(b, tr, "g-bot", "group", "other", "rb-other-blocked", "查一下", "")
	if len(adp.snapshotCalls()) != 0 {
		t.Fatalf("unauthorized user 'other' invoked agent on renamed bot connection: %d calls", len(adp.snapshotCalls()))
	}

	// 3. Delete "main" and keep another bot "secondary": live connection "main" still keeps its restriction.
	writeBotCfg("  - name: \"secondary\"\n    bot_id: \"b2\"\n    bot_secret: \"s2\"\n    default_agent: \"claude\"\n")
	if _, err := b.ReloadConfig(); err != nil {
		t.Fatalf("delete bot reload failed: %v", err)
	}
	if b.allowBotUser("main", "other") {
		t.Fatal("P1-02 reproduced: deleted bot widened access for still-running connection 'main'")
	}

	// 4. Invalid config reload preserves existing allow_from.
	if err := os.WriteFile(cfgFile, []byte("invalid: [yaml"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ReloadConfig(); err == nil {
		t.Fatal("expected invalid yaml reload error")
	}
	if b.allowBotUser("main", "other") || !b.allowBotUser("main", "member2") {
		t.Fatal("invalid reload corrupted bot allowlist")
	}
}

func TestDefaultEnvSwitchOverridesStaleContextAndAlignsPrompt(t *testing.T) {
	b, adp, tr := newScenarioHarness(t, nil)

	// 1. /init SIT3 writes SIT3 into CONTEXT.md and DefaultEnv, then admin switches to /env sit6.
	sendMsg(b, tr, "g-env", "group", "admin1", "env-1", "/init SIT3 活动联调群", "")
	sendMsg(b, tr, "g-env", "group", "admin1", "env-2", "/env sit6", "")

	g, err := b.store.GetGroup("g-env")
	if err != nil || g == nil || g.DefaultEnv != "sit6" {
		t.Fatalf("expected DefaultEnv=sit6, got %+v err=%v", g, err)
	}

	// 2. Ordinary member asks without naming an env: must mount ONLY toolbox-sit6 + unscoped gitnexus,
	//    and UserPrompt must explicitly tell the model SIT6 takes precedence over stale CONTEXT.md.
	sendMsg(b, tr, "g-env", "group", "alice", "env-3", "查一下订单表", "")
	calls := adp.snapshotCalls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 call, got %d", len(calls))
	}
	c1 := calls[0]
	if _, ok := c1.ReadOnlyMCP["toolbox-sit6"]; !ok {
		t.Fatalf("expected toolbox-sit6 mounted, got %+v", c1.ReadOnlyMCP)
	}
	if _, ok := c1.ReadOnlyMCP["toolbox-sit3"]; ok {
		t.Fatalf("P2-02 reproduced: stale SIT3 from CONTEXT.md still mounted alongside SIT6: %+v", c1.ReadOnlyMCP)
	}
	if _, ok := c1.ReadOnlyMCP["gitnexus"]; !ok {
		t.Fatalf("expected unscoped gitnexus preserved, got %+v", c1.ReadOnlyMCP)
	}
	if !strings.Contains(c1.UserPrompt, "SIT6") || !strings.Contains(c1.UserPrompt, "gitnexus") {
		t.Fatalf("UserPrompt lacks active SIT6 / mounted gitnexus instruction:\n%s", c1.UserPrompt)
	}

	// 3. Explicit override in question: ask SIT3 while group default is SIT6.
	sendMsg(b, tr, "g-env", "group", "alice", "env-4", "查一下 SIT3 的订单表", "")
	calls = adp.snapshotCalls()
	c2 := calls[1]
	if _, ok := c2.ReadOnlyMCP["toolbox-sit3"]; !ok || len(c2.ReadOnlyMCP) != 2 {
		t.Fatalf("explicit SIT3 override failed, got %+v", c2.ReadOnlyMCP)
	}
	if !strings.Contains(c2.UserPrompt, "SIT3") {
		t.Fatalf("resumed explicit SIT3 turn missing SIT3 env note in prompt:\n%s", c2.UserPrompt)
	}

	// 4. Follow-up without mentioning env stays sticky to SIT3 thread.
	sendMsg(b, tr, "g-env", "group", "alice", "env-5", "再查一下这个表的状态字段", "")
	calls = adp.snapshotCalls()
	c3 := calls[2]
	if _, ok := c3.ReadOnlyMCP["toolbox-sit3"]; !ok || len(c3.ReadOnlyMCP) != 2 {
		t.Fatalf("sticky SIT3 follow-up lost route, got %+v", c3.ReadOnlyMCP)
	}
	if !strings.Contains(c3.UserPrompt, "SIT3") {
		t.Fatalf("sticky SIT3 follow-up missing active env prompt:\n%s", c3.UserPrompt)
	}

	// 5. Explicit cross-env comparison mounts both SIT3 and SIT6 plus unscoped gitnexus.
	sendMsg(b, tr, "g-env", "group", "alice", "env-6", "对比一下 SIT3 和 SIT6 的活动表差异", "")
	calls = adp.snapshotCalls()
	c4 := calls[3]
	if _, ok := c4.ReadOnlyMCP["toolbox-sit3"]; !ok {
		t.Fatalf("comparison missing toolbox-sit3: %+v", c4.ReadOnlyMCP)
	}
	if _, ok := c4.ReadOnlyMCP["toolbox-sit6"]; !ok {
		t.Fatalf("comparison missing toolbox-sit6: %+v", c4.ReadOnlyMCP)
	}
	if _, ok := c4.ReadOnlyMCP["gitnexus"]; !ok {
		t.Fatalf("comparison missing unscoped gitnexus: %+v", c4.ReadOnlyMCP)
	}

	// 6. Unconfigured default env (sit2): must NOT silently fall back to stale SIT3 in CONTEXT.md.
	sendMsg(b, tr, "g-env", "group", "admin1", "env-7", "/env sit2", "")
	sendMsg(b, tr, "g-env", "group", "alice", "env-8", "查一下订单表", "")
	calls = adp.snapshotCalls()
	c5 := calls[4]
	if _, ok := c5.ReadOnlyMCP["toolbox-sit3"]; ok {
		t.Fatalf("unconfigured DefaultEnv=sit2 silently fell back to stale SIT3: %+v", c5.ReadOnlyMCP)
	}
	if _, ok := c5.ReadOnlyMCP["toolbox-sit6"]; ok {
		t.Fatalf("unconfigured DefaultEnv=sit2 leaked previous thread SIT6: %+v", c5.ReadOnlyMCP)
	}
	if _, ok := c5.ReadOnlyMCP["gitnexus"]; !ok || len(c5.ReadOnlyMCP) != 1 {
		t.Fatalf("unconfigured DefaultEnv=sit2 should mount only unscoped gitnexus, got %+v", c5.ReadOnlyMCP)
	}
	if !strings.Contains(c5.UserPrompt, "SIT2") {
		t.Fatalf("unconfigured DefaultEnv=sit2 prompt missing SIT2 gap notice:\n%s", c5.UserPrompt)
	}

	// 7. /env clear restores fallback to CONTEXT.md (SIT3).
	sendMsg(b, tr, "g-env", "group", "admin1", "env-9", "/env clear", "")
	sendMsg(b, tr, "g-env", "group", "alice", "env-10", "查一下订单表", "")
	calls = adp.snapshotCalls()
	c6 := calls[5]
	if _, ok := c6.ReadOnlyMCP["toolbox-sit3"]; !ok || len(c6.ReadOnlyMCP) != 2 {
		t.Fatalf("/env clear did not restore CONTEXT.md SIT3 fallback, got %+v", c6.ReadOnlyMCP)
	}
	// CONTEXT.md itself must remain preserved (not rewritten/destroyed).
	if !strings.Contains(b.ws.ReadContext("g-env"), "活动联调群") {
		t.Fatalf("CONTEXT.md was unexpectedly overwritten: %q", b.ws.ReadContext("g-env"))
	}
}

// P1-01: Historical MCP bearer env var names must remain dropped across
// server deletion, bearer env renaming, consecutive reloads, zero-MCP turns,
// and failed reloads without breaking new server proxy auth or admin DM passthrough.
func TestReloadRetainsDroppedMCPBearerVarsAcrossCycles(t *testing.T) {
	const (
		tokV1 = "REVIEWONLY_MCP_TOKEN"
		tokV2 = "REVIEWONLY_API_TOKEN"
		tokV3 = "NEWLIVE_MCP_TOKEN"
	)
	t.Setenv(tokV1, "val-v1")
	t.Setenv(tokV2, "val-v2")
	t.Setenv(tokV3, "val-v3")

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"ping"}]}}`))
	}))
	defer up.Close()

	b, adp, tr := newScenarioHarness(t, nil, func(c *config.Config) {
		c.DMPolicy = "open"
		c.ReadOnlyMCP = map[string]config.ReadOnlyServer{
			"reviewonly": {URL: "http://127.0.0.1:1/mcp", Tools: []string{"query"}, BearerEnv: tokV1},
		}
	})
	cfgFile := filepath.Join(t.TempDir(), "reload.yaml")
	writeReload := func(mcp map[string]config.ReadOnlyServer) {
		next := *b.config()
		next.ReadOnlyMCP = mcp
		raw, err := yaml.Marshal(next)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgFile, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	b.SetConfigPath(cfgFile)

	sendMsg(b, tr, "g-r", "group", "admin1", "rr-0", "/init", "")
	// Turn 1: initial server configured with tokV1.
	sendMsg(b, tr, "g-r", "group", "u1", "rr-1", "说明一下代码", "")

	// Reload 1: rename bearer env from tokV1 -> tokV2.
	writeReload(map[string]config.ReadOnlyServer{
		"reviewonly": {URL: "http://127.0.0.1:1/mcp", Tools: []string{"query"}, BearerEnv: tokV2},
	})
	if _, err := b.ReloadConfig(); err != nil {
		t.Fatalf("reload 1 failed: %v", err)
	}
	sendMsg(b, tr, "g-r", "group", "u1", "rr-2", "继续说明", "")

	// Reload 2: remove all MCP servers (zero mounted).
	writeReload(nil)
	if _, err := b.ReloadConfig(); err != nil {
		t.Fatalf("reload 2 failed: %v", err)
	}
	sendMsg(b, tr, "g-r", "group", "u1", "rr-3", "零挂载继续说明", "")

	// Failed reload (invalid YAML and validation error) must NOT alter effective policy.
	if err := os.WriteFile(cfgFile, []byte("bots: [invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ReloadConfig(); err == nil {
		t.Fatal("expected invalid YAML reload error")
	}
	if err := os.WriteFile(cfgFile, []byte("bots: []\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ReloadConfig(); err == nil {
		t.Fatal("expected validation reload error")
	}

	// Reload 3: add new live server with tokV3.
	writeReload(map[string]config.ReadOnlyServer{
		"newlive": {URL: up.URL, Tools: []string{"ping"}, BearerEnv: tokV3},
	})
	if _, err := b.ReloadConfig(); err != nil {
		t.Fatalf("reload 3 failed: %v", err)
	}
	sendMsg(b, tr, "g-r", "group", "u1", "rr-4", "查一下新服务", "")

	// Ordinary DM remains isolated (non-trusted) and still drops all historical bearer env vars.
	sendMsg(b, tr, "dm-u1", "single", "u1", "rr-5", "私聊排查", "")
	// Admin DM retains passthrough (no DropEnvVars).
	sendMsg(b, tr, "dm-admin1", "single", "admin1", "rr-6", "管理员私聊", "")

	calls := adp.snapshotCalls()
	if len(calls) != 6 {
		t.Fatalf("expected 6 turns, got %d", len(calls))
	}
	mustDrop := func(idx int, vars ...string) {
		t.Helper()
		for _, v := range vars {
			if !slices.Contains(calls[idx].DropEnvVars, v) {
				t.Fatalf("turn %d missing dropped env var %s: got %v", idx+1, v, calls[idx].DropEnvVars)
			}
		}
		for _, val := range []string{"val-v1", "val-v2", "val-v3"} {
			if strings.Contains(calls[idx].UserPrompt, val) || strings.Contains(calls[idx].SystemPrompt, val) {
				t.Fatalf("turn %d leaked env value into prompt", idx+1)
			}
		}
	}
	mustDrop(0, tokV1)
	mustDrop(1, tokV1, tokV2)
	mustDrop(2, tokV1, tokV2)
	if len(calls[2].ReadOnlyMCP) != 0 {
		t.Fatalf("turn 3 expected zero MCP, got %+v", calls[2].ReadOnlyMCP)
	}
	mustDrop(3, tokV1, tokV2, tokV3)
	mustDrop(4, tokV1, tokV2, tokV3)
	if calls[4].TrustedGroup {
		t.Fatal("ordinary DM must never be trusted")
	}
	if len(calls[5].DropEnvVars) != 0 || len(calls[5].ReadOnlyMCP) != 0 {
		t.Fatalf("admin DM should retain native env passthrough without auto-injecting ReadOnlyMCP: drop=%v mcp=%+v", calls[5].DropEnvVars, calls[5].ReadOnlyMCP)
	}

	if _, ok := calls[3].ReadOnlyMCP["newlive"]; !ok {
		t.Fatalf("turn 4 missing reloaded server newlive: %+v", calls[3].ReadOnlyMCP)
	}
}

// P2-02 A & B: Explicit unconfigured env never falls back to stale/default env,
// intra-env comparison never pulls in default/previous env, explicit multi-env
// comparison never pulls in a 3rd env, and custom scopes & SIT10 boundaries hold.
func TestExplicitMissingEnvAndComparisonRouting(t *testing.T) {
	b, adp, tr := newScenarioHarness(t, nil, func(c *config.Config) {
		c.ReadOnlyMCP["toolbox-sit1"] = config.ReadOnlyServer{URL: "http://127.0.0.1:19081/mcp", Scopes: []string{"sit1"}, Tools: []string{"t"}}
		c.ReadOnlyMCP["toolbox-uat"] = config.ReadOnlyServer{URL: "http://127.0.0.1:55109/mcp", Scopes: []string{"uat"}, Tools: []string{"t"}}
	})

	sendMsg(b, tr, "g-rt", "group", "admin1", "rt-0", "/init SIT6 讨论群", "")
	sendMsg(b, tr, "g-rt", "group", "admin1", "rt-1", "/env sit6", "")

	// 1. Control: user A asks SIT3 -> mounts toolbox-sit3 + gitnexus.
	sendMsg(b, tr, "g-rt", "group", "uA", "rt-2", "查 SIT3 订单", "")
	// 2. P2-02 A: user A switches to unconfigured SIT2 -> ONLY gitnexus, ActiveEnvNote & prompt mention SIT2 gap, NO SIT3/SIT6!
	sendMsg(b, tr, "g-rt", "group", "uA", "rt-3", "切到 SIT2 查订单", "")
	// 3. Follow-up "继续查" after missing SIT2 keeps SIT2 gap instead of silently switching to SIT6!
	sendMsg(b, tr, "g-rt", "group", "uA", "rt-4", "继续查一下订单明细", "")
	// 4. P2-02 B: user B fresh thread asks intra-SIT3 comparison -> ONLY toolbox-sit3 + gitnexus (NO SIT6)!
	sendMsg(b, tr, "g-rt", "group", "uB", "rt-5", "比较 SIT3 两笔订单的状态", "")
	// 5. Positive cross-env compare: SIT3 and SIT6 (even with user C previously on SIT1 -> NO 3rd SIT1!)
	sendMsg(b, tr, "g-rt", "group", "uC", "rt-6", "先查 SIT1 订单", "")
	sendMsg(b, tr, "g-rt", "group", "uC", "rt-7", "对比 SIT3 和 SIT6 的活动表差异", "")
	// 6. Cross-env compare with one missing side (SIT3 vs unconfigured SIT2) -> mounts ONLY SIT3 + gitnexus, notes SIT2 gap, NO SIT6!
	sendMsg(b, tr, "g-rt", "group", "uD", "rt-8", "对比 SIT3 和 SIT2 的订单差异", "")
	// 7. Boundary check: SIT10 must NOT match SIT1!
	sendMsg(b, tr, "g-rt", "group", "uE", "rt-9", "查 SIT10 订单", "")
	// 8. Custom scope UAT works.
	sendMsg(b, tr, "g-rt", "group", "uF", "rt-10", "查 UAT 订单", "")
	// 9. Quoted text mentioning SIT3 must NOT authorize SIT3 when default is SIT6.
	sendMsg(b, tr, "g-rt", "group", "uG", "rt-11", "查一下订单状态", "刚才测试说 SIT3 报错了")

	calls := adp.snapshotCalls()
	if len(calls) != 10 {
		t.Fatalf("expected 10 calls, got %d", len(calls))
	}

	// Call 0: SIT3 control
	if _, ok := calls[0].ReadOnlyMCP["toolbox-sit3"]; !ok || len(calls[0].ReadOnlyMCP) != 2 {
		t.Fatalf("call 0 SIT3 control wrong: %+v", calls[0].ReadOnlyMCP)
	}
	// Call 1: P2-02 A explicit missing SIT2
	if len(calls[1].ReadOnlyMCP) != 1 || calls[1].ReadOnlyMCP["gitnexus"].Tools == nil {
		t.Fatalf("P2-02 A failed: mounted wrong servers for missing SIT2: %+v", calls[1].ReadOnlyMCP)
	}
	if !strings.Contains(calls[1].PromptInput.ActiveEnvNote, "SIT2") || !strings.Contains(calls[1].UserPrompt, "SIT2") {
		t.Fatalf("P2-02 A missing SIT2 gap notice: note=%q", calls[1].PromptInput.ActiveEnvNote)
	}
	// Call 2: follow-up after missing SIT2 must not silently fall back to SIT6
	if len(calls[2].ReadOnlyMCP) != 1 || calls[2].ReadOnlyMCP["gitnexus"].Tools == nil || !strings.Contains(calls[2].PromptInput.ActiveEnvNote, "SIT2") {
		t.Fatalf("follow-up after missing SIT2 silently fell back: mcp=%+v note=%q", calls[2].ReadOnlyMCP, calls[2].PromptInput.ActiveEnvNote)
	}
	// Call 3: P2-02 B intra-SIT3 compare must NOT mount SIT6
	if _, ok := calls[3].ReadOnlyMCP["toolbox-sit3"]; !ok || len(calls[3].ReadOnlyMCP) != 2 || calls[3].ReadOnlyMCP["gitnexus"].Tools == nil {
		t.Fatalf("P2-02 B failed: intra-SIT3 compare over-mounted: %+v note=%q", calls[3].ReadOnlyMCP, calls[3].PromptInput.ActiveEnvNote)
	}
	if _, ok := calls[3].ReadOnlyMCP["toolbox-sit6"]; ok {
		t.Fatalf("P2-02 B failed: intra-SIT3 compare mounted SIT6")
	}
	// Call 5: explicit 2-env compare (SIT3 + SIT6) must NOT retain 3rd historical SIT1
	if _, ok := calls[5].ReadOnlyMCP["toolbox-sit3"]; !ok || calls[5].ReadOnlyMCP["toolbox-sit6"].Tools == nil || len(calls[5].ReadOnlyMCP) != 3 {
		t.Fatalf("explicit SIT3+SIT6 compare wrong: %+v", calls[5].ReadOnlyMCP)
	}
	if _, ok := calls[5].ReadOnlyMCP["toolbox-sit1"]; ok {
		t.Fatalf("explicit SIT3+SIT6 compare leaked 3rd historical env SIT1")
	}
	// Call 6: compare SIT3 and unconfigured SIT2 -> SIT3 + gitnexus only, notes SIT2 missing, no SIT6!
	if _, ok := calls[6].ReadOnlyMCP["toolbox-sit3"]; !ok || len(calls[6].ReadOnlyMCP) != 2 || !strings.Contains(calls[6].PromptInput.ActiveEnvNote, "SIT2") {
		t.Fatalf("compare SIT3 vs missing SIT2 wrong: mcp=%+v note=%q", calls[6].ReadOnlyMCP, calls[6].PromptInput.ActiveEnvNote)
	}
	if _, ok := calls[6].ReadOnlyMCP["toolbox-sit6"]; ok {
		t.Fatalf("compare SIT3 vs missing SIT2 wrongly added SIT6")
	}
	// Call 7: SIT10 must NOT match SIT1
	if _, ok := calls[7].ReadOnlyMCP["toolbox-sit1"]; ok || len(calls[7].ReadOnlyMCP) != 1 || !strings.Contains(calls[7].PromptInput.ActiveEnvNote, "SIT10") {
		t.Fatalf("SIT10 falsely matched SIT1: mcp=%+v note=%q", calls[7].ReadOnlyMCP, calls[7].PromptInput.ActiveEnvNote)
	}
	// Call 8: custom scope UAT
	if _, ok := calls[8].ReadOnlyMCP["toolbox-uat"]; !ok || len(calls[8].ReadOnlyMCP) != 2 {
		t.Fatalf("custom scope UAT failed: %+v", calls[8].ReadOnlyMCP)
	}
	// Call 9: quote with SIT3 must NOT authorize SIT3 (stays on default SIT6)
	if _, ok := calls[9].ReadOnlyMCP["toolbox-sit6"]; !ok || calls[9].ReadOnlyMCP["toolbox-sit3"].Tools != nil {
		t.Fatalf("quoted text wrongly authorized SIT3: %+v", calls[9].ReadOnlyMCP)
	}
}

// P2-06: OpenCode must never advertise unmounted scoped/general MCP or trusted
// group tools in either system rules or user prompts (group & ordinary DM, fresh & resume),
// while Claude and Codex continue mounting allowed MCP under the exact same config.
func TestOpenCodeCapabilitiesAndPromptHonesty(t *testing.T) {
	b, claudeAdp, tr := newScenarioHarness(t, nil, func(c *config.Config) {
		c.DMPolicy = "open"
	})
	ocAdp := &scenarioAdapter{name: "opencode"}
	codexAdp := &scenarioAdapter{name: "codex"}
	b.engine.Register(ocAdp)
	b.engine.Register(codexAdp)

	sendMsg(b, tr, "g-oc", "group", "admin1", "oc-0", "/init", "")
	sendMsg(b, tr, "g-oc", "group", "admin1", "oc-1", "/agent opencode", "")

	// OpenCode group fresh turn (mentions SIT3) & resume turn.
	sendMsg(b, tr, "g-oc", "group", "member1", "oc-2", "查 SIT3 订单", "")
	sendMsg(b, tr, "g-oc", "group", "member1", "oc-3", "继续看下这个订单状态", "")
	// OpenCode group turn with no env (only unscoped gitnexus configured).
	sendMsg(b, tr, "g-oc", "group", "member2", "oc-4", "分析一下代码结构", "")

	// Ordinary DM using OpenCode (fresh + resume).
	b.cfg.DefaultAgent = "opencode"
	sendMsg(b, tr, "dm-member", "single", "admin1", "oc-dm-setup", "/agent opencode", "")
	sendMsg(b, tr, "dm-member", "single", "member1", "oc-5", "查 SIT3 订单", "")
	sendMsg(b, tr, "dm-member", "single", "member1", "oc-6", "再看下原因", "")

	ocCalls := ocAdp.snapshotCalls()
	if len(ocCalls) != 5 {
		t.Fatalf("expected 5 opencode calls, got %d", len(ocCalls))
	}
	forbidden := []string{"已挂载环境工具", "已挂载只读 MCP", "已挂载的只读 MCP", "toolbox-sit3", "公司内部可信群"}
	for i, c := range ocCalls {
		if len(c.ReadOnlyMCP) != 0 {
			t.Fatalf("opencode call %d unexpectedly carried ReadOnlyMCP: %+v", i, c.ReadOnlyMCP)
		}
		if c.TrustedGroup || c.PromptInput.TrustedGroup {
			t.Fatalf("opencode call %d unexpectedly enabled TrustedGroup", i)
		}
		combined := c.SystemPrompt + "\n" + c.UserPrompt
		for _, bad := range forbidden {
			if strings.Contains(combined, bad) {
				t.Fatalf("opencode call %d falsely advertised %q:\nSYS:\n%s\nUSER:\n%s", i, bad, c.SystemPrompt, c.UserPrompt)
			}
		}
	}
	// Fresh & resumed SIT3 turns still inform the model about target SIT3 and its MCP gap.
	if !strings.Contains(ocCalls[0].UserPrompt, "SIT3") || !strings.Contains(ocCalls[0].UserPrompt, "未接入") {
		t.Fatalf("opencode fresh turn missing honest SIT3 gap note:\n%s", ocCalls[0].UserPrompt)
	}
	if ocCalls[1].ThreadID == "" || !strings.Contains(ocCalls[1].UserPrompt, "SIT3") || !strings.Contains(ocCalls[1].UserPrompt, "未接入") {
		t.Fatalf("opencode resumed turn missing honest SIT3 gap note:\n%s", ocCalls[1].UserPrompt)
	}

	// Same config under Claude and Codex still mounts toolbox-sit3 + gitnexus cleanly.
	sendMsg(b, tr, "g-oc", "group", "admin1", "oc-sw-cl", "/agent claude", "")
	sendMsg(b, tr, "g-oc", "group", "member1", "oc-cl-1", "查 SIT3 订单", "")
	sendMsg(b, tr, "g-oc", "group", "admin1", "oc-sw-cx", "/agent codex", "")
	sendMsg(b, tr, "g-oc", "group", "member1", "oc-cx-1", "查 SIT3 订单", "")

	clCalls := claudeAdp.snapshotCalls()
	cxCalls := codexAdp.snapshotCalls()
	if len(clCalls) != 1 || clCalls[0].ReadOnlyMCP["toolbox-sit3"].Tools == nil || clCalls[0].ReadOnlyMCP["gitnexus"].Tools == nil {
		t.Fatalf("claude failed to mount allowed MCP under same config: %+v", clCalls)
	}
	if len(cxCalls) != 1 || cxCalls[0].ReadOnlyMCP["toolbox-sit3"].Tools == nil || cxCalls[0].ReadOnlyMCP["gitnexus"].Tools == nil {
		t.Fatalf("codex failed to mount allowed MCP under same config: %+v", cxCalls)
	}
}

// P2-02 Round 3: target-set routing for intra-env re-compare, "对比 X 和默认环境",
// "切回默认环境", missing-env re-compare, explicit previous-env compare, unset/missing
// default env, duplicate compare targets, and multi-env history.
func TestBotEnvironmentTargetSetRouting(t *testing.T) {
	b, a, tr := newScenarioHarness(t, nil, func(c *config.Config) {
		c.ReadOnlyMCP["toolbox-sit1"] = config.ReadOnlyServer{Scopes: []string{"sit1"}, Tools: []string{"read"}}
	})
	sendMsg(b, tr, "g", "group", "admin1", "init", "/init SIT6 讨论群", "")
	sendMsg(b, tr, "g", "group", "admin1", "def", "/env sit6", "")

	scopedNames := func(req agent.TurnRequest) string {
		var out []string
		for _, n := range []string{"toolbox-sit1", "toolbox-sit3", "toolbox-sit6"} {
			if _, ok := req.ReadOnlyMCP[n]; ok {
				out = append(out, n)
			}
		}
		return strings.Join(out, ",")
	}

	// 1. All 5 rows from Round 3 table + follow-up turns verifying sticky route consistency.
	cases := []struct {
		name     string
		q1, q2   string
		q3       string // optional follow-up "继续查"
		want2    string
		want3    string
		wantNote string
	}{
		{
			name:  "recompare_same_sit3",
			q1:    "查 SIT3 订单",
			q2:    "再比较 SIT3 两笔订单的状态",
			want2: "toolbox-sit3",
		},
		{
			name:  "compare_sit3_and_default",
			q1:    "查 SIT1 订单",
			q2:    "对比 SIT3 和默认环境",
			want2: "toolbox-sit3,toolbox-sit6",
		},
		{
			name:  "switch_back_to_default_and_followup",
			q1:    "查 SIT3 订单",
			q2:    "切回默认环境查订单",
			q3:    "继续查一下状态",
			want2: "toolbox-sit6",
			want3: "toolbox-sit6",
		},
		{
			name:     "recompare_missing_sit2_and_followup",
			q1:       "查 SIT3 订单",
			q2:       "再比较 SIT2 两笔订单的状态",
			q3:       "继续查一下",
			want2:    "",
			want3:    "",
			wantNote: "SIT2",
		},
		{
			name:  "positive_compare_sit1_and_sit6",
			q1:    "查 SIT3 订单",
			q2:    "对比 SIT1 和 SIT6",
			want2: "toolbox-sit1,toolbox-sit6",
		},
		{
			name:  "explicit_compare_with_previous_env",
			q1:    "查 SIT1 订单",
			q2:    "对比 SIT3 和上个环境",
			want2: "toolbox-sit1,toolbox-sit3",
		},
		{
			name:  "duplicate_compare_target_dedupes",
			q1:    "查 SIT1 订单",
			q2:    "对比默认环境和 SIT6",
			want2: "toolbox-sit6",
		},
		{
			name:  "multi_env_history_switch_back_default",
			q1:    "对比 SIT1 和 SIT3",
			q2:    "切回默认环境查订单",
			want2: "toolbox-sit6",
		},
	}

	totalCalls := 0
	for i, tc := range cases {
		u := string(rune('a' + i))
		sendMsg(b, tr, "g", "group", u, u+"-1", tc.q1, "")
		totalCalls++
		sendMsg(b, tr, "g", "group", u, u+"-2", tc.q2, "")
		totalCalls++
		calls := a.snapshotCalls()
		if len(calls) != totalCalls {
			t.Fatalf("%s: expected %d calls, got %d", tc.name, totalCalls, len(calls))
		}
		req2 := calls[len(calls)-1]
		if _, ok := req2.ReadOnlyMCP["gitnexus"]; !ok {
			t.Fatalf("%s: lost unscoped gitnexus", tc.name)
		}
		if got := scopedNames(req2); got != tc.want2 {
			t.Fatalf("%s (%s): got %q want %q; note=%q", tc.name, tc.q2, got, tc.want2, req2.PromptInput.ActiveEnvNote)
		}
		if tc.wantNote != "" && (!strings.Contains(req2.PromptInput.ActiveEnvNote, tc.wantNote) || strings.Contains(req2.PromptInput.ActiveEnvNote, "已挂载环境工具")) {
			t.Fatalf("%s: unexpected ActiveEnvNote=%q", tc.name, req2.PromptInput.ActiveEnvNote)
		}
		if tc.q3 != "" {
			sendMsg(b, tr, "g", "group", u, u+"-3", tc.q3, "")
			totalCalls++
			calls = a.snapshotCalls()
			req3 := calls[len(calls)-1]
			if got := scopedNames(req3); got != tc.want3 {
				t.Fatalf("%s follow-up: got %q want %q; note=%q", tc.name, got, tc.want3, req3.PromptInput.ActiveEnvNote)
			}
			if tc.wantNote != "" && !strings.Contains(req3.PromptInput.ActiveEnvNote, tc.wantNote) {
				t.Fatalf("%s follow-up missing gap note %q: %q", tc.name, tc.wantNote, req3.PromptInput.ActiveEnvNote)
			}
		}
	}

	// 2. Unset default env (and empty CONTEXT.md): "切回默认环境" must NOT keep stale SIT3.
	sendMsg(b, tr, "g-nodef", "group", "admin1", "nd-0", "/init 通用排查群", "")
	sendMsg(b, tr, "g-nodef", "group", "u1", "nd-1", "查 SIT3 订单", "")
	sendMsg(b, tr, "g-nodef", "group", "u1", "nd-2", "切回默认环境查订单", "")
	calls := a.snapshotCalls()
	last := calls[len(calls)-1]
	if got := scopedNames(last); got != "" {
		t.Fatalf("unset default env kept stale env %q: note=%q", got, last.PromptInput.ActiveEnvNote)
	}
	if !strings.Contains(last.PromptInput.ActiveEnvNote, "尚未设置默认") {
		t.Fatalf("unset default env missing clarification notice: %q", last.PromptInput.ActiveEnvNote)
	}

	// 3. Unconfigured default env (/env sit2): "切回默认环境" drops SIT3 and reports SIT2 gap.
	sendMsg(b, tr, "g-nodef", "group", "admin1", "nd-3", "/env sit2", "")
	sendMsg(b, tr, "g-nodef", "group", "u2", "nd-4", "查 SIT3 订单", "")
	sendMsg(b, tr, "g-nodef", "group", "u2", "nd-5", "切回默认环境查订单", "")
	calls = a.snapshotCalls()
	last = calls[len(calls)-1]
	if got := scopedNames(last); got != "" || !strings.Contains(last.PromptInput.ActiveEnvNote, "SIT2") {
		t.Fatalf("missing default env switch wrong: scoped=%q note=%q", got, last.PromptInput.ActiveEnvNote)
	}
}

// P1-03 B/C & P1-04 bot-level: verify Recovery cache, LatestReplyInChat, /last replay,
// SQLite audit_logs.error_msg, captured slog logs, and admin DM error details never
// retain split-across-tool synthetic private key bodies or child subagent text.
func TestBotCrossToolSplitPEMReplayAuditLogAndAdminDM(t *testing.T) {
	const secret = "dummy-body-in-review-continued"
	var mode string
	var modelCalls int

	b, _, tr := newScenarioHarness(t, func(ctx context.Context, r agent.TurnRequest, emit agent.EventFunc) (*agent.TurnResult, error) {
		modelCalls++
		switch mode {
		case "split_ok":
			// Real Claude decoder path via parseClaudeStreamJSON-equivalent JSONL through RunOneShot mock?
			// Simulate the already-decoded sanitized answer from ClaudeAdapter, AND verify error path via real ClaudeAdapter below.
			return &agent.TurnResult{ThreadID: "t1", Answer: "[REDACTED_PRIVATE_KEY]\nnormal suffix"}, nil
		case "error_after_tool":
			return nil, os.ErrInvalid
		default:
			return &agent.TurnResult{ThreadID: "t2", Answer: "ok"}, nil
		}
	})

	// Capture slog output to verify no secret leaks to logs on error turns.
	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	// 1. Replay cache, LatestReplyInChat, and /last (no extra model call).
	mode = "split_ok"
	sendMsg(b, tr, "g-pem", "group", "admin1", "p-init", "/init", "")
	sendMsg(b, tr, "g-pem", "group", "u1", "p-q1", "check", "")
	if !strings.Contains(tr.latest(), "normal suffix") {
		t.Fatalf("missing safe suffix in reply: %q", tr.latest())
	}
	rec, err := b.store.Recovery("g-pem", "u1", "claude")
	if err != nil || strings.Contains(rec.Answer, secret) || !strings.Contains(rec.Answer, "normal suffix") {
		t.Fatalf("bad Recovery record: %q err=%v", rec.Answer, err)
	}
	recent, err := b.store.LatestReplyInChat("g-pem")
	if err != nil || recent == nil || strings.Contains(recent.Answer, secret) || !strings.Contains(recent.Answer, "normal suffix") {
		t.Fatalf("bad LatestReplyInChat record: %+v err=%v", recent, err)
	}
	callsBeforeLast := modelCalls
	sendMsg(b, tr, "g-pem", "group", "u1", "p-last", "/last", "")
	if modelCalls != callsBeforeLast {
		t.Fatal("/last unexpectedly re-invoked model")
	}
	if strings.Contains(tr.latest(), secret) || !strings.Contains(tr.latest(), "normal suffix") {
		t.Fatalf("bad /last output: %q", tr.latest())
	}

	// 2. Admin DM error path: ensure audit_logs, captured logs, and admin DM reply strip PEM secrets.
	b2, _, tr2 := newScenarioHarness(t, func(ctx context.Context, r agent.TurnRequest, emit agent.EventFunc) (*agent.TurnResult, error) {
		return nil, &pemErrForTest{msg: fixtureRSAHeader + "\n" + secret + "\n-----END RSA PRIVATE KEY-----\nreal failure reason"}
	})
	sendMsg(b2, tr2, "dm-admin1", "single", "admin1", "p-dm-err", "diagnose", "")
	dmReply := tr2.latest()
	if strings.Contains(dmReply, secret) || !strings.Contains(dmReply, "real failure reason") {
		t.Fatalf("admin DM error reply leaked secret or dropped reason: %q", dmReply)
	}
	if strings.Contains(logBuf.String(), secret) {
		t.Fatalf("captured slog output leaked secret: %s", logBuf.String())
	}
	db, err := sql.Open("sqlite", filepath.Join(b2.cfg.DataDir, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var errMsg string
	if err := db.QueryRow(`SELECT error_msg FROM audit_logs WHERE msgid = 'p-dm-err'`).Scan(&errMsg); err != nil {
		t.Fatalf("audit_logs row missing: %v", err)
	}
	if strings.Contains(errMsg, secret) || !strings.Contains(errMsg, "real failure reason") {
		t.Fatalf("audit_logs.error_msg leaked secret or dropped reason: %q", errMsg)
	}

	// 3. Empty answer (e.g. subagent-only turn after child isolation) must NOT save Recovery or LatestReplyInChat.
	b3, _, tr3 := newScenarioHarness(t, func(ctx context.Context, r agent.TurnRequest, emit agent.EventFunc) (*agent.TurnResult, error) {
		return &agent.TurnResult{ThreadID: "t-empty", Answer: ""}, nil
	})
	sendMsg(b3, tr3, "g-empty", "group", "admin1", "e-init", "/init", "")
	sendMsg(b3, tr3, "g-empty", "group", "u1", "e-q1", "check", "")
	if rec, err := b3.store.Recovery("g-empty", "u1", "claude"); err != nil || rec.Answer != "" {
		t.Fatalf("empty answer unexpectedly persisted Recovery: %q err=%v", rec.Answer, err)
	}
	if recent, err := b3.store.LatestReplyInChat("g-empty"); err != nil || recent != nil {
		t.Fatalf("empty answer unexpectedly persisted LatestReplyInChat: %+v err=%v", recent, err)
	}
}

type pemErrForTest struct{ msg string }

func (e *pemErrForTest) Error() string { return e.msg }

// P2-01 A2 bot-level: bound main and associated repos outside ProjectRoot are
// populated into TurnRequest.ProtectedDirs without expanding ExtraDirs.
func TestBotBoundRepoOriginsPopulatedInProtectedDirs(t *testing.T) {
	b, a, tr := fixture(t)
	b.cfg.GroupMode = "trusted"
	b.cfg.ProjectRoot = t.TempDir()
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, "unused.gitconfig"))

	for _, name := range []string{"alpha", "beta"} {
		dir := t.TempDir()
		b.cfg.Repos[name] = dir
		for _, args := range [][]string{
			{"init", "-b", "main"},
			{"-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", name},
		} {
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			if err := cmd.Run(); err != nil {
				t.Fatal(err)
			}
		}
	}
	dispatch(b, tr, "1", "owner", "/init alpha main")
	dispatch(b, tr, "2", "owner", "/项目 添加 beta main")
	dispatch(b, tr, "3", "owner", "/项目 同步")
	dispatch(b, tr, "4", "member", "verify")

	if len(a.calls) != 1 {
		t.Fatalf("expected 1 turn call, got %d", len(a.calls))
	}
	req := a.calls[0]
	if len(req.ExtraDirs) != 1 {
		t.Fatalf("ExtraDirs should remain strictly worktrees (len 1), got %v", req.ExtraDirs)
	}
	for _, name := range []string{"alpha", "beta"} {
		origin := filepath.Clean(b.cfg.Repos[name])
		found := false
		for _, pd := range req.ProtectedDirs {
			if strings.EqualFold(filepath.Clean(pd), origin) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("ProtectedDirs missing bound original repo %s (%q): got %v", name, origin, req.ProtectedDirs)
		}
		for _, ed := range req.ExtraDirs {
			if strings.EqualFold(filepath.Clean(ed), origin) {
				t.Fatalf("original repo %s leaked into ExtraDirs (would widen --add-dir)", name)
			}
		}
	}
}

// P2-02 Round 4: multi-turn environment comparison vs intra-env business-object
// comparison ("顺便比较 SIT1/SIT2 订单 A 和订单 B"), reusing existing 2-env history
// ("继续对比这两个环境"), and ambiguous singular previous-env reference ("对比 SIT6 和上个环境").
func TestBotEnvironmentCompareAndAmbiguousPrevRouting(t *testing.T) {
	b, a, tr := newScenarioHarness(t, nil, func(c *config.Config) {
		c.ReadOnlyMCP["toolbox-sit1"] = config.ReadOnlyServer{Scopes: []string{"sit1"}, Tools: []string{"read"}}
	})
	sendMsg(b, tr, "g", "group", "admin1", "init", "/init SIT6 讨论群", "")
	sendMsg(b, tr, "g", "group", "admin1", "env", "/env sit6", "")

	cases := []struct {
		name     string
		first    string
		second   string
		want     string
		wantNote string
	}{
		{"reuse_two_envs", "对比 SIT1 和 SIT3", "继续对比这两个环境", "13", ""},
		{"intra_env_missing_sit2_pair", "查 SIT3 订单", "顺便比较 SIT2 订单 A 和订单 B 的状态", "", "SIT2"},
		{"intra_env_sit1_pair", "查 SIT3 订单", "顺便比较 SIT1 订单 A 和订单 B 的状态", "1", ""},
		{"ambiguous_prev_env", "对比 SIT1 和 SIT3", "对比 SIT6 和上个环境", "6", "歧义"},
		{"intra_env_sit3_plural", "查 SIT3 订单", "再比较 SIT3 两笔订单的状态", "3", ""},
	}
	for i, tc := range cases {
		u := string(rune('a' + i))
		for j, q := range []string{tc.first, tc.second, "继续查"} {
			sendMsg(b, tr, "g", "group", u, fmt.Sprintf("%s-%d", u, j+1), q, "")
			calls := a.snapshotCalls()
			if len(calls) != 3*i+j+1 {
				t.Fatalf("%s turn %d: missing call", tc.name, j+1)
			}
			r := calls[len(calls)-1]
			if _, ok := r.ReadOnlyMCP["gitnexus"]; !ok {
				t.Fatalf("%s turn %d: lost general gitnexus MCP", tc.name, j+1)
			}
			if j == 0 {
				continue
			}
			got := ""
			for _, id := range []string{"1", "3", "6"} {
				if _, ok := r.ReadOnlyMCP["toolbox-sit"+id]; ok {
					got += id
				}
			}
			if got != tc.want {
				t.Fatalf("%s (%s -> %s, turn %d): got=%q want=%q note=%q", tc.name, tc.first, tc.second, j+1, got, tc.want, r.PromptInput.ActiveEnvNote)
			}
			if j == 1 && tc.wantNote != "" && !strings.Contains(r.PromptInput.ActiveEnvNote, tc.wantNote) {
				t.Fatalf("%s turn 2 missing expected note %q in %q", tc.name, tc.wantNote, r.PromptInput.ActiveEnvNote)
			}
		}
	}
	// After ambiguous clarification, user explicitly specifies "对比 SIT6 和 SIT1" -> mounts SIT1 + SIT6.
	sendMsg(b, tr, "g", "group", "d", "d-clarify", "对比 SIT6 和 SIT1", "")
	calls := a.snapshotCalls()
	last := calls[len(calls)-1]
	if _, ok1 := last.ReadOnlyMCP["toolbox-sit1"]; !ok1 || last.ReadOnlyMCP["toolbox-sit6"].Tools == nil || last.ReadOnlyMCP["toolbox-sit3"].Tools != nil {
		t.Fatalf("post-clarification route wrong: %+v", last.ReadOnlyMCP)
	}
}

// P1-03 B/C Round 4 & 5: end-to-end Bot + real ClaudeAdapter.RunOneShot subprocess
// (without exporting any test-only decoder bridge) verifying cut-22 split PEM across
// all 8 outputs (reply, recent, recovery, /last, success audit reply_preview, admin
// DM error, audit error_msg, slog) plus long >520B stderr redaction and long-answer truncation.
func TestBotFullChainRealClaudeSubprocessAndStderrAudit(t *testing.T) {
	const (
		pemBody    = "dummy-body-in-review-continued"
		stderrBody = "fifth-review-synthetic"
		stderrTail = "normal failure reason"
	)
	switch os.Getenv("WECOM_AGENT_DOCK_TEST_CLAUDE_MODE") {
	case "cut22_success":
		_, _ = io.ReadAll(os.Stdin)
		fmt.Println(`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"-----BEGIN RSA PRIVATE"}}}`)
		fmt.Println(`{"type":"stream_event","event":{"type":"content_block_start","content_block":{"type":"tool_use","id":"t1","name":"Read"}}}`)
		fmt.Println(`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":" KEY-----\ndummy-body-in-review-continued\n-----END RSA PRIVATE KEY-----\nnormal suffix"}}}`)
		fmt.Println(`{"type":"result","is_error":false,"result":" KEY-----\ndummy-body-in-review-continued\n-----END RSA PRIVATE KEY-----\nnormal suffix"}`)
		os.Exit(0)
	case "cut22_error":
		_, _ = io.ReadAll(os.Stdin)
		fmt.Println(`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"-----BEGIN RSA PRIVATE"}}}`)
		fmt.Println(`{"type":"stream_event","event":{"type":"content_block_start","content_block":{"type":"tool_use","id":"t1","name":"Read"}}}`)
		fmt.Println(`{"type":"result","is_error":true,"result":" KEY-----\ndummy-body-in-review-continued\n-----END RSA PRIVATE KEY-----\nnormal suffix"}`)
		os.Exit(0)
	case "long_stderr_fail":
		_, _ = io.ReadAll(os.Stdin)
		fmt.Fprintln(os.Stderr, fixtureRSAHeader+"\n"+strings.Repeat("x", 520)+"\n"+stderrBody+"\n-----END RSA PRIVATE KEY-----\n"+stderrTail)
		os.Exit(2)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	makeShim := func(mode string) string {
		dir := t.TempDir()
		if runtime.GOOS == "windows" {
			p := filepath.Join(dir, "fake-claude-"+mode+".cmd")
			body := fmt.Sprintf("@echo off\r\nset \"WECOM_AGENT_DOCK_TEST_CLAUDE_MODE=%s\"\r\n\"%s\" -test.run=^TestBotFullChainRealClaudeSubprocessAndStderrAudit$\r\nexit /b %%ERRORLEVEL%%\r\n", mode, exe)
			if err := os.WriteFile(p, []byte(body), 0700); err != nil {
				t.Fatal(err)
			}
			return p
		}
		p := filepath.Join(dir, "fake-claude-"+mode+".sh")
		body := fmt.Sprintf("#!/bin/sh\nWECOM_AGENT_DOCK_TEST_CLAUDE_MODE=%s exec %q -test.run='^TestBotFullChainRealClaudeSubprocessAndStderrAudit$'\n", mode, exe)
		if err := os.WriteFile(p, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// Isolate USERPROFILE/HOME so real ClaudeAdapter.buildEnv does not depend on host login files.
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)

	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)

	shimSuccess := makeShim("cut22_success")
	shimErr := makeShim("cut22_error")
	shimStderr := makeShim("long_stderr_fail")

	// 1. Cut-22 split PEM driven through REAL agent.ClaudeAdapter.RunOneShot -> full 8-point chain!
	var modelCalls int
	b1, _, tr1 := newScenarioHarness(t, func(ctx context.Context, r agent.TurnRequest, emit agent.EventFunc) (*agent.TurnResult, error) {
		modelCalls++
		bin := shimSuccess
		if !r.PromptInput.IsGroup {
			bin = shimErr
		}
		r.ReadOnlyMCP = nil
		return agent.NewClaudeAdapter(config.ClaudeConfig{Binary: bin}).RunOneShot(ctx, r, emit)
	})
	sendMsg(b1, tr1, "g-cut", "group", "admin1", "cut-init", "/init", "")
	sendMsg(b1, tr1, "g-cut", "group", "u1", "cut-actual", "check", "")
	actualReply := tr1.latest()
	rec, err := b1.store.Recovery("g-cut", "u1", "claude")
	if err != nil {
		t.Fatal(err)
	}
	recent, err := b1.store.LatestReplyInChat("g-cut")
	if err != nil || recent == nil {
		t.Fatal("missing recent reply")
	}
	sendMsg(b1, tr1, "g-cut", "group", "u1", "cut-last", "/last", "")
	lastReply := tr1.latest()
	if modelCalls != 1 {
		t.Fatalf("/last unexpectedly re-invoked model (calls=%d)", modelCalls)
	}
	sendMsg(b1, tr1, "dm-admin", "single", "admin1", "cut-err-dm", "diagnose", "")
	adminErrReply := tr1.latest()

	db1, err := sql.Open("sqlite", filepath.Join(b1.cfg.DataDir, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db1.Close()
	var replyPreview, errAuditMsg string
	if err := db1.QueryRow("SELECT reply_preview FROM audit_logs WHERE msgid = 'cut-actual'").Scan(&replyPreview); err != nil {
		t.Fatal(err)
	}
	if err := db1.QueryRow("SELECT error_msg FROM audit_logs WHERE msgid = 'cut-err-dm'").Scan(&errAuditMsg); err != nil {
		t.Fatal(err)
	}
	for name, val := range map[string]string{
		"actual":       actualReply,
		"recent":       recent.Answer,
		"recovery":     rec.Answer,
		"last":         lastReply,
		"replyPreview": replyPreview,
		"adminDM":      adminErrReply,
		"errorAudit":   errAuditMsg,
		"log":          logs.String(),
	} {
		if strings.Contains(val, pemBody) {
			t.Fatalf("cut-22 full chain leaked synthetic body in %s: %q", name, val)
		}
		if !strings.Contains(val, "normal suffix") {
			t.Fatalf("cut-22 full chain lost normal suffix in %s: %q", name, val)
		}
	}

	// 2. Real ClaudeAdapter.RunOneShot + RunProcessStream long >520B PEM stderr -> admin DM, audit, slog, and safe group hint.
	logs.Reset()
	b2, _, tr2 := newScenarioHarness(t, func(ctx context.Context, r agent.TurnRequest, emit agent.EventFunc) (*agent.TurnResult, error) {
		r.ReadOnlyMCP = nil
		return agent.NewClaudeAdapter(config.ClaudeConfig{Binary: shimStderr}).RunOneShot(ctx, r, emit)
	})
	sendMsg(b2, tr2, "dm-admin2", "single", "admin1", "stderr-admin", "diagnose", "")
	adminStderrReply := tr2.latest()
	sendMsg(b2, tr2, "g-err", "group", "admin1", "g-err-init", "/init", "")
	sendMsg(b2, tr2, "g-err", "group", "u1", "stderr-group", "diagnose", "")
	groupStderrReply := tr2.latest()

	db2, err := sql.Open("sqlite", filepath.Join(b2.cfg.DataDir, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	var stderrAuditErr string
	if err := db2.QueryRow("SELECT error_msg FROM audit_logs WHERE msgid = 'stderr-admin'").Scan(&stderrAuditErr); err != nil {
		t.Fatal(err)
	}
	for name, val := range map[string]string{"adminDM": adminStderrReply, "audit": stderrAuditErr, "log": logs.String()} {
		if !strings.Contains(val, stderrTail) {
			t.Fatalf("long stderr missing normal failure reason in %s: %q", name, val)
		}
		if strings.Contains(val, stderrBody) {
			t.Fatalf("long stderr retained synthetic body in %s: %q", name, val)
		}
	}
	if strings.Contains(groupStderrReply, stderrBody) || strings.Contains(groupStderrReply, stderrTail) {
		t.Fatalf("ordinary group reply should remain safe generic hint, got: %q", groupStderrReply)
	}

	// 3. Long answer with secret before truncation boundary: redacted BEFORE reply_preview truncation.
	longModelCalls := 0
	b3, _, tr3 := newScenarioHarness(t, func(ctx context.Context, r agent.TurnRequest, emit agent.EventFunc) (*agent.TurnResult, error) {
		longModelCalls++
		return &agent.TurnResult{
			ThreadID: "th-ok",
			Answer:   fixtureRSAHeader + "\n" + strings.Repeat("a", 500) + "\n" + pemBody + "\n-----END RSA PRIVATE KEY-----\nnormal suffix " + strings.Repeat("字", 320),
		}, nil
	})
	sendMsg(b3, tr3, "g-long", "group", "admin1", "long-init", "/init", "")
	sendMsg(b3, tr3, "g-long", "group", "u1", "long-actual", "check", "")
	sendMsg(b3, tr3, "g-long", "group", "u1", "long-last", "/last", "")
	if longModelCalls != 1 {
		t.Fatalf("long /last unexpectedly re-invoked model (calls=%d)", longModelCalls)
	}
	db3, err := sql.Open("sqlite", filepath.Join(b3.cfg.DataDir, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db3.Close()
	var longPreview string
	if err := db3.QueryRow("SELECT reply_preview FROM audit_logs WHERE msgid = 'long-actual'").Scan(&longPreview); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(longPreview, pemBody) || !strings.Contains(longPreview, "normal suffix") {
		t.Fatalf("long reply_preview wrong: %q", longPreview)
	}
}

// P1-01 Round 6: end-to-end Bot + real ClaudeAdapter.RunOneShot subprocess when
// non-empty result repeats pre-second-tool assistant text across both group
// success (+ /last) and admin DM error paths across all 8 outputs.
func TestBotRepeatedResultAfterSecondToolFullChain(t *testing.T) {
	const sample = "dummy-body-in-review-continued"
	switch os.Getenv("WECOM_AGENT_DOCK_TEST_R6_MODE") {
	case "repeat_success", "repeat_error":
		_, _ = io.ReadAll(os.Stdin)
		errFlag := "false"
		if os.Getenv("WECOM_AGENT_DOCK_TEST_R6_MODE") == "repeat_error" {
			errFlag = "true"
		}
		fmt.Println(`{"type":"assistant","message":{"content":[{"type":"text","text":"` + fixtureRSAHeader + `\n"},{"type":"tool_use","name":"Read","id":"t1"}]}}`)
		fmt.Println(`{"type":"assistant","message":{"content":[{"type":"text","text":"` + sample + `\n-----END RSA PRIVATE KEY-----\nnormal suffix"},{"type":"tool_use","name":"Read","id":"t2"}]}}`)
		fmt.Println(`{"type":"result","is_error":` + errFlag + `,"result":"` + sample + `\n-----END RSA PRIVATE KEY-----\nnormal suffix"}`)
		os.Exit(0)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	makeShim := func(mode string) string {
		dir := t.TempDir()
		if runtime.GOOS == "windows" {
			p := filepath.Join(dir, "fake-claude-"+mode+".cmd")
			body := fmt.Sprintf("@echo off\r\nset \"WECOM_AGENT_DOCK_TEST_R6_MODE=%s\"\r\n\"%s\" -test.run=^TestBotRepeatedResultAfterSecondToolFullChain$\r\nexit /b %%ERRORLEVEL%%\r\n", mode, exe)
			if err := os.WriteFile(p, []byte(body), 0700); err != nil {
				t.Fatal(err)
			}
			return p
		}
		p := filepath.Join(dir, "fake-claude-"+mode+".sh")
		body := fmt.Sprintf("#!/bin/sh\nWECOM_AGENT_DOCK_TEST_R6_MODE=%s exec %q -test.run='^TestBotRepeatedResultAfterSecondToolFullChain$'\n", mode, exe)
		if err := os.WriteFile(p, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
		return p
	}

	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)

	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)

	shimOK := makeShim("repeat_success")
	shimErr := makeShim("repeat_error")
	var calls int
	b, _, tr := newScenarioHarness(t, func(ctx context.Context, r agent.TurnRequest, emit agent.EventFunc) (*agent.TurnResult, error) {
		calls++
		bin := shimOK
		if !r.PromptInput.IsGroup {
			bin = shimErr
		}
		r.ReadOnlyMCP = nil
		return agent.NewClaudeAdapter(config.ClaudeConfig{Binary: bin}).RunOneShot(ctx, r, emit)
	})

	sendMsg(b, tr, "g", "group", "admin1", "init", "/init", "")
	sendMsg(b, tr, "g", "group", "u", "actual", "check", "")
	received := tr.latest()
	rec, err := b.store.Recovery("g", "u", "claude")
	if err != nil {
		t.Fatal(err)
	}
	recent, err := b.store.LatestReplyInChat("g")
	if err != nil || recent == nil {
		t.Fatal("missing recent reply")
	}
	sendMsg(b, tr, "g", "group", "u", "last", "/last", "")
	last := tr.latest()
	if calls != 1 {
		t.Fatalf("/last unexpectedly replayed model: calls=%d", calls)
	}
	sendMsg(b, tr, "admin1", "single", "admin1", "error-dm", "diagnose", "")
	adminDM := tr.latest()

	db, err := sql.Open("sqlite", filepath.Join(b.cfg.DataDir, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var errMsg, errStatus, preview string
	if err := db.QueryRow("SELECT error_msg, status FROM audit_logs WHERE msgid = 'error-dm'").Scan(&errMsg, &errStatus); err != nil {
		t.Fatal(err)
	}
	if errStatus == "ok" {
		t.Fatalf("error turn must not be recorded as ok: status=%q", errStatus)
	}
	if err := db.QueryRow("SELECT reply_preview FROM audit_logs WHERE msgid = 'actual'").Scan(&preview); err != nil {
		t.Fatal(err)
	}
	for name, val := range map[string]string{
		"preview":  preview,
		"actual":   received,
		"recent":   recent.Answer,
		"recovery": rec.Answer,
		"last":     last,
		"adminDM":  adminDM,
		"audit":    errMsg,
		"log":      logs.String(),
	} {
		if strings.Contains(val, sample) {
			t.Errorf("synthetic body leaked in %s: %q", name, val)
		}
		if !strings.Contains(val, "normal suffix") {
			t.Errorf("missing normal suffix in %s: %q", name, val)
		}
	}
}

// P2-01 Round 6: intra-env comparison with enumeration/comma/conjunction separators
// ("和", "与", "、", "，", ",") and explicit single-env phrasing never borrow previous
// environment, while preserving explicit cross-env comparison, default env, clause
// commas, and ambiguous multi-env clarification.
func TestBotIntraEnvSeparatorsAndCrossEnvComparisonRouting(t *testing.T) {
	b, a, tr := newScenarioHarness(t, nil, func(c *config.Config) {
		c.ReadOnlyMCP["toolbox-sit1"] = config.ReadOnlyServer{Scopes: []string{"sit1"}, Tools: []string{"read"}}
	})
	sendMsg(b, tr, "g", "group", "admin1", "init", "/init SIT6 讨论群", "")
	sendMsg(b, tr, "g", "group", "admin1", "env", "/env sit6", "")

	mountedIDs := func(r agent.TurnRequest) string {
		got := ""
		for _, id := range []string{"1", "3", "6"} {
			if _, ok := r.ReadOnlyMCP["toolbox-sit"+id]; ok {
				got += id
			}
		}
		return got
	}

	cases := []struct {
		name     string
		first    string
		second   string
		want     string
		wantNote string
	}{
		// 5 core cases from Round 6 table + comma & exclusive contrasts.
		{"enum_sit1", "查 SIT3 订单", "顺便比较 SIT1 内订单 A、订单 B 的状态", "1", ""},
		{"enum_missing_sit2", "查 SIT3 订单", "顺便比较 SIT2 内订单 A、订单 B 的状态", "", "SIT2"},
		{"conj_he_sit1", "查 SIT3 订单", "顺便比较 SIT1 订单 A 和订单 B 的状态", "1", ""},
		{"conj_yu_sit1", "查 SIT3 订单", "顺便比较 SIT1 的订单 A 与订单 B 的状态", "1", ""},
		{"only_in_sit1_enum", "查 SIT3 订单", "只在 SIT1 内比较订单 A、订单 B", "1", ""},
		{"cn_comma_sit1", "查 SIT3 订单", "顺便比较 SIT1 内订单 A，订单 B 的状态", "1", ""},
		{"ascii_comma_sit1", "查 SIT3 订单", "顺便比较 SIT1 内订单 A, 订单 B 的状态", "1", ""},
		{"cn_comma_missing_sit2", "查 SIT3 订单", "顺便比较 SIT2 内订单 A，订单 B 的状态", "", "SIT2"},
		{"only_in_sit1_brief", "查 SIT3 订单", "仅在 SIT1 内比较一下", "1", ""},
		// Positive cross-env controls must still mount both environments!
		{"cross_prep", "查 SIT3 订单", "和 SIT6 对比一下", "36", ""},
		{"cross_clause_comma_before", "查 SIT3 订单", "先看一下，顺便对比下 SIT6 的缓存", "36", ""},
		{"cross_clause_comma_after", "查 SIT3 订单", "顺便对比下 SIT6 的缓存，看看有没有差异", "36", ""},
		{"cross_with_default", "查 SIT1 订单", "对比 SIT3 和默认环境", "36", ""},
		{"cross_with_prev_singular", "查 SIT1 订单", "对比 SIT6 和上个环境", "16", ""},
		{"ambiguous_prev_multi", "对比 SIT1 和 SIT3", "对比 SIT6 和上个环境", "6", "歧义"},
	}

	totalCalls := 0
	for i, tc := range cases {
		u := fmt.Sprintf("u%02d", i)
		for j, q := range []string{tc.first, tc.second, "继续查"} {
			sendMsg(b, tr, "g", "group", u, fmt.Sprintf("%s-%d", u, j+1), q, "")
			totalCalls++
			calls := a.snapshotCalls()
			if len(calls) != totalCalls {
				t.Fatalf("%s turn %d: missing call", tc.name, j+1)
			}
			r := calls[len(calls)-1]
			if _, ok := r.ReadOnlyMCP["gitnexus"]; !ok {
				t.Fatalf("%s turn %d: missing general gitnexus", tc.name, j+1)
			}
			if j == 0 {
				continue
			}
			if got := mountedIDs(r); got != tc.want {
				t.Errorf("%s (%s -> %s, turn %d) got=%q want=%q note=%q", tc.name, tc.first, tc.second, j+1, got, tc.want, r.PromptInput.ActiveEnvNote)
			}
			if tc.wantNote != "" && !strings.Contains(r.PromptInput.ActiveEnvNote, tc.wantNote) {
				if j == 1 || tc.wantNote == "SIT2" {
					t.Errorf("%s turn %d missing note %q in %q", tc.name, j+1, tc.wantNote, r.PromptInput.ActiveEnvNote)
				}
			}
		}
	}

	// Clarification after ambiguous multi-env history continues cleanly with clarified targets.
	clarifyUser := fmt.Sprintf("u%02d", len(cases)-1)
	sendMsg(b, tr, "g", "group", clarifyUser, "clarify-1", "对比 SIT6 和 SIT1", "")
	sendMsg(b, tr, "g", "group", clarifyUser, "clarify-2", "继续查", "")
	calls := a.snapshotCalls()
	if got := mountedIDs(calls[len(calls)-2]); got != "16" {
		t.Fatalf("clarified turn got=%q want=16", got)
	}
	if got := mountedIDs(calls[len(calls)-1]); got != "16" {
		t.Fatalf("post-clarification follow-up got=%q want=16", got)
	}
}

// P1-01 Round 7: end-to-end Bot + real ClaudeAdapter.RunOneShot subprocess when
// full-turn result inserts a newline inside a split BEGIN header (cut 22 + "\n"),
// verifying all 8 success (/last) and admin DM error outputs contain zero
// synthetic body while preserving "normal suffix".
func TestBotFullReplayNewlineBreakFullChain(t *testing.T) {
	if os.Getenv("WECOM_AGENT_DOCK_TEST_R7_MODE") != "" {
		runFullReplayCase(t, os.Getenv("WECOM_AGENT_DOCK_TRIM_REPLAY") == "1")
		return
	}
	t.Run("original", func(t *testing.T) { runFullReplayCase(t, false) })
	t.Run("trimmed", func(t *testing.T) { t.Setenv("WECOM_AGENT_DOCK_TRIM_REPLAY", "1"); runFullReplayCase(t, true) })
}

func runFullReplayCase(t *testing.T, trim bool) {
	const sample = "dummy-body-in-review-continued"
	switch os.Getenv("WECOM_AGENT_DOCK_TEST_R7_MODE") {
	case "full_nl_success", "full_nl_error":
		_, _ = io.ReadAll(os.Stdin)
		errFlag := "false"
		if os.Getenv("WECOM_AGENT_DOCK_TEST_R7_MODE") == "full_nl_error" {
			errFlag = "true"
		}
		if trim {
			fmt.Println(`{"type":"assistant","message":{"content":[{"type":"text","text":"safe prefix\n-----BEGIN RSA PRIVATE"},{"type":"tool_use","name":"Read","id":"t1"}]}}`)
			fmt.Println(`{"type":"assistant","message":{"content":[{"type":"text","text":" KEY-----\ndummy-body-in-review-continued\n-----END RSA PRIVATE"},{"type":"tool_use","name":"Read","id":"t2"}]}}`)
			fmt.Println(`{"type":"assistant","message":{"content":[{"type":"text","text":" KEY-----\nnormal suffix"},{"type":"tool_use","name":"Read","id":"t3"}]}}`)
			fmt.Println(`{"type":"result","is_error":` + errFlag + `,"result":"safe prefix\n-----BEGIN RSA PRIVATE\nKEY-----\ndummy-body-in-review-continued\n-----END RSA PRIVATE\nKEY-----\nnormal suffix"}`)
		} else {
			fmt.Println(`{"type":"assistant","message":{"content":[{"type":"text","text":"-----BEGIN RSA PRIVATE"},{"type":"tool_use","name":"Read","id":"t1"}]}}`)
			fmt.Println(`{"type":"assistant","message":{"content":[{"type":"text","text":" KEY-----\n` + sample + `\n-----END RSA PRIVATE KEY-----\nnormal suffix"},{"type":"tool_use","name":"Read","id":"t2"}]}}`)
			fmt.Println(`{"type":"result","is_error":` + errFlag + `,"result":"-----BEGIN RSA PRIVATE\n KEY-----\n` + sample + `\n-----END RSA PRIVATE KEY-----\nnormal suffix"}`)
		}
		os.Exit(0)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	makeShim := func(mode string) string {
		dir := t.TempDir()
		if runtime.GOOS == "windows" {
			p := filepath.Join(dir, "fake-claude-"+mode+".cmd")
			body := fmt.Sprintf("@echo off\r\nset \"WECOM_AGENT_DOCK_TEST_R7_MODE=%s\"\r\n\"%s\" -test.run=^TestBotFullReplayNewlineBreakFullChain$\r\nexit /b %%ERRORLEVEL%%\r\n", mode, exe)
			if err := os.WriteFile(p, []byte(body), 0700); err != nil {
				t.Fatal(err)
			}
			return p
		}
		p := filepath.Join(dir, "fake-claude-"+mode+".sh")
		body := fmt.Sprintf("#!/bin/sh\nWECOM_AGENT_DOCK_TEST_R7_MODE=%s exec %q -test.run='^TestBotFullReplayNewlineBreakFullChain$'\n", mode, exe)
		if err := os.WriteFile(p, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
		return p
	}

	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)

	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)

	shimOK := makeShim("full_nl_success")
	shimErr := makeShim("full_nl_error")
	var calls int
	b, _, tr := newScenarioHarness(t, func(ctx context.Context, r agent.TurnRequest, emit agent.EventFunc) (*agent.TurnResult, error) {
		calls++
		bin := shimOK
		if !r.PromptInput.IsGroup {
			bin = shimErr
		}
		r.ReadOnlyMCP = nil
		return agent.NewClaudeAdapter(config.ClaudeConfig{Binary: bin}).RunOneShot(ctx, r, emit)
	})

	sendMsg(b, tr, "g", "group", "admin1", "init", "/init", "")
	sendMsg(b, tr, "g", "group", "u", "actual", "check", "")
	received := tr.latest()
	rec, err := b.store.Recovery("g", "u", "claude")
	if err != nil {
		t.Fatal(err)
	}
	recent, err := b.store.LatestReplyInChat("g")
	if err != nil || recent == nil {
		t.Fatal("missing recent reply")
	}
	sendMsg(b, tr, "g", "group", "u", "last", "/last", "")
	last := tr.latest()
	if calls != 1 {
		t.Fatalf("/last unexpectedly replayed model: calls=%d", calls)
	}
	sendMsg(b, tr, "admin1", "single", "admin1", "error-dm", "diagnose", "")
	adminDM := tr.latest()

	db, err := sql.Open("sqlite", filepath.Join(b.cfg.DataDir, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var errMsg, errStatus, preview string
	if err := db.QueryRow("SELECT error_msg, status FROM audit_logs WHERE msgid = 'error-dm'").Scan(&errMsg, &errStatus); err != nil {
		t.Fatal(err)
	}
	if errStatus == "ok" {
		t.Fatalf("error turn must not be rewritten to ok: status=%q", errStatus)
	}
	if err := db.QueryRow("SELECT reply_preview FROM audit_logs WHERE msgid = 'actual'").Scan(&preview); err != nil {
		t.Fatal(err)
	}
	for name, val := range map[string]string{
		"preview":  preview,
		"actual":   received,
		"recent":   recent.Answer,
		"recovery": rec.Answer,
		"last":     last,
		"adminDM":  adminDM,
		"audit":    errMsg,
		"log":      logs.String(),
	} {
		if strings.Contains(val, sample) {
			t.Errorf("synthetic body leaked in %s: %q", name, val)
		}
		if !strings.Contains(val, "normal suffix") {
			t.Errorf("missing normal suffix in %s: %q", name, val)
		}
	}
}

// P2-01 Round 7: intra-env object comparison across all conjunction/punctuation
// forms ("及", "及其", "以及", "与", "和", "跟", "同", "、", "，", ",", " / ") and
// explicit scope phrasing never borrows historical environment, while ordinary
// Chinese words containing "及"/"同"/"与"/"跟" (e.g. "涉及", "及时", "提及", "同步")
// never falsely block cross-env comparison.
func TestBotIntraEnvConjunctionsAndLexicalGuardRouting(t *testing.T) {
	b, a, tr := newScenarioHarness(t, nil, func(c *config.Config) {
		c.ReadOnlyMCP["toolbox-sit1"] = config.ReadOnlyServer{Scopes: []string{"sit1"}, Tools: []string{"read"}}
	})
	sendMsg(b, tr, "g", "group", "admin1", "init", "/init SIT6 讨论群", "")
	sendMsg(b, tr, "g", "group", "admin1", "env", "/env sit6", "")

	mountedIDs := func(r agent.TurnRequest) string {
		got := ""
		for _, id := range []string{"1", "3", "6"} {
			if _, ok := r.ReadOnlyMCP["toolbox-sit"+id]; ok {
				got += id
			}
		}
		return got
	}

	cases := []struct {
		name     string
		first    string
		second   string
		want     string
		wantNote string
	}{
		// Core 5 Round 7 cases + identical template across every connector.
		{"conj_ji_sit1", "查 SIT3 订单", "顺便比较 SIT1 内订单 A 及订单 B 的状态", "1", ""},
		{"conj_ji_missing_sit2", "查 SIT3 订单", "顺便比较 SIT2 内订单 A 及订单 B 的状态", "", "SIT2"},
		{"conj_yiji_sit1", "查 SIT3 订单", "顺便比较 SIT1 内订单 A 以及订单 B 的状态", "1", ""},
		{"conj_jiqi_sit1", "查 SIT3 订单", "顺便比较 SIT1 内订单 A 及其子订单 B 的状态", "1", ""},
		{"conj_yu_sit1", "查 SIT3 订单", "顺便比较 SIT1 内订单 A 与订单 B 的状态", "1", ""},
		{"conj_he_sit1", "查 SIT3 订单", "顺便比较 SIT1 内订单 A 和订单 B 的状态", "1", ""},
		{"conj_gen_sit1", "查 SIT3 订单", "顺便比较 SIT1 内订单 A 跟订单 B 的状态", "1", ""},
		{"conj_tong_sit1", "查 SIT3 订单", "顺便比较 SIT1 内订单 A 同订单 B 的状态", "1", ""},
		{"conj_dunhao_sit1", "查 SIT3 订单", "顺便比较 SIT1 内订单 A、订单 B 的状态", "1", ""},
		{"conj_cn_comma_sit1", "查 SIT3 订单", "顺便比较 SIT1 内订单 A，订单 B 的状态", "1", ""},
		{"conj_en_comma_sit1", "查 SIT3 订单", "顺便比较 SIT1 内订单 A, 订单 B 的状态", "1", ""},
		{"slash_no_space", "查 SIT3 订单", "顺便比较 SIT1 内订单 A/订单 B 的状态", "1", ""},
		{"slash_missing", "查 SIT3 订单", "顺便比较 SIT2 内订单 A/订单 B 的状态", "", "SIT2"},
		{"slash_exclusive", "查 SIT3 订单", "只在 SIT1 比较订单 A/订单 B", "1", ""},
		{"conj_slash_sit1", "查 SIT3 订单", "顺便比较 SIT1 内订单 A / 订单 B 的状态", "1", ""},
		{"conj_ji_no_nei_sit1", "查 SIT3 订单", "顺便比较 SIT1 订单 A 及订单 B 的状态", "1", ""},
		{"scope_in_sit1_before_verb", "查 SIT3 订单", "顺便在 SIT1 内比较一下订单状态变化", "1", ""},
		{"repeated_same_env_sit1", "查 SIT3 订单", "顺便比较 SIT1 订单 A 和 SIT1 订单 B 的状态", "1", ""},
		{"lexical_and_real_ji_sit1", "查 SIT3 订单", "顺便比较 SIT1 涉及的订单 A 及订单 B 的状态", "1", ""},
		// Ordinary words containing "及" / "同" / "与" / "跟" MUST NOT falsely trigger intra-env pair!
		{"lexical_sheji_cross_env", "查 SIT3 订单", "顺便比较下 SIT6 涉及的缓存", "36", ""},
		{"lexical_jishi_cross_env", "查 SIT3 订单", "顺便对比下 SIT6 及时同步状态", "36", ""},
		{"lexical_tiji_cross_env", "查 SIT3 订单", "顺便对比下 SIT6 提及的配置", "36", ""},
		{"lexical_chuji_cross_env", "查 SIT3 订单", "顺便比较下 SIT6 触及的限流", "36", ""},
		{"lexical_laibuji_cross_env", "查 SIT3 订单", "顺便比较下 SIT6 来不及同步的缓存", "36", ""},
		{"lexical_tongbu_cross_env", "查 SIT3 订单", "顺便对比下 SIT6 缓存同步状态", "36", ""},
		{"lexical_canyu_cross_env", "查 SIT3 订单", "顺便对比下 SIT6 参与活动状态", "36", ""},
		{"lexical_genzong_cross_env", "查 SIT3 订单", "顺便对比下 SIT6 订单跟踪状态", "36", ""},
		// Positive cross-env, default-env, and ambiguous multi-env controls.
		{"cross_prep_sit6", "查 SIT3 订单", "和 SIT6 对比一下", "36", ""},
		{"cross_default_env", "查 SIT1 订单", "对比 SIT3 和默认环境", "36", ""},
		{"ambiguous_prev_multi", "对比 SIT1 和 SIT3", "对比 SIT6 和上个环境", "6", "歧义"},
	}

	totalCalls := 0
	for i, tc := range cases {
		u := fmt.Sprintf("r7u%02d", i)
		for j, q := range []string{tc.first, tc.second, "继续查"} {
			sendMsg(b, tr, "g", "group", u, fmt.Sprintf("%s-%d", u, j+1), q, "")
			totalCalls++
			calls := a.snapshotCalls()
			if len(calls) != totalCalls {
				t.Fatalf("%s turn %d: missing call", tc.name, j+1)
			}
			r := calls[len(calls)-1]
			if _, ok := r.ReadOnlyMCP["gitnexus"]; !ok {
				t.Fatalf("%s turn %d: missing general gitnexus", tc.name, j+1)
			}
			if j == 0 {
				continue
			}
			if got := mountedIDs(r); got != tc.want {
				t.Errorf("%s (%s -> %s, turn %d) got=%q want=%q note=%q", tc.name, tc.first, tc.second, j+1, got, tc.want, r.PromptInput.ActiveEnvNote)
			}
			if tc.wantNote != "" && !strings.Contains(r.PromptInput.ActiveEnvNote, tc.wantNote) {
				if j == 1 || tc.wantNote == "SIT2" {
					t.Errorf("%s turn %d missing expected note %q in %q", tc.name, j+1, tc.wantNote, r.PromptInput.ActiveEnvNote)
				}
			}
		}
	}
}
