package bot

import (
	"context"
	"fmt"
	"strings"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

const memberReadChanged = "配置或管理员权限已变更，未展示查询结果。"

// Called only after bindMember has verified a direct, private text command.
// Listing local assignments must never trigger a bulk directory lookup.
func (b *Bot) memberRoles(ctx context.Context, msg *wecom.IncomingMessage, page string) string {
	cfg := b.config()
	roles, err := b.store.ListMemberRoles()
	if err != nil {
		return "读取本地后备角色失败。"
	}
	const size = 10
	start, end, ok := overviewPage(page, len(roles), size)
	if !ok {
		return "用法 /member list [页码]，页码从 1 开始。账号名为 list 时请用 id:list。"
	}
	raw := cfg.Access.ShowOriginal("admin", false, cfg.GroupAllowsOriginal())
	filter := b.credentialFilter.snapshot()
	var out strings.Builder
	fmt.Fprintf(&out, "**本地后备角色**（共 %d 人）", len(roles))
	hidden := 0
	for _, entry := range roles[start:end] {
		// A masked ID would look like a valid target for a later role edit.
		if !memberIDPattern.MatchString(entry.UserID) || !config.ValidMemberRole(entry.Role) || filter.text(entry.UserID, raw) != entry.UserID {
			hidden++
			continue
		}
		fmt.Fprintf(&out, "\n- `%s` · %s", entry.UserID, entry.Role)
	}
	if hidden > 0 {
		fmt.Fprintf(&out, "\n本页已隐藏 %d 条需要脱敏或无法确认的记录。", hidden)
	}
	if end < len(roles) {
		fmt.Fprintf(&out, "\n下一页 /member list %d", end/size+1)
	}
	out.WriteString("\n后备角色不授予提问或管理权限。用 /member <userid> 查询当前生效的角色和来源。")
	if ctx.Err() != nil || b.config() != cfg || !b.IsAdmin(msg.UserID) || !b.allowBotUser(msg.BotName, msg.UserID) {
		return memberReadChanged
	}
	return out.String()
}

func (b *Bot) memberRole(ctx context.Context, msg *wecom.IncomingMessage, id string) string {
	cfg := b.config()
	if b.replyText(id, true) != id {
		return "请核对 UserID，不要发送密钥。"
	}
	// Resolve exactly as /whoami does; never display directory attributes,
	// search terms or the result of a lookup made under revoked authority.
	info := b.member(ctx, cfg, &wecom.IncomingMessage{UserID: id, ChatType: "single"}, b.IsAdmin(id))
	fallback, err := b.store.GetKV(memberKey(id))
	if err != nil || fallback != "" && !config.ValidMemberRole(fallback) {
		return "无法读取该成员的后备角色，请在本机检查配置。"
	}
	if fallback == "" {
		fallback = "未设置"
	}
	if ctx.Err() != nil || b.config() != cfg || !b.IsAdmin(msg.UserID) || !b.allowBotUser(msg.BotName, msg.UserID) {
		return memberReadChanged
	}
	return fmt.Sprintf("当前生效角色：%s（%s）\n本地后备角色：%s\n角色不代表提问权限，也不验证该账号是否存在。", info.role, info.source, fallback) + b.contactNotice(cfg)
}
