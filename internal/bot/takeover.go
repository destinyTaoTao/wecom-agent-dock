package bot

import (
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

type takeoverKey struct {
	chatID string
	userID string
}

type takeoverEntry struct {
	seq       uint64
	expiresAt time.Time
	timer     *time.Timer
}

// takeoverState maintains strictly in-memory admin group takeover windows
// keyed by (chatID, userID). Process restarts automatically clear all windows.
type takeoverState struct {
	mu       sync.Mutex
	seq      uint64
	active   map[takeoverKey]*takeoverEntry
	inFlight map[takeoverKey]int                 // ref-counted active/queued elevated turns for immediate cancellation
	execKeys map[takeoverKey]map[string]struct{} // tracked "<chat>:<user>:<agent>:exec" keys for guaranteed eviction
}

// beginElevatedTurn registers an admitted/queued elevated turn for (chatID, userID)
// so /reload disabling admin_group_takeover, /takeover off, or admin revocation
// can immediately cancel in-flight or queued elevated tasks.
func (b *Bot) beginElevatedTurn(chatID, userID string) func() {
	if chatID == "" || userID == "" {
		return func() {}
	}
	k := takeoverKey{chatID: chatID, userID: userID}
	b.takeovers.mu.Lock()
	if b.takeovers.inFlight == nil {
		b.takeovers.inFlight = make(map[takeoverKey]int)
	}
	b.takeovers.inFlight[k]++
	b.takeovers.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			b.takeovers.mu.Lock()
			if n := b.takeovers.inFlight[k]; n <= 1 {
				delete(b.takeovers.inFlight, k)
			} else {
				b.takeovers.inFlight[k] = n - 1
			}
			b.takeovers.mu.Unlock()
		})
	}
}

func (b *Bot) recordExecSession(chatID, userID, sessionKey string) {
	if chatID == "" || userID == "" || sessionKey == "" {
		return
	}
	k := takeoverKey{chatID: chatID, userID: userID}
	b.takeovers.mu.Lock()
	if b.takeovers.execKeys == nil {
		b.takeovers.execKeys = make(map[takeoverKey]map[string]struct{})
	}
	set := b.takeovers.execKeys[k]
	if set == nil {
		set = make(map[string]struct{})
		b.takeovers.execKeys[k] = set
	}
	set[sessionKey] = struct{}{}
	b.takeovers.mu.Unlock()
}

func (b *Bot) evictExecSessions(chatID, userID string) {
	k := takeoverKey{chatID: chatID, userID: userID}
	b.takeovers.mu.Lock()
	var keys []string
	if set := b.takeovers.execKeys[k]; len(set) > 0 {
		keys = make([]string, 0, len(set))
		for sk := range set {
			keys = append(keys, sk)
		}
		delete(b.takeovers.execKeys, k)
	}
	b.takeovers.mu.Unlock()

	if b.engine == nil {
		return
	}
	seen := make(map[string]struct{}, len(keys)+3)
	for _, sk := range keys {
		seen[sk] = struct{}{}
		b.engine.EvictSession(sk)
	}
	for _, ag := range []string{"codex", "claude", "opencode"} {
		sk := chatID + ":" + userID + ":" + ag + ":exec"
		if _, ok := seen[sk]; !ok {
			b.engine.EvictSession(sk)
		}
	}
}

func (b *Bot) evictExecUserAllChats(userID string) {
	if userID == "" {
		return
	}
	var keys []string
	var timers []*time.Timer
	var cancelPairs []takeoverKey
	seenPair := make(map[takeoverKey]struct{})
	addPair := func(k takeoverKey) {
		if _, ok := seenPair[k]; !ok {
			seenPair[k] = struct{}{}
			cancelPairs = append(cancelPairs, k)
		}
	}
	b.takeovers.mu.Lock()
	for k, ent := range b.takeovers.active {
		if k.userID == userID {
			if ent.timer != nil {
				timers = append(timers, ent.timer)
			}
			addPair(k)
			delete(b.takeovers.active, k)
		}
	}
	for k, n := range b.takeovers.inFlight {
		if k.userID == userID && n > 0 {
			addPair(k)
		}
	}
	for k, set := range b.takeovers.execKeys {
		if k.userID == userID {
			for sk := range set {
				keys = append(keys, sk)
			}
			addPair(k)
			delete(b.takeovers.execKeys, k)
		}
	}
	b.takeovers.mu.Unlock()

	for _, t := range timers {
		t.Stop()
	}
	for _, k := range cancelPairs {
		if b.sched != nil {
			b.sched.CancelUser(k.chatID, k.userID)
		}
	}
	if b.engine != nil {
		seenKey := make(map[string]struct{}, len(keys)+len(cancelPairs)*3)
		for _, sk := range keys {
			seenKey[sk] = struct{}{}
			b.engine.EvictSession(sk)
		}
		for _, k := range cancelPairs {
			for _, ag := range []string{"codex", "claude", "opencode"} {
				sk := k.chatID + ":" + k.userID + ":" + ag + ":exec"
				if _, ok := seenKey[sk]; !ok {
					seenKey[sk] = struct{}{}
					b.engine.EvictSession(sk)
				}
			}
		}
	}
}

func (b *Bot) clearTakeoverChat(chatID string) {
	if chatID == "" {
		return
	}
	var timers []*time.Timer
	var keys []string
	var cancelPairs []takeoverKey
	seenPair := make(map[takeoverKey]struct{})
	addPair := func(k takeoverKey) {
		if _, ok := seenPair[k]; !ok {
			seenPair[k] = struct{}{}
			cancelPairs = append(cancelPairs, k)
		}
	}
	b.takeovers.mu.Lock()
	for k, ent := range b.takeovers.active {
		if k.chatID == chatID {
			if ent.timer != nil {
				timers = append(timers, ent.timer)
			}
			addPair(k)
			delete(b.takeovers.active, k)
		}
	}
	for k, n := range b.takeovers.inFlight {
		if k.chatID == chatID && n > 0 {
			addPair(k)
		}
	}
	for k, set := range b.takeovers.execKeys {
		if k.chatID == chatID {
			for sk := range set {
				keys = append(keys, sk)
			}
			addPair(k)
			delete(b.takeovers.execKeys, k)
		}
	}
	b.takeovers.mu.Unlock()

	for _, t := range timers {
		t.Stop()
	}
	for _, k := range cancelPairs {
		if b.sched != nil {
			b.sched.CancelUser(k.chatID, k.userID)
		}
	}
	if b.engine != nil {
		for _, sk := range keys {
			b.engine.EvictSession(sk)
		}
	}
}

func (b *Bot) clearAllTakeovers(evictSessions bool) {
	var timers []*time.Timer
	var keys []string
	var cancelPairs []takeoverKey
	seenPair := make(map[takeoverKey]struct{})
	addPair := func(k takeoverKey) {
		if _, ok := seenPair[k]; !ok {
			seenPair[k] = struct{}{}
			cancelPairs = append(cancelPairs, k)
		}
	}
	b.takeovers.mu.Lock()
	for k, ent := range b.takeovers.active {
		if ent.timer != nil {
			timers = append(timers, ent.timer)
		}
		addPair(k)
		delete(b.takeovers.active, k)
	}
	for k, n := range b.takeovers.inFlight {
		if n > 0 {
			addPair(k)
		}
	}
	for k, set := range b.takeovers.execKeys {
		for sk := range set {
			keys = append(keys, sk)
		}
		addPair(k)
		delete(b.takeovers.execKeys, k)
	}
	b.takeovers.mu.Unlock()

	for _, t := range timers {
		t.Stop()
	}
	if evictSessions {
		for _, k := range cancelPairs {
			if b.sched != nil {
				b.sched.CancelUser(k.chatID, k.userID)
			}
		}
		if b.engine != nil {
			seenKey := make(map[string]struct{}, len(keys)+len(cancelPairs)*3)
			for _, sk := range keys {
				seenKey[sk] = struct{}{}
				b.engine.EvictSession(sk)
			}
			for _, k := range cancelPairs {
				for _, ag := range []string{"codex", "claude", "opencode"} {
					sk := k.chatID + ":" + k.userID + ":" + ag + ":exec"
					if _, ok := seenKey[sk]; !ok {
						seenKey[sk] = struct{}{}
						b.engine.EvictSession(sk)
					}
				}
			}
		}
	}
}

func (b *Bot) activateTakeover(chatID, userID string, duration time.Duration) time.Time {
	now := b.now()
	expiresAt := now.Add(duration)
	k := takeoverKey{chatID: chatID, userID: userID}

	b.takeovers.mu.Lock()
	if b.takeovers.active == nil {
		b.takeovers.active = make(map[takeoverKey]*takeoverEntry)
	}
	if old, ok := b.takeovers.active[k]; ok && old.timer != nil {
		old.timer.Stop()
	}
	b.takeovers.seq++
	seq := b.takeovers.seq
	ent := &takeoverEntry{
		seq:       seq,
		expiresAt: expiresAt,
	}
	ent.timer = time.AfterFunc(duration, func() {
		expired := false
		b.takeovers.mu.Lock()
		if cur, ok := b.takeovers.active[k]; ok && cur.seq == seq {
			delete(b.takeovers.active, k)
			expired = true
		}
		b.takeovers.mu.Unlock()
		if expired {
			slog.Warn("admin group takeover expired", "chat", chatID, "user", userID)
			b.evictExecSessions(chatID, userID)
		}
	})
	b.takeovers.active[k] = ent
	b.takeovers.mu.Unlock()
	return expiresAt
}

func (b *Bot) deactivateTakeover(chatID, userID string) bool {
	k := takeoverKey{chatID: chatID, userID: userID}
	var oldTimer *time.Timer
	existed := false
	hasInFlight := false
	b.takeovers.mu.Lock()
	if ent, ok := b.takeovers.active[k]; ok {
		oldTimer = ent.timer
		delete(b.takeovers.active, k)
		existed = true
	}
	if b.takeovers.inFlight[k] > 0 {
		hasInFlight = true
	}
	b.takeovers.mu.Unlock()
	if oldTimer != nil {
		oldTimer.Stop()
	}
	if hasInFlight && b.sched != nil {
		b.sched.CancelUser(chatID, userID)
	}
	b.evictExecSessions(chatID, userID)
	return existed
}

func (b *Bot) takeoverRemaining(chatID, userID string) (time.Duration, time.Time, bool) {
	if chatID == "" || userID == "" {
		return 0, time.Time{}, false
	}
	k := takeoverKey{chatID: chatID, userID: userID}
	now := b.now()
	var expiredTimer *time.Timer
	var expiredNow bool

	b.takeovers.mu.Lock()
	ent, ok := b.takeovers.active[k]
	if !ok {
		b.takeovers.mu.Unlock()
		return 0, time.Time{}, false
	}
	rem := ent.expiresAt.Sub(now)
	exp := ent.expiresAt
	if rem <= 0 {
		expiredTimer = ent.timer
		delete(b.takeovers.active, k)
		expiredNow = true
	}
	b.takeovers.mu.Unlock()

	if expiredTimer != nil {
		expiredTimer.Stop()
	}
	if expiredNow {
		b.evictExecSessions(chatID, userID)
		return 0, time.Time{}, false
	}
	return rem, exp, true
}

func (b *Bot) isTakeoverActive(chatID, userID string) bool {
	_, _, ok := b.takeoverRemaining(chatID, userID)
	return ok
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
		return "", "用法：`/exec <指令>`（别名 `/执行`，仅对本条消息授予管理员原生最高权限，执行完零残留）。", false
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
		return fmt.Sprintf("🛡️ **管理员接管状态**：当前未激活（已允许开启，单次最长 %d 分钟）。\n- 一次性高权：`/exec <指令>`\n- 限时接管：`/takeover [1..%d]`", maxMins, maxMins)
	}

	if msg.FromVoice || msg.HasQuote || msg.HasMedia() {
		return "⚠️ 为防范误触发，`/takeover` 仅限文字直发，已拒绝语音、引用或附件消息。"
	}

	if low == "off" || low == "stop" || low == "close" || low == "关闭" || low == "结束" || low == "退出" {
		existed := b.deactivateTakeover(msg.ChatID, msg.UserID)
		if existed {
			slog.Warn("admin group takeover ended manually", "chat", msg.ChatID, "user", msg.UserID)
			return "✅ 已退出本群管理员接管模式，并已回收独立 `:exec` 热会话。"
		}
		return "ℹ️ 当前群未处于管理员接管模式（已确认无残留 `:exec` 热会话）。"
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
			"- 仅对你本人在本群的**文字直发**消息生效，语音/引用自动拒绝，同群其他成员零影响\n"+
			"- 使用独立 `:exec` 会话与源仓库目录，不污染群共享 worktree，不写入群公开问答记录\n"+
			"- 进程重启自动失效；随时发送 `/takeover off` 立即退出并回收热会话",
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
