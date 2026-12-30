package bot

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

// All maintenance prompts have their own one-shot adapter call. They share
// scheduling, /stop and credential filtering with the rest of the gateway.
func (b *Bot) draftText(ctx context.Context, msg *wecom.IncomingMessage, expected *config.Config, instructions, input string) (string, error) {
	cfg, drop := b.configAndDroppedEnvVars()
	current := func() bool { return b.config() == cfg && b.IsAdmin(msg.UserID) }
	if cfg != expected || !current() || len(input) > 48<<10 {
		return "", errors.New("权限已变化或整理内容过长")
	}
	g, err := b.store.GetGroup(msg.ChatID)
	if err != nil {
		return "", errors.New("无法读取当前群配置")
	}
	name := b.effectiveAgent(g, msg.BotName)
	s := groupSelection(g)
	p := agent.ResolveProfile(cfg.Agents, name, s.Model, s.Effort)
	selection := agent.Selection{Agent: name, Model: p.Model, Effort: p.Effort}
	var answer string
	var failure error
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	err = b.sched.SubmitWithQueueTimeout(ctx, msg.ChatID, msg.UserID, true, 30*time.Second, func(int) { msg.Admitted() }, func(slot context.Context) {
		if !current() || slot.Err() != nil {
			return
		}
		answer, failure = b.engine.Draft(slot, selection, instructions, b.replyText(input, true), mergeDropEnvVars(drop, cfg.TrustedDropEnvVars))
		if slot.Err() != nil {
			failure = slot.Err()
		}
	})
	if errors.Is(err, context.Canceled) || errors.Is(failure, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return "", errors.New("整理已停止")
	}
	if err == nil && ctx.Err() == nil && failure != nil && current() {
		hint := agent.FailureHintFor(failure, s, p)
		if hint == "" {
			hint = "请检查运行账号的隔离会话登录、模型和 CLI 版本。"
		}
		return "", errors.New("AI 整理使用隔离会话，可能无法沿用本机第三方模型配置。" + strings.TrimSuffix(hint, "。"))
	}
	if err != nil || ctx.Err() != nil || failure != nil || !current() || strings.TrimSpace(answer) == "" {
		return "", errors.New("整理未完成，请检查 Agent 状态、权限或稍后重试")
	}
	return b.replyText(strings.TrimSpace(answer), true), nil
}
