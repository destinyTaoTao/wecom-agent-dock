package bot

import (
	"fmt"
	"strings"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/workspace"
)

// Only suggest unambiguous built-in typos. Unknown slash words can be native
// skills or paths. Never run the suggested command or echo its arguments.
func commandSuggestion(head string) string {
	return commandSuggestionWithEngine(defaultParseEngine, head)
}

func commandSuggestionWithEngine(eng *agent.Engine, head string) string {
	s := strings.TrimRight(strings.ToLower(head), "。！？?!，,：:")
	if _, ok := knownCommands[s]; ok {
		return s
	}
	if resolveSlashAgentShortcut(eng, s) != "" {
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
		if len(word) >= 5 && resolveSlashAgentShortcut(eng, word) != "" {
			return word
		}
	}
	return ""
}

func isAdminInspectCommand(name string) bool {
	switch name {
	case "/context", "/project", "/env", "/model", "/agent", "/effort", "/role", "/dir":
		return true
	default:
		return false
	}
}

func nonAdminAdminCommandReply(cmdName string) string {
	if isAdminInspectCommand(cmdName) {
		return "🔒 该指令仅管理员可用。你可直接发 `/status` 查看本群项目、环境、模型与背景摘要，发 `/faq list` 查看沉淀结论，发 `/doc` 查看归档资料。"
	}
	return "🔒 该指令仅管理员可用。"
}

func roleQuestionExample(role, defaultEnv string) string {
	env := strings.ToUpper(strings.TrimSpace(defaultEnv))
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "pm":
		return "「当前下单超时自动取消的业务规则、开关和限制条件是什么？」"
	case "qa":
		if env != "" {
			return fmt.Sprintf("「帮我核对 %s 环境领券接口的校验规则与异常返回码」", env)
		}
		return "「帮我核对测试环境领券接口的校验规则与异常返回码」"
	default:
		if env != "" {
			return fmt.Sprintf("「帮我排查订单 ORD12345 在 %s 报错的原因和对应代码位置」", env)
		}
		return "「帮我排查订单 ORD12345 报错的原因和对应代码位置」"
	}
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
	case g == nil:
		if admin {
			return "我在。成员提问尚未开启。只开放给指定成员时，先用 `/allow <userid>` 设置名单，核对后发 `/init` 开群。"
		}
		return "我在。本群尚未开放提问，可私聊我发 `/whoami` 复制 UserID，联系管理员检查名单并发送 `/init`。"
	case !g.Enabled:
		if admin {
			return "我在。本群已暂停普通成员提问，发 `/on` 可恢复（如需核对名单发 `/allow list`）。"
		}
		return "我在。本群尚未开放提问，请联系管理员在本群发送 `/on`。"
	case !admin && !b.allowGroupMember(g, msg.UserID):
		return "我在。本群暂未向你开放提问，私聊发 `/whoami` 核对 UserID 后联系管理员。"
	default:
		cfg := b.config()
		projLabel := "未固定，提问时可带上项目名"
		if names := bindingNames(contextRevision(cfg, g, "").Projects); len(names) > 0 {
			projLabel = strings.Join(names, "、")
		}
		envLabel := "提问时请写明环境"
		if g.DefaultEnv != "" {
			envLabel = strings.ToUpper(g.DefaultEnv)
		}
		faqCount := workspace.CountFAQ(b.ws.ReadFAQ(msg.ChatID))
		docs, _ := b.ws.ListDocs(msg.ChatID)
		role := cfg.DefaultRole
		if g.Role != "" {
			role = g.Role
		}
		return fmt.Sprintf(
			"我在。直接 @我 提问，追问也一样。\n"+
				"当前项目：%s　默认环境：%s\n"+
				"群资料：%d 条已知结论，%d 份文档\n\n"+
				"例如%s\n"+
				"发 `/help` 查看用法。",
			projLabel, envLabel, faqCount, len(docs), roleQuestionExample(role, g.DefaultEnv),
		)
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
