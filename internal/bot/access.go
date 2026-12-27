package bot

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math/big"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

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
	if b.pairCode == "" {
		return ""
	}
	if !b.pairExpiresAt.IsZero() && b.now().After(b.pairExpiresAt) {
		return ""
	}
	return b.pairCode
}

func (b *Bot) announceRotatedPairCode(code string) {
	b.adminMu.RLock()
	notify := b.pairNotify
	b.adminMu.RUnlock()
	if notify != nil {
		notify(code)
		return
	}
	fmt.Printf("\n============================================================\n")
	fmt.Printf("配对码连续失败次数过多，已自动轮换新配对码！请在企业微信【私聊】机器人发送：\n")
	fmt.Printf("    /pair %s\n", code)
	fmt.Printf("（或在 config.yaml 的 admins 中填写你的企微 userid 后重启）\n")
	fmt.Printf("============================================================\n\n")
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
//  1. When quoting a recent public bot reply (any chunk or paragraph, with or without @mention/tag),
//     attach the original public question (plus 1 prior hop if linked by a shared business ID).
//  2. When the question or quoted message mentions a business/trace ID recently answered publicly
//     in this group (30m), attach that matched Q&A so teammates continue without repeating context.
func (b *Bot) findRelatedGroupQA(chatID, userID, text, quoteText string) string {
	refs := extractBusinessRefs(text + "\n" + quoteText)
	if strings.TrimSpace(quoteText) == "" && len(refs) == 0 {
		return ""
	}
	recent, err := b.store.ListRecentRepliesInChat(chatID, time.Now().Add(-30*time.Minute), 12)
	if err != nil || len(recent) == 0 {
		return ""
	}
	if idx := uniqueQuote(recent, quoteText); idx >= 0 {
		r := recent[idx]
		var parts []string
		if r.Question != "" {
			parts = append(parts, fmt.Sprintf("该引用对应的本群近期公开提问（%s）：%s",
				time.Unix(r.CreatedAt, 0).Format("15:04"), truncateForLog(r.Question, 300)))
		}
		// Multi-hop enrichment: if this quoted reply's own Q/A shares an exact
		// business ID with an earlier public Q&A in the same group, surface that root context too.
		hopRefs := extractBusinessRefs(r.Question + "\n" + r.Answer)
		if len(hopRefs) > 0 {
			for j := idx + 1; j < len(recent); j++ {
				prev := recent[j]
				if matchedRef := findCommonBusinessRef(hopRefs, prev.Question+"\n"+prev.Answer); matchedRef != "" {
					parts = append(parts, fmt.Sprintf("更早同单号公开排查（%s，标识 %s）：\n原问题：%s\n公开结论：%s",
						time.Unix(prev.CreatedAt, 0).Format("15:04"),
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
	if len(refs) == 0 {
		return ""
	}
	for _, r := range recent {
		if r.UserID == userID && strings.TrimSpace(quoteText) == "" {
			continue
		}
		if matchedRef := findCommonBusinessRef(refs, r.Question+"\n"+r.Answer); matchedRef != "" {
			return fmt.Sprintf("本群近期公开排查记录（%s，关联标识 %s）：\n原问题：%s\n公开结论：%s",
				time.Unix(r.CreatedAt, 0).Format("15:04"),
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
func uniqueQuote(recent []*store.RecentReply, text string) int {
	normalize := func(s string) string {
		s = strings.ReplaceAll(stripReplyDecorations(s), "**", "")
		return strings.ToLower(strings.Join(strings.Fields(s), " "))
	}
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

func sameScopedPolicy(a, b *config.Config) bool {
	return a.GroupMode == b.GroupMode && a.ProjectRoot == b.ProjectRoot &&
		a.WorkOnlyEnabled() == b.WorkOnlyEnabled() &&
		slices.Equal(a.RepoPatterns, b.RepoPatterns) &&
		slices.Equal(a.DelegableSkills, b.DelegableSkills) &&
		slices.Equal(a.PrivilegedSkills, b.PrivilegedSkills) &&
		slices.Equal(a.TrustedSkillExcludePrefixes, b.TrustedSkillExcludePrefixes) &&
		slices.Equal(a.TrustedDropEnvVars, b.TrustedDropEnvVars) &&
		slices.Equal(a.TrustedStateDirs, b.TrustedStateDirs) &&
		a.TrustedLarkDocsAs == b.TrustedLarkDocsAs &&
		reflect.DeepEqual(a.TrustedQueries, b.TrustedQueries) &&
		reflect.DeepEqual(a.ReadOnlyMCP, b.ReadOnlyMCP) &&
		reflect.DeepEqual(a.ReadOnlySkills, b.ReadOnlySkills) &&
		reflect.DeepEqual(a.Repos, b.Repos)
}
