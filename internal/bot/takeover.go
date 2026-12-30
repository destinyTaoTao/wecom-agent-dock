package bot

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

type takeoverKey struct {
	chatID string
	userID string
}

type takeoverEntry struct {
	id        string
	expiresAt time.Time
	timer     *time.Timer
}

type elevatedRun struct {
	key    takeoverKey
	window *takeoverEntry // nil for an independent /exec
	cancel context.CancelFunc
}

type takeoverState struct {
	mu     sync.Mutex
	active map[takeoverKey]*takeoverEntry
	runs   map[*elevatedRun]struct{}
}

// Pin the window before queueing. A later activation must not revive queued
// work or resume a thread from another authorization window.
func (b *Bot) beginElevatedTurn(parent context.Context, key takeoverKey, window *takeoverEntry) (context.Context, string, func()) {
	ctx, cancel := context.WithCancel(parent)
	run := &elevatedRun{key, window, cancel}
	id := rand.Text()
	b.takeovers.mu.Lock()
	if window != nil {
		id = window.id
		if b.takeovers.active[key] != window || !b.now().Before(window.expiresAt) {
			cancel()
		}
	}
	if b.takeovers.runs == nil {
		b.takeovers.runs = make(map[*elevatedRun]struct{})
	}
	b.takeovers.runs[run] = struct{}{}
	b.takeovers.mu.Unlock()
	return ctx, id, func() {
		cancel()
		b.takeovers.mu.Lock()
		delete(b.takeovers.runs, run)
		b.takeovers.mu.Unlock()
	}
}

// A timed conversation survives an independent /exec. Expiring an old
// window must not close a new window's process, even on the same adapter.
func windowAgent(name, id string) string {
	return name + "@" + id + ":exec"
}

func (b *Bot) evictWindow(key takeoverKey, id string) {
	if b.engine == nil {
		return
	}
	for _, name := range b.engine.Names() {
		b.engine.EvictSession(store.SessionKey(key.chatID, key.userID, windowAgent(name, id)))
	}
}

// Never cancel unrelated work in the same FIFO. CLI execution, including an
// unpooled process, and queued work are both children of the registered context.
func (b *Bot) clearElevations(match func(takeoverKey) bool, evict bool) bool {
	windows := map[takeoverKey]string{}
	cancelled := false
	b.takeovers.mu.Lock()
	for key, entry := range b.takeovers.active {
		if match(key) {
			entry.timer.Stop()
			delete(b.takeovers.active, key)
			windows[key] = entry.id
		}
	}
	for run := range b.takeovers.runs {
		if match(run.key) {
			run.cancel()
			cancelled = true
		}
	}
	b.takeovers.mu.Unlock()
	if evict {
		for key, id := range windows {
			b.evictWindow(key, id)
		}
	}
	return cancelled || len(windows) > 0
}

func (b *Bot) evictExecUserAllChats(userID string) {
	b.clearElevations(func(key takeoverKey) bool { return userID != "" && key.userID == userID }, true)
}
func (b *Bot) clearTakeoverChat(chatID string) {
	b.clearElevations(func(key takeoverKey) bool { return chatID != "" && key.chatID == chatID }, true)
}
func (b *Bot) clearAllTakeovers(evictSessions bool) {
	b.clearElevations(func(takeoverKey) bool { return true }, evictSessions)
}
func (b *Bot) deactivateTakeover(chatID, userID string) bool {
	return b.clearElevations(func(key takeoverKey) bool { return key == (takeoverKey{chatID, userID}) }, true)
}

func (b *Bot) endWindowLocked(key takeoverKey, entry *takeoverEntry) {
	entry.timer.Stop()
	delete(b.takeovers.active, key)
	for run := range b.takeovers.runs {
		if run.window == entry {
			run.cancel()
		}
	}
}

func (b *Bot) expireTakeover(key takeoverKey, entry *takeoverEntry) {
	b.takeovers.mu.Lock()
	if b.takeovers.active[key] != entry {
		b.takeovers.mu.Unlock()
		return
	}
	b.endWindowLocked(key, entry)
	b.takeovers.mu.Unlock()
	b.evictWindow(key, entry.id)
	slog.Info("admin group takeover expired", "chat", key.chatID, "user", key.userID)
}

func (b *Bot) activateTakeover(chatID, userID string, duration time.Duration) time.Time {
	key := takeoverKey{chatID, userID}
	entry := &takeoverEntry{id: rand.Text(), expiresAt: b.now().Add(duration)}
	b.takeovers.mu.Lock()
	if b.takeovers.active == nil {
		b.takeovers.active = make(map[takeoverKey]*takeoverEntry)
	}
	old := b.takeovers.active[key]
	if old != nil {
		b.endWindowLocked(key, old)
	}
	entry.timer = time.AfterFunc(duration, func() { b.expireTakeover(key, entry) })
	b.takeovers.active[key] = entry
	b.takeovers.mu.Unlock()
	if old != nil {
		b.evictWindow(key, old.id)
	}
	return entry.expiresAt
}

func (b *Bot) takeoverWindow(chatID, userID string) *takeoverEntry {
	key := takeoverKey{chatID, userID}
	b.takeovers.mu.Lock()
	entry := b.takeovers.active[key]
	b.takeovers.mu.Unlock()
	if entry != nil && !b.now().Before(entry.expiresAt) {
		b.expireTakeover(key, entry)
		return nil
	}
	return entry
}

func (b *Bot) takeoverRemaining(chatID, userID string) (time.Duration, time.Time, bool) {
	if entry := b.takeoverWindow(chatID, userID); entry != nil {
		return entry.expiresAt.Sub(b.now()), entry.expiresAt, true
	}
	return 0, time.Time{}, false
}

func (b *Bot) isTakeoverActive(chatID, userID string) bool {
	return b.takeoverWindow(chatID, userID) != nil
}

func (b *Bot) validateExecCommand(msg *wecom.IncomingMessage, arg string, isAdmin bool) (string, string, bool) {
	if !isAdmin || !b.IsAdmin(msg.UserID) {
		return "", "🔒 该指令仅管理员可用。", false
	}
	cfg := b.config()
	if !cfg.AdminGroupTakeover {
		return "", "🔒 群内管理员高权接管默认关闭。如需开启，请在 `config.yaml` 中设置 `admin_group_takeover: true` 后执行 `/reload`。", false
	}
	if msg.ChatType != "group" {
		return "", "ℹ️ 私聊中管理员默认已具备本机原生权限，直接发指令即可，无需 `/exec`。", false
	}
	if msg.FromVoice || msg.HasQuote || msg.HasMedia() {
		return "", "⚠️ 为防范间接提示注入与误触发，`/exec` 仅限文字直发，已拒绝语音、引用或附件消息。", false
	}
	instruction := strings.TrimSpace(arg)
	if instruction == "" {
		return "", "用法：`/exec <command>`（仅本次使用管理员权限，保留审计记录，结果全群可见）。", false
	}
	return instruction, "", true
}

func (b *Bot) handleTakeoverCommand(msg *wecom.IncomingMessage, arg string, isAdmin bool) string {
	if !isAdmin || !b.IsAdmin(msg.UserID) {
		return "🔒 该指令仅管理员可用。"
	}
	cfg := b.config()
	arg = strings.TrimSpace(arg)
	low := strings.ToLower(arg)

	if msg.ChatType != "group" {
		return "ℹ️ `/takeover` 仅适用于群聊；私聊中管理员默认已具备本机原生权限。"
	}

	if low == "status" || low == "状态" {
		if !cfg.AdminGroupTakeover {
			return "🛡️ **管理员接管状态**：未开启（`config.yaml` 中 `admin_group_takeover` 为 `false`）。"
		}
		if rem, exp, ok := b.takeoverRemaining(msg.ChatID, msg.UserID); ok {
			return fmt.Sprintf("🛡️ **管理员接管模式生效中**\n- 剩余时间：%s（到期：%s）\n- 作用域：仅对你本人在本群的文字直发消息生效，普通群员不受影响\n- 退出方式：发送 `/takeover off`",
				formatRemainingDuration(rem), exp.Format("15:04:05"))
		}
		maxMins := effectiveTakeoverMaxMinutes(cfg)
		return fmt.Sprintf("🛡️ **管理员接管状态**：当前未激活（已允许开启，单次最长 %d 分钟）。\n- 一次性高权：`/exec <command>`\n- 限时接管：`/takeover [1..%d]`", maxMins, maxMins)
	}

	if msg.FromVoice || msg.HasQuote || msg.HasMedia() {
		return "⚠️ 为防范误触发，`/takeover` 仅限文字直发，已拒绝语音、引用或附件消息。"
	}

	if low == "off" || low == "stop" || low == "close" || low == "关闭" || low == "结束" || low == "退出" {
		existed := b.deactivateTakeover(msg.ChatID, msg.UserID)
		if existed {
			slog.Warn("admin group takeover ended manually", "chat", msg.ChatID, "user", msg.UserID)
			return "✅ 已退出本群管理员接管模式。已执行的操作不会自动撤销。"
		}
		return "ℹ️ 你在本群没有开启管理员接管。"
	}

	if !cfg.AdminGroupTakeover {
		return "🔒 群内管理员高权接管默认关闭。如需开启，请在 `config.yaml` 中设置 `admin_group_takeover: true` 后执行 `/reload`。"
	}

	maxMins := effectiveTakeoverMaxMinutes(cfg)
	mins := maxMins
	if arg != "" {
		parsed, ok := parseTakeoverMinutes(arg, maxMins)
		if !ok {
			return fmt.Sprintf("❌ 接管时长无效，支持 `1..%d` 分钟（如 `/takeover 10` 或 `/takeover %dm`；不填默认 `%d` 分钟）。", maxMins, maxMins, maxMins)
		}
		mins = parsed
	}

	dur := time.Duration(mins) * time.Minute
	expiresAt := b.activateTakeover(msg.ChatID, msg.UserID, dur)
	slog.Warn("admin group takeover activated",
		"chat", msg.ChatID,
		"user", msg.UserID,
		"minutes", mins,
		"expires_at", expiresAt.Format(time.RFC3339),
	)
	return fmt.Sprintf(
		"🛡️ [管理员接管模式] **已开启**（%d 分钟，到期：%s）\n"+
			"- 仅对你本人在本群的**文字直发**消息生效，语音、引用和附件会被拒绝\n"+
			"- 使用独立会话和源目录，工具可能有写权限。保留审计记录，结果全群可见\n"+
			"- 发送 `/takeover off` 可提前退出。重启后接管自动失效",
		mins, expiresAt.Format("15:04:05"),
	)
}

func effectiveTakeoverMaxMinutes(cfg *config.Config) int {
	if cfg == nil || cfg.AdminTakeoverMaxMinutes < 1 {
		return config.DefaultAdminTakeoverMaxMinutes
	}
	if cfg.AdminTakeoverMaxMinutes > 60 {
		return 60
	}
	return cfg.AdminTakeoverMaxMinutes
}

func parseTakeoverMinutes(raw string, maxMins int) (int, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return 0, false
	}
	for _, suf := range []string{"分钟", "min", "m"} {
		if strings.HasSuffix(s, suf) {
			s = strings.TrimSpace(strings.TrimSuffix(s, suf))
			break
		}
	}
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > maxMins {
		return 0, false
	}
	return n, true
}

func formatRemainingDuration(d time.Duration) string {
	if d <= 0 {
		return "即将到期"
	}
	totalSec := int((d + 500*time.Millisecond) / time.Second)
	if totalSec < 60 {
		return fmt.Sprintf("%d 秒", max(1, totalSec))
	}
	days := totalSec / 86400
	hours := (totalSec % 86400) / 3600
	mins := (totalSec % 3600) / 60
	secs := totalSec % 60
	switch {
	case days > 0:
		if hours > 0 {
			return fmt.Sprintf("%d 天 %d 小时", days, hours)
		}
		return fmt.Sprintf("%d 天", days)
	case hours > 0:
		if mins > 0 {
			return fmt.Sprintf("%d 小时 %d 分钟", hours, mins)
		}
		return fmt.Sprintf("%d 小时", hours)
	default:
		if secs > 0 && mins < 10 {
			return fmt.Sprintf("%d 分 %d 秒", mins, secs)
		}
		return fmt.Sprintf("%d 分钟", mins)
	}
}
