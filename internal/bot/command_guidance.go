package bot

import (
	"strings"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

// Only suggest unambiguous built-in typos. Unknown slash words can be native
// skills or paths. Never run the suggested command or echo its arguments.
func commandSuggestion(head string) string {
	s := strings.TrimRight(strings.ToLower(head), "。！？?!，,：:")
	if _, ok := knownCommands[s]; ok {
		return s
	}
	switch s {
	case "/clear":
		return "/reset"
	case "/stat":
		return "/status"
	case "/unbind":
		return "/project remove <项目@分支>"
	case "/projects":
		return "/project list"
	case "/models":
		return "/model list"
	case "/agents":
		return "/agent list"
	}
	if len(s) < 4 || len(s) > 16 || strings.Trim(s[1:], "abcdefghijklmnopqrstuvwxyz") != "" {
		return ""
	}
	// A swapped pair or accidental double keystroke is common on mobile.
	// Avoid general fuzzy matching, which would also catch e.g. /news.
	for i := 1; i+1 < len(s); i++ {
		word := s[:i] + s[i+1:i+2] + s[i:i+1] + s[i+2:]
		if s[i] == s[i+1] {
			word = s[:i] + s[i+1:]
		}
		if _, ok := knownCommands[word]; ok {
			return word
		}
	}
	return ""
}

func commandArgumentHint(cmd parsedCmd) string {
	if cmd.arg == "" {
		return ""
	}
	switch cmd.name {
	case "/on":
		return "本次未开启。`/on` 不接受参数。只向指定成员开放时，先发 `/allow <userid>`，用 `/allow list` 核对后单独发送 `/on`。"
	case "/off", "/sync", "/grants":
		return "请单独发送 `" + cmd.name + "`，本次未执行。"
	}
	if strings.EqualFold(cmd.arg, "help") || cmd.arg == "帮助" {
		switch cmd.name {
		case "/allow", "/deny", "/unblock", "/reset", "/stop":
			return "未执行。发 `/help all` 查看用法。如需指定账号 help，请使用 `id:help`。"
		case "/init":
			return "未修改群配置。发 `/init template` 查看多项目示例，或发 `/help all` 查看用法。"
		case "/context":
			return "未修改背景。发 `/context` 查看当前设置，`/context history` 查看历史。"
		}
	}
	return ""
}

func (b *Bot) mentionReply(msg *wecom.IncomingMessage, admin bool) string {
	g, err := b.store.GetGroup(msg.ChatID)
	switch {
	case err != nil:
		return "我在，暂时无法确认群状态，请稍后再试。"
	case g == nil || !g.Enabled:
		if admin {
			return "我在。成员提问尚未开启。只开放给指定成员时，先用 `/allow <userid>` 设置名单。核对后发 `/init` 开群。"
		}
		return "我在。本群尚未开放提问，请联系管理员检查名单并发送 `/init`。"
	case !admin && !b.allowGroupMember(g, msg.UserID):
		return "我在。本群暂未向你开放提问，私聊发 `/whoami` 核对 UserID 后联系管理员。"
	default:
		return "我在，直接 @我 提问即可。发 `/help` 查看常用命令。"
	}
}

func (b *Bot) questionAccess(msg *wecom.IncomingMessage, admin bool) string {
	dm := "可提问"
	if !b.allowDM(msg.UserID, admin) {
		dm = "仅管理员开放"
		if b.config().DMPolicy == "allowlist" {
			dm = "未加入私聊白名单，请联系管理员"
		}
	}
	reply := "\n- 私聊提问：" + dm
	if msg.ChatType != "group" {
		return reply
	}
	g, err := b.store.GetGroup(msg.ChatID)
	group := "可提问"
	switch {
	case admin:
		group = "可提问（管理员不受群开关与名单限制）"
	case err != nil:
		group = "暂时无法确认，请稍后重试"
	case g == nil || !g.Enabled:
		group = "未开启，请联系管理员核对名单并开群"
	case !b.allowGroupMember(g, msg.UserID):
		group = "未获授权，请联系管理员核对本群名单"
	}
	return "\n- 本群提问：" + group + reply
}
