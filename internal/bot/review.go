package bot

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/workspace"
)

// Feedback can suppress automatic reuse. Only an explicitly approved entry
// becomes group knowledge, and it always passes the public output filter.
func (b *Bot) commitFAQ(msg *wecom.IncomingMessage, g *store.Group, question, answer, code string) error {
	if !b.IsAdmin(msg.UserID) {
		return errors.New("管理员权限已变更")
	}
	entry := &workspace.FAQEntry{
		Question: b.replyText(question, false), Conclusion: b.replyText(answer, false),
		PinnedBy: "管理员", ReviewCode: code,
	}
	return b.ws.CommitFAQ(msg.ChatID, entry, func(hash string) error {
		g.ContextHash = hash
		return b.store.UpsertGroup(g)
	})
}

func (b *Bot) handleFeedbackCommand(msg *wecom.IncomingMessage, arg string, admin bool) string {
	if msg.ChatType != "group" {
		return "请在提问的群聊里评价。"
	}
	g, err := b.store.GetGroup(msg.ChatID)
	if err != nil || g == nil || !admin && (!g.Enabled || !b.allowGroupMember(g, msg.UserID)) {
		return "🔒 本群未向你开放。"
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
		return "评价自己最近一次收到的群回复，可发 `/feedback good`、`/feedback bad` 或 `/feedback clear`。"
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

func (b *Bot) handleReview(msg *wecom.IncomingMessage, arg string) string {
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
			return b.reviewEntry(msg, fields[1], fields[0] == "pin")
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
	items, err := b.store.ReviewEntries(msg.ChatID, since, "")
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
		return out.String() + "\n暂无有效评价。收到答案后可以发 `/feedback good` 或 `/feedback bad`。"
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

func (b *Bot) reviewEntry(msg *wecom.IncomingMessage, code string, pin bool) string {
	items, err := b.store.ReviewEntries(msg.ChatID, time.Now().AddDate(0, 0, -30), code)
	if err != nil || len(items) != 1 {
		return "未找到本群唯一有效的复盘记录，请重新发送 `/review`。"
	}
	item := items[0]
	if !pin {
		return b.replyText(fmt.Sprintf("📋 `%s` · 👍 %d / 👎 %d\n\n**提问**\n%s\n\n**回答**\n%s", code, item.Likes, item.Dislikes, item.Question, item.Answer), false)
	}
	if item.Dislikes != 0 || item.Likes == 0 {
		return "这条回答仍待核实。请核实后用 `/pin <summary>` 保存。"
	}
	if strings.HasSuffix(item.Answer, "…") {
		return "回答可能已截断，请核对原文后用 `/pin <summary>` 保存。"
	}
	g, err := b.store.GetGroup(msg.ChatID)
	if err != nil || g == nil {
		return "无法读取本群配置。"
	}
	if err = b.commitFAQ(msg, g, item.Question, stripReplyDecorations(item.Answer), code); err != nil {
		if errors.Is(err, workspace.ErrAlreadyPinned) {
			return "已收录过这条结论，未重复写入。"
		}
		return "保存 FAQ.md 失败，请检查群目录和状态库。"
	}
	return "✅ 已收录至本群 `FAQ.md`，下次提问自动带入。"
}
