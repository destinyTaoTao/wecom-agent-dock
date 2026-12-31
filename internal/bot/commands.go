package bot

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/workspace"
)

type parsedCmd struct {
	name string
	arg  string
}

var defaultParseEngine = agent.NewEngine(config.AgentsConfig{}, agent.PoolOptions{})

var knownCommands = map[string]string{
	"/help":     "/help",
	"/帮助":       "/help",
	"/whoami":   "/whoami",
	"/groups":   "/groups",
	"/member":   "/member",
	"/auth":     "/auth",
	"/授权":       "/auth",
	"/我是谁":      "/whoami",
	"/pair":     "/pair",
	"/配对":       "/pair",
	"/init":     "/init",
	"/long":     "/long",
	"/last":     "/last",
	"/continue": "/continue",
	"/初始化":      "/init",
	"/on":       "/on",
	"/开启":       "/on",
	"/off":      "/off",
	"/关闭":       "/off",
	"/sync":     "/sync",
	"/项目":       "/project",
	"/project":  "/project",
	"/同步":       "/sync",
	"/context":  "/context",
	"/背景":       "/context",
	"/pin":      "/pin",
	"/review":   "/review",
	"/复盘":       "/review",
	"/feedback": "/feedback",
	"/反馈":       "/feedback",
	"/沉淀":       "/pin",
	"/doc":      "/doc",
	"/文档":       "/doc",
	"/存文档":      "/doc",
	"/faq":      "/faq",
	"/agent":    "/agent",
	"/model":    "/model",
	"/effort":   "/effort",
	"/引擎":       "/agent",
	"/role":     "/role",
	"/角色":       "/role",
	"/env":      "/env",
	"/环境":       "/env",
	"/reload":   "/reload",
	"/重载":       "/reload",
	"/dir":      "/dir",
	"/目录":       "/dir",
	"/allow":    "/allow",
	"/deny":     "/deny",
	"/unblock":  "/unblock",
	"/status":   "/status",
	"/状态":       "/status",
	"/reset":    "/reset",
	"/new":      "/new",
	"/新问题":      "/new",
	"/stop":     "/stop",
	"/取消":       "/stop",
	"/stats":    "/stats",
	"/统计":       "/stats",
	"/exec":     "/exec",
	"/执行":       "/exec",
	"/takeover": "/takeover",
	"/接管":       "/takeover",
	"/grant":    "/grant",
	"/授权技能":     "/grant",
	"/revoke":   "/revoke",
	"/撤销技能":     "/revoke",
	"/grants":   "/grants",
	"/技能授权":     "/grants",
}

// extractInlineReset detects explicit one-step reset-and-ask prefixes such as
// "/new 帮我看下商品下单报错" or "/新问题：查一下领券规则".
func extractInlineReset(raw string) (string, bool) {
	text := commandText(raw)
	if text == "" {
		return "", false
	}
	for _, prefix := range []string{"/new", "/新问题"} {
		if len(text) < len(prefix) || !strings.EqualFold(text[:len(prefix)], prefix) {
			continue
		}
		rest := text[len(prefix):]
		if rest == "" {
			return "", false
		}
		first := rest[0]
		isSep := first == ' ' || first == '\t' || first == '\n' || first == ':' || first == ','
		if !isSep {
			for _, sep := range []string{"：", "，", "　"} {
				if strings.HasPrefix(rest, sep) {
					rest = strings.TrimPrefix(rest, sep)
					isSep = true
					break
				}
			}
		} else {
			rest = rest[1:]
		}
		if !isSep {
			return "", false
		}
		rest = strings.TrimSpace(rest)
		if rest != "" {
			return rest, true
		}
	}
	return "", false
}

func commandText(raw string) string {
	text := wecom.CleanText(raw)
	if strings.HasPrefix(text, "／") {
		return "/" + strings.TrimPrefix(text, "／")
	}
	return text
}

func resolveAgentTarget(eng *agent.Engine, raw string) string {
	target := strings.ToLower(strings.TrimSpace(raw))
	if target == "" {
		return ""
	}
	if eng == nil {
		eng = defaultParseEngine
	}
	for _, name := range eng.Names() {
		if strings.ToLower(name) == target {
			return name
		}
		for _, alias := range eng.Aliases(name) {
			if strings.ToLower(strings.TrimSpace(alias)) == target {
				return name
			}
		}
	}
	if eng != defaultParseEngine {
		for _, name := range defaultParseEngine.Names() {
			for _, alias := range defaultParseEngine.Aliases(name) {
				if strings.ToLower(strings.TrimSpace(alias)) == target {
					if _, err := eng.Get(name); err == nil {
						return name
					}
				}
			}
		}
	}
	return ""
}

func resolveSlashAgentShortcut(eng *agent.Engine, head string) string {
	if !strings.HasPrefix(head, "/") || len(head) < 2 {
		return ""
	}
	low := strings.ToLower(head)
	if _, builtin := knownCommands[low]; builtin {
		return ""
	}
	if name := resolveAgentTarget(eng, low[1:]); name != "" {
		return "/agent:" + name
	}
	return ""
}

func (b *Bot) parseCommand(raw string) (parsedCmd, bool) {
	return parseCommandWithEngine(b.engine, raw)
}

func parseCommand(raw string) (parsedCmd, bool) {
	return parseCommandWithEngine(defaultParseEngine, raw)
}

func parseCommandWithEngine(eng *agent.Engine, raw string) (parsedCmd, bool) {
	text := commandText(raw)
	if !strings.HasPrefix(text, "/") {
		return parsedCmd{}, false
	}
	head, arg := splitFirstToken(text)
	lowHead := strings.ToLower(head)
	canonical, ok := knownCommands[lowHead]
	if !ok {
		if shortcut := resolveSlashAgentShortcut(eng, lowHead); shortcut != "" {
			canonical, ok = shortcut, true
		}
	}
	if !ok {
		if hint := commandSuggestionWithEngine(eng, head); hint != "" {
			return parsedCmd{name: "/suggest", arg: hint}, true
		}
		return parsedCmd{}, false
	}
	// The new-topic shortcut can only reset the sender. Never forward
	// its argument to /reset, which can also target someone else.
	if canonical == "/new" && arg == "" {
		return parsedCmd{name: "/reset"}, true
	}
	return expandShortcut(canonical, arg), true
}

func expandShortcut(canonical, arg string) parsedCmd {
	if target, ok := strings.CutPrefix(canonical, "/agent:"); ok {
		if strings.TrimSpace(arg) != "" {
			return parsedCmd{name: "/agent", arg: target + " " + strings.TrimSpace(arg)}
		}
		return parsedCmd{name: "/agent", arg: target}
	}
	return parsedCmd{name: canonical, arg: arg}
}

func splitFirstToken(text string) (string, string) {
	if i := strings.IndexFunc(text, unicode.IsSpace); i >= 0 {
		return text[:i], strings.TrimSpace(text[i:])
	}
	return text, ""
}

func isAdminOnlyCommand(name string) bool {
	switch name {
	case "/groups":
		return true
	case "/review", "/auth", "/member", "/project", "/init", "/on", "/off", "/sync", "/context", "/pin", "/agent", "/model", "/effort", "/role", "/env", "/reload", "/dir", "/allow", "/deny", "/unblock", "/stats", "/exec", "/takeover", "/grant", "/revoke", "/grants":
		return true
	default:
		return false
	}
}

func isStateChangingCommand(cmd parsedCmd) bool {
	switch cmd.name {
	case "/groups":
		return true // Require direct text even when a media item accompanies it.
	case "/review", "/feedback", "/auth", "/member", "/project", "/on", "/off", "/sync", "/pin", "/reload", "/allow", "/deny", "/unblock", "/reset", "/stop", "/pair", "/exec", "/grant", "/revoke":
		return true
	case "/init":
		low := strings.ToLower(strings.TrimSpace(cmd.arg))
		return low != "模板" && low != "template"
	case "/takeover":
		low := strings.ToLower(strings.TrimSpace(cmd.arg))
		return low != "status" && low != "状态"
	case "/context":
		return cmd.arg != "" && strings.ToLower(cmd.arg) != "show"
	case "/faq":
		sub, _ := splitFirstToken(strings.TrimSpace(cmd.arg))
		return strings.EqualFold(sub, "clear") || strings.EqualFold(sub, "delete")
	case "/doc":
		low := strings.ToLower(strings.TrimSpace(cmd.arg))
		return low != "" && low != "list" && low != "列表"
	case "/agent", "/model", "/effort", "/role", "/env", "/dir":
		return cmd.arg != ""
	default:
		return false
	}
}

func (b *Bot) groupReadDeniedReply(g *store.Group) string {
	switch {
	case g == nil:
		return "本群尚未初始化，请联系管理员执行 `/init`（如需白名单授权，可先私聊我发 `/whoami` 复制 UserID 给管理员）。"
	case !g.Enabled:
		return "🔒 当前群机器人已关闭（或尚未开启），请联系管理员发送 `/on` 或 `/init`。"
	default:
		return "🔒 当前群未向你开放访问权限。请私聊我发 `/whoami` 复制 UserID 后联系群管理员。"
	}
}

func (b *Bot) handleCommand(ctx context.Context, msg *wecom.IncomingMessage, cmd parsedCmd, isAdmin bool) string {
	isGroup := msg.ChatType == "group"
	// A reload can revoke an administrator between message admission and
	// command dispatch, including while waiting for another room mutation.
	revoked := func() bool {
		return ctx.Err() != nil || !b.allowBotUser(msg.BotName, msg.UserID) || isAdmin && !b.IsAdmin(msg.UserID)
	}
	const denied = "🔒 使用权限已变更，未执行指令。"
	if revoked() {
		return denied
	}

	if cmd.name == "/suggest" {
		if !isAdmin {
			sugHead, _ := splitFirstToken(cmd.arg)
			sugCanon := knownCommands[strings.ToLower(sugHead)]
			if sugCanon == "" && resolveSlashAgentShortcut(b.engine, strings.ToLower(sugHead)) != "" {
				sugCanon = "/agent"
			}
			if isAdminOnlyCommand(sugCanon) {
				if isAdminInspectCommand(sugCanon) {
					return nonAdminAdminCommandReply(sugCanon)
				}
				return "🔒 该指令仅管理员可用。发 `/help` 查看可用功能；如需向 AI 提问，请在斜杠前写明问题。"
			}
		}
		return "未执行指令。你想用 `" + cmd.arg + "` 吗？发 `/help` 查看用法。如需向 AI 提问，请在斜杠前写明问题。"
	}
	if cmd.name == "/mention" {
		return b.mentionReply(msg, isAdmin)
	}
	if cmd.name == "/groups" {
		if !isAdmin || msg.ChatType != "single" || msg.FromVoice || msg.HasQuote || msg.QuoteText != "" || msg.HasMedia() {
			return "仅管理员可在私聊中直接输入文字 `/groups` 查看群概览。"
		}
		return b.groupsOverview(msg, cmd.arg)
	}
	if cmd.name == "/auth" {
		return b.handleAuthorization(ctx, msg, cmd.arg, isAdmin)
	}
	if cmd.name == "/member" {
		return b.bindMember(ctx, msg, cmd.arg, isAdmin)
	}
	if cmd.name == "/whoami" {
		cfg := b.config()
		info := b.member(ctx, cfg, msg, isAdmin)
		role := map[string]string{"admin": "管理员", "dev": "研发", "qa": "测试", "pm": "产品", "member": "普通成员"}[info.role]
		view := "业务脱敏"
		if info.raw {
			view = "业务原文"
		}
		return fmt.Sprintf("👤 **身份信息**\n- UserID：%s\n- ChatID：%s\n- 会话类型：%s\n- 权限：%s（%s）\n- 当前展示：%s\n- 当前机器人：%s",
			msg.UserID, msg.ReplyCtx.ChatID, msg.ChatType, role, info.source, view, msg.BotName) + b.questionAccess(msg, isAdmin) + b.contactNotice(cfg)
	}
	// /doc may download media over HTTP; handle it before acquiring room.mu.
	if cmd.name == "/doc" {
		return b.handleDocCommand(ctx, msg, cmd.arg, isAdmin)
	}
	if cmd.name == "/reload" {
		if !isAdmin {
			return "🔒 该指令仅管理员可用。"
		}
		if msg.FromVoice || msg.HasQuote || msg.HasMedia() {
			return "⚠️ 为避免误操作，管理指令请直接发送文字，不要使用语音或引用消息。"
		}
		if cmd.arg != "" {
			return "请单独发送 `/reload`，本次未重载。"
		}
		summary, err := b.reloadConfig(msg.UserID, msg.BotName)
		if err != nil {
			return "❌ 热重载配置失败：" + err.Error()
		}
		return summary
	}

	if isAdminOnlyCommand(cmd.name) && !isAdmin {
		return nonAdminAdminCommandReply(cmd.name)
	}
	if !isGroup {
		switch cmd.name {
		case "/init", "/on", "/off", "/context", "/pin", "/allow", "/deny", "/unblock":
			return "请在目标群中 @我 后发送这条指令，私聊不会修改群设置。"
		}
	}

	// Reject state-changing commands coming from voice transcription, quotes (except /pin),
	// or media attachments (except /doc and /pin).
	if isStateChangingCommand(cmd) && (msg.FromVoice || (msg.HasQuote && cmd.name != "/pin") || (msg.HasMedia() && cmd.name != "/doc" && cmd.name != "/pin")) {
		return "⚠️ 为避免误操作，管理指令请直接发送文字，不要使用语音、引用或附件消息（`/pin` 与 `/doc` 除外）。"
	}

	if hint := commandArgumentHint(cmd); hint != "" {
		return hint
	}
	if isGroup && b.config().NativeGroupMode() != "" && (cmd.name == "/grant" || cmd.name == "/grants" || cmd.name == "/revoke") {
		return "本群由 CLI 直接加载本机技能，技能委派在原生模式下不生效。管理员可用 /allow、/deny 或 /off 管理提问权限。"
	}

	// Commands that do not mutate per-room group config transactions must never
	// queue behind room.mu (especially /stop, /help, /status, /pair).
	switch cmd.name {
	case "/pair":
		if isGroup {
			return "请在私聊中发送 `/pair <code>` 完成管理员绑定。"
		}
		return b.handlePairCommand(msg.UserID, cmd.arg)

	case "/help":
		var g *store.Group
		if isGroup {
			var err error
			g, err = b.store.GetGroup(msg.ChatID)
			if err != nil && !isAdmin {
				return "暂时无法确认本群权限，请稍后再试。"
			}
		}
		if !isAdmin {
			if !isGroup && !b.allowDM(msg.UserID, false) {
				return "当前账号未开放私聊提问。请在已开启的群中 @我 提问。可在这里发送 `/whoami` 核对 UserID，首次管理员配对请按本机提示发送 `/pair`。"
			}
			if isGroup {
				switch {
				case g == nil:
					return "本群尚未初始化，请联系管理员 @我 发送 `/init`。"
				case !g.Enabled:
					return "本群尚未开放提问，请联系管理员在本群发送 `/on`。"
				case !b.allowGroupMember(g, msg.UserID):
					return "本群暂未向你开放提问。请私聊我发送 `/whoami` 核对 UserID，并联系管理员检查本群名单。"
				}
			}
		}
		full := strings.EqualFold(strings.TrimSpace(cmd.arg), "all") || strings.TrimSpace(cmd.arg) == "全部"
		if !full {
			if isAdmin {
				return b.adminQuickHelp(isGroup, g)
			}
			return b.memberQuickHelp(isGroup)
		}
		return b.formatHelp(isAdmin, isGroup)

	case "/stop":
		return b.handleStopCommand(msg, cmd.arg, isAdmin)

	case "/status":
		if isGroup && !isAdmin {
			g, _ := b.store.GetGroup(msg.ChatID)
			if g == nil || !g.Enabled || !b.allowGroupMember(g, msg.UserID) {
				return b.groupReadDeniedReply(g)
			}
		}
		return b.handleStatusCommand(ctx, msg, isAdmin)

	case "/faq":
		if isGroup && !isAdmin {
			g, _ := b.store.GetGroup(msg.ChatID)
			if g == nil || !g.Enabled || !b.allowGroupMember(g, msg.UserID) {
				return b.groupReadDeniedReply(g)
			}
		}
		if isStateChangingCommand(cmd) {
			room := b.room(msg.ChatID)
			room.mu.Lock()
			defer room.mu.Unlock()
			if revoked() {
				return denied
			}
			return b.handleFAQCommand(msg, cmd.arg, isAdmin)
		}
		return b.handleFAQCommand(msg, cmd.arg, isAdmin)

	case "/reset":
		room := b.room(msg.ChatID)
		room.mu.Lock()
		defer room.mu.Unlock()
		if revoked() {
			return denied
		}
		return b.handleResetCommand(msg, cmd.arg, isAdmin)
	}

	// Read-only or Git-network commands manage room.mu only around short DB/state
	// sections so long network Git operations never block room.mu.
	switch cmd.name {
	case "/stats":
		return b.handleStatsCommand(cmd.arg)
	case "/takeover":
		return b.handleTakeoverCommand(msg, cmd.arg, isAdmin)
	case "/grants":
		return b.handleGrantsCommand(msg)
	case "/grant":
		return b.handleGrantCommand(msg, cmd.arg)
	case "/project":
		return b.handleProject(ctx, msg, cmd.arg)
	case "/agent", "/model", "/effort":
		return b.handleModelCommand(ctx, msg, cmd.name, cmd.arg)
	case "/context":
		if isGroup {
			sub, rest := splitFirstToken(cmd.arg)
			switch strings.ToLower(sub) {
			case "history", "rollback":
				return b.contextHistory(ctx, msg, strings.ToLower(sub), rest)
			case "", "set", "show", "append", "clear":
				// Literal edits retain the original, zero-token command path.
			default:
				return b.updateContext(ctx, msg, cmd.arg, false)
			}
		}
	case "/init":
		return b.handleInitCommand(ctx, msg, cmd.arg)
	case "/sync":
		return b.handleSyncCommand(ctx, msg)
	case "/review":
		return b.handleReview(ctx, msg, cmd.arg)
	case "/pin":
		return b.handlePinCommand(ctx, msg, cmd.arg)
	case "/dir":
		room := b.room(msg.ChatID)
		room.mu.Lock()
		if revoked() {
			room.mu.Unlock()
			return denied
		}
		reply, previous := b.handleDirCommand(msg, cmd.arg)
		room.mu.Unlock()
		if len(previous) != 0 {
			b.tryPruneUnusedWorktrees(ctx, msg.ChatID, previous)
		}
		return reply
	}

	room := b.room(msg.ChatID)
	room.mu.Lock()
	defer room.mu.Unlock()
	if revoked() {
		return denied
	}

	switch cmd.name {
	case "/on":
		return b.handleToggleCommand(msg, true)
	case "/off":
		return b.handleToggleCommand(msg, false)
	case "/revoke":
		return b.handleRevokeCommand(msg, cmd.arg)
	case "/context":
		return b.handleContextCommand(msg, cmd.arg)
	case "/feedback":
		return b.handleFeedbackCommand(msg, cmd.arg, isAdmin)
	case "/role":
		return b.handleRoleCommand(msg, cmd.arg)
	case "/env":
		return b.handleEnvCommand(msg, cmd.arg)
	case "/allow", "/deny", "/unblock":
		return b.handleAccessListCommand(msg, cmd)
	default:
		return "未知指令，发送 `/help` 查看可用指令。"
	}
}

func (b *Bot) memberQuickHelp(group bool) string {
	var out strings.Builder
	out.WriteString("**怎么问**\n")
	if group {
		out.WriteString("@我 直接提问，追问不用重复背景。发截图时把问题和图片放在同一条消息里。群内回复全群可见。\n")
		if mode := b.config().NativeGroupMode(); mode != "" {
			out.WriteString("⚠️ " + mode.Notice() + "\n")
		}
		out.WriteString("\n`/new 你的问题`　换个话题\n")
		out.WriteString("`/stop`　停止自己在本群的任务\n")
		out.WriteString("`/status`　查看当前项目和环境\n\n")
		out.WriteString("`/help all`　查看补发、续接、群资料等更多用法")
		return out.String()
	}
	out.WriteString("直接发送问题、截图或文件即可，追问不用重复背景。\n\n")
	out.WriteString("`/new 你的问题`　换个话题\n")
	out.WriteString("`/stop`　停止当前任务\n")
	out.WriteString("`/status`　查看当前状态和视角\n\n")
	out.WriteString("`/help all`　查看补发、续接、身份查询等更多用法")
	return out.String()
}

func (b *Bot) adminQuickHelp(group bool, g *store.Group) string {
	var out strings.Builder
	if group {
		out.WriteString("**群管理**\n")
		out.WriteString("@我 直接提问。换话题用 `/new 你的问题`，停止自己的任务用 `/stop`。\n")
		if mode := b.config().NativeGroupMode(); mode != "" {
			out.WriteString("⚠️ " + mode.Notice() + "\n")
		}
		switch {
		case g == nil:
			out.WriteString("本群尚未初始化：只开放给指定成员时，先用 `/allow <userid>` 设置并用 `/allow list` 核对名单，再发 `/init` 开群。\n")
			out.WriteString("`/init`　初始化并开启本群问答（如 `/init orders@main`）\n")
			out.WriteString("`/status`　查看群设置和权限\n")
			out.WriteString("`/help all`　查看项目、成员和引擎管理")
		case !g.Enabled:
			out.WriteString("本群当前已关闭普通成员提问，无需重复初始化。\n")
			out.WriteString("`/on`　恢复本群成员提问（可用 `/allow list` 先核对名单）\n")
			out.WriteString("`/status`　查看群设置和权限\n")
			out.WriteString("`/project list`　查看绑定项目\n")
			out.WriteString("`/help all`　查看项目、成员和引擎管理")
		default:
			out.WriteString("`/status`　查看群设置和权限\n")
			out.WriteString("`/project list`　查看绑定项目\n")
			out.WriteString("`/review`　查看群反馈\n")
			out.WriteString("`/help all`　查看项目、成员和引擎管理")
		}
		return out.String()
	}
	out.WriteString("**私聊管理**\n")
	out.WriteString("直接提问。换话题用 `/new 你的问题`，停止任务用 `/stop`。\n")
	out.WriteString("- `/groups` 查全部项目群概览（开群、项目绑定与名单指令请去目标群执行）\n")
	out.WriteString("- `/whoami` 核对身份，`/member list` 看后备角色，`/member <userid> qa` 设置后备角色\n")
	if cfg := b.config(); cfg != nil && cfg.Access.WeComCLI == "" {
		out.WriteString("- 如需查询通讯录或扫码，请在本机管理中心选 8（或 `configure` 第 10 项）启用企微工具\n")
	} else {
		out.WriteString("- `/member find <姓名>` 查 UserID，`/auth contact` 检查通讯录，`/auth <服务>` 处理指定授权请求\n")
	}
	out.WriteString("- `/status` 看状态，`/agent list` 查引擎，`/model` 看模型，`/effort` 看思考强度\n")
	out.WriteString("发 `/help all` 或 `/帮助 全部` 查看完整命令。")
	return out.String()
}

func (b *Bot) formatHelp(isAdmin, isGroup bool) string {
	var out strings.Builder
	if isGroup {
		out.WriteString("**群里怎么问**\n@我 说清问题，或引用一条消息再 @我。发截图时，把问题和图片放在同一条消息里。\n同群每人一段对话。连续提问会按顺序处理，答案全群可见。\n")
	} else {
		out.WriteString("**私聊怎么问**\n直接发问题、截图或文件。可以接着上次的话题问。\n")
	}
	mode := b.config().NativeGroupMode()
	if isGroup && mode != "" {
		out.WriteString("⚠️ " + mode.Notice() + "\n")
	}
	out.WriteString("\n**追问和进度**\n")
	out.WriteString("- `/new 你的问题` 换个话题（单发 `/new` 或 `/reset` 清空自己的会话）\n")
	out.WriteString("- `/stop` 停止当前任务；复杂长耗时排查发 `/long 你的问题`（单次最长 60 分钟）\n")
	out.WriteString("- `/last` 重发最近答案；超时收到续接提示后可发 `/continue`\n")
	if isGroup {
		out.WriteString("- `/status` 看当前项目和环境，`/faq list` 看已知结论目录，`/doc` 看归档资料，`/whoami` 查账号\n")
		out.WriteString("- 收到回复后可直接点击气泡下方的 👍 / 👎 评价（也可发 `/feedback good`、`/feedback bad` 或 `/feedback clear`）\n")
	} else {
		out.WriteString("- `/status` 看当前状态和视角，`/whoami` 查账号\n")
	}
	if !isAdmin {
		return strings.TrimSpace(out.String())
	}
	out.WriteString("\n**项目和引擎**\n")
	if isGroup {
		out.WriteString("- `/init` 开群，`/init orders@main` 绑定分支，`/init orders env SIT3` 绑定本地目录并指定环境，`/init template` 看多项目示例\n")
		out.WriteString("- 多分支可发 `/init 绑定 orders 的 main 和 dev 分支`。换分支可发 `/context 把 orders 的 dev 换成 release`\n")
		out.WriteString("- 让 AI 整理并开群可发 `/init ai 本群负责退款联调，绑定 orders 的 main 分支`\n")
		out.WriteString("- `/context 补充验收要求，重复申请只能退款一次` 校验通过后直接保存\n")
		out.WriteString("- `/context` 看项目、环境、迭代需求和飞书链接，`/context show` 看全文\n")
		out.WriteString("- `/context 默认环境改为 SIT3` 或 `/env SIT3` 改环境\n")
		out.WriteString("- 改背景后可直接追问。切换环境或换绑项目会停止旧任务，旧答案不能补发\n")
		out.WriteString("- 先用 `/context history` 查最新编号，`/context rollback 1` 直接恢复上一版\n")
	}
	out.WriteString("- `/project scan` 刷新索引，`/project search <name>` 查仓库，`/dir <repo|reset>` 绑定或重置目录\n")
	out.WriteString("- `/project list` 查看绑定，`/project add <repo>@<branch>` 追加分支，`/env <name|clear>` 设环境\n")
	out.WriteString("- `/project remove orders@dev` 解除指定绑定，`/project clear` 核对后用 `/project clear confirm` 清空绑定\n")
	out.WriteString("- `/project describe <repo> [notes]` 整理并直接保存摘要，供本机所有未绑定项目的群检索。请勿填写敏感信息\n")
	out.WriteString("- `/project describe list` 列出摘要，`/project describe clear <repo>` 删除指定摘要\n")
	if cfg := b.config(); cfg == nil || cfg.Sync.TTLMinutes > 0 {
		out.WriteString("- 指定分支到期后随提问自动同步，需立即刷新时发 `/sync`\n")
	} else {
		out.WriteString("- 分支自动同步已关闭，发 `/sync` 手动刷新已绑定分支\n")
	}
	out.WriteString("- `/agent list` 查本机可用引擎，`/agent <name> [model] [effort]` 切换，`/agent default` 恢复默认\n")
	out.WriteString("- `/model <ID>` 改模型，`/effort <档位>` 改思考强度。省略参数或填 `list` 查看，填 `default` 单独恢复该项\n")
	out.WriteString("- `/role dev|pm|qa` 设置当前会话的回答视角，`/role default` 恢复安装默认值\n")
	if isGroup {
		out.WriteString("\n**群管理**\n")
		out.WriteString("- `/context append <text>` 补背景，引用消息发 `/doc save <name>` 归档，`/pin` 收录到 FAQ\n")
		out.WriteString("- `/faq list` 查看编号，`/faq delete <编号>` 删除一条，`/faq clear` 查看清空确认提示\n")
		out.WriteString("- `/review` 看反馈，`/review show <id>` 看问答，`/review pin <id>` 收录核实过的结论\n")
		out.WriteString("- `/on` 开群，`/off` 关群，`/allow list` 看名单。首次 `/allow <userid>` 开启白名单，名单外的普通成员无法提问\n")
		out.WriteString("- `/allow remove <userid>` 只移出白名单，`/allow all` 按提示确认后清空黑白名单\n")
		out.WriteString("- `/deny <userid>` 禁止提问，`/unblock <userid>` 仅解除黑名单。" + memberIDHint + "\n")
		out.WriteString("- `/reset <userid>` 重置指定成员，`/reset all` 按提示确认后清空全群会话，`/stop all` 停止本群任务\n")
		out.WriteString("- `/status` 显示群编号与提问权限概要。`/dir` 和 `/allow list` 的目录和名单详情全群可见\n")
		out.WriteString("\n**授权与接管**（仅限文字直发）\n")
		if mode == "" {
			out.WriteString("- `/grant <skill> 30m <userid>` 授权个人，省略成员则授权全群。`/revoke <skill|all> [userid]` 撤销，`/grants` 查看\n")
		}
		out.WriteString("- 开启 admin_group_takeover 后，`/exec <instruction>` 执行一次，`/takeover [minutes|status|off]` 限时接管。结果全群可见。\n")
	} else {
		out.WriteString("\n**私聊管理**\n- `/groups` 查群概览，`/member list [页码]` 列后备角色，`/member <userid>` 查生效角色与来源\n")
		out.WriteString("- `/member <userid> dev|qa|pm|member|clear` 设置成员后备角色\n")
		if cfg := b.config(); cfg != nil && cfg.Access.WeComCLI == "" {
			out.WriteString("- 如需查询通讯录或扫码，请在本机管理中心选 8（或 `configure` 第 10 项）启用企微工具\n")
		} else {
			out.WriteString("- `/member find <姓名>` 查通讯录并核对 UserID，`/auth contact` 在本机授权通讯录\n- `/auth` 处理待授权请求，`/auth <服务>` 指定要处理的服务\n")
		}
	}
	out.WriteString("\n`/reload` 重载配置，`/stats [days]` 查看统计。")
	return out.String()
}

func (b *Bot) handlePairCommand(userID, code string) string {
	code = strings.TrimSpace(code)
	if code == "" {
		return "用法：`/pair <code>`"
	}
	var rotatedCode string
	reply := func() string {
		b.adminMu.Lock()
		defer b.adminMu.Unlock()
		if len(b.configAdmins)+len(b.pairedAdmins) > 0 {
			return "当前未启用配对模式（已有管理员配置）。"
		}
		now := b.now()
		if !b.pairExpiresAt.IsZero() && !now.Before(b.pairExpiresAt) {
			if b.pairCode != "" {
				slog.Warn("admin pairing code expired")
			}
			b.pairCode = ""
			b.pairFailures = 0
			return "⏰ 配对码已过期（有效期 15 分钟）。请在前台重启机器人获取新码，或在本机运行 bots 配置静态管理员后重启。"
		}
		if b.pairCode == "" || b.pairExpiresAt.IsZero() {
			return "配对尚未开启。请检查前台订阅状态，或在本机运行 bots 配置静态管理员后重启。"
		}
		if subtle.ConstantTimeCompare([]byte(code), []byte(b.pairCode)) != 1 {
			b.pairFailures++
			if b.pairFailures >= pairCodeMaxFailures {
				oldCode := b.pairCode
				nextCode, err := generateRotatedPairCode(oldCode)
				if err != nil {
					b.pairCode = ""
					b.pairExpiresAt = time.Time{}
					b.pairFailures = 0
					slog.Warn("admin pairing locked after repeated failures; rotation failed", "user", userID, "err", err)
					return "❌ 配对码连续错误次数过多，配对已锁定，请重启机器人或在 config.yaml 的 admins 中配置管理员。"
				}
				b.pairCode = nextCode
				b.pairFailures = 0
				rotatedCode = nextCode
				slog.Warn("admin pairing code rotated after repeated failures", "user", userID, "failures", pairCodeMaxFailures)
				return "❌ 配对码连续错误次数过多，已自动轮换新配对码，请查看本机控制台输出后重试。"
			}
			remaining := pairCodeMaxFailures - b.pairFailures
			return fmt.Sprintf("❌ 配对码错误，请核对本机控制台输出（还可尝试 %d 次）。", remaining)
		}
		b.pairedAdmins[userID] = true
		if err := b.saveDynamicAdminsLocked(); err != nil {
			delete(b.pairedAdmins, userID)
			return "配对保存失败，请稍后重试。"
		}
		b.pairCode = ""
		b.pairExpiresAt = time.Time{}
		b.pairFailures = 0
		return fmt.Sprintf("✅ 管理员绑定成功！你的 UserID `%s` 已加入管理员名单，现在可以在群内发送 `/init` 初始化项目群了。", userID)
	}()
	if rotatedCode != "" {
		b.announcePairCode(rotatedCode, true)
	}
	return reply
}

func (b *Bot) handleToggleCommand(msg *wecom.IncomingMessage, enable bool) string {
	g, err := b.ensureGroupRecord(msg.ChatID, msg.BotName)
	if err != nil {
		return "操作失败：" + err.Error()
	}
	if _, err := b.ws.EnsureGroupLayout(msg.ChatID); err != nil {
		return "操作失败：" + err.Error()
	}
	mode := b.config().NativeGroupMode()
	if enable && msg.ChatType == "group" && mode != "" && !b.engine.Capabilities(b.effectiveAgent(g, msg.BotName)).SupportsNativeGroup {
		return "当前引擎不支持原生群模式，请先用 /agent 切换。"
	}
	g.Enabled = enable
	if !enable {
		g.Epoch++
	}
	if err := b.store.UpsertGroup(g); err != nil {
		return "保存状态失败：" + err.Error()
	}
	if !enable {
		b.clearTakeoverChat(msg.ChatID)
		b.cancelRoom(msg.ChatID)
	}
	if enable {
		reply := "✅ 已开启本群机器人。" + b.groupAccessNotice(g, msg.BotName)
		if mode != "" && msg.ChatType == "group" {
			reply += "\n⚠️ " + mode.Notice()
		}
		return reply
	}
	return "🔒 已关闭本群普通成员提问权限（已取消本群在途任务并退出接管模式，管理员仍可使用）。"
}

func (b *Bot) handleSyncCommand(ctx context.Context, msg *wecom.IncomingMessage) string {
	return b.syncProjects(ctx, msg)
}

func (b *Bot) handleContextCommand(msg *wecom.IncomingMessage, arg string) string {
	g, err := b.ensureGroupRecord(msg.ChatID, msg.BotName)
	if err != nil {
		return "读取群配置失败：" + err.Error()
	}
	arg = strings.TrimSpace(arg)
	if arg == "" || strings.EqualFold(arg, "show") {
		cur := b.ws.ReadContext(msg.ChatID)
		if arg == "" {
			return "**本群背景**\n" + b.contextPreview(contextRevision(b.config(), g, cur), 600) +
				"\n\n发 `/context show` 看全文，发 `/context history` 查看历史。"
		}
		if cur == "" {
			return "尚未填写群背景。试试 `/context 本群负责订单退款联调`。"
		}
		return "**群背景全文**\n\n" + liveContext(b.config(), g, cur, g.Role)
	}

	sub, rest := splitFirstToken(arg)
	old := b.ws.ReadContext(msg.ChatID)
	var content string
	switch strings.ToLower(sub) {
	case "show":
		return "用法：/context show"
	case "set":
		if rest == "" {
			return "用法：/context set <text>"
		}
		content = rest
	case "clear":
		if rest != "" {
			return "用法：/context clear"
		}
	default:
		addition := arg
		if strings.EqualFold(sub, "append") {
			if rest == "" {
				return "用法：/context append <text>"
			}
			addition = rest
		}
		content = strings.TrimSpace(old + "\n\n" + addition)
	}
	prior := contextRevision(b.config(), g, old)
	err = b.saveContext(g, content, &prior, false)
	if err != nil {
		return "保存群背景失败：" + err.Error()
	}
	return "✅ 群背景已更新。发 `/context` 查看，发 `/context rollback` 恢复上一版。"
}

func (b *Bot) normalizePinQuoteText(s string) string {
	s = stripReplyDecorations(s)
	s = b.replyText(s, false)
	s = strings.ReplaceAll(s, "**", "")
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

func (b *Bot) handlePinCommand(ctx context.Context, msg *wecom.IncomingMessage, arg string) string {
	var question, conclusion, code, extraNote string
	manualSummary := false
	partialQuote := false
	trimmedArg := strings.TrimSpace(arg)

	room := b.room(msg.ChatID)
	room.mu.Lock()
	if ctx.Err() != nil || !b.IsAdmin(msg.UserID) || !b.allowBotUser(msg.BotName, msg.UserID) {
		room.mu.Unlock()
		return "🔒 使用权限已变更，未执行指令。"
	}
	cfg := b.config()
	g0, err := b.store.GetGroup(msg.ChatID)
	if err != nil {
		room.mu.Unlock()
		return "操作失败：" + err.Error()
	}
	capturedGroup := cloneGroup(g0)
	var capturedEpoch int64
	if capturedGroup != nil {
		capturedEpoch = capturedGroup.Epoch
	}

	if strings.TrimSpace(msg.QuoteText) != "" {
		conclusion = stripReplyDecorations(msg.QuoteText)
		if trimmedArg != "" {
			question = trimmedArg
			manualSummary = true
		}
		if recent, err := b.store.ListRecentRepliesInChat(msg.ChatID, time.Now().AddDate(0, 0, -30), 50); err == nil && len(recent) > 0 {
			if idx := uniqueQuote(recent, msg.QuoteText); idx >= 0 {
				matched := recent[idx]
				matchedCode := ""
				if len(matched.StreamID) >= 10 && reviewCode.MatchString(matched.StreamID[:10]) {
					matchedCode = matched.StreamID[:10]
				}
				isTruncated := strings.HasSuffix(strings.TrimSpace(matched.Answer), "…")
				normQuote := b.normalizePinQuoteText(msg.QuoteText)
				normAns := b.normalizePinQuoteText(matched.Answer)
				switch {
				case !manualSummary && !isTruncated && normQuote != "" && normQuote == normAns:
					if strings.TrimSpace(matched.Question) != "" {
						question = matched.Question
					}
					conclusion = stripReplyDecorations(matched.Answer)
					code = matchedCode
				case manualSummary && !isTruncated && normQuote != "" && normQuote == normAns:
					code = matchedCode
				case isTruncated && (normQuote == normAns || strings.Contains(normAns, normQuote) || strings.Contains(normQuote, normAns)):
					partialQuote = true
					extraNote = "原历史记录已截断，仅按所引用的片段保存（未占用原回答复盘编号）。"
				case normQuote != "" && strings.Contains(normAns, normQuote):
					partialQuote = true
					if matchedCode != "" {
						extraNote = fmt.Sprintf("仅收录所引用的片段（未占用原回答复盘编号，仍可用 /review pin %s 收录完整回答）。", matchedCode)
					} else {
						extraNote = "仅收录所引用的片段（未占用原回答复盘编号，仍可用 /review pin <id> 收录完整回答）。"
					}
				}
			}
		}
	} else if trimmedArg != "" {
		conclusion = trimmedArg
		manualSummary = true
	} else {
		latest, err := b.store.LatestReplyInChat(msg.ChatID)
		if err != nil || latest == nil || strings.TrimSpace(latest.Answer) == "" {
			room.mu.Unlock()
			return "未找到可沉淀的回复。请**引用一条机器人答案**发送 `/pin`，或直接发 `/pin <summary>`。"
		}
		if strings.HasSuffix(strings.TrimSpace(latest.Answer), "…") {
			room.mu.Unlock()
			return "最近一条回答记录已截断，请核对原文后发 `/pin <summary>` 保存。"
		}
		question = latest.Question
		conclusion = stripReplyDecorations(latest.Answer)
		if len(latest.StreamID) >= 10 && reviewCode.MatchString(latest.StreamID[:10]) {
			code = latest.StreamID[:10]
		}
	}

	if strings.TrimSpace(conclusion) == "" {
		room.mu.Unlock()
		return "未找到可沉淀的内容。请引用一条机器人答案发送 `/pin`，或直接发 `/pin <summary>`。"
	}
	if code != "" && slices.Contains(workspace.PinnedReviewCodes(b.ws.ReadFAQ(msg.ChatID)), code) {
		room.mu.Unlock()
		return faqAlreadyPinned
	}
	room.mu.Unlock()

	conclusion, sumOutcome, sumErr := b.maybeSummarizeFAQ(ctx, msg, cfg, capturedGroup, question, conclusion, manualSummary)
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
	if capturedGroup == nil {
		if curGroup != nil {
			return faqWorkspaceChanged
		}
	} else if curGroup == nil || curGroup.Epoch != capturedEpoch || curGroup.Enabled != capturedGroup.Enabled || !samePinWorkspace(curGroup, capturedGroup) {
		return faqWorkspaceChanged
	}
	if errors.Is(sumErr, context.Canceled) || ctx.Err() != nil {
		return faqCancelledReply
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
	num, err := b.commitFAQ(msg, g, question, conclusion, code, snapshot, env)
	if err != nil {
		if errors.Is(err, workspace.ErrAlreadyPinned) {
			return faqAlreadyPinned
		}
		return "保存 FAQ.md 失败：" + err.Error()
	}
	modeTag := ""
	switch {
	case partialQuote:
		modeTag = "仅收录引用片段"
	case manualSummary:
		modeTag = "手写结论"
	case sumOutcome == faqSummarized:
		modeTag = "已提炼紧凑摘要"
	case sumOutcome == faqFallbackOriginal:
		modeTag = "摘要未完成，已回退保存原文"
	}
	return b.formatFAQPinReceipt(num, conclusion, modeTag, extraNote, snapshot, env)
}

func (b *Bot) handleFAQCommand(msg *wecom.IncomingMessage, arg string, isAdmin bool) string {
	sub, rest := splitFirstToken(strings.TrimSpace(arg))
	showNumber := 0
	hasShowNumber := false
	if strings.EqualFold(sub, "show") {
		n, err := strconv.Atoi(strings.TrimSpace(rest))
		if rest == "" || strings.ContainsFunc(strings.TrimSpace(rest), unicode.IsSpace) || err != nil {
			return "用法：`/faq <编号>` 或 `/faq show <编号>`（请先发 `/faq list` 查看编号）。"
		}
		showNumber, hasShowNumber = n, true
	} else if sub != "" && rest == "" {
		if n, err := strconv.Atoi(sub); err == nil {
			showNumber, hasShowNumber = n, true
		}
	}
	if hasShowNumber {
		faq := b.ws.ReadFAQ(msg.ChatID)
		entry, err := workspace.FAQEntryAt(faq, showNumber)
		if err != nil {
			return err.Error()
		}
		return fmt.Sprintf("📌 **FAQ #%d**（共 %d 条）\n%s", showNumber, workspace.CountFAQ(faq), entry)
	}

	switch strings.ToLower(sub) {
	case "clear", "delete":
		if !isAdmin {
			return "🔒 仅管理员可删除或清空 FAQ。"
		}
		clearAll := strings.EqualFold(sub, "clear")
		number, numberErr := strconv.Atoi(rest)
		if clearAll && !strings.EqualFold(rest, "confirm") {
			return "这会清空本会话全部 FAQ，无法撤销。本次未修改。请先用 `/faq list` 核对，确认后发送 `/faq clear confirm`。"
		}
		if !clearAll && (numberErr != nil || number < 1) {
			return "请先发 `/faq list` 核对最新编号，再发 `/faq delete <编号>`。"
		}
		g, err := b.ensureGroupRecord(msg.ChatID, msg.BotName)
		if err != nil {
			return "无法读取群配置。"
		}
		save := func(hash string) error {
			g.ContextHash = hash
			return b.store.UpsertGroup(g)
		}
		if clearAll {
			if _, err = b.ws.CommitFAQ(msg.ChatID, nil, save); err != nil {
				return "清空 FAQ 失败，请在本机检查文件和数据库。"
			}
			return "✅ 本会话 `FAQ.md` 已清空。"
		}
		if err = b.ws.DeleteFAQ(msg.ChatID, number, save); err != nil {
			if err == workspace.ErrFAQNumber {
				return err.Error()
			}
			return "删除 FAQ 失败，请在本机检查文件和数据库。"
		}
		return fmt.Sprintf("✅ 已删除第 %d 条 FAQ。编号已更新，请用 `/faq list` 重新核对。", number)
	case "list":
		items := workspace.FAQSummaries(b.ws.ReadFAQ(msg.ChatID))
		if len(items) == 0 {
			return "暂无已收录的 FAQ。管理员可引用答案发 `/pin`。"
		}
		const size = 10
		start, end, ok := overviewPage(rest, len(items), size)
		if !ok {
			return "用法：`/faq list [页码]`，请核对页码。"
		}
		var out strings.Builder
		fmt.Fprintf(&out, "**FAQ 目录** · 共 %d 条", len(items))
		for i := start; i < end; i++ {
			fmt.Fprintf(&out, "\n%d. %s", i+1, items[i])
		}
		if end < len(items) {
			fmt.Fprintf(&out, "\n下一页 `/faq list %d`", end/size+1)
		}
		if isAdmin {
			out.WriteString("\n发 `/faq <编号>` 查看单条详情，按最新编号发送 `/faq delete <编号>` 可删除单条。")
		} else {
			out.WriteString("\n发 `/faq <编号>` 可查看单条完整结论。")
		}
		return out.String()
	case "":
	default:
		return "发 `/faq list` 查看编号目录，`/faq <编号>` 查看单条详情，`/faq` 查看全文。管理员可删除单条或发 `/faq clear` 查看清空提示。"
	}
	faq := b.ws.ReadFAQ(msg.ChatID)
	if faq == "" {
		return "当前群尚未沉淀 FAQ，管理员可引用机器人回复发送 `/pin`。"
	}
	return faq
}

func (b *Bot) handleRoleCommand(msg *wecom.IncomingMessage, arg string) string {
	g, err := b.ensureGroupRecord(msg.ChatID, msg.BotName)
	if err != nil {
		return "读取群配置失败：" + err.Error()
	}
	if strings.TrimSpace(arg) == "" {
		return fmt.Sprintf("🎭 当前会话视角 `%s`，新群默认 `%s`。可选 `dev` 研发 / `pm` 产品 / `qa` 测试。使用 `/role default` 恢复默认视角，权限不变。", g.Role, b.config().DefaultRole)
	}
	role := config.NormalizeRole(arg)
	if strings.EqualFold(strings.TrimSpace(arg), "default") {
		role = b.config().DefaultRole
	}
	if role == "" {
		return "无效角色。可选：`dev`（研发）、`pm`（产品/业务）、`qa`（测试）。"
	}
	g.Role = role
	if err := b.store.UpsertGroup(g); err != nil {
		return "保存角色失败：" + err.Error()
	}
	return fmt.Sprintf("✅ 当前会话已切换为 `%s` 视角，下一轮提问生效。个人已指定的回答视角优先，权限不变。", role)
}

func (b *Bot) handleEnvCommand(msg *wecom.IncomingMessage, arg string) string {
	g, err := b.ensureGroupRecord(msg.ChatID, msg.BotName)
	if err != nil {
		return "读取群配置失败：" + err.Error()
	}
	cfg := b.config()
	native := msg.ChatType == "group" && cfg.NativeGroupMode() != ""
	arg = strings.TrimSpace(arg)
	if arg == "" {
		if g.DefaultEnv == "" {
			return "🌐 当前群未设置默认测试环境（按提问关键词或 CONTEXT.md 自动匹配）。\n设置方式：`/env <env>`，清空发 `/env clear`。"
		}
		if native {
			return fmt.Sprintf("🌐 本群默认环境为 %s。每轮作为提示传给 CLI，实际连接由本机技能和 MCP 决定。", strings.ToUpper(g.DefaultEnv))
		}
		return fmt.Sprintf("🌐 当前群默认测试环境：`%s`（提问未写环境时将按配置挂载对应的只读 MCP）。\n切换发 `/env <env>`，清空发 `/env clear`。", strings.ToUpper(g.DefaultEnv))
	}
	low := strings.ToLower(arg)
	norm := ""
	switch low {
	case "clear", "reset", "none", "清除", "重置", "取消":
	default:
		norm = environmentKey(cfg, arg)
		if native && norm == "" {
			norm = nativeEnvironmentName(arg)
			if norm == "" {
				return "请填写一个环境名，例如 /env staging 或 /env SIT3。"
			}
		}
		if norm == "" {
			return "无效环境。请填写 read_only_mcp.scopes 中的环境名、别名或 SIT 编号。清空发 `/env clear`。"
		}
	}
	if g.DefaultEnv == norm {
		if norm == "" {
			return "当前未设置默认环境，无需清空。"
		}
		return fmt.Sprintf("默认环境已经是 `%s`，设置未变。", strings.ToUpper(norm))
	}
	g.DefaultEnv = norm
	if err := b.replaceWorkspace(g); err != nil {
		return "保存默认环境失败：" + err.Error()
	}
	notice := workspaceSwitchNotice(msg.ChatType)
	if norm == "" {
		return "✅ 已清空本群默认环境。后续按问题、群背景或分支匹配环境。" + notice
	}
	if native {
		return fmt.Sprintf("✅ 本群默认环境已设为 %s，实际连接由 CLI 决定。", strings.ToUpper(norm)) + notice
	}
	return fmt.Sprintf("✅ 本群默认环境已设为 `%s`，按配置挂载对应的只读 MCP。", strings.ToUpper(norm)) + notice
}

func (b *Bot) handleDirCommand(msg *wecom.IncomingMessage, arg string) (string, []store.Project) {
	g, err := b.ensureGroupRecord(msg.ChatID, msg.BotName)
	if err != nil {
		return "读取群配置失败：" + err.Error(), nil
	}
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return fmt.Sprintf("📁 当前工作目录：`%s`", b.resolveGroupWorkDir(g)), nil
	}
	previous := projects(g)
	localOnly := g.Branch == "" && g.WorktreePath == "" && len(g.Projects) == 0
	if strings.EqualFold(arg, "reset") || arg == "重置" || arg == "默认" {
		if localOnly && g.RepoAlias == "" && g.RepoOriginPath == "" && len(g.RelatedDirs) == 0 {
			return "当前已使用默认工作目录，设置未变。", nil
		}
		g.RepoAlias = ""
		g.RepoOriginPath = ""
		g.Branch = ""
		g.WorktreePath = ""
		g.RelatedDirs = nil
		g.Projects = nil
		if err := b.replaceWorkspace(g); err != nil {
			return "保存目录失败：" + err.Error(), nil
		}
		return fmt.Sprintf("✅ 已重置工作目录，恢复默认按需查找 `%s`。", b.resolveGroupWorkDir(g)) + workspaceSwitchNotice(msg.ChatType), previous
	}

	tokens := strings.FieldsFunc(arg, func(r rune) bool {
		return r == ' ' || r == '\t' || r == ',' || r == '，' || r == '、'
	})
	// A single absolute path can contain spaces. Never interpret an
	// unresolved alias relative to the service working directory.
	whole := config.ExpandHome(strings.Trim(arg, "\"'"))
	if filepath.IsAbs(whole) {
		if info, err := os.Stat(whole); err == nil && info.IsDir() {
			tokens = []string{whole}
		}
	}
	var dirs []string
	var firstAlias string
	for _, tok := range tokens {
		tok = strings.Trim(tok, `"'`)
		if tok == "" {
			continue
		}
		if resolved, err := b.resolveProject(b.config(), tok); err == nil {
			if len(dirs) == 0 {
				firstAlias = tok
			}
			dirs = append(dirs, resolved)
			continue
		}
		abs := config.ExpandHome(tok)
		if info, statErr := os.Stat(abs); statErr == nil && info.IsDir() && safeProjectDir(b.config(), abs) {
			dirs = append(dirs, filepath.Clean(abs))
			continue
		}
		return fmt.Sprintf("❌ 未找到目录或仓库别名 `%s`。", tok), nil
	}
	if len(dirs) == 0 {
		return "请提供至少一个有效仓库别名或本地路径。", nil
	}
	if localOnly && g.RepoAlias == firstAlias && g.RepoOriginPath == dirs[0] && slices.Equal(g.RelatedDirs, dirs[1:]) {
		return "工作目录设置未变。", nil
	}
	g.RepoAlias = firstAlias
	g.RepoOriginPath = dirs[0]
	g.Branch = ""
	g.WorktreePath = ""
	g.RelatedDirs = dirs[1:]
	g.Projects = nil
	if err := b.replaceWorkspace(g); err != nil {
		return "保存目录失败：" + err.Error(), nil
	}
	return fmt.Sprintf("✅ 已绑定工作目录：`%s`（关联目录 %d 个）。", dirs[0], len(g.RelatedDirs)) + workspaceSwitchNotice(msg.ChatType), previous
}

const accessListHint = "首次 `/allow <userid>` 会开启白名单，名单外的普通成员无法提问。`/allow remove <userid>` 只移出白名单。`/unblock <userid>` 只解除黑名单，恢复白名单成员用 `/allow <userid>`。`/allow all` 按提示确认后清空黑白名单。"

// Report admission for this member, not just the two lists. An unblock
// never adds someone to a whitelist or widens the bot's own policy.
func (b *Bot) memberAdmissionHint(g *store.Group, bot, target string) string {
	id := target
	if strings.EqualFold(id, "list") || strings.EqualFold(id, "all") || strings.EqualFold(id, "remove") || strings.EqualFold(id, "help") {
		id = "id:" + id
	}
	var hint string
	if !b.allowBotUser(bot, target) {
		hint = "该账号未通过当前机器人准入，请先在本机核对 `allow_from`。"
	}
	switch {
	case (g.Allowlist || len(g.AllowedUsers) != 0) && !slices.Contains(g.AllowedUsers, target):
		hint += fmt.Sprintf("该成员不在白名单中，仍不能提问。恢复时请发 `/allow %s`。", id)
	case slices.Contains(g.BlockedUsers, target):
		hint += fmt.Sprintf("恢复时用 `/unblock %s` 解除黑名单。", id)
	}
	if !g.Enabled {
		hint += "本群尚未开放提问，请核对名单后发送 `/on`。"
	}
	if hint == "" {
		return "该成员现在可以提问。"
	}
	return hint
}

func formatAccessList(g *store.Group) string {
	mode := "开放（黑名单除外）"
	if g.Allowlist || len(g.AllowedUsers) != 0 {
		mode = "白名单（仅名单内的普通成员可提问）"
	}
	if !g.Enabled {
		mode = "已关闭，重新开启后为" + mode
	}
	formatIDs := func(ids []string) string {
		if len(ids) == 0 {
			return "无"
		}
		return "`" + strings.Join(ids, "`、`") + "`"
	}
	return fmt.Sprintf("**本群提问权限** %s\n白名单（%d）%s\n黑名单（%d）%s\n管理员不受群名单限制，所有账号均需通过机器人准入。\n%s",
		mode, len(g.AllowedUsers), formatIDs(g.AllowedUsers), len(g.BlockedUsers), formatIDs(g.BlockedUsers), accessListHint)
}

func (b *Bot) handleAccessListCommand(msg *wecom.IncomingMessage, cmd parsedCmd) string {
	allow, unblock := cmd.name == "/allow", cmd.name == "/unblock"
	arg := strings.TrimSpace(cmd.arg)
	if arg == "" {
		return "`/allow list` 查看本群名单，`/deny <userid>` 禁止成员提问。" + accessListHint + "\n" + memberIDHint
	}
	list := allow && (strings.EqualFold(arg, "list") || arg == "列表")
	confirmed := allow && strings.EqualFold(arg, "all confirm")
	reset := confirmed || (allow && strings.EqualFold(arg, "all"))
	sub, rest := splitFirstToken(arg)
	remove := allow && strings.EqualFold(sub, "remove")
	if remove {
		if rest == "" {
			return "用法：`/allow remove <userid>`，仅移出白名单，不拉黑。账号名为 remove 时，请用 `/allow id:remove` 添加。"
		}
		arg = rest
	}
	var target string
	if !list && !reset {
		var problem string
		target, problem = b.groupMemberTarget(msg.ChatID, arg)
		if problem != "" {
			return problem
		}
		if !remove && b.IsAdmin(target) {
			return "管理员不受本群名单限制，未修改。"
		}
		if allow && !remove && !b.allowBotUser(msg.BotName, target) {
			return "该账号未通过当前机器人准入，未修改本群名单。请先在本机核对该机器人的 `allow_from`。"
		}
	}
	g, err := b.store.GetGroup(msg.ChatID)
	if err != nil {
		return "读取群配置失败：" + err.Error()
	}
	if g == nil {
		if list || reset || unblock || remove {
			return "本群尚未初始化，没有成员名单。" + accessListHint
		}
		g, err = b.ensureGroupRecord(msg.ChatID, msg.BotName)
		if err != nil {
			return "读取群配置失败：" + err.Error()
		}
	}
	if list {
		return formatAccessList(g)
	}
	if remove {
		if !slices.Contains(g.AllowedUsers, target) {
			return "该账号不在本群白名单中，未修改。" + b.groupAccessNotice(g, msg.BotName)
		}
		g.Allowlist = true // Removing the final entry must not open the room.
		g.AllowedUsers = removeString(g.AllowedUsers, target)
		if err := b.saveAccess(g); err != nil {
			return "保存授权失败：" + err.Error()
		}
		return fmt.Sprintf("✅ 已将 `%s` 移出本群白名单，黑名单不变。", target) + b.groupAccessNotice(g, msg.BotName)
	}
	if reset {
		if !g.Allowlist && len(g.AllowedUsers)+len(g.BlockedUsers) == 0 {
			return "本群未限制成员名单，无需清空。"
		}
		if !confirmed {
			return fmt.Sprintf("⚠️ 白名单 %d 人，黑名单 %d 人。全部清空后，本群开启时所有通过机器人准入的成员均可提问。本次未修改。请先用 `/allow list` 核对，确定全部清空再发 `/allow all confirm`。", len(g.AllowedUsers), len(g.BlockedUsers))
		}
		g.Allowlist = false
		g.AllowedUsers = nil
		g.BlockedUsers = nil
		if err := b.saveAccess(g); err != nil {
			return "保存授权失败：" + err.Error()
		}
		return "✅ 已清空本群黑白名单。" + b.groupAccessNotice(g, msg.BotName)
	}
	if unblock {
		if !slices.Contains(g.BlockedUsers, target) {
			return "该账号不在本群黑名单中，未修改。" + b.memberAdmissionHint(g, msg.BotName, target)
		}
		g.BlockedUsers = removeString(g.BlockedUsers, target)
		if err := b.saveAccess(g); err != nil {
			return "保存授权失败：" + err.Error()
		}
		return fmt.Sprintf("✅ 已将 `%s` 移出本群黑名单，白名单不变。", target) + b.memberAdmissionHint(g, msg.BotName, target)
	}
	if allow {
		first := !g.Allowlist && len(g.AllowedUsers) == 0
		if slices.Contains(g.AllowedUsers, target) && !slices.Contains(g.BlockedUsers, target) {
			return fmt.Sprintf("UserID `%s` 已在本群白名单中。", target) + b.groupAccessNotice(g, msg.BotName)
		}
		g.Allowlist = true
		g.BlockedUsers = removeString(g.BlockedUsers, target)
		if !slices.Contains(g.AllowedUsers, target) {
			g.AllowedUsers = append(g.AllowedUsers, target)
		}
		if err := b.saveAccess(g); err != nil {
			return "保存授权失败：" + err.Error()
		}
		reply := fmt.Sprintf("✅ 已将 UserID `%s` 加入本群白名单（共 %d 人）。", target, len(g.AllowedUsers))
		if first {
			reply += "已开启白名单，名单外的普通成员无法提问。发 `/allow list` 核对。"
		}
		return reply + b.groupAccessNotice(g, msg.BotName)
	}
	if slices.Contains(g.BlockedUsers, target) && !slices.Contains(g.AllowedUsers, target) {
		return fmt.Sprintf("UserID `%s` 已在本群黑名单中。", target) + b.memberAdmissionHint(g, msg.BotName, target)
	}
	g.AllowedUsers = removeString(g.AllowedUsers, target)
	if !slices.Contains(g.BlockedUsers, target) {
		g.BlockedUsers = append(g.BlockedUsers, target)
	}
	if err := b.saveAccess(g); err != nil {
		return "保存授权失败：" + err.Error()
	}
	return fmt.Sprintf("🔒 已禁止 UserID `%s` 在本群提问。", target) + b.memberAdmissionHint(g, msg.BotName, target)
}

func (b *Bot) handleResetCommand(msg *wecom.IncomingMessage, arg string, isAdmin bool) string {
	target := strings.TrimSpace(arg)
	if target == "" {
		b.sched.CancelUser(msg.ChatID, msg.UserID)
		b.engine.EvictUser(msg.ChatID, msg.UserID)
		if _, err := b.store.DeleteUserSessions(msg.ChatID, msg.UserID); err != nil {
			return "重置失败：" + err.Error()
		}
		return "✅ 已清空你的当前会话，下次提问将开启全新上下文。"
	}
	if !isAdmin {
		return "🔒 普通成员仅可重置自己的会话，请直接发送 `/reset`。"
	}
	if msg.ChatType != "group" {
		return "私聊中请直接发送 `/reset` 重置自己。管理群会话请在目标群中操作。"
	}
	if strings.EqualFold(target, "all") {
		return "这会停止本群所有任务并清空所有成员会话。本次未执行，确认后请发 `/reset all confirm`。"
	}
	if strings.EqualFold(target, "all confirm") {
		b.cancelRoom(msg.ChatID)
		n, err := b.store.DeleteChatSessions(msg.ChatID)
		if err != nil {
			return "重置失败：" + err.Error()
		}
		return fmt.Sprintf("✅ 已清空本群全部会话（共 %d 条）。", n)
	}
	target, problem := b.groupMemberTarget(msg.ChatID, target)
	if problem != "" {
		return problem
	}
	b.sched.CancelUser(msg.ChatID, target)
	b.engine.EvictUser(msg.ChatID, target)
	n, err := b.store.DeleteUserSessions(msg.ChatID, target)
	if err != nil {
		return "重置失败：" + err.Error()
	}
	return fmt.Sprintf("✅ 已重置 `%s` 在本群的会话（共 %d 条）。", target, n)
}

func (b *Bot) handleStopCommand(msg *wecom.IncomingMessage, arg string, isAdmin bool) string {
	target := strings.TrimSpace(arg)
	room := b.room(msg.ChatID)
	if target == "" {
		n := b.sched.CancelUser(msg.ChatID, msg.UserID) + room.cancelSync(msg.UserID)
		b.engine.EvictUser(msg.ChatID, msg.UserID)
		if n == 0 {
			return "你当前没有正在执行或排队的任务。"
		}
		return fmt.Sprintf("⏹️ 已请求停止你的 %d 个任务。运行中的任务退出后会释放并发槽位。", n)
	}
	if !isAdmin {
		return "🔒 普通成员仅可停止自己的任务，请直接发送 `/stop`。"
	}
	if msg.ChatType != "group" {
		return "私聊中请直接发送 `/stop` 停止自己的任务。管理群任务请在目标群中操作。"
	}
	if strings.EqualFold(target, "all") {
		n := b.sched.CancelChat(msg.ChatID) + room.cancelSync("")
		b.engine.EvictChat(msg.ChatID)
		return fmt.Sprintf("⏹️ 已请求停止本群全部 %d 个在途或排队任务。", n)
	}
	target, problem := b.groupMemberTarget(msg.ChatID, target)
	if problem != "" {
		return problem
	}
	n := b.sched.CancelUser(msg.ChatID, target) + room.cancelSync(target)
	b.engine.EvictUser(msg.ChatID, target)
	return fmt.Sprintf("⏹️ 已请求停止 `%s` 的 %d 个任务。", target, n)
}

func formatPerspectiveStatus(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "dev":
		return "`dev`（研发）"
	case "qa":
		return "`qa`（测试）"
	case "pm":
		return "`pm`（产品）"
	default:
		return "`" + role + "`"
	}
}

func (b *Bot) handleStatusCommand(ctx context.Context, msg *wecom.IncomingMessage, isAdmin bool) string {
	cfg := b.config()
	g, _ := b.store.GetGroup(msg.ChatID)
	snap := b.sched.Stats(msg.ChatID)
	var out strings.Builder

	if msg.ChatType == "group" {
		if g == nil {
			out.WriteString("🔒 **群状态**：尚未初始化\n")
		} else if g.Enabled {
			out.WriteString("✅ **群状态**：已开启\n")
		} else {
			out.WriteString("🔒 **群状态**：已关闭（仅管理员可用）\n")
		}
		fmt.Fprintf(&out, "- 群编号：`%s`\n", groupRef(msg.ChatID))
		if isAdmin && g != nil {
			policy := "开放（通过机器人准入的成员，黑名单除外）"
			if g.Allowlist || len(g.AllowedUsers) > 0 {
				policy = fmt.Sprintf("白名单模式（%d 人）", len(g.AllowedUsers))
				if len(g.AllowedUsers) == 0 {
					policy += "，当前仅管理员可提问"
				}
			}
			if !g.Enabled {
				policy = "暂停，开启后为" + policy
			}
			fmt.Fprintf(&out, "- 提问权限：%s · 黑名单 %d 人。`/allow list` 会在群里显示名单\n", policy, len(g.BlockedUsers))
		}
	} else {
		out.WriteString("💬 **私聊状态**：正常\n")
	}

	effAgent := b.effectiveAgent(g, msg.BotName)
	role := cfg.DefaultRole
	var model, effort string
	if g != nil {
		if g.Role != "" {
			role = g.Role
		}
		model, effort = g.Model, g.Effort
	}
	profile := agent.ResolveProfile(cfg.Agents, effAgent, model, effort)
	model = profile.Label()
	perspective := b.member(ctx, cfg, msg, isAdmin).perspective(role)
	fmt.Fprintf(&out, "- AI 引擎：`%s`（模型：%s）\n", effAgent, model)
	if msg.ChatType == "group" {
		fmt.Fprintf(&out, "- 群默认视角：%s | 你的当前视角：%s\n", formatPerspectiveStatus(role), formatPerspectiveStatus(perspective))
	} else {
		fmt.Fprintf(&out, "- 你的当前视角：%s\n", formatPerspectiveStatus(perspective))
	}
	if g != nil && g.DefaultEnv != "" {
		out.WriteString(fmt.Sprintf("- 默认环境：`%s`\n", strings.ToUpper(g.DefaultEnv)))
	} else if msg.ChatType == "group" {
		out.WriteString("- 默认环境：未固定（提问时可写明如 SIT3）\n")
	}
	mode := cfg.NativeGroupMode()
	if mode != "" && msg.ChatType == "group" {
		out.WriteString("- ⚠️ " + mode.Notice() + "\n")
		if !b.engine.Capabilities(effAgent).SupportsNativeGroup {
			out.WriteString("- 当前引擎不支持原生群模式，请管理员用 /agent 切换。\n")
		}
	} else if isAdmin && msg.ChatType == "group" {
		label := "严格只读隔离"
		if cfg.IsTrustedGroupMode() {
			label = "可信群（受控工具和授权技能）"
		}
		out.WriteString("- 群安全模式：" + label + "\n")
	} else if !isAdmin && msg.ChatType != "group" {
		out.WriteString("- 私聊权限模式：受限\n")
	}
	if isAdmin && msg.ChatType != "group" {
		out.WriteString(fmt.Sprintf("- 工作目录：`%s`\n", b.resolveGroupWorkDir(g)))
		out.WriteString(fmt.Sprintf("- 私聊权限模式：%s\n", profile.AdminMode))
	}
	if isAdmin && msg.ChatType == "group" {
		if rem, exp, active := b.takeoverRemaining(msg.ChatID, msg.UserID); active {
			out.WriteString(fmt.Sprintf("- 管理员接管：🛡️ 生效中（剩余 %s，%s 到期；发 `/takeover off` 退出）\n",
				formatRemainingDuration(rem), exp.Format("15:04:05")))
		} else if cfg.AdminGroupTakeover {
			out.WriteString("- 管理员接管：已开启待命（可用 `/exec <command>` 或 `/takeover [minutes]`）\n")
		} else {
			out.WriteString("- 管理员接管：未开启（`admin_group_takeover: false`）\n")
		}
	}
	bindings := contextRevision(cfg, g, "").Projects
	if names := bindingNames(bindings); len(names) > 0 {
		fmt.Fprintf(&out, "- 绑定项目：%s\n", strings.Join(names, "、"))
	} else if msg.ChatType == "group" {
		out.WriteString("- 项目：未绑定\n")
	}
	if g != nil && len(projects(g)) > 0 {
		syncStr := "尚未整组同步，管理员可发 `/sync` 刷新全部分支"
		if g.LastSyncAt > 0 {
			syncStr = time.Unix(g.LastSyncAt, 0).Format("01-02 15:04:05")
		}
		fmt.Fprintf(&out, "- 分支最近同步：%s\n", syncStr)
	}
	docs, _ := b.ws.ListDocs(msg.ChatID)
	faqText := b.ws.ReadFAQ(msg.ChatID)
	faqCount := workspace.CountFAQ(faqText)
	out.WriteString(fmt.Sprintf("- 群资料库：归档文档 %d 份（`/doc`）| FAQ %d 条（`/faq`）\n", len(docs), faqCount))
	if isAdmin && msg.ChatType == "group" {
		if pending, err := b.store.PendingPositiveReviewCount(msg.ChatID, time.Now().AddDate(0, 0, -7), workspace.PinnedReviewCodes(faqText)...); err == nil && pending > 0 {
			fmt.Fprintf(&out, "- 待复盘好评 %d 条（`/review`）\n", pending)
		}
		if len(faqText) > 4096 {
			fmt.Fprintf(&out, "- ⚠️ FAQ 容量：%s（已超 4KB 全文内联上限并切换为目录索引，建议发 `/faq list` 与 `/faq delete <编号>` 清理过时条目）\n", formatByteSize(int64(len(faqText))))
		} else if len(faqText) >= 3584 {
			fmt.Fprintf(&out, "- 💡 FAQ 容量：%s（已接近 4KB 全文内联上限，建议适时清理过时条目）\n", formatByteSize(int64(len(faqText))))
		}
	}
	if msg.ChatType == "group" && mode == "" {
		if grantSummary := b.formatGrantSummaryForStatus(cfg, msg.ChatID, msg.UserID, isAdmin); grantSummary != "" {
			out.WriteString(fmt.Sprintf("- 技能委派：%s\n", grantSummary))
		} else if isAdmin && len(cfg.DelegableSkills) > 0 {
			out.WriteString("- 技能委派：无（可用 `/grant` 限时授权）\n")
		}
	}
	if isAdmin || msg.ChatType != "group" {
		out.WriteString(fmt.Sprintf("- 并发状态：本会话运行 %d / 排队 %d | 全局运行 %d/%d / 排队 %d\n",
			snap.ActiveInChat, snap.QueuedInChat, snap.ActiveGlobal, cfg.Concurrency.MaxGlobal, snap.QueuedGlobal))
		if ps := b.engine.PoolStats(); ps.Enabled {
			out.WriteString(fmt.Sprintf("- 热会话池：常驻 %d/%d（运行 %d / 空闲 %d）| 累计命中 %d / 冷启 %d\n",
				ps.Current, ps.MaxSessions, ps.InUse, ps.Idle, ps.Hits, ps.Misses))
		}
	} else {
		out.WriteString(fmt.Sprintf("- 当前任务：本群运行 %d / 排队 %d\n", snap.ActiveInChat, snap.QueuedInChat))
	}

	if notes := b.ws.ContextNotes(b.ws.ReadContext(msg.ChatID)); notes != "" {
		preview := b.replyText(notes, true)
		if r := []rune(preview); len(r) > 600 {
			preview = string(r[:600]) + "\n…（已截断）"
			if isAdmin && msg.ChatType == "group" {
				preview += "查看全文请发 `/context show`。"
			} else if msg.ChatType == "group" {
				preview += "需要更多背景时请联系群管理员。"
			}
		}
		out.WriteString("\n**群背景摘要**\n" + preview)
	}
	return out.String()
}

func (b *Bot) handleStatsCommand(arg string) string {
	days := 7
	if n, err := strconv.Atoi(strings.TrimSpace(arg)); err == nil && n > 0 && n <= 365 {
		days = n
	} else if strings.TrimSpace(arg) != "" {
		return "用法：`/stats [天数]`，默认 7 天，可填 1 到 365。"
	}
	st, err := b.store.QueryStats(time.Now().AddDate(0, 0, -days))
	if err != nil {
		return "查询统计失败：" + err.Error()
	}
	rate := 0.0
	if st.TotalRequests > 0 {
		rate = float64(st.SuccessCount) * 100 / float64(st.TotalRequests)
	}
	var out strings.Builder
	fmt.Fprintf(&out,
		"📊 **近 %d 天运行统计**\n"+
			"- 排查总数：%d（成功 %d / 失败 %d / 超时 %d，成功率 %.1f%%）\n"+
			"- 耗时分布：平均 %.1fs · P50 %.1fs · P95 %.1fs\n"+
			"- 问答 Token 消耗：输入 %d / 输出 %d\n",
		days, st.TotalRequests, st.SuccessCount, st.ErrorCount, st.TimeoutCount, rate,
		float64(st.AvgDurationMS)/1000.0, float64(st.P50DurationMS)/1000.0, float64(st.P95DurationMS)/1000.0,
		st.InputTokens, st.OutputTokens,
	)
	if st.DraftCalls > 0 || st.DraftInputTokens > 0 || st.DraftOutputTokens > 0 {
		fmt.Fprintf(&out, "- 整理命令 Token：输入 %d / 输出 %d（%d 次）\n", st.DraftInputTokens, st.DraftOutputTokens, st.DraftCalls)
	}
	fmt.Fprintf(&out,
		"- 活跃范围：%d 个群 / %d 位成员\n"+
			"- 质量反馈：👍 %d / 👎 %d",
		st.ActiveGroups, st.ActiveUsers,
		st.Likes, st.Dislikes,
	)
	if len(st.ByAgent) > 0 {
		out.WriteString("\n\n**按引擎明细**")
		for _, a := range st.ByAgent {
			aRate := 0.0
			if a.TotalRequests > 0 {
				aRate = float64(a.SuccessCount) * 100 / float64(a.TotalRequests)
			}
			fmt.Fprintf(&out, "\n- `%s`：%d 次（成功率 %.0f%%，超时 %d）· 均 %.1fs / P50 %.1fs / P95 %.1fs",
				a.Agent, a.TotalRequests, aRate, a.TimeoutCount,
				float64(a.AvgDurationMS)/1000.0, float64(a.P50DurationMS)/1000.0, float64(a.P95DurationMS)/1000.0,
			)
		}
	}
	return out.String()
}

func removeString(list []string, target string) []string {
	out := make([]string, 0, len(list))
	for _, s := range list {
		if s != target {
			out = append(out, s)
		}
	}
	return out
}

func stripDetachedTag(s string) string {
	if strings.HasPrefix(s, "📌 ") {
		if idx := strings.Index(s, " · "); idx > 0 && idx < 24 {
			return strings.TrimSpace(s[idx+len(" · "):])
		}
	}
	return s
}

// Preserve conventional "/init repo SIT3 ..." notes; never turn an unknown
// branch into a successful unversioned binding after a failed remote lookup.
func environmentNote(s string) bool {
	switch strings.ToUpper(s) {
	case "SIT", "UAT", "生产", "线上", "测试":
		return true
	}
	return numberedEnvironment(s) != ""
}

func (b *Bot) handleDocCommand(ctx context.Context, msg *wecom.IncomingMessage, arg string, isAdmin bool) string {
	isGroup := msg.ChatType == "group"
	arg = strings.TrimSpace(arg)
	sub, rest := splitFirstToken(arg)
	subLow := strings.ToLower(sub)

	if isGroup && !isAdmin {
		g, _ := b.store.GetGroup(msg.ChatID)
		if g == nil || !g.Enabled || !b.allowGroupMember(g, msg.UserID) {
			return b.groupReadDeniedReply(g)
		}
	}

	// Archive text only on an explicit save command. Listing with a quote is read-only.
	save := subLow == "save" || subLow == "add" || sub == "存" || sub == "保存"
	quote := save && msg.HasQuote && !msg.HasMedia() && strings.TrimSpace(msg.QuoteText) != ""
	if msg.HasMedia() || quote {
		if !isAdmin {
			return "🔒 仅管理员可归档群文档；普通成员发 `/doc` 可查看已归档文档列表。"
		}
		if msg.FromVoice {
			return "⚠️ 请直接发送文字指令归档文档，不要使用语音。"
		}
		if err := msg.LoadMedia(ctx); err != nil {
			return "❌ " + err.Error()
		}
		customName := arg
		if save {
			customName = rest
		}
		files := msg.Files
		if quote {
			if customName == "" {
				customName = "群消息"
			}
			if !strings.EqualFold(filepath.Ext(customName), ".md") {
				customName += ".md"
			}
			if strings.HasPrefix(customName, ".") || strings.ContainsAny(customName, "/\\\r\n~") {
				return "文档名称请使用简短的标题。"
			}
			files = []wecom.MediaAttachment{{Kind: "file", FileName: customName, Data: []byte(b.replyText(msg.QuoteText, false) + "\n")}}
		}
		room := b.room(msg.ChatID)
		room.mu.Lock()
		defer room.mu.Unlock()
		if ctx.Err() != nil || !b.IsAdmin(msg.UserID) || !b.allowBotUser(msg.BotName, msg.UserID) {
			return "🔒 已停止归档，请检查管理员权限。"
		}
		g, err := b.ensureGroupRecord(msg.ChatID, msg.BotName)
		if err != nil {
			return "操作失败，无法读取群配置。"
		}
		saved, err := b.ws.SaveDocs(msg.ChatID, customName, msg.Images, files)
		if err != nil {
			return "❌ 归档失败：" + err.Error()
		}
		g.ContextHash = b.ws.ContextHash(msg.ChatID)
		if err := b.store.UpsertGroup(g); err != nil {
			return "⚠️ 文件已归档，群配置更新失败，请用 /doc 核对。"
		}
		return fmt.Sprintf("✅ 已归档至本群文档库（`docs/`）：%s\n全群后续提问将按需自动参考。", strings.Join(saved, "、"))
	}

	// 2. Delete a document (admin only)
	if subLow == "del" || subLow == "rm" || subLow == "delete" || sub == "删除" {
		if !isAdmin {
			return "🔒 仅管理员可删除群文档。"
		}
		if msg.FromVoice || msg.HasQuote {
			return "⚠️ 删除文档请直接发送文字指令：`/doc delete <file>`。"
		}
		if rest == "" {
			return "用法：`/doc delete <file>`"
		}
		room := b.room(msg.ChatID)
		room.mu.Lock()
		defer room.mu.Unlock()
		if ctx.Err() != nil || !b.IsAdmin(msg.UserID) || !b.allowBotUser(msg.BotName, msg.UserID) {
			return "🔒 已停止删除，请检查管理员权限。"
		}
		if err := b.ws.DeleteDoc(msg.ChatID, rest); err != nil {
			return "❌ 删除失败：" + err.Error()
		}
		if g, _ := b.store.GetGroup(msg.ChatID); g != nil {
			g.ContextHash = b.ws.ContextHash(msg.ChatID)
			if err := b.store.UpsertGroup(g); err != nil {
				return "⚠️ 文件已删除，群配置更新失败，请用 /doc 核对。"
			}
		}
		return fmt.Sprintf("✅ 已删除群文档 `%s`。", filepath.Base(rest))
	}

	// 3. List archived docs
	if arg == "" || subLow == "list" || sub == "列表" {
		docs, err := b.ws.ListDocs(msg.ChatID)
		if err != nil {
			return "读取群文档列表失败：" + err.Error()
		}
		if len(docs) == 0 {
			if isAdmin {
				return "文档库为空。引用需求消息后发 `/doc save acceptance` 即可归档，附件需企微回调提供原文件。"
			}
			return "当前群尚未归档需求或接口文档。"
		}
		var out strings.Builder
		out.WriteString(fmt.Sprintf("📚 **本群已归档文档（共 %d 份）**\n", len(docs)))
		for _, d := range docs {
			fmt.Fprintf(&out, "- `%s`（%s · %s）\n", d.Name, formatByteSize(d.Size), d.ModTime.Format("01-02 15:04"))
		}
		if isAdmin {
			out.WriteString("\n管理员可引用文字或文件发 `/doc save <name>` 归档，或发 `/doc delete <file>` 清理。")
		}
		return strings.TrimSpace(out.String())
	}

	if isAdmin {
		return "未收到可归档的内容。请引用文字发 `/doc save <name>`，或在企微能提供原文件时引用附件。查看列表发 `/doc`。"
	}
	return "发送 `/doc` 可查看本群已归档文档列表。"
}

func formatByteSize(n int64) string {
	switch {
	case n >= 1024*1024:
		return fmt.Sprintf("%.1fMB", float64(n)/(1024*1024))
	case n >= 1024:
		return fmt.Sprintf("%.1fKB", float64(n)/1024)
	default:
		return fmt.Sprintf("%dB", n)
	}
}
