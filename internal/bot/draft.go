package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

type commandAuditKey struct{}

type commandAuditSink struct {
	mu  sync.Mutex
	log *store.AuditLog
}

func withCommandAudit(ctx context.Context, a *store.AuditLog) context.Context {
	if a == nil {
		return ctx
	}
	return context.WithValue(ctx, commandAuditKey{}, &commandAuditSink{log: a})
}

func (b *Bot) recordCommandDraftAudit(ctx context.Context, agentName, fallbackModel, effort string, dur time.Duration, res *agent.TurnResult) {
	sink, _ := ctx.Value(commandAuditKey{}).(*commandAuditSink)
	if sink == nil || sink.log == nil {
		return
	}
	model := fallbackModel
	if res != nil && strings.TrimSpace(res.Model) != "" {
		model = res.Model
	}
	model = b.replyText(strings.TrimSpace(model), false)
	var ms int64
	if dur > 0 {
		ms = max(1, dur.Milliseconds())
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	sink.log.Agent = agentName
	if model != "" {
		sink.log.Model = model
	}
	if effort != "" {
		sink.log.Details.Effort = effort
	}
	sink.log.DurationMS += ms
	sink.log.Details.EngineMS += ms
	if res != nil {
		sink.log.InputTokens += max(0, res.Usage.InputTokens)
		sink.log.OutputTokens += max(0, res.Usage.OutputTokens)
		sink.log.Details.CachedTokens += max(0, res.Usage.CachedTokens)
	}
}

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
	if !b.engine.Capabilities(name).SupportsDraft {
		return "", fmt.Errorf("%s 不支持隔离的 AI 整理，请手动填写或用 /agent 切换引擎", b.engine.DisplayName(name))
	}
	s := groupSelection(g)
	p := agent.ResolveProfile(cfg.Agents, name, s.Model, s.Effort)
	selection := agent.Selection{Agent: name, Model: p.Model, Effort: p.Effort}
	var draftRes *agent.TurnResult
	var draftDur time.Duration
	var draftRan bool
	var failure error
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	err = b.sched.SubmitWithQueueTimeout(ctx, msg.ChatID, msg.UserID, true, 30*time.Second, func(int) { msg.Admitted() }, func(slot context.Context) {
		if !current() || slot.Err() != nil {
			return
		}
		start := time.Now()
		draftRan = true
		draftRes, failure = b.engine.DraftTurn(slot, selection, instructions, b.replyText(input, true), mergeDropEnvVars(drop, cfg.TrustedDropEnvVars))
		draftDur = time.Since(start)
		if slot.Err() != nil {
			failure = slot.Err()
		}
	})
	if draftRan {
		b.recordCommandDraftAudit(ctx, name, p.Model, p.Effort, draftDur, draftRes)
	}
	var answer string
	if draftRes != nil {
		answer = draftRes.Answer
	}
	if errors.Is(err, context.Canceled) || errors.Is(failure, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return "", fmt.Errorf("整理已停止: %w", context.Canceled)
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
