package bot

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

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

type skillGrantManager struct {
	mu     sync.Mutex
	seq    uint64
	timers map[skillGrantTimerKey]*skillGrantTimerEntry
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
	b.armSkillGrantTimersLocked(chatID, grants)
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
		delay := time.Unix(g.ExpiresAt, 0).Sub(now) + 50*time.Millisecond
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
	if b.store != nil {
		if active, pruned, err := b.readActiveSkillGrantsLocked(tk.chatID); err == nil && pruned {
			_ = b.writeSkillGrantsLocked(tk.chatID, active)
		}
	}
	b.skillGrants.mu.Unlock()

	if b.engine != nil {
		if tk.userID == "" {
			b.engine.EvictChat(tk.chatID)
		} else {
			b.engine.EvictUser(tk.chatID, tk.userID)
		}
	}
	slog.Info("skill grant expired; evicted warm sessions",
		"chat", tk.chatID, "user", tk.userID, "skill", g.Skill)
}

func skillExcludedByPrefixes(skill string, excludePrefixes []string) bool {
	if skill == "" || len(excludePrefixes) == 0 {
		return false
	}
	low := strings.ToLower(skill)
	for _, p := range excludePrefixes {
		p = strings.ToLower(strings.TrimSpace(p))
		if p != "" && strings.HasPrefix(low, p) {
			return true
		}
	}
	return false
}

func isSkillDelegableUnderConfig(cfg *config.Config, skill string) bool {
	if cfg == nil || skill == "" {
		return false
	}
	if skillExcludedByPrefixes(skill, cfg.TrustedSkillExcludePrefixes) {
		return false
	}
	if config.MatchSkillPattern(skill, cfg.PrivilegedSkills) {
		return false
	}
	return config.MatchSkillPattern(skill, cfg.DelegableSkills)
}

// effectiveGrantedSkills returns the sorted, deduplicated active delegated skill
// names valid for (chatID, userID) under the current config's delegable_skills rules.
func (b *Bot) effectiveGrantedSkills(cfg *config.Config, chatID, userID string) []string {
	if cfg == nil || len(cfg.DelegableSkills) == 0 || chatID == "" {
		return nil
	}
	grants, err := b.loadActiveSkillGrants(chatID)
	if err != nil || len(grants) == 0 {
		return nil
	}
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

// localSkillExists checks whether skill exists in any live local skill directory
// scanned by agent/policy.go (~/.agents/skills, codex_home/skills or ~/.codex/skills, ~/.claude/skills)
// and contains a regular SKILL.md file.
func localSkillExists(cfg *config.Config, skill string) (string, bool) {
	if skill == "" || strings.HasPrefix(skill, ".") || strings.Contains(skill, "..") || strings.ContainsAny(skill, `/\*`) {
		return "", false
	}
	user, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(user) == "" {
		return "", false
	}
	sources := []string{filepath.Join(user, ".agents", "skills")}
	if cfg != nil && strings.TrimSpace(cfg.Agents.Codex.CodexHome) != "" {
		sources = append(sources, filepath.Join(cfg.Agents.Codex.CodexHome, "skills"))
	} else {
		sources = append(sources, filepath.Join(user, ".codex", "skills"))
	}
	sources = append(sources, filepath.Join(user, ".claude", "skills"))

	for _, srcRoot := range sources {
		entries, err := os.ReadDir(srcRoot)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			name := entry.Name()
			if !strings.EqualFold(name, skill) {
				continue
			}
			cand := filepath.Join(srcRoot, name)
			resolved, err := filepath.EvalSymlinks(cand)
			if err != nil {
				continue
			}
			info, err := os.Stat(filepath.Join(resolved, "SKILL.md"))
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			return name, true
		}
	}
	return "", false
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
		return "用法：`/grant <技能名> [30m|2h|1d|on] [@userid]`（别名 `/授权技能`）\n- 未填时长默认 `30m`（范围 `1m`~`7d`，`on` 为持续有效）\n- 未填 `@userid` 对本群生效，填写 `@userid` 仅对该成员生效"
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
		if strings.HasPrefix(tok, "@") {
			uid := strings.TrimSpace(strings.TrimPrefix(tok, "@"))
			if uid == "" || len(uid) > 128 || targetUser != "" {
				return "❌ 目标成员格式无效，请使用 `@userid`。"
			}
			targetUser = uid
			continue
		}
		if d, perm, ok, errMsg := parseGrantDurationSpec(tok); ok {
			if hasDuration {
				return "❌ 重复指定了委派时长，用法：`/grant <技能名> [30m|2h|1d|on] [@userid]`。"
			}
			dur, permanent, hasDuration = d, perm, true
			continue
		} else if errMsg != "" {
			return errMsg
		}
		if looksLikeDurationToken(tok) {
			return "❌ 时长格式无效，支持 `30m`、`2h`、`1d`（最长 `7d`）或 `on`。"
		}
		// Allow bare userid in final position after a parsed duration (e.g. "/grant skill 2h alice").
		if idx == len(fields[1:])-1 && hasDuration && targetUser == "" && len(tok) <= 128 {
			targetUser = tok
			continue
		}
		return "❌ 参数无效，用法：`/grant <技能名> [30m|2h|1d|on] [@userid]`（指定成员请带 `@`）。"
	}

	cfg := b.config()
	if skillExcludedByPrefixes(rawSkill, cfg.TrustedSkillExcludePrefixes) {
		return fmt.Sprintf("🔒 技能 `%s` 命中永久排除前缀（`trusted_skill_exclude_prefixes`），禁止委派。", rawSkill)
	}
	if config.MatchSkillPattern(rawSkill, cfg.PrivilegedSkills) {
		return fmt.Sprintf("🔒 技能 `%s` 属于管理员专属特权技能（`privileged_skills`），禁止委派；管理员可使用 `/exec` 执行。", rawSkill)
	}
	if !config.MatchSkillPattern(rawSkill, cfg.DelegableSkills) {
		return fmt.Sprintf("🔒 技能 `%s` 未配置在 `delegable_skills` 白名单中，无法委派。", rawSkill)
	}
	canonicalSkill, exists := localSkillExists(cfg, rawSkill)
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

	// Evict target user's idle/active warm session when user-scoped so the grant
	// takes effect immediately; group-wide grants naturally rotate via boundary on next turn.
	if b.engine != nil && targetUser != "" {
		b.engine.EvictUser(msg.ChatID, targetUser)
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

	reply := fmt.Sprintf("✅ **已委派技能** `%s`\n- 生效范围：%s\n- 有效期：%s\n- 回收方式：到期自动失效，或随时发 `/revoke %s`",
		canonicalSkill, scopeLabel, ttlLabel, canonicalSkill)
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
		return "用法：`/revoke <技能名|all> [@userid]`（别名 `/撤销技能`）"
	}
	targetSkill := strings.TrimSpace(fields[0])
	revokeAll := strings.EqualFold(targetSkill, "all") || targetSkill == "全部"
	targetUser := ""
	if len(fields) == 2 {
		targetUser = strings.TrimSpace(strings.TrimPrefix(fields[1], "@"))
		if targetUser == "" {
			return "❌ 目标成员格式无效，请使用 `@userid`。"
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

	// Advance g.Epoch, cancel affected in-flight turns, and evict warm sessions.
	g, err := b.ensureGroupRecord(msg.ChatID, msg.BotName)
	if err != nil {
		return "❌ 撤销已写入但更新群会话代次失败：" + err.Error()
	}
	g.Epoch++
	if err := b.store.UpsertGroup(g); err != nil {
		return "❌ 撤销已写入但保存群状态失败：" + err.Error()
	}

	if targetUser == "" || removedGroupWide {
		b.sched.CancelChat(msg.ChatID)
		if b.engine != nil {
			b.engine.EvictChat(msg.ChatID)
		}
	} else {
		b.sched.CancelUser(msg.ChatID, targetUser)
		if b.engine != nil {
			b.engine.EvictUser(msg.ChatID, targetUser)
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
		return fmt.Sprintf("📋 **当前群技能委派**：暂无有效委派。\n- 可委派模式：`%s`\n- 授权用法：`/grant <技能名> [30m|2h|1d|on] [@userid]`",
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
	out.WriteString("\n撤销发 `/revoke <技能名|all> [@userid]`。")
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
