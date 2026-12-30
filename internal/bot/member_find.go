package bot

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

// Keep directory text out of mentions, links, executable command examples
// and multi-line Markdown. A keyword is one JSON string, never shell input.
var directoryName = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{M}\p{N} ._·'（）()-]{0,63}$`)

func (b *Bot) findMembers(parent context.Context, msg *wecom.IncomingMessage, keyword string) string {
	if !directoryName.MatchString(keyword) {
		return "用法 /member find <姓名或关键词>，请输入 1 至 64 个字符的单行关键词。"
	}
	cfg := b.config()
	if cfg.Access.WeComCLI == "" {
		return "未配置 access.wecom_cli（可在本机管理中心选 8 或 configure 第 10 项启用），无法查询通讯录。" + memberIDHint
	}
	if !b.positions.probes.TryRLock() {
		return "正在检查或授权通讯录，请稍后重试。"
	}
	defer b.positions.probes.RUnlock()
	search := b.positions.search
	if search == nil {
		search = searchDirectory
	}
	ctx, cancel := context.WithTimeout(parent, 4*time.Second)
	defer cancel()
	raw, err := search(ctx, cfg.Access.WeComCLI, keyword)
	if ctx.Err() != nil {
		return "通讯录查询已超时或取消，请稍后重试。"
	}
	if b.config() != cfg || !b.IsAdmin(msg.UserID) || !b.allowBotUser(msg.BotName, msg.UserID) {
		return "配置或管理员权限已变更，未展示查询结果。"
	}
	var grant *wecom.CLIAuthorization
	if errors.As(err, &grant) {
		if grant.Valid() {
			b.noteSearchGrant(cfg, msg.BotName, grant.ExpiresAt())
		}
		return "企微通讯录需要授权。请在私聊发送 /auth contact，完成本机扫码后再查询。"
	}
	users, parseErr := directoryUsers(raw)
	if err != nil || parseErr != nil || users == nil {
		return "通讯录查询失败，请检查本机企微 CLI 登录和网络。可在私聊发送 /auth contact 检查权限。"
	}
	b.noteSearchGrant(cfg, msg.BotName, time.Time{})
	if len(users) == 0 {
		return "未查到匹配成员，请换一个关键词。" + memberIDHint
	}
	if len(users) > 5 {
		return "候选超过 5 人，请用更完整的姓名或关键词重新查询。"
	}
	// Never insert a partially redacted ID into an authorization command or
	// grant access based on a name, even when the CLI returns just one match.
	original := cfg.Access.ShowOriginal("admin", false, cfg.GroupAllowsOriginal())
	filter := b.credentialFilter.snapshot()
	var result strings.Builder
	seen := make(map[string]bool)
	hidden := 0
	result.WriteString("通讯录候选（姓名 · UserID）\n")
	for _, user := range users {
		name, id := strings.TrimSpace(user.Name), user.UserID
		key := strings.ToLower(id)
		if !directoryName.MatchString(name) || !memberIDPattern.MatchString(id) || seen[key] {
			return "无法可靠识别候选成员，未展示结果。" + memberIDHint
		}
		seen[key] = true
		// Credentials invalidate the entire response even for admins with raw
		// access. Only business redaction may hide an individual candidate.
		if filter.text(name, true) != name || filter.text(id, true) != id {
			return "候选信息需脱敏，无法展示完整身份。" + memberIDHint
		}
		if !original && (wecom.MaskBusiness(name) != name || wecom.MaskBusiness(id) != id) {
			hidden++
			continue
		}
		fmt.Fprintf(&result, "- `%s` · `%s`\n", name, id)
	}
	if hidden == len(users) {
		return fmt.Sprintf("当前权限下已隐藏全部 %d 位候选，无法展示完整身份。", hidden) + memberIDHint
	}
	if hidden > 0 {
		fmt.Fprintf(&result, "另有 %d 位候选因脱敏已隐藏，可见结果不能视为唯一匹配。\n仅查询，未授权。%s", hidden, memberIDHint)
		return result.String()
	}
	result.WriteString("仅查询，未授权。请先与本人核对 UserID，再单独发送管理命令。")
	return result.String()
}
