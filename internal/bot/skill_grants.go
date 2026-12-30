package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

const (
	skillGrantKVPrefix   = "skill_grants:"
	defaultSkillGrantTTL = 30 * time.Minute
	minSkillGrantTTL     = 1 * time.Minute
	maxSkillGrantTTL     = 7 * 24 * time.Hour
)

type skillGrant struct {
	Skill     string `json:"skill"`
	UserID    string `json:"user_id,omitempty"` // empty = entire group
	ExpiresAt int64  `json:"expires_at"`        // 0 = permanent until /revoke
	GrantedBy string `json:"granted_by"`
	GrantedAt int64  `json:"granted_at"`
}

type skillGrantTimerKey struct {
	chatID string
	userID string
	skill  string // lowercased
}

type skillGrantTimerEntry struct {
	seq       uint64
	expiresAt int64
	timer     *time.Timer
}

var errExpiredGrant = errors.New("skill grant expired or revoked")

type grantedRun struct {
	chatID, userID string
	skills         []string
	cancel         context.CancelCauseFunc
}

type skillGrantManager struct {
	running map[*grantedRun]struct{}
	mu      sync.Mutex
	seq     uint64
	timers  map[skillGrantTimerKey]*skillGrantTimerEntry
}

func skillGrantKey(chatID string) string {
	return skillGrantKVPrefix + chatID
}

func (b *Bot) initSkillGrantsOnStartup() {
	if b.store == nil {
		return
	}
	groups, err := b.store.ListGroups()
	if err != nil {
		slog.Warn("load groups for skill grants failed", "err", err)
		return
	}
	for _, g := range groups {
		if g == nil || g.ChatID == "" {
			continue
		}
		_, _ = b.loadActiveSkillGrants(g.ChatID)
	}
}

func (b *Bot) stopSkillGrantTimers() {
	b.skillGrants.mu.Lock()
	timers := make([]*time.Timer, 0, len(b.skillGrants.timers))
	for k, ent := range b.skillGrants.timers {
		if ent.timer != nil {
			timers = append(timers, ent.timer)
		}
		delete(b.skillGrants.timers, k)
	}
	b.skillGrants.mu.Unlock()
	for _, t := range timers {
		t.Stop()
	}
}

func (b *Bot) loadActiveSkillGrants(chatID string) ([]skillGrant, error) {
	if b.store == nil || strings.TrimSpace(chatID) == "" {
		return nil, nil
	}
	b.skillGrants.mu.Lock()
	grants, pruned, err := b.readActiveSkillGrantsLocked(chatID)
	if err == nil {
		b.armSkillGrantTimersLocked(chatID, grants)
	}
	b.skillGrants.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if pruned {
		// Best-effort compaction of expired rows back to kv_state.
		b.skillGrants.mu.Lock()
		fresh, _, rerr := b.readActiveSkillGrantsLocked(chatID)
		if rerr == nil {
			_ = b.writeSkillGrantsLocked(chatID, fresh)
		}
		b.skillGrants.mu.Unlock()
	}
	return grants, nil
}

func (b *Bot) readActiveSkillGrantsLocked(chatID string) (active []skillGrant, pruned bool, err error) {
	raw, err := b.store.GetKV(skillGrantKey(chatID))
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil, false, err
	}
	var all []skillGrant
	if err := json.Unmarshal([]byte(raw), &all); err != nil {
		return nil, false, fmt.Errorf("技能委派记录损坏: %w", err)
	}
	nowUnix := b.now().Unix()
	active = make([]skillGrant, 0, len(all))
	for _, g := range all {
		g.Skill = strings.TrimSpace(g.Skill)
		g.UserID = strings.TrimSpace(g.UserID)
		if g.Skill == "" {
			pruned = true
			continue
		}
		if g.ExpiresAt > 0 && g.ExpiresAt <= nowUnix {
			pruned = true
			continue
		}
		active = append(active, g)
	}
	return active, pruned, nil
}

func (b *Bot) writeSkillGrantsLocked(chatID string, grants []skillGrant) error {
	if len(grants) == 0 {
		return b.store.SetKV(skillGrantKey(chatID), "[]")
	}
	raw, err := json.Marshal(grants)
	if err != nil {
		return err
	}
	return b.store.SetKV(skillGrantKey(chatID), string(raw))
}

func (b *Bot) armSkillGrantTimersLocked(chatID string, grants []skillGrant) {
	// Also cover expiry found lazily by a reader before the timer fires.
	// Overlapping group and personal grants can independently keep a skill live.
	for run := range b.skillGrants.running {
		if run.chatID != chatID {
			continue
		}
		for _, name := range run.skills {
			if !slices.ContainsFunc(grants, func(g skillGrant) bool {
				return (g.UserID == "" || g.UserID == run.userID) && strings.EqualFold(g.Skill, name)
			}) {
				run.cancel(errExpiredGrant)
				break
			}
		}
	}
	if b.skillGrants.timers == nil {
		b.skillGrants.timers = make(map[skillGrantTimerKey]*skillGrantTimerEntry)
	}
	now := b.now()
	keep := make(map[skillGrantTimerKey]int64, len(grants))
	for _, g := range grants {
		if g.ExpiresAt <= 0 {
			continue
		}
		tk := skillGrantTimerKey{
			chatID: chatID,
			userID: g.UserID,
			skill:  strings.ToLower(g.Skill),
		}
		keep[tk] = g.ExpiresAt
		if cur, ok := b.skillGrants.timers[tk]; ok && cur.expiresAt == g.ExpiresAt {
			continue
		} else if ok && cur.timer != nil {
			cur.timer.Stop()
		}
		delay := time.Unix(g.ExpiresAt, 0).Sub(now)
		if delay < time.Millisecond {
			delay = time.Millisecond
		}
		b.skillGrants.seq++
		seq := b.skillGrants.seq
		grantCopy := g
		ent := &skillGrantTimerEntry{
			seq:       seq,
			expiresAt: g.ExpiresAt,
		}
		ent.timer = time.AfterFunc(delay, func() {
			b.onSkillGrantExpired(tk, seq, grantCopy)
		})
		b.skillGrants.timers[tk] = ent
	}
	for tk, ent := range b.skillGrants.timers {
		if tk.chatID != chatID {
			continue
		}
		if _, ok := keep[tk]; !ok {
			if ent.timer != nil {
				ent.timer.Stop()
			}
			delete(b.skillGrants.timers, tk)
		}
	}
}

func (b *Bot) onSkillGrantExpired(tk skillGrantTimerKey, seq uint64, g skillGrant) {
	b.skillGrants.mu.Lock()
	cur, ok := b.skillGrants.timers[tk]
	if !ok || cur.seq != seq {
		b.skillGrants.mu.Unlock()
		return
	}
	delete(b.skillGrants.timers, tk)
	active, pruned, err := b.readActiveSkillGrantsLocked(tk.chatID)
	if err == nil {
		if pruned {
			_ = b.writeSkillGrantsLocked(tk.chatID, active)
		}
		b.armSkillGrantTimersLocked(tk.chatID, active)
	} else {
		for run := range b.skillGrants.running {
			if run.chatID == tk.chatID {
				run.cancel(errExpiredGrant)
			}
		}
	}
	b.skillGrants.mu.Unlock()
	if b.engine != nil {
		b.engine.RetireSessions(tk.chatID, tk.userID)
	}
	slog.Info("skill grant expired; evicted warm sessions",
		"chat", tk.chatID, "user", tk.userID, "skill", g.Skill)
}

func isSkillDelegableUnderConfig(cfg *config.Config, skill string) bool {
	if cfg == nil || skill == "" {
		return false
	}
	if config.SkillExcluded(skill, cfg.TrustedSkillExcludePrefixes) {
		return false
	}
	if config.MatchSkillPattern(skill, cfg.PrivilegedSkills) {
		return false
	}
	return config.MatchSkillPattern(skill, cfg.DelegableSkills)
}

// Bind a task to the exact grants observed when it starts. Registration and
// grant changes share a mutex, so no revoke can slip between read and dispatch.
func (b *Bot) bindGrantedSkills(ctx context.Context, cfg *config.Config, chatID, userID string) (context.Context, []string, func(), error) {
	if len(cfg.DelegableSkills) == 0 {
		return ctx, nil, func() {}, nil
	}
	b.skillGrants.mu.Lock()
	defer b.skillGrants.mu.Unlock()
	active, _, err := b.readActiveSkillGrantsLocked(chatID)
	if err != nil {
		return ctx, nil, nil, err
	}
	b.armSkillGrantTimersLocked(chatID, active)
	skills := grantedSkillNames(cfg, active, userID)
	if len(skills) == 0 {
		return ctx, nil, func() {}, nil
	}
	ctx, cancel := context.WithCancelCause(ctx)
	run := &grantedRun{chatID, userID, skills, cancel}
	if b.skillGrants.running == nil {
		b.skillGrants.running = make(map[*grantedRun]struct{})
	}
	b.skillGrants.running[run] = struct{}{}
	return ctx, skills, func() {
		b.skillGrants.mu.Lock()
		delete(b.skillGrants.running, run)
		b.skillGrants.mu.Unlock()
		cancel(nil)
	}, nil
}

func (b *Bot) effectiveGrantedSkills(cfg *config.Config, chatID, userID string) []string {
	grants, err := b.loadActiveSkillGrants(chatID)
	if err != nil {
		return nil
	}
	return grantedSkillNames(cfg, grants, userID)
}

func grantedSkillNames(cfg *config.Config, grants []skillGrant, userID string) []string {
	seen := make(map[string]struct{}, len(grants))
	out := make([]string, 0, len(grants))
	for _, g := range grants {
		if g.UserID != "" && g.UserID != userID {
			continue
		}
		if !isSkillDelegableUnderConfig(cfg, g.Skill) {
			continue
		}
		low := strings.ToLower(g.Skill)
		if _, dup := seen[low]; dup {
			continue
		}
		seen[low] = struct{}{}
		out = append(out, g.Skill)
	}
	slices.Sort(out)
	return out
}

// effectiveChatGrants returns all non-expired grants in chatID that are still
// permitted by current cfg.DelegableSkills / PrivilegedSkills / ExcludePrefixes.
func (b *Bot) effectiveChatGrants(cfg *config.Config, chatID string) []skillGrant {
	if cfg == nil || chatID == "" {
		return nil
	}
	grants, err := b.loadActiveSkillGrants(chatID)
	if err != nil || len(grants) == 0 {
		return nil
	}
	out := make([]skillGrant, 0, len(grants))
	for _, g := range grants {
		if !isSkillDelegableUnderConfig(cfg, g.Skill) {
			continue
		}
		out = append(out, g)
	}
	slices.SortFunc(out, func(a, b skillGrant) int {
		if c := strings.Compare(strings.ToLower(a.Skill), strings.ToLower(b.Skill)); c != 0 {
			return c
		}
		return strings.Compare(a.UserID, b.UserID)
	})
	return out
}

func parseGrantDurationSpec(raw string) (dur time.Duration, permanent bool, ok bool, errMsg string) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return defaultSkillGrantTTL, false, true, ""
	}
	if s == "on" || s == "持续" || s == "永久" {
		return 0, true, true, ""
	}
	if strings.HasSuffix(s, "d") && len(s) >= 2 {
		numStr := s[:len(s)-1]
		days, err := strconv.Atoi(numStr)
		if err != nil {
			return 0, false, false, "❌ 时长格式无效，支持 `30m`、`2h`、`1d`（最长 `7d`）或 `on`。"
		}
		d := time.Duration(days) * 24 * time.Hour
		if d < minSkillGrantTTL || d > maxSkillGrantTTL {
			return 0, false, false, "❌ 委派时长须在 `1m` 至 `7d` 之间，或使用 `on`。"
		}
		return d, false, true, ""
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, false, false, ""
	}
	if d < minSkillGrantTTL || d > maxSkillGrantTTL {
		return 0, false, false, "❌ 委派时长须在 `1m` 至 `7d` 之间（如 `30m`、`2h`、`1d`），或使用 `on`。"
	}
	return d, false, true, ""
}

func looksLikeDurationToken(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return false
	}
	return (s[0] >= '0' && s[0] <= '9') || s[0] == '-' || s == "on" || s == "持续" || s == "永久"
}

func (b *Bot) handleGrantCommand(msg *wecom.IncomingMessage, arg string) string {
	if !b.IsAdmin(msg.UserID) {
		return "🔒 该指令仅管理员可用。"
	}
	if msg.ChatType != "group" {
		return "ℹ️ 技能委派仅用于群聊；管理员在私聊中默认已拥有本机原生全部技能。"
	}
	fields := strings.Fields(strings.TrimSpace(arg))
	if len(fields) == 0 || len(fields) > 3 {
		return "用法：`/grant <skill> [30m|2h|1d|on] [id:userid]`\n- 未填时长默认 `30m`（范围 `1m`~`7d`，`on` 为持续有效）\n- 省略成员对全群生效，个人可用 `/grant <skill> 30m <userid>`。" + memberIDHint
	}

	rawSkill := strings.TrimSpace(fields[0])
	if !config.ValidSkillPattern(rawSkill) || strings.HasSuffix(rawSkill, "*") {
		return fmt.Sprintf("❌ 无效技能名 `%s`（需填写具体技能目录名，不支持通配符）。", rawSkill)
	}

	dur := defaultSkillGrantTTL
	permanent := false
	var targetUser string
	hasDuration := false

	for idx, tok := range fields[1:] {
		if strings.HasPrefix(tok, "@") || strings.HasPrefix(tok, "id:") {
			if targetUser != "" {
				return "❌ 只能指定一名成员。" + memberIDHint
			}
			targetUser = tok
			continue
		}
		// After a duration, a plain number can be a UserID. A second
		// duration (including a malformed one) must not become a target.
		if idx == len(fields)-2 && hasDuration && targetUser == "" && (!looksLikeDurationToken(tok) || strings.Trim(tok, "0123456789") == "") {
			targetUser = tok
			continue
		}
		if d, perm, ok, errMsg := parseGrantDurationSpec(tok); ok {
			if hasDuration {
				return "❌ 重复指定了委派时长。指定成员可用 `/grant <skill> 30m id:userid`。"
			}
			dur, permanent, hasDuration = d, perm, true
			continue
		} else if errMsg != "" {
			return errMsg
		}
		if looksLikeDurationToken(tok) {
			return "❌ 时长格式无效，支持 `30m`、`2h`、`1d`（最长 `7d`）或 `on`。"
		}
		return "❌ 参数无效。个人授权用 `/grant <skill> 30m <userid>`。" + memberIDHint
	}
	if targetUser != "" {
		var problem string
		targetUser, problem = b.groupMemberTarget(msg.ChatID, targetUser)
		if problem != "" {
			return problem
		}
	}

	cfg := b.config()
	if config.SkillExcluded(rawSkill, cfg.TrustedSkillExcludePrefixes) {
		return fmt.Sprintf("🔒 技能 `%s` 命中永久排除前缀（`trusted_skill_exclude_prefixes`），禁止委派。", rawSkill)
	}
	if config.MatchSkillPattern(rawSkill, cfg.PrivilegedSkills) {
		return fmt.Sprintf("🔒 技能 `%s` 属于管理员专属特权技能（`privileged_skills`），禁止委派；管理员可使用 `/exec` 执行。", rawSkill)
	}
	if !config.MatchSkillPattern(rawSkill, cfg.DelegableSkills) {
		return fmt.Sprintf("🔒 技能 `%s` 未配置在 `delegable_skills` 白名单中，无法委派。", rawSkill)
	}
	canonicalSkill, exists := agent.DelegableSkill(cfg, rawSkill)
	if !exists {
		return fmt.Sprintf("❌ 本机技能目录中未找到 `%s`（需包含 `SKILL.md`），请先确认已安装。", rawSkill)
	}

	now := b.now()
	var expiresAt int64
	if !permanent {
		expiresAt = now.Add(dur).Unix()
	}
	entry := skillGrant{
		Skill:     canonicalSkill,
		UserID:    targetUser,
		ExpiresAt: expiresAt,
		GrantedBy: msg.UserID,
		GrantedAt: now.Unix(),
	}

	b.skillGrants.mu.Lock()
	active, _, err := b.readActiveSkillGrantsLocked(msg.ChatID)
	if err != nil {
		b.skillGrants.mu.Unlock()
		return "❌ 读取技能委派状态失败：" + err.Error()
	}
	replaced := false
	for i := range active {
		if strings.EqualFold(active[i].Skill, canonicalSkill) && active[i].UserID == targetUser {
			active[i] = entry
			replaced = true
			break
		}
	}
	if !replaced {
		active = append(active, entry)
	}
	if err := b.writeSkillGrantsLocked(msg.ChatID, active); err != nil {
		b.skillGrants.mu.Unlock()
		return "❌ 保存技能委派失败：" + err.Error()
	}
	b.armSkillGrantTimersLocked(msg.ChatID, active)
	b.skillGrants.mu.Unlock()

	if b.engine != nil {
		b.engine.RetireSessions(msg.ChatID, targetUser)
	}

	scopeLabel := "全群成员"
	if targetUser != "" {
		scopeLabel = "仅 `" + targetUser + "`"
	}
	ttlLabel := "持续有效（至手动 `/revoke`）"
	if !permanent {
		ttlLabel = fmt.Sprintf("%s（到期：%s）", formatRemainingDuration(dur), time.Unix(expiresAt, 0).Format("01-02 15:04:05"))
	}
	slog.Info("skill grant updated",
		"chat", msg.ChatID, "skill", canonicalSkill, "target_user", targetUser,
		"granted_by", msg.UserID, "expires_at", expiresAt)

	revoke := "/revoke " + canonicalSkill
	if targetUser != "" {
		revoke += " " + targetUser
	}
	reply := fmt.Sprintf("✅ **已委派技能** `%s`\n- 生效范围：%s\n- 有效期：%s\n- 回收方式：`%s`",
		canonicalSkill, scopeLabel, ttlLabel, revoke)
	if !cfg.IsTrustedGroupMode() {
		reply += "\n> 提示：当前 `group_mode` 非 `trusted`，该委派将在 `group_mode: trusted` 下生效。"
	}
	return reply
}

func (b *Bot) handleRevokeCommand(msg *wecom.IncomingMessage, arg string) string {
	if !b.IsAdmin(msg.UserID) {
		return "🔒 该指令仅管理员可用。"
	}
	if msg.ChatType != "group" {
		return "ℹ️ 技能委派仅用于群聊。"
	}
	fields := strings.Fields(strings.TrimSpace(arg))
	if len(fields) == 0 || len(fields) > 2 {
		return "用法：`/revoke <skill|all> [userid]`，省略成员会撤销所有匹配的委派。" + memberIDHint
	}
	targetSkill := strings.TrimSpace(fields[0])
	revokeAll := strings.EqualFold(targetSkill, "all") || targetSkill == "全部"
	targetUser := ""
	if len(fields) == 2 {
		// A revoke can only match an exact stored grant, even if the
		// member's old callbacks have already been pruned.
		targetUser, _ = parseMemberTarget(fields[1])
		if targetUser == "" {
			return "❌ 目标成员格式无效，未撤销。" + memberIDHint
		}
	}

	b.skillGrants.mu.Lock()
	active, _, err := b.readActiveSkillGrantsLocked(msg.ChatID)
	if err != nil {
		b.skillGrants.mu.Unlock()
		return "❌ 读取技能委派状态失败：" + err.Error()
	}
	var kept []skillGrant
	var removed []skillGrant
	removedGroupWide := false
	hasRemainingGroupGrantForSkill := false

	for _, g := range active {
		skillMatch := revokeAll || strings.EqualFold(g.Skill, targetSkill)
		userMatch := targetUser == "" || g.UserID == targetUser
		if skillMatch && userMatch {
			removed = append(removed, g)
			if g.UserID == "" {
				removedGroupWide = true
			}
			continue
		}
		if skillMatch && targetUser != "" && g.UserID == "" {
			hasRemainingGroupGrantForSkill = true
		}
		kept = append(kept, g)
	}
	if len(removed) == 0 {
		b.skillGrants.mu.Unlock()
		if targetUser != "" && strings.HasPrefix(fields[1], "@") {
			return "未找到该 UserID 对应的个人委派，未改变全群委派。请用 `/grants` 核对。" + memberIDHint
		}
		if hasRemainingGroupGrantForSkill {
			return fmt.Sprintf("ℹ️ 未找到仅针对 `%s` 的单独授权，但本群存在**全群级** `%s` 委派；如需撤销全群授权请发 `/revoke %s`。", targetUser, targetSkill, targetSkill)
		}
		return "ℹ️ 当前群未找到匹配的技能委派记录。"
	}
	if err := b.writeSkillGrantsLocked(msg.ChatID, kept); err != nil {
		b.skillGrants.mu.Unlock()
		return "❌ 保存撤销结果失败：" + err.Error()
	}
	b.armSkillGrantTimersLocked(msg.ChatID, kept)
	b.skillGrants.mu.Unlock()

	// A queued request resolves the latest policy on admission. Already
	// running tasks were cancelled above only if they lost a required grant.
	if b.engine != nil {
		if removedGroupWide {
			b.engine.RetireSessions(msg.ChatID, "")
		} else {
			retired := map[string]bool{}
			for _, grant := range removed {
				if !retired[grant.UserID] {
					b.engine.RetireSessions(msg.ChatID, grant.UserID)
					retired[grant.UserID] = true
				}
			}
		}
	}

	slog.Warn("skill grant revoked",
		"chat", msg.ChatID, "skill", targetSkill, "target_user", targetUser,
		"removed_count", len(removed), "revoked_by", msg.UserID)

	names := make([]string, 0, len(removed))
	for _, r := range removed {
		if r.UserID == "" {
			names = append(names, fmt.Sprintf("`%s`（全群）", r.Skill))
		} else {
			names = append(names, fmt.Sprintf("`%s`（@%s）", r.Skill, r.UserID))
		}
	}
	reply := fmt.Sprintf("✅ **已撤销技能委派**（共 %d 项）：%s\n已终止受影响在途任务并回收热会话。", len(removed), strings.Join(names, "、"))
	if hasRemainingGroupGrantForSkill {
		reply += fmt.Sprintf("\n> 提示：本群仍存在全群级委派，如需对全群回收请发 `/revoke %s`。", targetSkill)
	}
	return reply
}

func (b *Bot) handleGrantsCommand(msg *wecom.IncomingMessage) string {
	if !b.IsAdmin(msg.UserID) {
		return "🔒 该指令仅管理员可用。"
	}
	if msg.ChatType != "group" {
		return "ℹ️ 技能委派仅用于群聊；管理员在私聊中默认拥有本机原生全部技能。"
	}
	cfg := b.config()
	grants := b.effectiveChatGrants(cfg, msg.ChatID)
	if len(grants) == 0 {
		if len(cfg.DelegableSkills) == 0 {
			return "📋 **当前群技能委派**：无（`config.yaml` 尚未配置 `delegable_skills` 白名单）。"
		}
		return fmt.Sprintf("📋 **当前群技能委派**：暂无有效委派。\n- 可委派模式：`%s`\n- 授权用法：`/grant <skill> [30m|2h|1d|on] [id:userid]`，省略成员对全群生效。",
			strings.Join(cfg.DelegableSkills, "`, `"))
	}
	now := b.now()
	var out strings.Builder
	fmt.Fprintf(&out, "📋 **当前群有效技能委派（共 %d 项）**\n", len(grants))
	for _, g := range grants {
		scope := "全群"
		if g.UserID != "" {
			scope = "@" + g.UserID
		}
		ttl := "持续有效"
		if g.ExpiresAt > 0 {
			rem := time.Unix(g.ExpiresAt, 0).Sub(now)
			ttl = fmt.Sprintf("剩余 %s（%s 到期）", formatRemainingDuration(rem), time.Unix(g.ExpiresAt, 0).Format("01-02 15:04"))
		}
		fmt.Fprintf(&out, "- `%s` · %s · %s\n", g.Skill, scope, ttl)
	}
	out.WriteString("\n撤销发 `/revoke <skill|all> [userid]`，省略成员会撤销所有匹配的委派。")
	return strings.TrimSpace(out.String())
}

func (b *Bot) formatGrantSummaryForStatus(cfg *config.Config, chatID, userID string, isAdmin bool) string {
	grants := b.effectiveChatGrants(cfg, chatID)
	if len(grants) == 0 {
		return ""
	}
	now := b.now()
	var parts []string
	for _, g := range grants {
		if !isAdmin && g.UserID != "" && g.UserID != userID {
			continue
		}
		scope := "全群"
		if g.UserID != "" {
			if isAdmin {
				scope = "@" + g.UserID
			} else {
				scope = "仅本人"
			}
		}
		ttl := "持续"
		if g.ExpiresAt > 0 {
			ttl = "余 " + formatRemainingDuration(time.Unix(g.ExpiresAt, 0).Sub(now))
		}
		parts = append(parts, fmt.Sprintf("`%s`(%s, %s)", g.Skill, scope, ttl))
	}
	return strings.Join(parts, "、")
}
