package bot

import (
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/workspace"
)

// This is a display reference only. Never use a truncated identifier to
// authorize a write or to route a message to a different conversation.
func groupRef(chat string) string {
	sum := sha256.Sum256([]byte(chat))
	return fmt.Sprintf("G-%X-%X", sum[:2], sum[2:4])
}

func overviewPage(arg string, count, size int) (start, end int, ok bool) {
	page := 1
	if arg != "" {
		n, err := strconv.Atoi(strings.TrimSpace(arg))
		if err != nil || n < 1 || n > max(1, (count+size-1)/size) {
			return 0, 0, false
		}
		page = n
	}
	start = (page - 1) * size
	return start, min(count, start+size), true
}

func (b *Bot) groupsOverview(msg *wecom.IncomingMessage, arg string) string {
	if msg.ChatType != "single" || !b.IsAdmin(msg.UserID) || msg.HasMedia() || msg.FromVoice || msg.HasQuote || msg.QuoteText != "" {
		return "仅管理员可在私聊直接发送 /groups。"
	}
	cfg := b.config()
	groups, err := b.store.ListGroups()
	if err != nil {
		return "暂时无法读取群设置。"
	}
	visible := groups[:0]
	enabled := 0
	for _, g := range groups {
		if strings.HasPrefix(g.ChatID, "~dm~") {
			continue
		}
		visible = append(visible, g)
		if g.Enabled {
			enabled++
		}
	}
	const size = 6
	start, end, ok := overviewPage(arg, len(visible), size)
	if !ok {
		return "请发送 /groups 或 /groups <页码>，页码从 1 开始。"
	}
	var out strings.Builder
	fmt.Fprintf(&out, "本机群配置 %d 个 · 已开启 %d 个 · %s\n群编号可在目标群用 /status 核对。引擎按当前机器人显示。", len(visible), enabled, cfg.GroupMode)
	since7d := time.Now().AddDate(0, 0, -7)
	for _, g := range visible[start:end] {
		state := "关闭"
		if g.Enabled {
			state = "开启"
		}
		policy := "开放"
		if g.Allowlist || len(g.AllowedUsers) > 0 {
			policy = fmt.Sprintf("白名单 %d 人", len(g.AllowedUsers))
		}
		if len(g.BlockedUsers) > 0 {
			policy += fmt.Sprintf(" · 黑名单 %d 人", len(g.BlockedUsers))
		}
		env := strings.ToUpper(g.DefaultEnv)
		if env == "" {
			env = "环境未设"
		}
		names := strings.Join(bindingNames(contextRevision(cfg, g, "").Projects), "、")
		if names == "" {
			names = "未绑定"
		}
		secondLine := truncateForLog(names, 110)
		if brief := b.groupBriefSummary(g.ChatID); brief != "" {
			secondLine += " · " + brief
		}
		faqText := b.ws.ReadFAQ(g.ChatID)
		if pending, err := b.store.PendingPositiveReviewCount(g.ChatID, since7d, workspace.PinnedReviewCodes(faqText)...); err == nil && pending > 0 {
			secondLine += fmt.Sprintf(" · 待复盘好评 %d 条（/review）", pending)
		}
		if len(faqText) >= 3584 {
			secondLine += " · ⚠️ FAQ 接近/超 4KB"
		}
		fmt.Fprintf(&out, "\n- %s · %s · %s · %s · %s\n  %s", groupRef(g.ChatID), state, b.effectiveAgent(g, msg.BotName), env, policy, secondLine)
	}
	if end < len(visible) {
		fmt.Fprintf(&out, "\n下一页 /groups %d", end/size+1)
	}
	if cfg != b.config() || !b.IsAdmin(msg.UserID) || !b.allowBotUser(msg.BotName, msg.UserID) {
		return "配置或权限已变化，请重新查询。"
	}
	return out.String()
}

func (b *Bot) groupBriefSummary(chatID string) string {
	raw := b.ws.ReadContext(chatID)
	if raw == "" {
		return ""
	}
	details := b.ws.ContextDetails(raw)
	summary := strings.TrimSpace(details.Iteration)
	if summary == "" {
		for line := range strings.SplitSeq(details.Background, "\n") {
			line = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "-*• "))
			if line != "" {
				summary = line
				break
			}
		}
	}
	summary = strings.Join(strings.Fields(summary), " ")
	if summary == "" {
		return ""
	}
	return truncateForLog(b.replyText(summary, false), 30)
}
