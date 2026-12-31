package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/scheduler"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/workspace"
)

type botRuntimeConfig struct {
	botID        string
	botSecret    string
	wsURL        string
	defaultAgent string
	allowFrom    []string
}

type Bot struct {
	auditFailures      atomic.Uint64
	reloadMu           sync.Mutex
	accessChecks       map[*activeAccess]struct{} // guarded by cfgMu
	cfgMu              sync.RWMutex
	credentialFilter   *replyCredentials
	cfg                *config.Config
	cfgPath            string
	restartRequired    bool              // guarded by cfgMu, includes changes not applied by /reload
	knownMCPBearerEnvs map[string]string // normalized env var name -> canonical name (names only, never values)
	projectIndex       projectCatalog
	store              *store.Store
	ws                 *workspace.Manager
	engine             *agent.Engine
	sched              *scheduler.Scheduler

	liveBots          map[string]botRuntimeConfig // running connection name -> active policy
	clients           []*wecom.Client
	statusMu          sync.Mutex
	connectionStatus  map[string]string // last safe diagnostic per running bot
	statsCacheMu      sync.Mutex
	cachedStats7d     *store.StatsSummary
	cachedStatsExpiry time.Time

	adminMu          sync.RWMutex
	configAdmins     map[string]bool
	pairedAdmins     map[string]bool
	positions        positionCache
	grants           grantState
	takeovers        takeoverState
	skillGrants      skillGrantManager
	pairCode         string
	pairExpiresAt    time.Time
	pairFailures     int
	pairNow          func() time.Time
	pairNotify       func(newCode string)
	pinPreCommitHook func()

	batches  sync.Map // (bot, chat, user) -> waiting attachment
	rooms    sync.Map // chat ID -> *roomState
	stopOnce sync.Once
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

func (b *Bot) SetConfigPath(path string) {
	b.cfgMu.Lock()
	b.cfgPath = strings.TrimSpace(path)
	b.cfgMu.Unlock()
}

func (b *Bot) config() *config.Config {
	b.cfgMu.RLock()
	c := b.cfg
	b.cfgMu.RUnlock()
	return c
}

func envVarNormKey(k string) string {
	if runtime.GOOS == "windows" {
		return strings.ToUpper(k)
	}
	return k
}

func (b *Bot) recordMCPBearerEnvsLocked(names []string) {
	if b.knownMCPBearerEnvs == nil {
		b.knownMCPBearerEnvs = make(map[string]string, len(names))
	}
	for _, k := range names {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		nk := envVarNormKey(k)
		if _, exists := b.knownMCPBearerEnvs[nk]; !exists {
			b.knownMCPBearerEnvs[nk] = k
		}
	}
}

// configAndDroppedEnvVars atomically snapshots the active config alongside the
// immutable, sorted union of all current and previously configured ReadOnlyMCP
// bearer env var names so deleting or renaming a server via /reload never
// re-exposes an old host credential variable to scoped subprocesses.
func (b *Bot) configAndDroppedEnvVars() (*config.Config, []string) {
	// A reload publishes policy first to revoke running work. New and
	// previously queued turns must wait for the adapters and pool to catch up.
	// Never hold this barrier during a turn or while calling access checks.
	b.reloadMu.Lock()
	defer b.reloadMu.Unlock()
	b.cfgMu.RLock()
	c := b.cfg
	seen := make(map[string]string, len(b.knownMCPBearerEnvs)+len(c.ReadOnlyMCP))
	for nk, name := range b.knownMCPBearerEnvs {
		seen[nk] = name
	}
	b.cfgMu.RUnlock()
	for _, k := range c.ReadOnlyMCPBearerEnvVars() {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		nk := envVarNormKey(k)
		if _, exists := seen[nk]; !exists {
			seen[nk] = k
		}
	}
	if len(seen) == 0 {
		return c, nil
	}
	out := make([]string, 0, len(seen))
	for _, name := range seen {
		out = append(out, name)
	}
	slices.Sort(out)
	return c, out
}

// ReloadConfig reloads non-connection settings from config.yaml on disk without
// dropping live WeCom WebSocket sessions.
func (b *Bot) ReloadConfig() (string, error) {
	return b.reloadConfig("", "")
}

func (b *Bot) reloadConfig(actor, botName string) (string, error) {
	b.reloadMu.Lock()
	defer b.reloadMu.Unlock()
	if actor != "" && (!b.IsAdmin(actor) || !b.allowBotUser(botName, actor)) {
		return "", errors.New("管理员权限已变更，未重载配置")
	}
	b.cfgMu.RLock()
	path := b.cfgPath
	cur := b.cfg
	curLiveBots := make(map[string]botRuntimeConfig, len(b.liveBots))
	for name, rt := range b.liveBots {
		curLiveBots[name] = botRuntimeConfig{
			botID:        rt.botID,
			botSecret:    rt.botSecret,
			wsURL:        rt.wsURL,
			defaultAgent: rt.defaultAgent,
			allowFrom:    append([]string(nil), rt.allowFrom...),
		}
	}
	b.cfgMu.RUnlock()
	if path == "" {
		return "", errors.New("未绑定配置文件路径，无法热重载")
	}
	fresh, err := config.Load(path)
	if err != nil {
		return "", err
	}
	if err := fresh.ValidateForRun(); err != nil {
		return "", err
	}
	if err := b.engine.ValidateGroupDefaults(fresh); err != nil {
		return "", err
	}
	nextPairedAdmins, err := b.loadPairedAdmins()
	if err != nil {
		return "", err
	}
	var notes []string
	if !samePath(fresh.DataDir, cur.DataDir) {
		fresh.DataDir = cur.DataDir
		notes = append(notes, "data_dir 变更需重启生效")
	}

	if strings.TrimSpace(fresh.Observability.HealthAddr) != strings.TrimSpace(cur.Observability.HealthAddr) {
		fresh.Observability.HealthAddr = cur.Observability.HealthAddr
		notes = append(notes, "observability.health_addr 变更需重启生效")
	}

	var logChanged []string
	if !strings.EqualFold(strings.TrimSpace(fresh.Logging.Level), strings.TrimSpace(cur.Logging.Level)) {
		logChanged = append(logChanged, "logging.level")
	}
	if !samePath(effectiveLogFile(fresh), effectiveLogFile(cur)) {
		logChanged = append(logChanged, "logging.file")
	}
	if fresh.Logging.MaxSizeMB != cur.Logging.MaxSizeMB {
		logChanged = append(logChanged, "logging.max_size_mb")
	}
	if fresh.Logging.MaxBackups != cur.Logging.MaxBackups {
		logChanged = append(logChanged, "logging.max_backups")
	}
	if len(logChanged) > 0 {
		fresh.Logging = cur.Logging
		notes = append(notes, strings.Join(logChanged, "/")+" 变更需重启生效")
	}

	freshByName := make(map[string]config.BotConfig, len(fresh.Bots))
	for _, bc := range fresh.Bots {
		freshByName[bc.Name] = bc
	}
	nextLiveBots := make(map[string]botRuntimeConfig, len(curLiveBots))
	botConnChanged := false
	botSecretChanged := false
	for name, oldRT := range curLiveBots {
		bc, exists := freshByName[name]
		if exists &&
			(oldRT.botID == "" || bc.BotID == oldRT.botID) &&
			(oldRT.wsURL == "" || bc.WSURL == oldRT.wsURL) {
			nextRT := oldRT
			nextRT.defaultAgent = bc.DefaultAgent
			nextRT.allowFrom = append([]string(nil), bc.AllowFrom...)
			if oldRT.botSecret != "" && bc.BotSecret != oldRT.botSecret {
				botSecretChanged = true
			}
			nextLiveBots[name] = nextRT
		} else {
			// Running connection was renamed, removed, or had its endpoint/bot_id
			// changed; preserve its active restriction until process restart.
			nextLiveBots[name] = oldRT
			botConnChanged = true
		}
	}
	if len(curLiveBots) > 0 {
		for _, bc := range fresh.Bots {
			if _, existed := curLiveBots[bc.Name]; !existed {
				botConnChanged = true
			}
		}
	}
	if botConnChanged {
		notes = append(notes, "机器人增删/改名/连接身份变更需重启生效（已运行连接保留原白名单与默认引擎）")
	}
	if botSecretChanged {
		notes = append(notes, "bot_secret 变更需重启生效")
	}

	nextConfigAdmins := make(map[string]bool, len(fresh.Admins))
	for _, a := range fresh.Admins {
		if t := strings.TrimSpace(a); t != "" {
			nextConfigAdmins[t] = true
		}
	}

	b.credentialFilter.configure(fresh, nextLiveBots)
	b.cfgMu.Lock()
	b.recordMCPBearerEnvsLocked(b.cfg.ReadOnlyMCPBearerEnvVars())
	b.recordMCPBearerEnvsLocked(fresh.ReadOnlyMCPBearerEnvVars())
	b.cfg = fresh
	b.restartRequired = len(notes) > 0
	b.liveBots = nextLiveBots
	checks := make([]*activeAccess, 0, len(b.accessChecks))
	for check := range b.accessChecks {
		checks = append(checks, check)
	}
	var revokedAdmins []string
	b.adminMu.Lock()
	for uid := range b.configAdmins {
		if !nextConfigAdmins[uid] && !nextPairedAdmins[uid] {
			revokedAdmins = append(revokedAdmins, uid)
		}
	}
	for uid := range b.pairedAdmins {
		if !nextConfigAdmins[uid] && !nextPairedAdmins[uid] {
			revokedAdmins = append(revokedAdmins, uid)
		}
	}
	b.configAdmins = nextConfigAdmins
	b.pairedAdmins = nextPairedAdmins
	if len(b.configAdmins)+len(b.pairedAdmins) > 0 {
		b.pairCode = ""
		b.pairExpiresAt = time.Time{}
		b.pairFailures = 0
	}
	b.adminMu.Unlock()
	b.cfgMu.Unlock()
	for _, check := range checks {
		if !check.valid() {
			check.cancel()
		}
	}
	b.grants.reset()

	for _, uid := range revokedAdmins {
		b.evictExecUserAllChats(uid)
		b.sched.CancelUserAllChats(uid)
		if b.engine != nil {
			b.engine.EvictUserAllChats(uid)
		}
	}
	if !fresh.AdminGroupTakeover {
		b.clearAllTakeovers(true)
	}

	if b.engine != nil {
		b.engine.UpdateConfig(fresh.Agents)
		b.engine.UpdatePoolOptions(agent.PoolOptions{
			MaxSessions: fresh.Concurrency.MaxWarmSessions,
			IdleTTL:     time.Duration(fresh.Concurrency.WarmIdleMinutes) * time.Minute,
		})
	}
	if b.sched != nil {
		b.sched.UpdateOptions(scheduler.Options{
			MaxGlobal:       fresh.Concurrency.MaxGlobal,
			MaxPerGroup:     fresh.Concurrency.MaxPerGroup,
			MaxQueuePerUser: fresh.Concurrency.MaxQueuePerUser,
			RateLimitPerMin: fresh.Concurrency.RateLimitPerMin,
		})
	}
	if b.ws != nil {
		b.ws.SetAdminDisplayName(fresh.AdminDisplayName)
	}

	var models []string
	if b.engine != nil {
		for _, name := range b.engine.Names() {
			profile := agent.ResolveProfile(fresh.Agents, name, "", "")
			models = append(models, fmt.Sprintf("%s：`%s`", b.engine.DisplayName(name), profile.Label()))
		}
	}
	summary := fmt.Sprintf(
		"✅ **配置热重载完成**（已清理空闲热会话，下轮提问立即生效）\n"+
			"- 默认引擎：`%s` | 群模式：`%s`\n"+
			"- %s\n"+
			"- 仓库别名：%d 个 | 受控 MCP：%d 个 | 受控参考技能：%d 个",
		fresh.DefaultAgent, fresh.GroupMode, strings.Join(models, " | "),
		len(fresh.Repos), len(fresh.ReadOnlyMCP), len(fresh.ReadOnlySkills),
	)
	if mode := fresh.NativeGroupMode(); mode != "" {
		notes = append(notes, mode.Notice())
	}
	if len(notes) > 0 {
		summary += "\n- 提示：" + strings.Join(notes, "；")
	}
	slog.Info("reloaded config", "path", path, "default_agent", fresh.DefaultAgent, "group_mode", fresh.GroupMode, "mcp", len(fresh.ReadOnlyMCP), "repos", len(fresh.Repos), "revoked_admins", len(revokedAdmins))
	return summary, nil
}

func (b *Bot) loadPairedAdmins() (map[string]bool, error) {
	out := make(map[string]bool)
	raw, err := b.store.GetKV("paired_admins")
	if err != nil {
		return nil, err
	}
	if raw == "" {
		return out, nil
	}
	var saved []string
	if json.Unmarshal([]byte(raw), &saved) != nil {
		return nil, errors.New("管理员记录无效")
	}
	for _, a := range saved {
		if t := strings.TrimSpace(a); t != "" {
			out[t] = true
		}
	}
	return out, nil
}

func New(cfg *config.Config, st *store.Store, wsMgr *workspace.Manager, eng *agent.Engine) (*Bot, error) {
	if err := eng.ValidateGroupDefaults(cfg); err != nil {
		return nil, err
	}
	b := &Bot{
		cfg:                cfg,
		credentialFilter:   credentialFilter(cfg, nil),
		knownMCPBearerEnvs: make(map[string]string),
		store:              st,
		ws:                 wsMgr,
		engine:             eng,
		liveBots:           make(map[string]botRuntimeConfig, len(cfg.Bots)),
		configAdmins:       make(map[string]bool, len(cfg.Admins)),
		pairedAdmins:       make(map[string]bool),
		sched: scheduler.New(scheduler.Options{
			MaxGlobal:       cfg.Concurrency.MaxGlobal,
			MaxPerGroup:     cfg.Concurrency.MaxPerGroup,
			MaxQueuePerUser: cfg.Concurrency.MaxQueuePerUser,
			RateLimitPerMin: cfg.Concurrency.RateLimitPerMin,
		}),
	}
	b.recordMCPBearerEnvsLocked(cfg.ReadOnlyMCPBearerEnvVars())
	for _, a := range cfg.Admins {
		if t := strings.TrimSpace(a); t != "" {
			b.configAdmins[t] = true
		}
	}
	paired, err := b.loadPairedAdmins()
	if err != nil {
		return nil, err
	}
	b.pairedAdmins = paired
	if len(b.configAdmins) == 0 && len(b.pairedAdmins) == 0 {
		b.pairCode, err = generatePairCode()
		if err != nil {
			return nil, err
		}
		// The first accepted subscription starts the pairing window.
	}
	for _, bc := range cfg.Bots {
		b.liveBots[bc.Name] = botRuntimeConfig{
			botID:        bc.BotID,
			botSecret:    bc.BotSecret,
			wsURL:        bc.WSURL,
			defaultAgent: bc.DefaultAgent,
			allowFrom:    append([]string(nil), bc.AllowFrom...),
		}
	}
	b.initSkillGrantsOnStartup()
	return b, nil
}

// Before the first message can fetch a shared branch, give every persisted
// pre-upgrade binding a chance to verify its still-local tracking ref.
func (b *Bot) bootstrapWorktrees(parent context.Context) {
	groups, err := b.store.ListGroups()
	if err != nil {
		slog.Warn("could not load groups for worktree verification")
		return
	}
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	failed := 0
	for _, g := range groups {
		for _, p := range projects(g) {
			if p.Dir == "" || p.Branch == "" || p.Repo == "" {
				continue
			}
			if ctx.Err() != nil {
				slog.Warn("startup worktree verification interrupted")
				return
			}
			if err := b.ws.BootstrapSnapshot(ctx, g.ChatID, p.Repo, p.Dir, p.Branch); err != nil {
				failed++
			}
		}
	}
	if failed > 0 {
		slog.Warn("worktrees require verification at next use", "count", failed)
	}
}

// Start connects all configured WeCom bots and starts background maintenance.
func (b *Bot) Start(parent context.Context) error {
	ctx, cancel := context.WithCancel(parent)
	b.cancel = cancel
	b.bootstrapWorktrees(ctx)

	for _, bc := range b.cfg.Bots {
		bc := bc
		b.cfgMu.Lock()
		if _, exists := b.liveBots[bc.Name]; !exists {
			b.liveBots[bc.Name] = botRuntimeConfig{
				botID:        bc.BotID,
				botSecret:    bc.BotSecret,
				wsURL:        bc.WSURL,
				defaultAgent: bc.DefaultAgent,
				allowFrom:    append([]string(nil), bc.AllowFrom...),
			}
		}
		b.cfgMu.Unlock()
		client := wecom.NewClient(wecom.ClientOptions{
			Name:      bc.Name,
			BotID:     bc.BotID,
			BotSecret: bc.BotSecret,
			WSURL:     bc.WSURL,
			OnMessage: func(c *wecom.Client, m *wecom.IncomingMessage) {
				b.HandleMessage(ctx, c, m)
			},
			OnFeedback: func(_ *wecom.Client, ev *wecom.FeedbackEvent) {
				b.HandleFeedback(ev)
			},
			OnEnterChat: func(c *wecom.Client, ev *wecom.EnterChatEvent) {
				b.HandleEnterChat(ctx, c, ev)
			},
			OnStatus: b.onConnectionStatus,
		})
		if err := client.Start(ctx); err != nil {
			cancel()
			return fmt.Errorf("start bot %s: %w", bc.Name, err)
		}
		b.clients = append(b.clients, client)
	}

	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		b.maintenanceLoop(ctx)
	}()
	return nil
}

func (b *Bot) Stop() {
	b.stopOnce.Do(func() {
		b.grants.reset()
		b.clearAllTakeovers(false)
		b.stopSkillGrantTimers()
		if b.cancel != nil {
			b.cancel()
		}
		b.sched.Close()
		if b.engine != nil {
			b.engine.Close()
		}
		for _, c := range b.clients {
			_ = c.Stop()
		}
		b.wg.Wait()
	})
}

// Healthy returns true if at least one configured WeCom bot connection is online.
func (b *Bot) Healthy() bool {
	for _, c := range b.clients {
		if c.Connected() {
			return true
		}
	}
	return false
}

// StatusSnapshot returns structured runtime metrics for the loopback /status endpoint.
func (b *Bot) StatusSnapshot() map[string]any {
	b.cfgMu.RLock()
	cfg, restart := b.cfg, b.restartRequired
	b.cfgMu.RUnlock()
	bots := make(map[string]bool, len(b.clients))
	online := 0
	for _, c := range b.clients {
		on := c.Connected()
		bots[c.Name()] = on
		if on {
			online++
		}
	}
	degraded := len(b.clients) > 0 && online < len(b.clients)
	b.statusMu.Lock()
	diags := make(map[string]string, len(b.connectionStatus))
	for name, line := range b.connectionStatus {
		diags[name] = wecom.RedactSecrets(line)
	}
	b.statusMu.Unlock()
	snap := b.sched.Stats("")
	out := map[string]any{
		"bots":             bots,
		"degraded":         degraded,
		"bot_diagnostics":  diags,
		"loaded_files":     cfg.LoadedFiles,
		"restart_required": restart,
		"default_agent":    cfg.DefaultAgent,
		"group_mode":       cfg.GroupMode,
		"scheduler": map[string]int{
			"active_global": snap.ActiveGlobal,
			"queued_global": snap.QueuedGlobal,
			"max_global":    cfg.Concurrency.MaxGlobal,
		},
		"warm_pool":            b.engine.PoolStats(),
		"audit_write_failures": b.auditFailures.Load(),
	}
	if sum, err := b.queryStats7dCached(); err == nil {
		out["stats_7d"] = sum
	}
	return out
}

func (b *Bot) queryStats7dCached() (*store.StatsSummary, error) {
	b.statsCacheMu.Lock()
	defer b.statsCacheMu.Unlock()
	now := b.now()
	if b.cachedStats7d != nil && now.Before(b.cachedStatsExpiry) {
		cloned := *b.cachedStats7d
		cloned.ByAgent = slices.Clone(b.cachedStats7d.ByAgent)
		return &cloned, nil
	}
	sum, err := b.store.QueryStats(now.AddDate(0, 0, -7))
	if err != nil {
		return nil, err
	}
	b.cachedStats7d = sum
	b.cachedStatsExpiry = now.Add(5 * time.Second)
	cloned := *sum
	cloned.ByAgent = slices.Clone(sum.ByAgent)
	return &cloned, nil
}

func (b *Bot) onConnectionStatus(name, status string, err error) {
	detail := wecom.ConnectionHint(status, err)
	path := filepath.Join(b.config().DataDir, "status.txt")
	// Multiple bots can come online concurrently. Avoid overwriting another
	// bot's diagnostic or repeatedly printing the same recovery steps.
	b.statusMu.Lock()
	if b.connectionStatus == nil {
		b.connectionStatus = make(map[string]string)
	}
	line := fmt.Sprintf("[%q] %s  %s", name, status, detail)
	if b.connectionStatus[name] != line {
		b.connectionStatus[name] = line
		fmt.Println(line)
	}
	lines := make([]string, 0, len(b.connectionStatus))
	for _, entry := range b.connectionStatus {
		lines = append(lines, entry)
	}
	slices.Sort(lines)
	summary := time.Now().Format("2006-01-02 15:04:05") + "\n" + strings.Join(lines, "\n") + "\n"
	if writeErr := os.WriteFile(path, []byte(summary), 0o600); writeErr != nil {
		slog.Warn("无法更新本机连接状态文件", "err", writeErr)
	}
	b.statusMu.Unlock()
	if status == "connected" {
		b.startPairing()
	}
}

func (b *Bot) maintenanceLoop(ctx context.Context) {
	first := time.NewTimer(2 * time.Minute)
	defer first.Stop()
	select {
	case <-ctx.Done():
		return
	case <-first.C:
		b.runCleanupOnce()
	}

	ticker := time.NewTicker(6 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.runCleanupOnce()
		}
	}
}

func (b *Bot) runCleanupOnce() {
	cfg := b.config()
	tmpAge := time.Duration(cfg.Sync.CleanupTmpDays) * 24 * time.Hour
	if n, err := b.ws.CleanupOldTmp(tmpAge); err != nil {
		slog.Warn("could not fully clean temporary directories", "removed", n, "error", err)
	} else if n > 0 {
		slog.Info("cleaned expired tmp dirs", "count", n)
	}
	sessAge := time.Duration(cfg.Sync.CleanupSessionDays) * 24 * time.Hour
	if n, err := b.store.PruneColdSessions(time.Now().Add(-sessAge)); err == nil && n > 0 {
		slog.Info("pruned cold sessions", "count", n)
	}
	if n, err := b.ws.CleanupPrivateHomes(sessAge); err != nil {
		slog.Warn("could not fully clean private session homes", "removed", n, "error", err)
	} else if n > 0 {
		slog.Info("cleaned expired private session homes", "count", n)
	}
	_, _ = b.store.PruneDedup(time.Now().Add(-7 * 24 * time.Hour))
	_, _ = b.store.PruneOldReplies(time.Now().Add(-30 * 24 * time.Hour))
	_, _ = b.store.PruneOldAudits(time.Now().AddDate(0, 0, -90))
}

func (b *Bot) inPairingWindow() bool {
	b.adminMu.RLock()
	defer b.adminMu.RUnlock()
	return len(b.configAdmins)+len(b.pairedAdmins) == 0 &&
		b.pairCode != "" && !b.pairExpiresAt.IsZero() && b.now().Before(b.pairExpiresAt)
}

// HandleEnterChat sends a zero-token private welcome card via WeCom's native
// enter_chat event without invoking any model or revealing the pairing secret.
func (b *Bot) HandleEnterChat(ctx context.Context, tr wecom.WelcomeTransport, ev *wecom.EnterChatEvent) {
	if ev == nil || tr == nil || ev.ChatType != "single" {
		return
	}
	userID := strings.TrimSpace(ev.UserID)
	if userID == "" || !b.allowBotUser(ev.BotName, userID) {
		return
	}
	var text string
	switch {
	case b.inPairingWindow():
		text = "👋 欢迎使用！当前处于首次管理员配对窗口，请查看本机前台窗口显示的 6 位配对码，在此私聊直接发送 /pair <6位码> 完成管理员绑定（请勿发到群里）。"
	case b.IsAdmin(userID):
		text = "👋 你好，管理员！可直接在此提问，或发送 /groups 查看全部项目群概览、/status 查看运行状态、/help 查看管理指引。"
	case !b.allowDM(userID, false):
		text = fmt.Sprintf("👋 你好！你的企微 UserID 是：%s\n当前私聊未开放直接提问。可复制上方 UserID 发给群管理员开通权限，随后在已开启的项目群中 @我 提问。", userID)
	default:
		text = fmt.Sprintf("👋 你好！你的企微 UserID 是：%s\n你可直接在此私聊向我提问，或去已开启的项目群 @我 协同排查（发 /help 查看用法）。", userID)
	}
	// Redact credentials without masking the user's own UserID, matching /whoami.
	snap := b.credentialFilter.snapshot()
	if snap.credentials != nil {
		text = snap.credentials.Replace(text)
	}
	text = wecom.RedactSecrets(text)
	wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := tr.ReplyWelcomeText(wctx, ev.ReplyCtx, text); err != nil {
		slog.Debug("enter_chat welcome skipped or failed", "bot", ev.BotName, "err", err)
	}
}

func (b *Bot) HandleFeedback(ev *wecom.FeedbackEvent) {
	if ev == nil || ev.StreamID == "" || ev.Voter == "" || ev.Rating < 1 || ev.Rating > 3 {
		return
	}
	reply, err := b.store.GetReplyByStreamID(ev.StreamID)
	if err != nil || reply == nil || (ev.ChatID != "" && ev.ChatID != reply.ChatID) {
		return
	}
	eventKey := ev.MsgID
	if eventKey == "" {
		eventKey = fmt.Sprintf("%s:%s:%d:%d", ev.StreamID, ev.Voter, ev.Rating, ev.CreateTime)
	}
	created := time.Now().Unix()
	// WeCom timestamps are seconds. Prefer event order over arrival order.
	if ev.CreateTime > 0 && ev.CreateTime <= created {
		created = ev.CreateTime
	}
	inserted, err := b.store.RecordFeedback(&store.FeedbackLog{
		EventKey:  eventKey,
		StreamID:  reply.StreamID,
		ChatID:    reply.ChatID,
		Voter:     ev.Voter,
		Rating:    ev.Rating,
		Reasons:   ev.Reasons,
		Comment:   truncateForLog(b.replyText(ev.Comment, false), 300),
		CreatedAt: created,
	})
	if err != nil {
		slog.Warn("record feedback failed", "err", err)
		return
	}
	if inserted {
		slog.Info("recorded feedback", "stream_id", ev.StreamID, "rating", ev.Rating)
	}
}

func (b *Bot) recordAudit(a *store.AuditLog) bool {
	if err := b.store.InsertAudit(a); err != nil {
		b.auditFailures.Add(1)
		slog.Error("audit write failed", "trace", shortTraceID(a.MsgID), "status", a.Status, "err", b.replyText(err.Error(), false))
		return false
	}
	return true
}

// HandleMessage is the 4-layer inbound pipeline:
//  1. SQLite idempotent dedup
//  2. Zero-token command interceptor + access control
//  3. Per-user FIFO / cross-user concurrent scheduler
//  4. Workspace sync + unified Agent Engine execution + streaming reply
func (b *Bot) HandleMessage(ctx context.Context, tr wecom.Transport, msg *wecom.IncomingMessage) {
	if msg == nil || msg.UserID == "" || msg.ChatID == "" || msg.MsgID == "" || (msg.ChatType != "single" && msg.ChatType != "group") {
		return
	}
	defer msg.Admitted()
	traceID := shortTraceID(msg.MsgID)
	log := slog.With("trace", traceID, "bot", msg.BotName, "chat", msg.ChatID, "user", msg.UserID)

	receipt := &store.AuditLog{BotName: msg.BotName, ChatID: msg.ChatID, UserID: msg.UserID, MsgID: msg.MsgID, Status: "declined"}
	first, err := b.store.BeginMessage(receipt)
	if err != nil {
		b.auditFailures.Add(1)
		log.Error("cannot record callback", "err", b.replyText(err.Error(), false))
		b.quickReply(ctx, tr, msg.ReplyCtx, "消息去重或审计暂不可用，未执行操作，请稍后重试。")
		return
	} else if !first {
		log.Debug("duplicate message ignored")
		return
	}

	// Pre-admission replies (permission checks, missing setup, oversized
	// input) intentionally retain no user-controlled prompt or reply body.
	handled := false
	defer func() {
		if !handled {
			b.recordAudit(receipt)
		}
	}()
	isGroup := msg.ChatType == "group"
	// Capture before admission. A queued question must never inherit a different
	// execution or access policy if the local configuration is reloaded while it waits.
	b.cfgMu.RLock()
	admittedCfg := b.cfg
	isAdmin := b.IsAdmin(msg.UserID)
	b.cfgMu.RUnlock()
	var nativeMode config.NativeMode
	if isGroup {
		nativeMode = admittedCfg.NativeGroupMode()
	}

	if !b.allowBotUser(msg.BotName, msg.UserID) {
		b.quickReply(ctx, tr, msg.ReplyCtx, "🔒 当前机器人未向你的账号开放使用权限。")
		return
	}
	if len(msg.Text) > 65536 {
		b.quickReply(ctx, tr, msg.ReplyCtx, "⚠️ 单条消息超过 64KB 上限，请精简文字或改为发送文件附件。")
		return
	}

	// Pre-LLM zero-token command interceptor.
	// Handle /exec separately: invalid attempts reject at zero-token layer, while
	// valid /exec turns receive a single-use authorization and a separate audit entry.
	adminElevated := false
	elevatedMode := ""
	longTurn := false
	forceFresh := false
	cmd, ok := b.parseCommand(msg.Text)
	if msg.MentionOnly && isGroup {
		cmd, ok = parsedCmd{name: "/mention"}, true
	}
	switch cmd.name {
	case "/last", "/continue", "/agent", "/model", "/effort":
		if msg.HasMedia() || msg.HasQuote || msg.QuoteText != "" || msg.FromVoice {
			b.quickReply(ctx, tr, msg.ReplyCtx, "请单独发送文字指令，不要使用引用、语音或附件。本次未执行。")
			return
		}
	}
	if ok && cmd.name == "/new" {
		forceFresh = true
		msg.Text = cmd.arg
	} else if ok && (cmd.name == "/last" || cmd.name == "/continue") {
		if cmd.arg != "" {
			b.quickReply(ctx, tr, msg.ReplyCtx, "请单独发送文字指令 `"+cmd.name+"`，不要附加其他内容。")
			return
		}
		msg.Text = cmd.name
	} else if ok && cmd.name == "/long" {
		// A single ordinary question, never a second command dispatch.
		_, shortcut := b.parseCommand(cmd.arg)
		_, reset := extractInlineReset(cmd.arg)
		if cmd.arg == "" || shortcut || reset || strings.HasPrefix(cmd.arg, "/") || strings.HasPrefix(cmd.arg, "／") {
			b.quickReply(ctx, tr, msg.ReplyCtx, "用法：/long <question>，请直接输入问题，不能嵌套命令。")
			return
		}
		longTurn = true
		msg.Text = cmd.arg
	} else if ok && cmd.name == "/exec" {
		instr, rejectReply, validExec := b.validateExecCommand(msg, cmd.arg, isAdmin)
		if !validExec {
			msg.Admitted()
			b.quickReply(ctx, tr, msg.ReplyCtx, rejectReply)
			handled = true
			b.recordAudit(&store.AuditLog{
				BotName:      msg.BotName,
				ChatID:       msg.ChatID,
				UserID:       msg.UserID,
				MsgID:        msg.MsgID,
				Prompt:       cmd.name,
				ReplyPreview: truncateForLog(b.replyText(rejectReply, false), 300),
				Status:       "command",
			})
			log.Info("handled command", "cmd", cmd.name, "rejected", true)
			return
		}
		adminElevated = true
		elevatedMode = "exec"
		msg.Text = instr
	} else if ok && (!msg.HasMedia() || isStateChangingCommand(cmd) || cmd.name == "/doc" || cmd.name == "/takeover") {
		if !isGroup && !b.allowDM(msg.UserID, isAdmin) && cmd.name != "/pair" && cmd.name != "/whoami" && cmd.name != "/help" {
			b.quickReply(ctx, tr, msg.ReplyCtx, "🔒 当前私聊未授权。可在此发送 `/whoami` 查看并复制你的 UserID，提问请去已开启的项目群 `@我`。")
			return
		}
		commandCtx := ctx
		// /auth deliberately outlives its reply. The grant manager owns the
		// QR window and cancels it on reload or shutdown.
		if cmd.name != "/auth" {
			var stopWatching func()
			commandCtx, stopWatching = b.watchAccess(ctx, func() bool {
				return b.allowBotUser(msg.BotName, msg.UserID)
			})
			defer stopWatching()
		}
		cmdAudit := &store.AuditLog{
			BotName: msg.BotName,
			ChatID:  msg.ChatID,
			UserID:  msg.UserID,
			MsgID:   msg.MsgID,
			Prompt:  cmd.name,
			Status:  "command",
		}
		commandCtx = withCommandAudit(commandCtx, cmdAudit)
		progress := beginCommandProgress(commandCtx, tr, msg, cmd, isAdmin)
		defer progress.close()
		reply := b.handleCommand(commandCtx, msg, cmd, isAdmin)
		msg.Admitted()
		// Administrative commands may echo FAQ or context. Keep credential
		// redaction independent of business visibility, including mock transports.
		if cmd.name != "/whoami" && cmd.name != "/pair" {
			cfg := b.config()
			original := isAdmin && cfg.Access.ShowOriginal("admin", isGroup, cfg.GroupAllowsOriginal())
			if cmd.name == "/faq" || cmd.name == "/context" || cmd.name == "/status" {
				original = b.member(ctx, cfg, msg, isAdmin).raw
			}
			reply = b.replyText(reply, original && cfg == b.config() && b.IsAdmin(msg.UserID) == isAdmin)
		}
		if !b.allowBotUser(msg.BotName, msg.UserID) {
			reply = "🔒 当前机器人已不再向你的账号开放，请联系运行机器的管理员。"
		}
		if !progress.finish(ctx, reply) {
			b.quickReply(ctx, tr, msg.ReplyCtx, reply)
		}
		handled = true
		// Directory candidates and group membership lists belong only in the reply.
		var preview string
		if cmd.name != "/member" && cmd.name != "/groups" && cmd.name != "/allow" && cmd.name != "/deny" && cmd.name != "/unblock" {
			preview = truncateForLog(b.replyText(reply, false), 300)
		}
		cmdAudit.ReplyPreview = preview
		b.recordAudit(cmdAudit)
		log.Info("handled command", "cmd", cmd.name)
		return
	}

	var window *takeoverEntry
	if !adminElevated && isGroup && isAdmin {
		window = b.takeoverWindow(msg.ChatID, msg.UserID)
	}
	if window != nil {
		if !b.IsAdmin(msg.UserID) || !b.allowBotUser(msg.BotName, msg.UserID) || !b.config().AdminGroupTakeover {
			b.deactivateTakeover(msg.ChatID, msg.UserID)
		} else if longTurn {
			b.quickReply(ctx, tr, msg.ReplyCtx, "接管期间不能使用 /long。请先发 /takeover off 退出接管。")
			return
		} else if msg.FromVoice || msg.HasQuote || msg.HasMedia() {
			rejectReply := "⚠️ 当前处于管理员接管模式，高权执行仅限文字直发，已拒绝语音、引用或附件消息。如需普通排查请先发送 `/takeover off`。"
			msg.Admitted()
			b.quickReply(ctx, tr, msg.ReplyCtx, rejectReply)
			handled = true
			b.recordAudit(&store.AuditLog{
				BotName:      msg.BotName,
				ChatID:       msg.ChatID,
				UserID:       msg.UserID,
				MsgID:        msg.MsgID,
				Prompt:       "/takeover(rejected-non-text)",
				ReplyPreview: truncateForLog(b.replyText(rejectReply, false), 300),
				Status:       "command",
			})
			log.Warn("rejected non-text message during admin group takeover", "from_voice", msg.FromVoice, "has_quote", msg.HasQuote, "has_media", msg.HasMedia())
			return
		} else {
			adminElevated = true
			elevatedMode = "takeover"
		}
	}

	if !isGroup && !b.allowDM(msg.UserID, isAdmin) {
		b.quickReply(ctx, tr, msg.ReplyCtx, "🔒 私聊仅对授权成员开放，请在已开启的项目群中 `@我` 提问。如需开通权限，可在此发送 `/whoami` 复制你的 UserID 发给管理员。")
		return
	}

	var g *store.Group
	var releaseMember func()
	if isGroup && !isAdmin {
		g, ctx, releaseMember, err = b.admitGroupTurn(ctx, msg.ChatID, msg.UserID)
	} else {
		g, err = b.store.GetGroup(msg.ChatID)
	}
	if err != nil {
		log.Error("load group failed", "err", err)
		b.quickReply(ctx, tr, msg.ReplyCtx, "系统状态读取异常，请稍后重试。")
		return
	}

	if isGroup && !isAdmin {
		if g == nil {
			b.quickReply(ctx, tr, msg.ReplyCtx, "本群尚未初始化，请联系管理员执行 `/init`（如需白名单授权，可先私聊我发 `/whoami` 复制 UserID 给管理员）。")
			return
		}
		if !g.Enabled {
			b.quickReply(ctx, tr, msg.ReplyCtx, "🔒 当前群机器人已关闭（或尚未开启），请联系管理员发送 `/on` 或 `/init` 开启。")
			return
		}
		if releaseMember == nil {
			b.quickReply(ctx, tr, msg.ReplyCtx, "🔒 当前群未向你开放提问权限。请打开与我的私聊（或私聊发 `/whoami`）复制 UserID 发给群管理员开通。")
			return
		}
		defer releaseMember()
	}

	if g == nil {
		room := b.room(msg.ChatID)
		room.mu.Lock()
		g, err = b.ensureGroupRecord(msg.ChatID, msg.BotName)
		room.mu.Unlock()
		if err != nil {
			b.quickReply(ctx, tr, msg.ReplyCtx, "初始化会话失败："+err.Error())
			return
		}
	}

	if !longTurn && !forceFresh && elevatedMode != "exec" && !msg.FromVoice && !msg.HasQuote && msg.QuoteText == "" && !msg.HasMedia() {
		if trimmed := strings.TrimSpace(msg.Text); (trimmed == "停" || trimmed == "取消") &&
			(b.sched.HasUserTask(msg.ChatID, msg.UserID) || b.room(msg.ChatID).hasSyncForUser(msg.UserID)) {
			const stopHint = "任务仍在运行，请单独发 /stop 停止。"
			b.quickReply(ctx, tr, msg.ReplyCtx, stopHint)
			handled = true
			b.recordAudit(&store.AuditLog{
				BotName:      msg.BotName,
				ChatID:       msg.ChatID,
				UserID:       msg.UserID,
				MsgID:        msg.MsgID,
				Prompt:       trimmed,
				ReplyPreview: stopHint,
				Status:       "command",
			})
			return
		}
	}

	if !forceFresh && elevatedMode != "exec" {
		if rest, ok := extractInlineReset(msg.Text); ok {
			forceFresh = true
			msg.Text = rest
		}
	}

	batchKey := [3]string{msg.BotName, msg.ChatID, msg.UserID}
	if !adminElevated {
		if raw, ok := b.batches.LoadAndDelete(batchKey); ok {
			batch := raw.(*pendingMedia)
			if !longTurn && !forceFresh && !msg.HasMedia() && !msg.HasQuote && !msg.FromVoice && msg.Text != "" && !strings.HasPrefix(msg.Text, "/") && !strings.HasPrefix(msg.Text, "／") && batch.epoch == g.Epoch && time.Now().Before(batch.until) {
				if batch.offer(msg.Text) {
					b.quickReply(ctx, tr, msg.ReplyCtx, "已合并到上一条附件。")
					return
				}
			}
		}
	}
	effAgent := b.effectiveAgent(g, msg.BotName)
	if _, err := b.engine.Get(effAgent); err != nil {
		b.quickReply(ctx, tr, msg.ReplyCtx, "❌ "+err.Error())
		return
	}

	stream := b.newStreamResponder(ctx, tr, msg)
	startStage := b.formatInitialStage(g, effAgent, adminElevated)

	auditAgent := effAgent
	if adminElevated {
		auditAgent = effAgent + ":exec"
	}
	startedAt := time.Now()
	audit := &store.AuditLog{
		BotName:   msg.BotName,
		ChatID:    msg.ChatID,
		UserID:    msg.UserID,
		MsgID:     msg.MsgID,
		Agent:     auditAgent,
		Model:     agent.ResolveProfile(b.config().Agents, effAgent, g.Model, g.Effort).Model,
		Prompt:    truncateForLog(b.replyText(msg.Text, false), 1000),
		Status:    "running",
		CreatedAt: startedAt.Unix(),
	}

	capturedEpoch := g.Epoch
	var admitted, recorded bool
	var batch *pendingMedia

	var authorizationID string
	if adminElevated {
		var releaseElevated func()
		ctx, authorizationID, releaseElevated = b.beginElevatedTurn(ctx, takeoverKey{msg.ChatID, msg.UserID}, window)
		defer releaseElevated()
	}

	cfg := b.config()
	queueTimeout := time.Duration(admittedCfg.Concurrency.QueueTimeoutSeconds) * time.Second
	handled = true
	if adminElevated {
		nativeMode = ""
	}
	audit.Details.NativeMode = string(nativeMode)
	audit.Details.StreamID = stream.StreamID()
	// A plain /last needs no checkout. Keep it in the same per-user FIFO
	// and apply the usual rate, group and global limits.
	var queueReason scheduler.QueueReason
	opts := scheduler.SubmitOptions{
		QueueTimeout:    queueTimeout,
		SerializeInChat: nativeMode != "" && len(projects(g)) > 0 && recoveryCommand(msg, forceFresh, elevatedMode) != "/last",
		OnQueueReason: func(reason scheduler.QueueReason) {
			queueReason = reason
		},
	}
	schedErr := b.sched.SubmitWithOptions(ctx, msg.ChatID, msg.UserID, isAdmin, opts,
		func(pos int) {
			admitted = true
			if !adminElevated && msg.HasMedia() && msg.Text == "" && !msg.HasQuote && cfg.Concurrency.MergeWindowMS > 0 {
				batch = &pendingMedia{ctx: ctx, epoch: g.Epoch, ready: make(chan struct{}), until: time.Now().Add(time.Duration(cfg.Concurrency.MergeWindowMS) * time.Millisecond)}
				b.batches.Store(batchKey, batch)
			}
			msg.Admitted()
			if pos > 0 {
				log.Info("turn queued", "agent", auditAgent, "position", pos, "reason", queueReason)
			}
			recorded = b.recordAudit(audit)
			switch {
			case pos <= 0:
				stream.Start(startStage)
			case queueReason == scheduler.QueueSameUser:
				if isGroup {
					stream.Start("你的上一条问题还在处理，这条会按顺序继续。发 /stop 可停止你在本群的任务。")
				} else {
					stream.Start("你的上一条问题还在处理，这条会按顺序继续。发 /stop 可停止你的任务。")
				}
			default:
				stream.Start("当前任务较多，已为你排队。轮到你时会自动处理，发 /stop 可取消。")
			}
		},
		func(slotCtx context.Context) {
			if !recorded {
				audit.Status = "error"
				audit.ErrorMsg = "admission audit unavailable"
				b.recordAudit(audit)
				_, _ = stream.Finish(context.Background(), "审计暂不可用，未调用模型，请稍后重试。")
				return
			}
			b.executeTurn(slotCtx, log, msg, g, capturedEpoch, effAgent, batch, stream, audit, startedAt, isAdmin, forceFresh, longTurn, adminElevated, elevatedMode, authorizationID, admittedCfg, nativeMode)
		},
	)

	if batch != nil {
		b.batches.CompareAndDelete(batchKey, batch)
	}
	if schedErr != nil && audit.Status == "running" {
		var userMsg string
		switch {
		case errors.Is(schedErr, scheduler.ErrRateLimited):
			audit.Status = "rejected"
			userMsg = "⏱️ 提问过于频繁，请稍候片刻再试。"
		case errors.Is(schedErr, scheduler.ErrUserQueueFull):
			audit.Status = "rejected"
			userMsg = "⏳ 你当前已有多个排队中的排查任务，请等待完成或发送 `/stop` 取消。"
		case errors.Is(schedErr, scheduler.ErrQueueTimeout):
			audit.Status = "timeout"
			audit.ErrorMsg = "queue timeout"
			userMsg = "⏱️ 排队等待超时，尚未调用模型，请稍后重试。"
		case errors.Is(schedErr, context.Canceled):
			audit.Status = "cancelled"
			userMsg = "⏹️ 本次排查已取消。"
		default:
			audit.Status = "error"
			audit.ErrorMsg = schedErr.Error()
			userMsg = "❌ 任务调度失败：" + schedErr.Error()
		}
		audit.DurationMS = time.Since(startedAt).Milliseconds()
		b.recordAudit(audit)
		if admitted {
			_, _ = stream.Finish(context.Background(), userMsg)
		} else {
			b.quickReply(ctx, tr, msg.ReplyCtx, userMsg)
		}
	}
}

func (b *Bot) newStreamResponder(ctx context.Context, tr wecom.Transport, msg *wecom.IncomingMessage) *wecom.StreamResponder {
	cfg := b.config()
	progressInterval := time.Duration(cfg.Concurrency.ProgressIntervalSeconds) * time.Second
	snap := b.sched.Stats(msg.ChatID)
	window := time.Duration(cfg.Concurrency.BackgroundAfterSeconds) * time.Second
	if window <= 0 {
		window = wecom.DefaultStreamWindow
	}
	streamCfg := wecom.StreamConfig{
		StreamWindow:      window,
		StreamGraceWindow: window + (wecom.DefaultStreamGraceWindow - wecom.DefaultStreamWindow),
		StreamDetachGuard: wecom.DefaultStreamDetachGuard,
		ProgressInterval:  progressInterval,
		MinUpdateSpacing:  wecom.AdaptiveUpdateSpacing(snap.ActiveInChat + 1),
		FirstStageSpacing: wecom.DefaultFirstStageSpacing,
		MaxStreamBytes:    wecom.DefaultMaxStreamBytes,
		EnableFeedback:    true,
	}
	if msg.ChatType == "group" && msg.UserID != "" {
		streamCfg.MentionPrefix = "<@" + msg.UserID + "> "
		switch cfg.MentionMode {
		case "always":
			streamCfg.MentionInline = true
			streamCfg.MentionDetached = true
		case "detached":
			streamCfg.MentionDetached = true
		}
	}
	return wecom.NewStreamResponderWithConfig(ctx, tr, msg.ReplyCtx, streamCfg)
}

func (b *Bot) quickReply(ctx context.Context, tr wecom.Transport, rctx wecom.ReplyContext, content string) {
	if strings.TrimSpace(content) == "" {
		return
	}
	c, cancel := context.WithTimeout(ctx, wecom.DefaultReplyTimeout)
	defer cancel()
	content = b.replyText(content, true)
	if len(wecom.RepairBoldFlanking(wecom.RedactSecrets(content))) > wecom.DefaultMaxStreamBytes {
		if _, _, err := tr.SendMarkdownConfirmed(c, rctx, content, ""); err != nil {
			slog.Warn("long command reply failed", "chat_id", rctx.ChatID, "err", err)
		}
		return
	}
	id := fmt.Sprintf("cmd_%d", time.Now().UnixNano())
	if err := tr.ReplyStreamFrame(c, rctx, id, content, true, false); err != nil {
		if wecom.CanSendProactively(err) && c.Err() == nil {
			_, _, err = tr.SendMarkdownConfirmed(c, rctx, content, "")
		}
		if err != nil {
			slog.Warn("quick reply failed", "chat_id", rctx.ChatID, "err", err)
		}
	}
}

func (b *Bot) ensureGroupRecord(chatID, _ string) (*store.Group, error) {
	cfg := b.config()
	g, err := b.store.GetGroup(chatID)
	if err != nil {
		return nil, err
	}
	if g != nil {
		return g, nil
	}
	g = &store.Group{
		ChatID:  chatID,
		Enabled: false,
		Agent:   "",
		Role:    cfg.DefaultRole,
		Epoch:   1,
	}
	if err := b.store.UpsertGroup(g); err != nil {
		return nil, err
	}
	return g, nil
}

func (b *Bot) effectiveAgent(g *store.Group, botName string) string {
	if g != nil && g.Agent != "" {
		return g.Agent
	}
	b.cfgMu.RLock()
	a := b.liveBots[botName].defaultAgent
	def := b.cfg.DefaultAgent
	b.cfgMu.RUnlock()
	if a != "" {
		return a
	}
	return def
}

func (b *Bot) resolveGroupWorkDir(g *store.Group) string {
	cfg := b.config()
	if g != nil {
		if g.WorktreePath != "" {
			if info, err := os.Stat(g.WorktreePath); err == nil && info.IsDir() {
				return g.WorktreePath
			}
		}
		if g.RepoOriginPath != "" {
			if info, err := os.Stat(g.RepoOriginPath); err == nil && info.IsDir() {
				return g.RepoOriginPath
			}
		}
	}
	if cfg.ProjectRoot != "" {
		if info, err := os.Stat(cfg.ProjectRoot); err == nil && info.IsDir() {
			return cfg.ProjectRoot
		}
	}
	if g != nil {
		return b.ws.GroupDir(g.ChatID)
	}
	return ""
}

func (b *Bot) formatInitialStage(g *store.Group, agentName string, adminElevated bool) string {
	label := b.engine.DisplayName(agentName)
	if adminElevated {
		if g != nil && g.RepoAlias != "" {
			return fmt.Sprintf("🛡️ [管理员接管模式] 已收到，正在用 %s 在 %s 原生环境执行…", label, g.RepoAlias)
		}
		return fmt.Sprintf("🛡️ [管理员接管模式] 已收到，正在用 %s 以管理员原生权限执行…", label)
	}
	if g != nil && g.RepoAlias != "" && g.Branch != "" {
		return fmt.Sprintf("📥 已收到 · %s · %s @ %s", label, g.RepoAlias, g.Branch)
	}
	if g != nil && g.RepoAlias != "" {
		return fmt.Sprintf("📥 已收到 · %s · %s", label, g.RepoAlias)
	}
	return fmt.Sprintf("📥 已收到 · %s", label)
}

func (b *Bot) formatWorkingStage(g *store.Group, agentName string, adminElevated bool) string {
	label := b.engine.DisplayName(agentName)
	if adminElevated {
		return fmt.Sprintf("🛡️ [管理员接管模式] 正在使用 %s 原生工具执行…", label)
	}
	if g != nil && g.Branch != "" {
		return fmt.Sprintf("🔍 %s 正在排查 %s 分支", label, g.Branch)
	}
	return fmt.Sprintf("🔍 %s 正在分析问题", label)
}

func shortTraceID(msgID string) string {
	s := strings.TrimSpace(msgID)
	if len(s) >= 8 {
		return s[len(s)-8:]
	}
	if s != "" {
		return s
	}
	return fmt.Sprintf("%x", time.Now().UnixNano()&0xffffffff)
}

func truncateForLog(s string, maxRunes int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= maxRunes {
		return string(r)
	}
	return string(r[:maxRunes]) + "…"
}

type pendingMedia struct {
	ctx    context.Context
	epoch  int64
	until  time.Time
	mu     sync.Mutex
	text   string
	closed bool
	ready  chan struct{}
}

func (p *pendingMedia) offer(text string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.ctx.Err() != nil || p.text != "" || time.Now().After(p.until) {
		return false
	}
	p.text = text
	close(p.ready)
	return true
}
func (p *pendingMedia) take(ctx context.Context) string {
	if d := time.Until(p.until); d > 0 {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-p.ready:
		case <-ctx.Done():
		case <-timer.C:
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	return p.text
}

func effectiveLogFile(cfg *config.Config) string {
	if strings.TrimSpace(cfg.Logging.File) != "" {
		return filepath.Clean(cfg.Logging.File)
	}
	return filepath.Clean(filepath.Join(cfg.DataDir, "bot.log"))
}

func samePath(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}
