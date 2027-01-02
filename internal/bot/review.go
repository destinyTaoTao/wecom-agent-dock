package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/workspace"
)

const (
	faqDraftInstructions = `将下方已核实的问答提炼为可长期复用的本群 FAQ 紧凑结论（纯文本或精简要点，总字数严格控制在 180 字以内）。保留：适用业务场景或问题、已确认结论与规则、关键代码文件/配置/表名依据；剔除：寒暄、排查过程流水账和一次性偶发单号（除非本身是固定配置项）。直接输出提炼后的结论正文，不要外加标题、JSON 或代码块围栏。`
	faqCancelledReply    = "⏹️ 已取消本次 FAQ 收录，未写入文件。"
	faqWorkspaceChanged  = "群环境或项目设置已变化，本次未收录，请核对后再试。"
	faqAlreadyPinned     = "已收录过这条结论，未重复写入。"
)

type faqSummaryOutcome int

const (
	faqKeptOriginal faqSummaryOutcome = iota
	faqSummarized
	faqFallbackOriginal
)

func (b *Bot) maybeSummarizeFAQ(ctx context.Context, msg *wecom.IncomingMessage, cfg *config.Config, g *store.Group, question, conclusion string, manual bool) (string, faqSummaryOutcome, error) {
	if errors.Is(ctx.Err(), context.Canceled) {
		return "", faqKeptOriginal, ctx.Err()
	}
	if manual || utf8.RuneCountInString(conclusion) <= 600 || cfg == nil {
		return conclusion, faqKeptOriginal, nil
	}
	agentName := b.effectiveAgent(g, msg.BotName)
	if !b.engine.Capabilities(agentName).SupportsDraft {
		return conclusion, faqKeptOriginal, nil
	}
	raw, err := json.Marshal(map[string]string{
		"question": b.replyText(strings.TrimSpace(question), false),
		"answer":   b.replyText(strings.TrimSpace(conclusion), false),
	})
	if err != nil || len(raw) > 48<<10 {
		return conclusion, faqFallbackOriginal, nil
	}
	sctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	out, err := b.draftText(sctx, msg, cfg, faqDraftInstructions, string(raw))
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return "", faqKeptOriginal, err
		}
		return conclusion, faqFallbackOriginal, nil
	}
	trimmed := strings.TrimSpace(stripReplyDecorations(out))
	n := utf8.RuneCountInString(trimmed)
	if n < 10 || n > 220 {
		return conclusion, faqFallbackOriginal, nil
	}
	return trimmed, faqSummarized, nil
}

func (b *Bot) faqSnapshotTag(ctx context.Context, cfg *config.Config, g *store.Group) (string, string) {
	if g == nil || cfg == nil {
		return "", ""
	}
	env := strings.ToUpper(strings.TrimSpace(g.DefaultEnv))
	bound := boundProjects(cfg, g)
	if len(bound) == 0 {
		return "", env
	}
	ictx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var parts []string
	for _, p := range bound {
		alias := normalizedProjectAlias(p.Alias, p.Repo)
		if alias == "" {
			continue
		}
		if p.Branch != "" {
			label := alias + "@" + p.Branch
			if p.Dir != "" && p.Repo != "" {
				if res, err := b.ws.InspectBoundWorktree(ictx, g.ChatID, p.Repo, p.Dir, p.Branch); err == nil && res.Commit != "" {
					label = fmt.Sprintf("%s@%s(%s)", alias, p.Branch, res.Commit)
				}
			}
			parts = append(parts, label)
		} else {
			parts = append(parts, alias)
		}
	}
	return b.replyText(strings.Join(parts, "、"), false), env
}

// Feedback can suppress automatic reuse. Only an explicitly approved entry
// becomes group knowledge, and it always passes the public output filter.
func (b *Bot) commitFAQ(msg *wecom.IncomingMessage, g *store.Group, question, answer, code, snapshot, env string) (int, error) {
	if !b.IsAdmin(msg.UserID) || !b.allowBotUser(msg.BotName, msg.UserID) {
		return 0, errors.New("管理员权限已变更")
	}
	storedSnap := strings.TrimSpace(snapshot)
	if storedSnap != "" && !strings.Contains(storedSnap, "收录时快照") {
		storedSnap += "（收录时快照）"
	}
	entry := &workspace.FAQEntry{
		Question:   b.replyText(question, false),
		Conclusion: b.replyText(answer, false),
		PinnedBy:   "管理员",
		ReviewCode: code,
		Snapshot:   b.replyText(storedSnap, false),
		Env:        b.replyText(env, false),
	}
	return b.ws.CommitFAQ(msg.ChatID, entry, func(hash string) error {
		g.ContextHash = hash
		return b.store.UpsertGroup(g)
	})
}

func (b *Bot) formatFAQPinReceipt(num int, conclusion, modeTag, extraNote, snapshot, env string) string {
	var out strings.Builder
	fmt.Fprintf(&out, "✅ 已收录为 FAQ #%d", num)
	if modeTag != "" {
		out.WriteString("（" + modeTag + "）")
	}
	out.WriteString(" · `FAQ.md`")
	if preview := truncateForLog(strings.Join(strings.Fields(b.replyText(conclusion, false)), " "), 160); preview != "" {
		out.WriteString("\n" + preview)
	}
	if extraNote != "" {
		out.WriteString("\n" + extraNote)
	}
	cleanEnv := strings.TrimSpace(b.replyText(env, false))
	cleanSnap := strings.TrimSpace(b.replyText(snapshot, false))
	switch {
	case cleanEnv != "" && cleanSnap != "":
		fmt.Fprintf(&out, "\n收录时默认环境：%s · 收录时快照：%s", cleanEnv, cleanSnap)
	case cleanEnv != "":
		fmt.Fprintf(&out, "\n收录时默认环境：%s", cleanEnv)
	case cleanSnap != "":
		fmt.Fprintf(&out, "\n收录时快照：%s", cleanSnap)
	}
	fmt.Fprintf(&out, "\n发 `/faq %d` 查看完整内容。", num)
	return out.String()
}

func (b *Bot) handleFeedbackCommand(msg *wecom.IncomingMessage, arg string, admin bool) string {
	if msg.ChatType != "group" {
		return "请在提问的群聊里评价。"
	}
	g, err := b.store.GetGroup(msg.ChatID)
	if err != nil {
		return "暂时无法确认本群权限，请稍后再试。"
	}
	if !admin && (g == nil || !g.Enabled || !b.allowGroupMember(g, msg.UserID)) {
		return b.groupReadDeniedReply(g)
	}
	var rating int
	switch strings.ToLower(strings.TrimSpace(arg)) {
	case "有用", "好", "good", "like":
		rating = 1
	case "有误", "不准", "bad", "dislike":
		rating = 2
	case "取消", "clear", "cancel":
		rating = 3
	default:
		return "可直接点击机器人回复气泡下方的 👍 / 👎 评价；文字评价自己最近一次群回复可发 `/feedback good`、`/feedback bad` 或 `/feedback clear`。"
	}
	id, err := b.store.LastPublicStream(msg.ChatID, msg.UserID, time.Now().Add(-30*time.Minute))
	if err != nil {
		return "无法读取最近的回答。"
	}
	if id == "" {
		return "近 30 分钟内，没有找到你在本群收到的回答。"
	}
	_, err = b.store.RecordFeedback(&store.FeedbackLog{StreamID: id, ChatID: msg.ChatID, Voter: msg.UserID, Rating: rating, EventKey: "message:" + msg.MsgID})
	if err != nil {
		return "反馈保存失败，请稍后重试。"
	}
	switch rating {
	case 1:
		return "👍 已记为有用，管理员复盘时可确认收录。"
	case 2:
		return "📝 已标记待核实，后续不会自动引用这条回答。"
	default:
		return "已撤销你对最近这条回答的评价。"
	}
}

var reviewCode = regexp.MustCompile(`^[a-f0-9]{10}$`)

func (b *Bot) handleReview(ctx context.Context, msg *wecom.IncomingMessage, arg string) string {
	if msg.ChatType != "group" {
		return "请在需要复盘的群聊中使用。"
	}
	if !b.IsAdmin(msg.UserID) {
		return "🔒 仅管理员可查看本群复盘。"
	}
	fields := strings.Fields(strings.ToLower(arg))
	days := 7
	switch len(fields) {
	case 0:
	case 1:
		n, err := strconv.Atoi(fields[0])
		if err != nil || n < 1 || n > 30 {
			return "用法 `/review [days]`，天数可填 1 到 30。"
		}
		days = n
	case 2:
		if (fields[0] == "show" || fields[0] == "pin") && reviewCode.MatchString(fields[1]) {
			return b.reviewEntry(ctx, msg, fields[1], fields[0] == "pin")
		}
		fallthrough
	default:
		return "用 `/review show <id>` 核对内容，确认后发 `/review pin <id>`。"
	}
	since := time.Now().AddDate(0, 0, -days)
	c, err := b.store.ReviewCounts(msg.ChatID, since)
	if err != nil {
		return "本群运行统计暂不可用。"
	}
	pinned := workspace.PinnedReviewCodes(b.ws.ReadFAQ(msg.ChatID))
	items, err := b.store.ReviewEntries(msg.ChatID, since, "", pinned...)
	if err != nil {
		return "本群反馈暂不可用。"
	}
	var out strings.Builder
	fmt.Fprintf(&out, "📋 **本群近 %d 天复盘**\n已送达 %d · 超时 %d · 失败 %d · 发送未确认 %d · 异常中断 %d\n", days, c.Delivered, c.Timeout, c.Failed, c.Unconfirmed, c.Aborted)
	if c.Timeout > 0 {
		out.WriteString("超时任务可先缩小查询时间段，按单号或 TraceId 排查。\n")
	}
	if c.Unconfirmed > 0 {
		out.WriteString("请核对连接和消息配额。30 分钟内可用 `/last` 取回缓存答案。\n")
	}
	if len(items) == 0 {
		return out.String() + "\n暂无有效评价。群成员收到答案后可直接点击气泡下方的 👍 / 👎 评价（或发 `/feedback good` / `/feedback bad`）。"
	}
	title := ""
	for _, item := range items {
		next := "✅ 可收录"
		if item.Dislikes > 0 {
			next = "🔎 待核实"
		}
		if title != next {
			title = next
			fmt.Fprintf(&out, "\n**%s**\n", title)
		}
		q := strings.Join(strings.Fields(item.Question), " ")
		if q == "" {
			q = "附件或引用提问"
		}
		fmt.Fprintf(&out, "- `%s` · 👍 %d / 👎 %d · %s\n", item.Code, item.Likes, item.Dislikes, truncateForLog(q, 52))
	}
	out.WriteString("\n每类最多显示 3 条。`/review show <id>` 可在本群查看脱敏问答，核对后用 `/review pin <id>` 收录。")
	return b.replyText(out.String(), false)
}

func (b *Bot) reviewEntry(ctx context.Context, msg *wecom.IncomingMessage, code string, pin bool) string {
	if !pin {
		items, err := b.store.ReviewEntries(msg.ChatID, time.Now().AddDate(0, 0, -30), code)
		if err != nil || len(items) != 1 {
			return "未找到本群唯一有效的复盘记录，请重新发送 `/review`。"
		}
		item := items[0]
		pinnedBadge := ""
		if slices.Contains(workspace.PinnedReviewCodes(b.ws.ReadFAQ(msg.ChatID)), code) {
			pinnedBadge = " · 📌 已收录"
		}
		return b.replyText(fmt.Sprintf("📋 `%s` · 👍 %d / 👎 %d%s\n\n**提问**\n%s\n\n**回答**\n%s", code, item.Likes, item.Dislikes, pinnedBadge, item.Question, item.Answer), false)
	}

	room := b.room(msg.ChatID)
	ctx, finish := room.trackPin(ctx, msg)
	defer finish()
	room.mu.Lock()
	if ctx.Err() != nil {
		room.mu.Unlock()
		return faqCancelledReply
	}
	if !b.IsAdmin(msg.UserID) || !b.allowBotUser(msg.BotName, msg.UserID) {
		room.mu.Unlock()
		return "🔒 使用权限已变更，未执行指令。"
	}
	if slices.Contains(workspace.PinnedReviewCodes(b.ws.ReadFAQ(msg.ChatID)), code) {
		room.mu.Unlock()
		return faqAlreadyPinned
	}
	items, err := b.store.ReviewEntries(msg.ChatID, time.Now().AddDate(0, 0, -30), code)
	if err != nil || len(items) != 1 {
		room.mu.Unlock()
		return "未找到本群唯一有效的复盘记录，请重新发送 `/review`。"
	}
	item := items[0]
	if item.Dislikes != 0 || item.Likes == 0 {
		room.mu.Unlock()
		return "这条回答仍待核实。请核实后用 `/pin <summary>` 保存。"
	}
	if strings.HasSuffix(strings.TrimSpace(item.Answer), "…") {
		room.mu.Unlock()
		return "回答可能已截断，请核对原文后用 `/pin <summary>` 保存。"
	}
	cfg := b.config()
	g0, err := b.store.GetGroup(msg.ChatID)
	if err != nil || g0 == nil {
		room.mu.Unlock()
		return "无法读取本群配置。"
	}
	capturedGroup := cloneGroup(g0)
	room.mu.Unlock()
	return b.saveFAQ(ctx, msg, cfg, capturedGroup, faqPin{
		question: item.Question, conclusion: stripReplyDecorations(item.Answer), code: code, review: true,
	})
}

type faqPin struct {
	question, conclusion, code, note string
	manual, partial, review          bool
}

// The scheduler owns only the draft. Keep cancellation available during the
// snapshot and room lock wait too. Removing the entry starts the commit.
func (r *roomState) cancelPins(user string) bool {
	r.syncMu.Lock()
	defer r.syncMu.Unlock()
	stopped := false
	for msg, cancel := range r.pins {
		if user == "" || msg.UserID == user {
			cancel()
			delete(r.pins, msg)
			stopped = true
		}
	}
	return stopped
}

func (r *roomState) trackPin(ctx context.Context, msg *wecom.IncomingMessage) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	r.syncMu.Lock()
	if r.pins == nil {
		r.pins = make(map[*wecom.IncomingMessage]context.CancelFunc)
	}
	r.pins[msg] = cancel
	r.syncMu.Unlock()
	return ctx, func() {
		r.untrackPin(msg)
		cancel()
	}
}

func (r *roomState) untrackPin(msg *wecom.IncomingMessage) {
	r.syncMu.Lock()
	delete(r.pins, msg)
	r.syncMu.Unlock()
}

func (b *Bot) saveFAQ(ctx context.Context, msg *wecom.IncomingMessage, cfg *config.Config, capturedGroup *store.Group, pin faqPin) string {
	room := b.room(msg.ChatID)
	question, code := pin.question, pin.code
	conclusion, sumOutcome, sumErr := b.maybeSummarizeFAQ(ctx, msg, cfg, capturedGroup, question, pin.conclusion, pin.manual)
	var snapshot string
	if sumErr == nil {
		snapshot, _ = b.faqSnapshotTag(ctx, cfg, capturedGroup)
	}
	if b.pinPreCommitHook != nil {
		b.pinPreCommitHook()
	}

	room.mu.Lock()
	defer room.mu.Unlock()
	if !b.IsAdmin(msg.UserID) || !b.allowBotUser(msg.BotName, msg.UserID) {
		return "🔒 使用权限已变更，未执行指令。"
	}
	curGroup, err := b.store.GetGroup(msg.ChatID)
	if err != nil {
		return "操作失败：" + err.Error()
	}
	if !samePinWorkspace(curGroup, capturedGroup) {
		return faqWorkspaceChanged
	}
	if errors.Is(sumErr, context.Canceled) || ctx.Err() != nil {
		return faqCancelledReply
	}

	if pin.review {
		// Re-check under room.mu in case votes changed while summarizing.
		latestItems, err := b.store.ReviewEntries(msg.ChatID, time.Now().AddDate(0, 0, -30), code)
		if err != nil || len(latestItems) != 1 {
			return "未找到本群唯一有效的复盘记录，请重新发送 `/review`。"
		}
		if latestItems[0].Dislikes != 0 || latestItems[0].Likes == 0 {
			return "这条回答仍待核实。请核实后用 `/pin <summary>` 保存。"
		}
	}
	g := curGroup
	if g == nil {
		g, err = b.ensureGroupRecord(msg.ChatID, msg.BotName)
		if err != nil {
			return "操作失败：" + err.Error()
		}
	}
	env := strings.ToUpper(strings.TrimSpace(g.DefaultEnv))
	if snapshot == "" {
		if names := bindingNames(contextRevision(b.config(), g, "").Projects); len(names) > 0 {
			snapshot = b.replyText(strings.Join(names, "、"), false)
		}
	}
	// /stop and the start of the write are ordered by syncMu.
	room.untrackPin(msg)
	if ctx.Err() != nil {
		return faqCancelledReply
	}
	num, err := b.commitFAQ(msg, g, question, conclusion, code, snapshot, env)
	if err != nil {
		if errors.Is(err, workspace.ErrAlreadyPinned) {
			return faqAlreadyPinned
		}
		return "保存 FAQ.md 失败，请检查群目录和状态库。"
	}
	modeTag := ""
	switch {
	case pin.partial:
		modeTag = "仅收录引用片段"
	case pin.manual:
		modeTag = "手写结论"
	case sumOutcome == faqSummarized:
		modeTag = "已提炼紧凑摘要"
	case sumOutcome == faqFallbackOriginal:
		modeTag = "摘要未完成，已回退保存原文"
	}
	return b.formatFAQPinReceipt(num, conclusion, modeTag, pin.note, snapshot, env)
}
