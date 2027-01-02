package bot

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
)

const (
	pairCodeTTL         = 15 * time.Minute
	pairCodeMaxFailures = 5
)

func (b *Bot) now() time.Time {
	if b.pairNow != nil {
		return b.pairNow()
	}
	return time.Now()
}

func (b *Bot) PairCode() string {
	b.adminMu.RLock()
	defer b.adminMu.RUnlock()
	if b.pairExpiresAt.IsZero() || !b.now().Before(b.pairExpiresAt) {
		return ""
	}
	return b.pairCode
}

func (b *Bot) startPairing() {
	b.adminMu.Lock()
	if b.pairCode == "" || !b.pairExpiresAt.IsZero() {
		b.adminMu.Unlock()
		return
	}
	b.pairExpiresAt = b.now().Add(pairCodeTTL)
	code := b.pairCode
	b.adminMu.Unlock()
	b.announcePairCode(code, false)
}

func (b *Bot) announcePairCode(code string, rotated bool) {
	b.adminMu.RLock()
	notify := b.pairNotify
	current := code != "" && b.pairCode == code && b.now().Before(b.pairExpiresAt)
	deadline := b.pairExpiresAt
	b.adminMu.RUnlock()
	if !current {
		return
	}
	if notify != nil {
		notify(code)
		return
	}
	writePairAnnouncement(os.Stdout, code, deadline, rotated)
}

func writePairAnnouncement(out *os.File, code string, deadline time.Time, rotated bool) {
	// A LaunchAgent or shell may redirect stdout to a persistent log.
	if info, err := out.Stat(); err != nil || info.Mode()&os.ModeCharDevice == 0 {
		fmt.Fprintln(out, "无法确认输出直达终端，配对码已隐藏。请先停止当前实例，再在前台启动，不要重定向输出。")
		fmt.Fprintln(out, "Windows 请用 PowerShell 或双击 start.cmd，macOS 请用终端或双击 start.command。也可运行 bots 添加静态管理员后重启。")
		return
	}
	message := "首次订阅成功，管理员配对码有效期为 15 分钟。"
	if rotated {
		message = "配对码已自动轮换，原有效期不变。"
	}
	fmt.Fprintf(out, "\n%s请在 %s 前私聊机器人发送以下命令，请勿发到群里。\n    /pair %s\n配对成功后，私聊 /whoami 核实身份，再设置登录自启。\n\n", message, deadline.Format("15:04:05"), code)
}

func (b *Bot) IsAdmin(userID string) bool {
	id := strings.TrimSpace(userID)
	b.adminMu.RLock()
	defer b.adminMu.RUnlock()
	return b.configAdmins[id] || b.pairedAdmins[id]
}

// saveDynamicAdminsLocked persists ONLY dynamically paired admins (never
// config-granted admins) so revoking an admin from config.yaml always takes effect.
func (b *Bot) saveDynamicAdminsLocked() error {
	list := make([]string, 0, len(b.pairedAdmins))
	for id := range b.pairedAdmins {
		list = append(list, id)
	}
	slices.Sort(list)
	raw, err := json.Marshal(list)
	if err != nil {
		return err
	}
	return b.store.SetKV("paired_admins", string(raw))
}

func (b *Bot) primaryAdminUserID() string {
	cfg := b.config()
	for _, a := range cfg.Admins {
		if t := strings.TrimSpace(a); t != "" {
			return t
		}
	}
	b.adminMu.RLock()
	defer b.adminMu.RUnlock()
	var ids []string
	for id := range b.pairedAdmins {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	if len(ids) > 0 {
		return ids[0]
	}
	return ""
}

func (b *Bot) allowBotUser(botName, userID string) bool {
	b.cfgMu.RLock()
	if len(b.liveBots) == 0 {
		b.cfgMu.RUnlock()
		return true
	}
	rt, ok := b.liveBots[botName]
	list := rt.allowFrom
	b.cfgMu.RUnlock()
	if !ok {
		return false
	}
	if len(list) == 0 {
		return true
	}
	for _, entry := range list {
		if entry == "*" || entry == userID {
			return true
		}
	}
	return false
}

func (b *Bot) allowDM(userID string, isAdmin bool) bool {
	if isAdmin {
		return true
	}
	cfg := b.config()
	switch cfg.DMPolicy {
	case "open":
		return true
	case "allowlist":
		return slices.Contains(cfg.AllowedDMUsers, userID)
	default:
		return false
	}
}

func (b *Bot) allowGroupMember(g *store.Group, userID string) bool {
	if slices.Contains(g.BlockedUsers, userID) {
		return false
	}
	if g.Allowlist || len(g.AllowedUsers) > 0 {
		return slices.Contains(g.AllowedUsers, userID)
	}
	return true
}

type memberTurn struct {
	user   string
	cancel context.CancelFunc
}

// Capture admission and register the revocation callback under the same lock
// as list edits. A revoke followed by an immediate re-grant cannot revive a
// pending submission, a queued request, or an answer still being delivered.
func (b *Bot) admitGroupTurn(ctx context.Context, chat, user string) (*store.Group, context.Context, func(), error) {
	room := b.room(chat)
	room.mu.Lock()
	defer room.mu.Unlock()
	g, err := b.store.GetGroup(chat)
	if err != nil || g == nil || !g.Enabled || !b.allowGroupMember(g, user) {
		return g, ctx, nil, err
	}
	if room.memberTurns == nil {
		room.memberTurns = make(map[*memberTurn]struct{})
	}
	ctx, cancel := context.WithCancel(ctx)
	turn := &memberTurn{user: user, cancel: cancel}
	room.memberTurns[turn] = struct{}{}
	return g, ctx, func() {
		cancel()
		room.mu.Lock()
		delete(room.memberTurns, turn)
		room.mu.Unlock()
	}, nil
}

// Caller holds room.mu. Do not advance the workspace epoch for roster edits.
// The scheduler removes queued requests when their parent context is canceled.
func (b *Bot) saveAccess(g *store.Group) error {
	if err := b.store.UpsertGroup(g); err != nil {
		return err
	}
	room := b.room(g.ChatID)
	for turn := range room.memberTurns {
		if !b.allowGroupMember(g, turn.user) {
			turn.cancel()
			delete(room.memberTurns, turn)
			b.engine.EvictUser(g.ChatID, turn.user)
		}
	}
	return nil
}

// Opening a room never clears either the bot's admission policy or the
// room's lists. Avoid suggesting that everyone in the room can now ask.
func (b *Bot) groupAccessNotice(g *store.Group, botName string) string {
	if !g.Enabled {
		return "本群尚未开放普通成员提问。请核对名单后发送 `/on`。"
	}
	if g.Allowlist || len(g.AllowedUsers) > 0 {
		if len(g.AllowedUsers) == 0 {
			return "白名单为空，普通成员暂时无法提问。发 `/allow <userid>` 添加成员，或用 `/allow list` 核对。"
		}
		for _, id := range g.AllowedUsers {
			if !b.IsAdmin(id) && b.allowBotUser(botName, id) && !slices.Contains(g.BlockedUsers, id) {
				return "仅通过机器人准入且在白名单内的普通成员可 @我 提问。"
			}
		}
		return "当前白名单中没有通过机器人准入的普通成员。请核对 `/allow list` 与 `allow_from`。"
	}
	if len(g.BlockedUsers) != 0 {
		return "除黑名单外，通过机器人准入的成员可 @我 提问。"
	}
	return "通过机器人准入的成员可 @我 提问。"
}

var (
	reBusinessRef      = regexp.MustCompile(`(?i)\b(?:[A-Za-z0-9._-]{2,40}\^\d{9,16}\^\d{1,20}|[a-f0-9]{32}|[A-Z]{2,10}[-_]?\d{3,24})\b`)
	reLeadingAngleMent = regexp.MustCompile(`^(?:<@[^>\r\n]{1,64}>[ \t\n]*)+`)
)

// stripReplyDecorations removes bot-added @mentions, detached stream tags
// ("📌 abcdef · "), and trailing timing/tool quote footers so quote matching
// and /pin operate on the real answer body.
func stripReplyDecorations(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	s = reLeadingAngleMent.ReplaceAllString(s, "")
	s = strings.TrimSpace(stripDetachedTag(s))
	// Strip again in case "<@u1> 📌 abcdef · " had mention before tag or vice versa.
	s = reLeadingAngleMent.ReplaceAllString(s, "")
	s = strings.TrimSpace(stripDetachedTag(s))

	lines := strings.Split(s, "\n")
	for len(lines) > 0 {
		last := strings.TrimSpace(lines[len(lines)-1])
		if last == "" || strings.HasPrefix(last, "> ⏱ ") || strings.HasPrefix(last, "> 工具：") || strings.HasPrefix(last, "> 快照：") {
			lines = lines[:len(lines)-1]
			continue
		}
		break
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// findRelatedGroupQA enriches cross-user and multi-hop follow-ups strictly within the same group:
//  1. When quoting a recent public bot reply (tight 30m / 12-item window, any chunk or paragraph),
//     attach the original public question (plus 1 prior hop up to 24h if linked by a shared business ID).
//  2. When the question or quoted message mentions an exact business/trace ID answered publicly
//     in this group within 24h (limit=50), attach that matched Q&A so teammates continue without repeating context.
func (b *Bot) findRelatedGroupQA(chatID, userID, text, quoteText string) string {
	refs := extractBusinessRefs(text + "\n" + quoteText)
	hasQuote := strings.TrimSpace(quoteText) != ""
	if !hasQuote && len(refs) == 0 {
		return ""
	}
	now := time.Now()
	if hasQuote {
		recentQuote, err := b.store.ListRecentRepliesInChat(chatID, now.Add(-30*time.Minute), 12)
		if err == nil && len(recentQuote) > 0 {
			if idx := uniqueQuote(recentQuote, quoteText, normalizeQuote); idx >= 0 {
				r := recentQuote[idx]
				var parts []string
				if r.Question != "" {
					parts = append(parts, fmt.Sprintf("该引用对应的本群近期公开提问（%s）：%s",
						time.Unix(r.CreatedAt, 0).Format("15:04"), truncateForLog(r.Question, 300)))
				}
				// Multi-hop enrichment: if this quoted reply's own Q/A shares an exact
				// business ID with an earlier public Q&A in the same group (up to 24h), surface that root context too.
				hopRefs := extractBusinessRefs(r.Question + "\n" + r.Answer)
				if len(hopRefs) > 0 {
					history, herr := b.store.ListRecentRepliesInChat(chatID, now.Add(-24*time.Hour), 50)
					if herr != nil || len(history) == 0 {
						history = recentQuote[idx+1:]
					}
					for _, prev := range history {
						if prev.StreamID == r.StreamID || prev.CreatedAt > r.CreatedAt {
							continue
						}
						if matchedRef := findCommonBusinessRef(hopRefs, prev.Question+"\n"+prev.Answer); matchedRef != "" {
							parts = append(parts, fmt.Sprintf("更早同单号公开排查（%s，标识 %s）：\n原问题：%s\n公开结论：%s",
								time.Unix(prev.CreatedAt, 0).Format("01-02 15:04"),
								matchedRef,
								truncateForLog(prev.Question, 200),
								truncateForLog(prev.Answer, 400),
							))
							break
						}
					}
				}
				return strings.Join(parts, "\n\n")
			}
		}
	}
	if len(refs) == 0 {
		return ""
	}
	history, err := b.store.ListRecentRepliesInChat(chatID, now.Add(-24*time.Hour), 50)
	if err != nil || len(history) == 0 {
		return ""
	}
	for _, r := range history {
		if r.UserID == userID && !hasQuote {
			continue
		}
		if matchedRef := findCommonBusinessRef(refs, r.Question+"\n"+r.Answer); matchedRef != "" {
			return fmt.Sprintf("本群近期公开排查记录（%s，关联标识 %s）：\n原问题：%s\n公开结论：%s",
				time.Unix(r.CreatedAt, 0).Format("01-02 15:04"),
				matchedRef,
				truncateForLog(r.Question, 260),
				truncateForLog(r.Answer, 600),
			)
		}
	}
	return ""
}

// findCommonBusinessRef compares complete extracted business identifiers
// (case-insensitively) instead of raw substring containment so shorter IDs
// like ORD123 never false-match longer IDs like ORD1234.
func findCommonBusinessRef(wantRefs []string, candidateText string) string {
	if len(wantRefs) == 0 || strings.TrimSpace(candidateText) == "" {
		return ""
	}
	candRefs := extractBusinessRefs(candidateText)
	if len(candRefs) == 0 {
		return ""
	}
	candSet := make(map[string]struct{}, len(candRefs))
	for _, c := range candRefs {
		candSet[strings.ToLower(c)] = struct{}{}
	}
	for _, ref := range wantRefs {
		if _, ok := candSet[strings.ToLower(ref)]; ok {
			return ref
		}
	}
	return ""
}

func extractBusinessRefs(text string) []string {
	matches := reBusinessRef.FindAllString(text, -1)
	if len(matches) == 0 {
		return nil
	}
	ignorePrefix := []string{"http", "pod", "err", "rpc", "tcp", "sit", "uat", "dev", "utf", "sha", "md5", "api"}
	var out []string
	seen := make(map[string]bool)
	for _, m := range matches {
		low := strings.ToLower(m)
		skip := false
		for _, p := range ignorePrefix {
			if strings.HasPrefix(low, p) && len(low) <= len(p)+4 {
				skip = true
				break
			}
		}
		if skip || seen[low] {
			continue
		}
		seen[low] = true
		out = append(out, m)
	}
	return out
}

// Quoting a common paragraph is not enough to attribute another person's
// question. Compare the entire available fragment, not just its first line.
func normalizeQuote(s string) string {
	s = strings.ReplaceAll(stripReplyDecorations(s), "**", "")
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

func uniqueQuote(recent []*store.RecentReply, text string, normalize func(string) string) int {
	meaningful := func(s string) bool {
		n := 0
		for _, r := range s {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				n++
				if n >= 10 {
					return true
				}
			}
		}
		return false
	}
	q := normalize(text)
	if !meaningful(q) {
		return -1
	}
	match := -1
	for i, r := range recent {
		a := normalize(r.Answer)
		if !meaningful(a) || (!strings.Contains(a, q) && !strings.Contains(q, a)) {
			continue
		}
		if match >= 0 {
			return -1
		}
		match = i
	}
	return match
}

// Only reject unambiguous standalone requests. Product names, technical
// questions and terse follow-ups still go through the agent's work policy.
var entertainmentOnly = regexp.MustCompile(`^(?:请|麻烦|你能|帮我|给我|能不能|来|再)*(?:(?:讲|说|来|写)(?:一?个|一?篇|一?段|一?首)?(?:笑话|小说|睡前故事|情诗)|(?:推荐|找)(?:几部|一部|几首|一些|个)?(?:电影|电视剧|歌曲|动漫)|陪我聊聊?天|(?:看看|算算|查查)?(?:今天|明天|本周)?的?(?:星座运势|桃花运)(?:怎么样|如何)?)(?:吧|吗|呀|呗|好不好)?$`)

func offTopic(text string) bool {
	s := strings.Trim(strings.TrimSpace(text), " ，,？?。.!！～~")
	return len(s) <= 180 && entertainmentOnly.MatchString(s)
}

func generatePairCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(900000))
	if err != nil {
		return "", fmt.Errorf("generate pairing code: %w", err)
	}
	return fmt.Sprintf("%06d", n.Int64()+100000), nil
}

func generateRotatedPairCode(previous string) (string, error) {
	for i := 0; i < 8; i++ {
		code, err := generatePairCode()
		if err != nil {
			return "", err
		}
		if code != previous {
			return code, nil
		}
	}
	return generatePairCode()
}

type activeAccess struct {
	valid  func() bool
	cancel context.CancelFunc
}

// Check after registering too: a reload may finish between capturing the
// original policy and registering this turn. Never invoke callbacks under cfgMu.
func (b *Bot) watchAccess(parent context.Context, valid func() bool) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	check := &activeAccess{valid, cancel}
	b.cfgMu.Lock()
	if b.accessChecks == nil {
		b.accessChecks = map[*activeAccess]struct{}{}
	}
	b.accessChecks[check] = struct{}{}
	b.cfgMu.Unlock()
	if !valid() {
		cancel()
	}
	return ctx, func() {
		cancel()
		b.cfgMu.Lock()
		delete(b.accessChecks, check)
		b.cfgMu.Unlock()
	}
}

// Keep active-turn cancellation, answer recovery and CLI session reuse on
// the same data policy. Display permissions are checked anew on each reply.
func dataPolicy(cfg *config.Config, engine string, scoped bool) []any {
	return []any{
		agent.ExecutionPolicy(cfg.Agents, engine, scoped),
		cfg.ProjectRoot, cfg.Repos, cfg.RepoPatterns,
		cfg.GroupMode, cfg.WorkOnlyEnabled(),
		cfg.ReadOnlyMCP, cfg.TrustedQueries, cfg.TrustedLarkDocsAs, cfg.TrustedLarkTables,
		cfg.ReadOnlySkills, cfg.ReadOnlySkillTriggers,
		sortedStringsCopy(cfg.TrustedSkillExcludePrefixes),
		sortedStringsCopy(cfg.PrivilegedSkills),
		sortedStringsCopy(cfg.DelegableSkills),
		sortedStringsCopy(cfg.TrustedStateDirs),
		sortedStringsCopy(cfg.TrustedDropEnvVars),
	}
}
