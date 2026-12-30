package bot

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/workspace"
)

// setupSlowGitRepo creates a local git repository and configures an origin HTTP
// remote backed by a blocking httptest server so real `git fetch` blocks until
// its context is cancelled.
func setupSlowGitRepo(t *testing.T) (repoDir string, fetchStarted <-chan struct{}, stopServer func()) {
	t.Helper()
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	t.Setenv("no_proxy", "127.0.0.1,localhost")

	repoDir = t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}
	run("init", "-b", "main")
	run("-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "initial")

	started := make(chan struct{})
	var startOnce sync.Once
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startOnce.Do(func() { close(started) })
		select {
		case <-r.Context().Done():
		case <-release:
		case <-time.After(15 * time.Second):
		}
	}))
	stopFn := func() {
		select {
		case <-release:
		default:
			close(release)
		}
		srv.Close()
	}
	t.Cleanup(stopFn)

	return repoDir, started, func() {
		run("config", "http.proxy", "")
		run("remote", "add", "origin", srv.URL+"/repo.git")
	}
}

func TestSlowGitAutoTTLSyncStopAndStatusReturnQuickly(t *testing.T) {
	b, adp, tr := fixture(t)
	repoDir, fetchStarted, attachSlowOrigin := setupSlowGitRepo(t)
	b.cfg.Repos["alpha"] = repoDir
	b.cfg.Sync.TTLMinutes = 5

	dispatch(b, tr, "init-1", "owner", "/init alpha main")
	if !strings.Contains(tr.latest(), "初始化完成") {
		t.Fatalf("expected /init success, got %q", tr.latest())
	}

	// Attach blocking HTTP remote after initial local worktree creation, then expire TTL.
	attachSlowOrigin()
	if err := b.store.UpdateGroupLastSync("g", time.Now().Add(-10*time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}

	trTurn := &faultTransport{}
	turnDone := make(chan struct{})
	go func() {
		defer close(turnDone)
		dispatch(b, trTurn, "turn-slow", "alice", "查一下下单逻辑")
	}()

	select {
	case <-fetchStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("git fetch did not start during TTL auto-sync")
	}

	// While TTL auto-sync is blocked in network git fetch, /status, /help, and /stop
	// must NOT block on room.mu and must return within 500ms.
	trStatus := &faultTransport{}
	t0 := time.Now()
	dispatch(b, trStatus, "cmd-status", "alice", "/status")
	statusDur := time.Since(t0)
	if statusDur >= 500*time.Millisecond {
		t.Fatalf("/status blocked during slow git TTL sync: took %v", statusDur)
	}
	if !strings.Contains(trStatus.latest(), "群状态") {
		t.Fatalf("unexpected /status reply during sync: %q", trStatus.latest())
	}

	trHelp := &faultTransport{}
	tHelp := time.Now()
	dispatch(b, trHelp, "cmd-help", "alice", "/help")
	if d := time.Since(tHelp); d >= 500*time.Millisecond {
		t.Fatalf("/help blocked during slow git TTL sync: took %v", d)
	}

	trStop := &faultTransport{}
	tStop := time.Now()
	dispatch(b, trStop, "cmd-stop", "alice", "/stop")
	stopDur := time.Since(tStop)
	if stopDur >= 500*time.Millisecond {
		t.Fatalf("/stop blocked during slow git TTL sync: took %v", stopDur)
	}
	if !strings.Contains(trStop.latest(), "已请求停止") {
		t.Fatalf("expected /stop to cancel active syncing turn, got %q", trStop.latest())
	}

	select {
	case <-turnDone:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked TTL sync turn did not exit promptly after /stop")
	}

	if len(adp.calls) != 0 {
		t.Fatalf("cancelled turn should never invoke agent, got %d calls", len(adp.calls))
	}
	if snap := b.sched.Stats("g"); snap.ActiveGlobal != 0 || snap.QueuedGlobal != 0 {
		t.Fatalf("scheduler slot leaked after /stop during git sync: %+v", snap)
	}
	room := b.room("g")
	if !room.code.TryLock() {
		t.Fatal("room.code remained locked after cancelled git sync")
	}
	room.code.Unlock()
}

func TestSlowGitManualSyncStopAndStatusReturnQuickly(t *testing.T) {
	b, _, tr := fixture(t)
	repoDir, fetchStarted, attachSlowOrigin := setupSlowGitRepo(t)
	b.cfg.Repos["alpha"] = repoDir

	dispatch(b, tr, "init-1", "owner", "/init alpha main")
	if !strings.Contains(tr.latest(), "初始化完成") {
		t.Fatalf("expected /init success, got %q", tr.latest())
	}
	attachSlowOrigin()

	trSync := &faultTransport{}
	syncDone := make(chan struct{})
	go func() {
		defer close(syncDone)
		dispatch(b, trSync, "cmd-sync", "owner", "/sync")
	}()

	select {
	case <-fetchStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("manual /sync git fetch did not start")
	}

	trStatus := &faultTransport{}
	tStatus := time.Now()
	dispatch(b, trStatus, "cmd-status", "owner", "/status")
	if d := time.Since(tStatus); d >= 500*time.Millisecond {
		t.Fatalf("/status blocked during manual /sync: took %v", d)
	}
	if !strings.Contains(trStatus.latest(), "群状态") {
		t.Fatalf("unexpected /status reply during manual /sync: %q", trStatus.latest())
	}

	trStop := &faultTransport{}
	tStop := time.Now()
	dispatch(b, trStop, "cmd-stop", "owner", "/stop")
	if d := time.Since(tStop); d >= 500*time.Millisecond {
		t.Fatalf("/stop blocked during manual /sync: took %v", d)
	}
	if !strings.Contains(trStop.latest(), "已请求停止") {
		t.Fatalf("expected /stop to cancel manual /sync, got %q", trStop.latest())
	}

	select {
	case <-syncDone:
	case <-time.After(2 * time.Second):
		t.Fatal("manual /sync did not abort promptly after /stop")
	}
	if !strings.Contains(trSync.latest(), "已取消") {
		t.Fatalf("expected cancelled /sync message, got %q", trSync.latest())
	}

	room := b.room("g")
	if !room.code.TryLock() {
		t.Fatal("room.code remained locked after cancelled manual /sync")
	}
	room.code.Unlock()
}

func TestSlowGitInitStopAndStatusReturnQuickly(t *testing.T) {
	b, _, _ := fixture(t)
	repoDir, fetchStarted, attachSlowOrigin := setupSlowGitRepo(t)
	attachSlowOrigin()
	b.cfg.Repos["alpha"] = repoDir

	trInit := &faultTransport{}
	initDone := make(chan struct{})
	go func() {
		defer close(initDone)
		dispatch(b, trInit, "cmd-init", "owner", "/init alpha main")
	}()

	select {
	case <-fetchStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("/init git fetch did not start")
	}

	trStatus := &faultTransport{}
	tStatus := time.Now()
	dispatch(b, trStatus, "cmd-status", "owner", "/status")
	if d := time.Since(tStatus); d >= 500*time.Millisecond {
		t.Fatalf("/status blocked during slow /init: took %v", d)
	}

	trStop := &faultTransport{}
	tStop := time.Now()
	dispatch(b, trStop, "cmd-stop", "owner", "/stop")
	if d := time.Since(tStop); d >= 500*time.Millisecond {
		t.Fatalf("/stop blocked during slow /init: took %v", d)
	}
	if !strings.Contains(trStop.latest(), "已请求停止") {
		t.Fatalf("expected /stop to cancel slow /init, got %q", trStop.latest())
	}

	select {
	case <-initDone:
	case <-time.After(2 * time.Second):
		t.Fatal("slow /init did not abort promptly after /stop")
	}
	if !strings.Contains(trInit.latest(), "已取消") {
		t.Fatalf("expected cancelled /init reply, got %q", trInit.latest())
	}

	room := b.room("g")
	if !room.code.TryLock() {
		t.Fatal("room.code remained locked after cancelled /init")
	}
	room.code.Unlock()
}

func TestReloadConfigHotUpdatesOpenCodeAndRestartNotes(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	cfgPath := filepath.Join(tmp, "config.yaml")

	writeYAML := func(body string) {
		t.Helper()
		if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	initialYAML := fmt.Sprintf(`data_dir: %q
project_root: %q
admins: ["admin1"]
admin_display_name: "旧负责人"
default_agent: "opencode"
group_mode: "restricted"
bots:
  - name: "main"
    bot_id: "b1"
    bot_secret: "secret-v1"
    default_agent: "opencode"
concurrency:
  max_global: 2
  max_per_group: 1
  max_queue_per_user: 1
  rate_limit_per_min: 1
  max_warm_sessions: 2
  warm_idle_minutes: 5
agents:
  claude:
    model: "claude-sonnet"
  codex:
    model: "gpt-5"
  opencode:
    model: "openai/gpt-5"
    agent_name: "reviewer"
observability:
  health_addr: "127.0.0.1:18900"
logging:
  level: "info"
  max_size_mb: 10
  max_backups: 3
`, filepath.ToSlash(dataDir), filepath.ToSlash(tmp))
	writeYAML(initialYAML)

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(tmp, "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	wsMgr := workspace.NewManager(cfg.DataDir, cfg.AdminDisplayName)
	eng := agent.NewEngine(cfg.Agents, agent.PoolOptions{MaxSessions: 0})
	defer eng.Close()
	eng.Register(&fakeAdapter{name: "opencode", display: "OpenCode"})

	b, err := New(cfg, st, wsMgr, eng)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Stop()
	b.SetConfigPath(cfgPath)

	tr := &mockTransport{}
	sendMsg(b, tr, "g-oc", "group", "admin1", "oc-init", "/init", "")
	sendMsg(b, tr, "g-oc", "group", "admin1", "oc-status-1", "/status", "")
	if got := tr.latest(); !strings.Contains(got, "opencode") || !strings.Contains(got, "openai/gpt-5 · reviewer") {
		t.Fatalf("/status missing opencode default model: %q", got)
	}

	// Exhaust initial RateLimitPerMin=1 for non-admin user.
	if !b.sched.AllowRate("g-oc", "u1", false) {
		t.Fatal("expected first rate check to pass")
	}
	if b.sched.AllowRate("g-oc", "u1", false) {
		t.Fatal("expected second rate check to be blocked at initial limit=1")
	}

	// 1. Hot-reloadable changes only -> NO restart notes; scheduler, workspace, and opencode summary update immediately.
	hotYAML := fmt.Sprintf(`data_dir: %q
project_root: %q
admins: ["admin1"]
admin_display_name: "新负责人"
default_agent: "opencode"
group_mode: "restricted"
bots:
  - name: "main"
    bot_id: "b1"
    bot_secret: "secret-v1"
    default_agent: "opencode"
concurrency:
  max_global: 4
  max_per_group: 3
  max_queue_per_user: 4
  rate_limit_per_min: 10
  max_warm_sessions: 2
  warm_idle_minutes: 5
agents:
  claude:
    model: "claude-sonnet"
  codex:
    model: "gpt-5"
  opencode:
    model: "anthropic/claude-sonnet"
observability:
  health_addr: "127.0.0.1:18900"
logging:
  level: "info"
  max_size_mb: 10
  max_backups: 3
`, filepath.ToSlash(dataDir), filepath.ToSlash(tmp))
	writeYAML(hotYAML)

	summary, err := b.ReloadConfig()
	if err != nil {
		t.Fatalf("hot ReloadConfig failed: %v", err)
	}
	if !strings.Contains(summary, "OpenCode：`anthropic/claude-sonnet`") {
		t.Fatalf("ReloadConfig summary missing OpenCode model: %q", summary)
	}
	if got := b.StatusSnapshot(); got["restart_required"] != false || got["loaded_files"] != b.config().LoadedFiles {
		t.Fatal("hot reload did not update management status")
	}
	if strings.Contains(summary, "需重启生效") {
		t.Fatalf("hot-only reload should not emit restart warning: %q", summary)
	}
	if got := wsMgr.AdminDisplayName(); got != "新负责人" {
		t.Fatalf("workspace AdminDisplayName not updated on reload: got %q", got)
	}
	if tmpl := wsMgr.DefaultContextTemplate("demo", "main", ""); !strings.Contains(tmpl, "@新负责人") {
		t.Fatalf("DefaultContextTemplate did not use updated admin display name: %q", tmpl)
	}
	if !b.sched.AllowRate("g-oc", "u1", false) {
		t.Fatal("scheduler RateLimitPerMin was not updated on ReloadConfig")
	}
	sendMsg(b, tr, "g-oc", "group", "admin1", "oc-status-2", "/status", "")
	if got := tr.latest(); !strings.Contains(got, "anthropic/claude-sonnet") {
		t.Fatalf("/status did not reflect reloaded opencode model: %q", got)
	}

	// 2. Restart-required fields changed -> notes accurately report every changed restart-only section and preserve live values.
	restartYAML := fmt.Sprintf(`data_dir: %q
project_root: %q
admins: ["admin1"]
admin_display_name: "新负责人"
default_agent: "opencode"
group_mode: "restricted"
bots:
  - name: "main"
    bot_id: "b1"
    bot_secret: "secret-v2"
    default_agent: "opencode"
  - name: "extra"
    bot_id: "b2"
    bot_secret: "secret-b2"
    default_agent: "opencode"
concurrency:
  max_global: 4
  max_per_group: 3
  max_queue_per_user: 4
  rate_limit_per_min: 10
  max_warm_sessions: 8
  warm_idle_minutes: 30
agents:
  opencode:
    model: "anthropic/claude-sonnet"
observability:
  health_addr: "127.0.0.1:19999"
logging:
  level: "debug"
  file: %q
  max_size_mb: 50
  max_backups: 9
`, filepath.ToSlash(filepath.Join(tmp, "other-data")), filepath.ToSlash(tmp), filepath.ToSlash(filepath.Join(tmp, "custom.log")))
	writeYAML(restartYAML)

	summary2, err := b.ReloadConfig()
	if err != nil {
		t.Fatalf("restart-fields ReloadConfig failed: %v", err)
	}
	for _, want := range []string{
		"data_dir 变更需重启生效",
		"observability.health_addr 变更需重启生效",
		"logging.level/logging.file/logging.max_size_mb/logging.max_backups 变更需重启生效",
		"机器人增删/改名/连接身份变更需重启生效",
		"bot_secret 变更需重启生效",
	} {
		if !strings.Contains(summary2, want) {
			t.Fatalf("ReloadConfig summary missing %q:\n%s", want, summary2)
		}
	}
	if strings.Contains(summary2, "max_warm_sessions") || strings.Contains(summary2, "warm_idle_minutes") {
		t.Fatalf("warm pool options should hot-reload without restart note:\n%s", summary2)
	}
	if b.StatusSnapshot()["restart_required"] != true {
		t.Fatal("restart-only changes must remain visible in management")
	}
	curCfg := b.config()
	if curCfg.Concurrency.MaxWarmSessions != 8 || curCfg.Concurrency.WarmIdleMinutes != 30 {
		t.Fatalf("warm pool config should hot-reload live values, got %+v", curCfg.Concurrency)
	}
	if ps := eng.PoolStats(); !ps.Enabled || ps.MaxSessions != 8 {
		t.Fatalf("engine pool options were not hot-reloaded, got %+v", ps)
	}
	if curCfg.Observability.HealthAddr != "127.0.0.1:18900" {
		t.Fatalf("restart-only health_addr should preserve running value, got %q", curCfg.Observability.HealthAddr)
	}
	if curCfg.Logging.Level != "info" || curCfg.Logging.MaxSizeMB != 10 || curCfg.Logging.MaxBackups != 3 {
		t.Fatalf("restart-only logging config should preserve running values, got %+v", curCfg.Logging)
	}
}

func TestPairCodeHardeningRotationExpiryAndRecovery(t *testing.T) {
	newUnpairedBot := func(t *testing.T, clock *time.Time) (*Bot, *mockTransport, *[]string) {
		t.Helper()
		tmp := t.TempDir()
		cfg := config.DefaultConfig()
		cfg.DataDir = tmp
		cfg.ProjectRoot = tmp
		cfg.Admins = nil
		cfg.Bots = []config.BotConfig{{Name: "main", BotID: "b1", BotSecret: "s1"}}
		cfg.ApplyDefaults()

		st, err := store.Open(filepath.Join(tmp, "bot.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })

		eng := agent.NewEngine(cfg.Agents, agent.PoolOptions{})
		t.Cleanup(eng.Close)

		b, err := New(cfg, st, workspace.NewManager(tmp, "负责人"), eng)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(b.Stop)

		var rotated []string
		b.adminMu.Lock()
		b.pairNow = func() time.Time { return *clock }
		b.pairExpiresAt = clock.Add(pairCodeTTL)
		b.pairNotify = func(code string) { rotated = append(rotated, code) }
		b.adminMu.Unlock()
		return b, &mockTransport{}, &rotated
	}

	t.Run("five-failures-rotate-code", func(t *testing.T) {
		now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
		b, tr, rotated := newUnpairedBot(t, &now)
		initial := b.PairCode()
		if len(initial) != 6 {
			t.Fatalf("expected 6-digit pair code, got %q", initial)
		}
		wrong := "000000"
		if wrong == initial {
			wrong = "111111"
		}

		// First 4 failures decrement remaining attempts without rotating.
		for i := 1; i <= 4; i++ {
			sendMsg(b, tr, "u1", "single", "u1", fmt.Sprintf("p-fail-%d", i), "/pair "+wrong, "")
			if !strings.Contains(tr.latest(), fmt.Sprintf("还可尝试 %d 次", 5-i)) {
				t.Fatalf("attempt %d unexpected reply: %q", i, tr.latest())
			}
			if b.PairCode() != initial || len(*rotated) != 0 {
				t.Fatalf("code rotated prematurely on attempt %d", i)
			}
		}

		// 5th failure rotates to a new 6-digit code and notifies console.
		sendMsg(b, tr, "u1", "single", "u1", "p-fail-5", "/pair "+wrong, "")
		if !strings.Contains(tr.latest(), "自动轮换") {
			t.Fatalf("5th failure did not report rotation: %q", tr.latest())
		}
		if len(*rotated) != 1 {
			t.Fatalf("expected 1 rotation console notification, got %d", len(*rotated))
		}
		next := b.PairCode()
		if len(next) != 6 || next == initial || next != (*rotated)[0] {
			t.Fatalf("invalid rotated code: initial=%q next=%q notified=%v", initial, next, *rotated)
		}

		// Old code is now rejected.
		sendMsg(b, tr, "u1", "single", "u1", "p-old", "/pair "+initial, "")
		if b.IsAdmin("u1") || !strings.Contains(tr.latest(), "配对码错误") {
			t.Fatalf("old pair code was still accepted: %q", tr.latest())
		}

		// New rotated code succeeds and binds admin.
		sendMsg(b, tr, "u1", "single", "u1", "p-new", "/pair "+next, "")
		if !b.IsAdmin("u1") || !strings.Contains(tr.latest(), "绑定成功") {
			t.Fatalf("rotated pair code failed to bind admin: %q", tr.latest())
		}
		if b.PairCode() != "" {
			t.Fatalf("pair code should be cleared after binding, got %q", b.PairCode())
		}
	})

	t.Run("expired-code-rejected", func(t *testing.T) {
		now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
		b, tr, _ := newUnpairedBot(t, &now)
		code := b.PairCode()
		if code == "" {
			t.Fatal("expected initial pair code")
		}

		// Advance clock past 15-minute TTL.
		now = now.Add(pairCodeTTL + time.Second)
		if got := b.PairCode(); got != "" {
			t.Fatalf("expired PairCode() should be empty, got %q", got)
		}
		sendMsg(b, tr, "u2", "single", "u2", "p-exp", "/pair "+code, "")
		if b.IsAdmin("u2") || !strings.Contains(tr.latest(), "已过期") {
			t.Fatalf("expired pair code was not rejected cleanly: %q", tr.latest())
		}
	})

	t.Run("four-failures-then-valid-succeeds", func(t *testing.T) {
		now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
		b, tr, rotated := newUnpairedBot(t, &now)
		code := b.PairCode()
		wrong := "999999"
		if wrong == code {
			wrong = "888888"
		}
		for i := 1; i <= 4; i++ {
			sendMsg(b, tr, "u3", "single", "u3", fmt.Sprintf("p4-%d", i), "/pair "+wrong, "")
		}
		sendMsg(b, tr, "u3", "single", "u3", "p4-ok", "/pair "+code, "")
		if !b.IsAdmin("u3") || len(*rotated) != 0 {
			t.Fatalf("valid code on 5th try should bind admin without rotation: admin=%v rotated=%v reply=%q", b.IsAdmin("u3"), *rotated, tr.latest())
		}
	})
}
