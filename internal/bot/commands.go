package bot

import (
	"context"
	"crypto/subtle"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

type parsedCmd struct {
	name string
	arg  string
}

var knownCommands = map[string]string{
	"/help":     "/help",
	"/帮助":       "/help",
	"/whoami":   "/whoami",
	"/member":   "/member",
	"/auth":     "/auth",
	"/授权":       "/auth",
	"/我是谁":      "/whoami",
	"/pair":     "/pair",
	"/配对":       "/pair",
	"/init":     "/init",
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
	"/沉淀":       "/pin",
	"/doc":      "/doc",
	"/文档":       "/doc",
	"/存文档":      "/doc",
	"/faq":      "/faq",
	"/agent":    "/agent",
	"/引擎":       "/agent",
	"/claude":   "/agent:claude",
	"/codex":    "/agent:codex",
	"/opencode": "/agent:opencode",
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
	"/status":   "/status",
	"/状态":       "/status",
	"/reset":    "/reset",
	"/新问题":      "/reset",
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

// Bare Chinese aliases that work even without leading "/" (strict exact match to avoid false positives).
var bareAliases = map[string]string{
	"帮助":        "/help",
	"怎么用":       "/help",
	"状态":        "/status",
	"背景":        "/status",
	"开启":        "/on",
	"关闭":        "/off",
	"新问题":       "/reset",
	"换话题":       "/reset",
	"重来":        "/reset",
	"取消":        "/stop",
	"停":         "/stop",
	"看faq":      "/faq",
	"查faq":      "/faq",
	"高频结论":      "/faq",
	"同步代码":      "/sync",
	"拉代码":       "/sync",
	"存文档":       "/doc",
	"产品视角":      "/role:pm",
	"测试视角":      "/role:qa",
	"研发视角":      "/role:dev",
	"切claude":   "/agent:claude",
	"切codex":    "/agent:codex",
	"切opencode": "/agent:opencode",
}

// extractInlineReset detects one-step reset-and-ask prefixes such as
// "新问题 帮我看下商品下单报错" or "换话题：查一下领券规则".
func extractInlineReset(raw string) (string, bool) {
	text := wecom.CleanText(raw)
	if text == "" {
		return "", false
	}
	for _, prefix := range []string{"新问题", "换话题", "重来"} {
		if !strings.HasPrefix(text, prefix) {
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

func parseCommand(raw string) (parsedCmd, bool) {
	text := wecom.CleanText(raw)
	if text == "" {
		return parsedCmd{}, false
	}
	if strings.HasPrefix(text, "／") {
		text = "/" + strings.TrimPrefix(text, "／")
	}
	if bare, ok := bareAliases[strings.ToLower(text)]; ok {
		return expandShortcut(bare, ""), true
	}
	if !strings.HasPrefix(text, "/") {
		return parsedCmd{}, false
	}
	head, arg := splitFirstToken(text)
	canonical, ok := knownCommands[strings.ToLower(head)]
	if !ok {
		return parsedCmd{}, false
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
	if target, ok := strings.CutPrefix(canonical, "/role:"); ok {
		return parsedCmd{name: "/role", arg: target}
	}
	return parsedCmd{name: canonical, arg: arg}
}

func splitFirstToken(text string) (string, string) {
	if i := strings.IndexAny(text, " \t\r\n"); i >= 0 {
		return text[:i], strings.TrimSpace(text[i+1:])
	}
	return text, ""
}

func isAdminOnlyCommand(name string) bool {
	switch name {
	case "/auth", "/member", "/project", "/init", "/on", "/off", "/sync", "/context", "/pin", "/agent", "/role", "/env", "/reload", "/dir", "/allow", "/deny", "/stats", "/exec", "/takeover", "/grant", "/revoke", "/grants":
		return true
	default:
		return false
	}
}

func isStateChangingCommand(cmd parsedCmd) bool {
	switch cmd.name {
	case "/auth", "/member", "/project", "/on", "/off", "/sync", "/pin", "/reload", "/allow", "/deny", "/reset", "/stop", "/pair", "/exec", "/grant", "/revoke":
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
		return strings.ToLower(cmd.arg) == "clear"
	case "/doc":
		low := strings.ToLower(strings.TrimSpace(cmd.arg))
		return low != "" && low != "list" && low != "列表"
	case "/agent", "/role", "/env", "/dir":
		return cmd.arg != ""
	default:
		return false
	}
}

func (b *Bot) handleCommand(ctx context.Context, msg *wecom.IncomingMessage, cmd parsedCmd, isAdmin bool) string {
	isGroup := msg.ChatType == "group"

	if cmd.name == "/auth" {
		return b.handleAuthorization(ctx, msg, cmd.arg, isAdmin)
	}
	if cmd.name == "/member" {
		return b.bindMember(msg, cmd.arg, isAdmin)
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
			msg.UserID, msg.ChatID, msg.ChatType, role, info.source, view, msg.BotName) + b.contactNotice(cfg)
	}
	// /doc may download media over HTTP; handle it before acquiring room.mu.
	if cmd.name == "/doc" {
		return b.handleDocCommand(ctx, msg, cmd.arg, isAdmin)
	}
	if cmd.name == "/reload" {
		if !isAdmin {
			return "🔒 该指令仅管理员可用。"
		}
		if msg.FromVoice || msg.HasQuote {
			return "⚠️ 为避免误操作，管理指令请直接发送文字，不要使用语音或引用消息。"
		}
		summary, err := b.ReloadConfig()
		if err != nil {
			return "❌ 热重载配置失败：" + err.Error()
		}
		return summary
	}

	if isAdminOnlyCommand(cmd.name) && !isAdmin {
		return "🔒 该指令仅管理员可用。"
	}

	// Reject state-changing commands coming from voice transcription, quotes (except /pin),
	// or media attachments (except /doc and /pin).
	if isStateChangingCommand(cmd) && (msg.FromVoice || (msg.HasQuote && cmd.name != "/pin") || (msg.HasMedia() && cmd.name != "/doc" && cmd.name != "/pin")) {
		return "⚠️ 为避免误操作，管理指令请直接发送文字，不要使用语音、引用或附件消息（`/pin` 与 `/doc` 除外）。"
	}

	// Commands that do not mutate per-room group config transactions must never
	// queue behind room.mu (especially /stop, /help, /status, /pair).
	switch cmd.name {
	case "/pair":
		if isGroup {
			return "请在私聊中发送 `/pair <配对码>` 完成管理员绑定。"
		}
		return b.handlePairCommand(msg.UserID, cmd.arg)

	case "/help":
		return b.formatHelp(isAdmin, isGroup)

	case "/stop":
		return b.handleStopCommand(msg, cmd.arg, isAdmin)

	case "/status":
		if isGroup && !isAdmin {
			g, _ := b.store.GetGroup(msg.ChatID)
			if g == nil {
				return "本群尚未初始化，请联系管理员执行 `/init`。"
			}
			if !g.Enabled || !b.allowGroupMember(g, msg.UserID) {
				return "🔒 当前群未对你开放访问权限，请联系管理员。"
			}
		}
		return b.handleStatusCommand(msg, isAdmin)

	case "/faq":
		if isGroup && !isAdmin {
			g, _ := b.store.GetGroup(msg.ChatID)
			if g == nil || !g.Enabled || !b.allowGroupMember(g, msg.UserID) {
				return "🔒 当前群未对你开放访问权限，请联系管理员。"
			}
		}
		if strings.EqualFold(strings.TrimSpace(cmd.arg), "clear") {
			room := b.room(msg.ChatID)
			room.mu.Lock()
			defer room.mu.Unlock()
			return b.handleFAQCommand(msg, cmd.arg, isAdmin)
		}
		return b.handleFAQCommand(msg, cmd.arg, isAdmin)

	case "/reset":
		room := b.room(msg.ChatID)
		room.mu.Lock()
		defer room.mu.Unlock()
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
	case "/init":
		return b.handleInitCommand(ctx, msg, cmd.arg)
	case "/sync":
		return b.handleSyncCommand(ctx, msg)
	}

	room := b.room(msg.ChatID)
	room.mu.Lock()
	defer room.mu.Unlock()

	switch cmd.name {
	case "/on":
		return b.handleToggleCommand(msg, true)
	case "/off":
		return b.handleToggleCommand(msg, false)
	case "/revoke":
		return b.handleRevokeCommand(msg, cmd.arg)
	case "/context":
		return b.handleContextCommand(msg, cmd.arg)
	case "/pin":
		return b.handlePinCommand(msg, cmd.arg)
	case "/agent":
		return b.handleAgentCommand(msg, cmd.arg)
	case "/role":
		return b.handleRoleCommand(msg, cmd.arg)
	case "/env":
		return b.handleEnvCommand(msg, cmd.arg)
	case "/dir":
		return b.handleDirCommand(msg, cmd.arg)
	case "/allow":
		return b.handleAccessListCommand(msg, cmd.arg, true)
	case "/deny":
		return b.handleAccessListCommand(msg, cmd.arg, false)
	default:
		return "未知指令，发送 `/help` 查看可用指令。"
	}
}

func (b *Bot) formatHelp(isAdmin, isGroup bool) string {
	var out strings.Builder
	if isGroup {
		out.WriteString("**WeCom Agent Dock · 群聊使用指南**\n")
		out.WriteString("直接 `@我 + 问题` 即可（支持图文、语音、文件与引用消息），每人每群独立会话、互不干扰。\n\n")
	} else {
		out.WriteString("**WeCom Agent Dock · 私聊使用指南**\n直接发送文字、截图或文件即可开始协作与排查。\n\n")
	}

	out.WriteString("**日常排查**\n")
	out.WriteString("- `新问题 <问题>`（或 `换话题` / `重来` / `/reset`）：开启全新上下文\n")
	out.WriteString("- `取消`（`停` / `/stop`）：中止本人当前任务 | `/last` 重发上次答案 | `继续`（`/continue`）续接\n")
	out.WriteString("- `状态`（`背景` / `/status`）| `看faq`（`/faq`）| `/doc` 查看归档文档 | `/whoami` 查看身份\n")

	if isAdmin {
		out.WriteString("\n**管理员 · 群初始化与代码**\n")
		out.WriteString("- `/init 模板`：获取可复制的多行结构化初始化卡片\n")
		out.WriteString("- `/init [仓库] [分支] [环境说明]`：快捷初始化并开启群（带分支自动建独立 worktree）\n")
		out.WriteString("- `/project scan` · `/project search 关键词` · `/项目 添加 <仓库> <分支>` · `列表` · `同步` | `同步代码`（`/sync`）| `/dir <仓库|reset>`\n")

		out.WriteString("\n**管理员 · 上下文、引擎与管控**\n")
		out.WriteString("- `/context [set|append|clear] <内容>` | `/pin [结论]` 沉淀 FAQ | `存文档`（`/doc`）归档文档\n")
		out.WriteString("- `切claude` / `切codex` / `/agent <引擎> [模型]` | `研发/产品/测试视角`（`/role`）| `/env <环境|clear>`\n")
		out.WriteString("- `开启` / `关闭`（`/on` / `/off`）| `/allow <userid|all>` / `/deny <userid>` | `/reload` 热重载 | `/stats [天数]`\n")
		out.WriteString("- `/reset [@人|all]` / `/stop [all]`：按人或全群清理会话与任务\n")

		out.WriteString("\n**管理员 · 高权接管与技能委派（仅文字直发）**\n")
		out.WriteString("- `/exec <指令>`（`/执行`）：单次群内原生高权执行（需配置开启 `admin_group_takeover`）\n")
		out.WriteString("- `/takeover [分钟|status|off]`（`/接管`）：限时群内接管，到期自动回收\n")
		out.WriteString("- `/grant <技能> [30m|2h|1d|on] [@user]`（`/授权技能`）| `/revoke <技能|all> [@user]`（`/撤销技能`）| `/grants`（`/技能授权`）\n")
		if !isGroup {
			out.WriteString("\n**私聊专属运维**\n")
			out.WriteString("- `/member <userid> dev|qa|pm|member|clear`：设置成员后备角色\n")
			out.WriteString("- `/auth` / `/auth contact`：在本机弹出企微 CLI 授权二维码\n")
		}
	}
	return strings.TrimSpace(out.String())
}

func (b *Bot) handlePairCommand(userID, code string) string {
	code = strings.TrimSpace(code)
	if code == "" {
		return "用法：`/pair <6位配对码>`"
	}
	var rotatedCode string
	reply := func() string {
		b.adminMu.Lock()
		defer b.adminMu.Unlock()
		if b.pairCode == "" {
			return "当前未启用配对模式（已有管理员配置）。"
		}
		now := b.now()
		if !b.pairExpiresAt.IsZero() && now.After(b.pairExpiresAt) {
			b.pairCode = ""
			b.pairExpiresAt = time.Time{}
			b.pairFailures = 0
			slog.Warn("admin pairing code expired", "user", userID)
			return "⏰ 配对码已过期（有效期 15 分钟），请重启机器人获取新配对码，或在 config.yaml 的 admins 中配置管理员。"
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
		b.announceRotatedPairCode(rotatedCode)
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
		return "✅ 已开启本群成员提问权限。成员现在可直接 `@我` 提问。"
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
		if cur == "" {
			return "当前群尚未设置 `CONTEXT.md`，发送 `/context <背景内容>` 添加。"
		}
		return "**当前群 CONTEXT.md**\n\n" + cur
	}

	sub, rest := splitFirstToken(arg)
	var content string
	switch strings.ToLower(sub) {
	case "set":
		if rest == "" {
			return "用法：/context set <完整背景内容>"
		}
		content = rest
	case "clear":
	default:
		addition := arg
		if strings.EqualFold(sub, "append") {
			if rest == "" {
				return "用法：/context append <要追加的背景内容>"
			}
			addition = rest
		}
		content = strings.TrimSpace(b.ws.ReadContext(msg.ChatID) + "\n\n" + addition)
	}
	err = b.ws.CommitContext(msg.ChatID, content, func(hash string) error {
		g.ContextHash = hash
		return b.store.UpsertGroup(g)
	})
	if err != nil {
		return "保存群背景失败：" + err.Error()
	}
	return "✅ 本群 `CONTEXT.md` 已更新，下一轮提问自动生效。"
}

func (b *Bot) handlePinCommand(msg *wecom.IncomingMessage, arg string) string {
	g, err := b.ensureGroupRecord(msg.ChatID, msg.BotName)
	if err != nil {
		return "操作失败：" + err.Error()
	}
	var question, conclusion string
	if strings.TrimSpace(msg.QuoteText) != "" {
		conclusion = stripReplyDecorations(msg.QuoteText)
		if strings.TrimSpace(arg) != "" {
			question = strings.TrimSpace(arg)
		}
	} else if strings.TrimSpace(arg) != "" {
		conclusion = strings.TrimSpace(arg)
	} else {
		latest, err := b.store.LatestReplyInChat(msg.ChatID)
		if err != nil || latest == nil || strings.TrimSpace(latest.Answer) == "" {
			return "未找到可沉淀的回复。请**引用一条机器人答案**发送 `/pin`，或直接发 `/pin <结论摘要>`。"
		}
		question = latest.Question
		conclusion = latest.Answer
	}

	hash, err := b.ws.AppendFAQ(msg.ChatID, question, conclusion, msg.UserID)
	if err != nil {
		return "写入 FAQ.md 失败：" + err.Error()
	}
	g.ContextHash = hash
	if err := b.store.UpsertGroup(g); err != nil {
		return "保存群配置失败：" + err.Error()
	}
	return "✅ 已将该排查结论沉淀至本群 `FAQ.md`，全群后续排查将自动复用。"
}

func (b *Bot) handleFAQCommand(msg *wecom.IncomingMessage, arg string, isAdmin bool) string {
	if strings.EqualFold(strings.TrimSpace(arg), "clear") {
		if !isAdmin {
			return "🔒 仅管理员可清空 FAQ。"
		}
		hash, err := b.ws.ClearFAQ(msg.ChatID)
		if err != nil {
			return "清空 FAQ 失败：" + err.Error()
		}
		if g, _ := b.store.GetGroup(msg.ChatID); g != nil {
			g.ContextHash = hash
			if err := b.store.UpsertGroup(g); err != nil {
				return "保存群配置失败：" + err.Error()
			}
		}
		return "✅ 本群 `FAQ.md` 已清空。"
	}
	faq := b.ws.ReadFAQ(msg.ChatID)
	if faq == "" {
		return "当前群尚未沉淀 FAQ，管理员可引用机器人回复发送 `/pin`。"
	}
	return faq
}

func (b *Bot) handleAgentCommand(msg *wecom.IncomingMessage, arg string) string {
	g, err := b.ensureGroupRecord(msg.ChatID, msg.BotName)
	if err != nil {
		return "读取群配置失败：" + err.Error()
	}
	arg = strings.TrimSpace(arg)
	if arg == "" {
		eff := b.effectiveAgent(g, msg.BotName)
		model := g.Model
		if model == "" {
			model = "（引擎默认）"
		}
		return fmt.Sprintf("🤖 当前 AI 引擎：`%s` | 模型：%s\n切换方式：`/agent <codex|claude|opencode> [model]`", eff, model)
	}
	fields := strings.Fields(arg)
	target := config.NormalizeAgent(fields[0])
	if target == "" {
		return "不支持的引擎。可选：`codex`、`claude`、`opencode`。"
	}
	if _, err := b.engine.Get(target); err != nil {
		return err.Error()
	}
	g.Agent = target
	if len(fields) >= 2 {
		if strings.EqualFold(fields[1], "default") || fields[1] == "默认" {
			g.Model = ""
		} else {
			g.Model = fields[1]
		}
	} else {
		g.Model = ""
	}
	g.Epoch++
	if err := b.store.UpsertGroup(g); err != nil {
		return "保存引擎设置失败：" + err.Error()
	}
	b.cancelRoom(g.ChatID)
	modelLabel := g.Model
	if modelLabel == "" {
		modelLabel = "默认模型"
	}
	return fmt.Sprintf("✅ 本群已切换为 `%s`（%s），下一轮提问生效（各引擎会话独立保存）。", g.Agent, modelLabel)
}

func (b *Bot) handleRoleCommand(msg *wecom.IncomingMessage, arg string) string {
	g, err := b.ensureGroupRecord(msg.ChatID, msg.BotName)
	if err != nil {
		return "读取群配置失败：" + err.Error()
	}
	if strings.TrimSpace(arg) == "" {
		return fmt.Sprintf("🎭 当前群回复角色：`%s`（可选：`dev` 研发 / `pm` 产品 / `qa` 测试）", g.Role)
	}
	role := config.NormalizeRole(arg)
	if role == "" {
		return "无效角色。可选：`dev`（研发）、`pm`（产品/业务）、`qa`（测试）。"
	}
	g.Role = role
	if err := b.store.UpsertGroup(g); err != nil {
		return "保存角色失败：" + err.Error()
	}
	return fmt.Sprintf("✅ 本群已切换为 `%s` 视角，下一轮提问生效。", role)
}

func (b *Bot) handleEnvCommand(msg *wecom.IncomingMessage, arg string) string {
	g, err := b.ensureGroupRecord(msg.ChatID, msg.BotName)
	if err != nil {
		return "读取群配置失败：" + err.Error()
	}
	arg = strings.TrimSpace(arg)
	if arg == "" {
		if g.DefaultEnv == "" {
			return "🌐 当前群未设置默认测试环境（按提问关键词或 CONTEXT.md 自动匹配）。\n设置方式：`/env <环境名>`，清空发 `/env clear`。"
		}
		return fmt.Sprintf("🌐 当前群默认测试环境：`%s`（提问未写环境时将按配置挂载对应的只读 MCP）。\n切换发 `/env <环境名>`，清空发 `/env clear`。", strings.ToUpper(g.DefaultEnv))
	}
	low := strings.ToLower(arg)
	if low == "clear" || low == "reset" || low == "none" || low == "清除" || low == "重置" || low == "取消" {
		g.DefaultEnv = ""
		if err := b.store.UpsertGroup(g); err != nil {
			return "清空默认环境失败：" + err.Error()
		}
		return "✅ 已清空本群默认环境，恢复按提问关键词自动匹配。"
	}
	norm := environmentKey(b.config(), arg)
	if norm == "" {
		return "无效环境。请填写 read_only_mcp.scopes 中的环境名、别名或 SIT 编号。清空发 `/env clear`。"
	}
	g.DefaultEnv = norm
	if err := b.store.UpsertGroup(g); err != nil {
		return "保存默认环境失败：" + err.Error()
	}
	return fmt.Sprintf("✅ 本群默认环境已设为 `%s`（未指定环境时按配置挂载对应的只读 MCP，下轮提问生效）。", strings.ToUpper(norm))
}

func (b *Bot) handleDirCommand(msg *wecom.IncomingMessage, arg string) string {
	g, err := b.ensureGroupRecord(msg.ChatID, msg.BotName)
	if err != nil {
		return "读取群配置失败：" + err.Error()
	}
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return fmt.Sprintf("📁 当前工作目录：`%s`", b.resolveGroupWorkDir(g))
	}
	if strings.EqualFold(arg, "reset") || arg == "重置" || arg == "默认" {
		g.RepoAlias = ""
		g.RepoOriginPath = ""
		g.Branch = ""
		g.WorktreePath = ""
		g.RelatedDirs = nil
		g.Projects = nil
		if err := b.replaceWorkspace(g); err != nil {
			return "保存目录失败：" + err.Error()
		}
		return fmt.Sprintf("✅ 已重置工作目录，恢复默认按需查找 `%s`。", b.resolveGroupWorkDir(g))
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
		return fmt.Sprintf("❌ 未找到目录或仓库别名 `%s`。", tok)
	}
	if len(dirs) == 0 {
		return "请提供至少一个有效仓库别名或本地路径。"
	}
	g.RepoAlias = firstAlias
	g.RepoOriginPath = dirs[0]
	g.Branch = ""
	g.WorktreePath = ""
	g.RelatedDirs = dirs[1:]
	g.Projects = nil
	if err := b.replaceWorkspace(g); err != nil {
		return "保存目录失败：" + err.Error()
	}
	return fmt.Sprintf("✅ 已绑定工作目录：`%s`（关联目录 %d 个），下次提问开启新会话。", dirs[0], len(g.RelatedDirs))
}

func (b *Bot) handleAccessListCommand(msg *wecom.IncomingMessage, arg string, allow bool) string {
	g, err := b.ensureGroupRecord(msg.ChatID, msg.BotName)
	if err != nil {
		return "读取群配置失败：" + err.Error()
	}
	target := strings.TrimPrefix(strings.TrimSpace(arg), "@")
	if target == "" {
		if allow {
			return "用法：`/allow <userid>`（添加白名单成员）或 `/allow all`（清空用户白名单，对全群开放）"
		}
		return "用法：`/deny <userid>`（禁止某成员在本群提问）"
	}
	if allow && strings.EqualFold(target, "all") {
		g.Allowlist = false
		g.AllowedUsers = nil
		g.BlockedUsers = nil
		if err := b.saveAccess(g); err != nil {
			return "保存授权失败：" + err.Error()
		}
		return "✅ 已放开本群全部成员权限（清空用户白/黑名单）。"
	}
	if allow {
		g.Allowlist = true
		g.BlockedUsers = removeString(g.BlockedUsers, target)
		if !slices.Contains(g.AllowedUsers, target) {
			g.AllowedUsers = append(g.AllowedUsers, target)
		}
		if err := b.saveAccess(g); err != nil {
			return "保存授权失败：" + err.Error()
		}
		return fmt.Sprintf("✅ 已将 `%s` 加入本群允许名单（当前白名单共 %d 人；发 `/allow all` 可恢复全群开放）。", target, len(g.AllowedUsers))
	}
	g.AllowedUsers = removeString(g.AllowedUsers, target)
	if !slices.Contains(g.BlockedUsers, target) {
		g.BlockedUsers = append(g.BlockedUsers, target)
	}
	if err := b.saveAccess(g); err != nil {
		return "保存授权失败：" + err.Error()
	}
	return fmt.Sprintf("🔒 已禁止 `%s` 在本群使用机器人。", target)
}

func (b *Bot) handleResetCommand(msg *wecom.IncomingMessage, arg string, isAdmin bool) string {
	target := strings.TrimPrefix(strings.TrimSpace(arg), "@")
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
	if strings.EqualFold(target, "all") {
		b.sched.CancelChat(msg.ChatID)
		b.engine.EvictChat(msg.ChatID)
		n, err := b.store.DeleteChatSessions(msg.ChatID)
		if err != nil {
			return "重置失败：" + err.Error()
		}
		return fmt.Sprintf("✅ 已清空本群全部会话（共 %d 条）。", n)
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
	target := strings.TrimPrefix(strings.TrimSpace(arg), "@")
	room := b.room(msg.ChatID)
	if target == "" {
		n := b.sched.CancelUser(msg.ChatID, msg.UserID) + room.cancelSync(msg.UserID)
		b.engine.EvictUser(msg.ChatID, msg.UserID)
		if n == 0 {
			return "你当前没有正在执行或排队的任务。"
		}
		return fmt.Sprintf("⏹️ 已强杀你的 %d 个排查任务并释放并发槽位。", n)
	}
	if !isAdmin {
		return "🔒 普通成员仅可停止自己的任务，请直接发送 `/stop`。"
	}
	if strings.EqualFold(target, "all") {
		n := b.sched.CancelChat(msg.ChatID) + room.cancelSync("")
		b.engine.EvictChat(msg.ChatID)
		return fmt.Sprintf("⏹️ 已停止本群全部 %d 个在途/排队任务。", n)
	}
	n := b.sched.CancelUser(msg.ChatID, target) + room.cancelSync(target)
	b.engine.EvictUser(msg.ChatID, target)
	return fmt.Sprintf("⏹️ 已停止 `%s` 的 %d 个任务。", target, n)
}

func (b *Bot) handleStatusCommand(msg *wecom.IncomingMessage, isAdmin bool) string {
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
	} else {
		out.WriteString("💬 **私聊状态**：正常\n")
	}

	effAgent := b.effectiveAgent(g, msg.BotName)
	role := cfg.DefaultRole
	model := "默认"
	if g != nil {
		if g.Role != "" {
			role = g.Role
		}
		if g.Model != "" {
			model = g.Model
		}
	}
	if model == "默认" {
		switch effAgent {
		case "claude":
			if cfg.Agents.Claude.Model != "" {
				model = cfg.Agents.Claude.Model
			}
			if cfg.Agents.Claude.Effort != "" {
				model += " · " + cfg.Agents.Claude.Effort
			}
		case "codex":
			if cfg.Agents.Codex.Model != "" {
				model = cfg.Agents.Codex.Model
			}
			if cfg.Agents.Codex.Effort != "" {
				model += " · " + cfg.Agents.Codex.Effort
			}
		case "opencode":
			if cfg.Agents.OpenCode.Model != "" {
				model = cfg.Agents.OpenCode.Model
			}
			if cfg.Agents.OpenCode.AgentName != "" {
				model += " · " + cfg.Agents.OpenCode.AgentName
			}
		}
	}
	out.WriteString(fmt.Sprintf("- AI 引擎：`%s`（模型：%s）| 视角：`%s`\n", effAgent, model, role))
	if g != nil && g.DefaultEnv != "" {
		out.WriteString(fmt.Sprintf("- 默认环境：`%s`\n", strings.ToUpper(g.DefaultEnv)))
	}
	if isAdmin || msg.ChatType != "group" {
		modeLabel := "严格只读隔离"
		if cfg.IsTrustedGroupMode() {
			modeLabel = "公司内部可信（放开日志/Disconf/只读SQL）"
		}
		out.WriteString(fmt.Sprintf("- 群安全模式：%s\n", modeLabel))
		out.WriteString(fmt.Sprintf("- 工作目录：`%s`\n", b.resolveGroupWorkDir(g)))
	} else if g != nil && g.RepoAlias != "" {
		out.WriteString(fmt.Sprintf("- 绑定项目：`%s`\n", g.RepoAlias))
	}
	if isAdmin && msg.ChatType != "group" {
		out.WriteString(fmt.Sprintf("- 私聊权限模式：%s\n", formatAdminDMPermissionMode(cfg, effAgent)))
	}
	if isAdmin && msg.ChatType == "group" {
		if rem, exp, active := b.takeoverRemaining(msg.ChatID, msg.UserID); active {
			out.WriteString(fmt.Sprintf("- 管理员接管：🛡️ 生效中（剩余 %s，%s 到期；发 `/takeover off` 退出）\n",
				formatRemainingDuration(rem), exp.Format("15:04:05")))
		} else if cfg.AdminGroupTakeover {
			out.WriteString("- 管理员接管：已开启待命（可用 `/exec <指令>` 或 `/takeover [分钟]`）\n")
		} else {
			out.WriteString("- 管理员接管：未开启（`admin_group_takeover: false`）\n")
		}
	}
	if g != nil {
		for _, p := range g.Projects {
			fmt.Fprintf(&out, "- 关联分支：%s @ %s\n", p.Alias, p.Branch)
		}
	}
	if g != nil && g.Branch != "" {
		syncStr := "尚未同步"
		if g.LastSyncAt > 0 {
			syncStr = time.Unix(g.LastSyncAt, 0).Format("01-02 15:04:05")
		}
		out.WriteString(fmt.Sprintf("- 绑定分支：`%s` | 最近同步：%s\n", g.Branch, syncStr))
	}
	docs, _ := b.ws.ListDocs(msg.ChatID)
	faqCount := countFAQEntries(b.ws.ReadFAQ(msg.ChatID))
	out.WriteString(fmt.Sprintf("- 群资料库：归档文档 %d 份（`/doc`）| FAQ %d 条（`/faq`）\n", len(docs), faqCount))
	if msg.ChatType == "group" {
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

	if isAdmin && g != nil && (g.Allowlist || len(g.AllowedUsers) > 0 || len(g.BlockedUsers) > 0) {
		out.WriteString(fmt.Sprintf("- 用户管控：白名单 %v | 黑名单 %v\n", g.AllowedUsers, g.BlockedUsers))
	}

	if ctxText := b.ws.ReadContext(msg.ChatID); ctxText != "" {
		preview := ctxText
		if r := []rune(preview); len(r) > 600 {
			preview = string(r[:600]) + "\n…（已截断，完整内容请发 `/context show`）"
		}
		out.WriteString("\n**群背景摘要**\n" + preview)
	}
	return out.String()
}

func countFAQEntries(faqMD string) int {
	count := 0
	for _, line := range strings.Split(strings.ReplaceAll(faqMD, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "## ") {
			count++
		}
	}
	return count
}

func formatAdminDMPermissionMode(cfg *config.Config, effAgent string) string {
	switch effAgent {
	case "claude":
		pm := strings.TrimSpace(cfg.Agents.Claude.PermissionMode)
		if pm == "" {
			pm = "dontAsk"
		}
		mcpMode := "本机原生 MCP"
		if cfg.Agents.Claude.AdminInjectReadOnlyMCP {
			mcpMode = "本机原生 + 附加 read_only_mcp"
		}
		if strings.EqualFold(pm, "dontAsk") || strings.EqualFold(pm, "plan") {
			return fmt.Sprintf("`%s`（保守模式；如需私聊直接写文件/执行命令可配 `bypassPermissions` 或 `auto`）· %s", pm, mcpMode)
		}
		return fmt.Sprintf("`%s`（原生全权）· %s", pm, mcpMode)
	case "codex":
		sb := strings.TrimSpace(cfg.Agents.Codex.SandboxMode)
		if sb == "" {
			sb = "read-only"
		}
		if strings.EqualFold(sb, "read-only") {
			return fmt.Sprintf("`%s`（保守只读；如需私聊修改代码可配 `workspace-write` / `yolo` / `danger-full-access`）· 本机原生 MCP", sb)
		}
		return fmt.Sprintf("`%s`（可写）· 本机原生 MCP", sb)
	case "opencode":
		return "本机原生配置"
	default:
		return "原生默认"
	}
}

func (b *Bot) handleStatsCommand(arg string) string {
	days := 7
	if n, err := strconv.Atoi(strings.TrimSpace(arg)); err == nil && n > 0 && n <= 365 {
		days = n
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
			"- Token 消耗：输入 %d / 输出 %d\n"+
			"- 活跃范围：%d 个群 / %d 位成员\n"+
			"- 质量反馈：👍 %d / 👎 %d",
		days, st.TotalRequests, st.SuccessCount, st.ErrorCount, st.TimeoutCount, rate,
		float64(st.AvgDurationMS)/1000.0, float64(st.P50DurationMS)/1000.0, float64(st.P95DurationMS)/1000.0,
		st.InputTokens, st.OutputTokens,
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
			return "🔒 当前群未对你开放访问权限，请联系管理员。"
		}
	}

	// 1. Archive uploaded or quoted attachment(s) into groups/<chat>/docs/
	if msg.HasMedia() {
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
		if subLow == "save" || subLow == "add" || subLow == "存" || subLow == "保存" {
			customName = rest
		}
		room := b.room(msg.ChatID)
		room.mu.Lock()
		defer room.mu.Unlock()
		g, err := b.ensureGroupRecord(msg.ChatID, msg.BotName)
		if err != nil {
			return "操作失败：" + err.Error()
		}
		saved, err := b.ws.SaveDocs(msg.ChatID, customName, msg.Images, msg.Files)
		if err != nil {
			return "❌ 归档失败：" + err.Error()
		}
		g.ContextHash = b.ws.ContextHash(msg.ChatID)
		_ = b.store.UpsertGroup(g)
		return fmt.Sprintf("✅ 已归档至本群文档库（`docs/`）：%s\n全群后续提问将按需自动参考。", strings.Join(saved, "、"))
	}

	// 2. Delete a document (admin only)
	if subLow == "del" || subLow == "rm" || subLow == "delete" || sub == "删除" {
		if !isAdmin {
			return "🔒 仅管理员可删除群文档。"
		}
		if msg.FromVoice || msg.HasQuote {
			return "⚠️ 删除文档请直接发送文字指令：`/doc 删除 <文件名>`。"
		}
		if rest == "" {
			return "用法：`/doc 删除 <文件名>`"
		}
		room := b.room(msg.ChatID)
		room.mu.Lock()
		defer room.mu.Unlock()
		if err := b.ws.DeleteDoc(msg.ChatID, rest); err != nil {
			return "❌ 删除失败：" + err.Error()
		}
		if g, _ := b.store.GetGroup(msg.ChatID); g != nil {
			g.ContextHash = b.ws.ContextHash(msg.ChatID)
			_ = b.store.UpsertGroup(g)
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
				return "当前群文档库（`docs/`）为空。发送文件或**引用群里发过的文件**并回复 `存文档`（或 `/doc`）即可长期归档。"
			}
			return "当前群尚未归档需求或接口文档。"
		}
		var out strings.Builder
		out.WriteString(fmt.Sprintf("📚 **本群已归档文档（共 %d 份）**\n", len(docs)))
		for _, d := range docs {
			fmt.Fprintf(&out, "- `%s`（%s · %s）\n", d.Name, formatByteSize(d.Size), d.ModTime.Format("01-02 15:04"))
		}
		if isAdmin {
			out.WriteString("\n管理员可引用文件回复 `存文档` 新增，或发 `/doc 删除 <文件名>` 清理。")
		}
		return strings.TrimSpace(out.String())
	}

	if isAdmin {
		return "未检测到文件附件。请带文件发送 `/doc`，或**引用群内文件消息**回复 `存文档`；查看列表发 `/doc`，删除发 `/doc 删除 <文件名>`。"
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
