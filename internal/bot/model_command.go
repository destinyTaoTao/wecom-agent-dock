package bot

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

func groupSelection(g *store.Group) agent.Selection {
	if g == nil {
		return agent.Selection{}
	}
	return agent.Selection{Agent: g.Agent, Model: g.Model, Effort: g.Effort}
}

// The command layer must never echo a CLI's diagnostic, path, or local model
// catalog into a chat. Run these offline probes outside the room lock.
func (b *Bot) checkGroupSelection(ctx context.Context, cfg *config.Config, msg *wecom.IncomingMessage, s agent.Selection) string {
	if s.Agent == "" {
		s.Agent = b.effectiveAgent(nil, msg.BotName)
	}
	if msg.ChatType != "group" {
		cfg = nil
	} else if cfg.DMPolicy != config.DefaultDMPolicy {
		// A group override cannot select a CLI for any member's DM.
		group := *cfg
		group.DMPolicy = config.DefaultDMPolicy
		cfg = &group
	}
	if cfg.NativeGroupMode() != "" && !b.engine.Capabilities(s.Agent).SupportsNativeGroup {
		return "该引擎不支持原生群模式。发 /agent list 查看可用引擎。未修改群配置。"
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	st := b.engine.CheckSelection(ctx, cfg, s)
	if !st.Available || ctx.Err() != nil {
		if msg.ChatType != "group" {
			return "该引擎不可用或缺少管理员私聊所需参数。未修改本次私聊设置。请用 /agent list 查看其他引擎，或在运行机器核对 CLI 版本和参数。"
		}
		return "该引擎不可用或缺少所选参数。未修改群配置。请用 /agent list 查看其他引擎，或在运行机器执行 check 核对 CLI。"
	}
	return ""
}

func (b *Bot) availableEngines(ctx context.Context, cfg *config.Config, msg *wecom.IncomingMessage) string {
	names := b.engine.Names()
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() {
			if b.checkGroupSelection(ctx, cfg, msg, agent.Selection{Agent: name}) != "" {
				names[i] = ""
			}
		})
	}
	wg.Wait()
	var available []string
	for _, name := range names {
		if name != "" {
			available = append(available, name)
		}
	}
	if len(available) == 0 {
		return "未检测到兼容引擎，请在运行机器执行 check。"
	}
	scope := "本群"
	if msg.ChatType != "group" {
		scope = "管理员私聊"
	}
	return scope + "可用 " + strings.Join(available, " / ") + "（仅检查 CLI，未验证登录和模型权限）。"
}

func (b *Bot) handleModelCommand(ctx context.Context, msg *wecom.IncomingMessage, cmd, arg string) string {
	cfg := b.config()
	g, err := b.store.GetGroup(msg.ChatID)
	if err != nil {
		return "读取引擎设置失败，请稍后重试。"
	}
	prior := groupSelection(g)
	current := b.effectiveAgent(g, msg.BotName)
	describe := func(s agent.Selection) string {
		name, label := s.Agent, "固定引擎"
		if name == "" {
			name, label = b.effectiveAgent(nil, msg.BotName), "跟随配置"
		}
		p := agent.ResolveProfile(cfg.Agents, name, s.Model, s.Effort)
		return fmt.Sprintf("`%s`（%s）· %s", name, p.Label(), label)
	}
	valid := func() bool {
		return ctx.Err() == nil && cfg == b.config() && b.IsAdmin(msg.UserID) && b.allowBotUser(msg.BotName, msg.UserID)
	}
	arg = strings.TrimSpace(arg)
	if arg == "" || strings.EqualFold(arg, "list") || strings.EqualFold(arg, "help") {
		status := "当前 AI 引擎 " + describe(prior)
		if cmd == "/agent" {
			choices := b.availableEngines(ctx, cfg, msg)
			if !valid() {
				return "配置或权限已变化，请重试。"
			}
			return status + "\n" + choices + "\n`/agent <引擎> [模型] [强度]` 切换。同一引擎省略的设置保持不变，`/agent default` 恢复跟随。单独修改用 /model 或 /effort。"
		}
		profile := agent.ResolveProfile(cfg.Agents, current, prior.Model, prior.Effort)
		describeField := func(label, override, effective string) string {
			source := "当前会话指定"
			if override == "" {
				source = "跟随引擎配置"
			}
			if effective == "" {
				effective, source = "CLI 默认", "未指定覆盖值"
			}
			return fmt.Sprintf("当前引擎 `%s`，%s `%s`（%s）", current, label, effective, source)
		}
		if cmd == "/effort" {
			levels := config.EffortLevels(current)
			if len(levels) == 0 {
				return status + "\n该引擎不支持单独指定思考强度。"
			}
			return describeField("思考强度", prior.Effort, profile.Effort) + "\n可选 " + strings.Join(levels, " / ") + "。`/effort default` 恢复配置强度。"
		}
		return describeField("模型", prior.Model, profile.Model) + "\n`/model <模型 ID>` 单独修改，`/model default` 恢复配置模型。请勿发送密钥。\n候选模型仅在本机管理中心 6 → 9 查看。模型名为 list 或 help 时请用 `/model set list` 或 `/model set help`。"
	}
	next := prior
	if cmd == "/agent" {
		next, err = b.engine.ParseSelectionFor(arg, prior)
		if err != nil {
			return "❌ " + err.Error()
		}
	} else {
		fields := strings.Fields(arg)
		if cmd == "/model" && strings.EqualFold(fields[0], "set") {
			if len(fields) != 2 {
				return "用法 `/model set <模型 ID>`，请勿发送密钥。"
			}
			arg = fields[1]
		} else if strings.EqualFold(arg, "default") || arg == "默认" {
			arg = ""
		}
		// Pin a custom profile to its adapter so a future default switch cannot
		// silently forward a model identifier to another provider.
		if arg != "" {
			next.Agent = current
		}
		if cmd == "/model" {
			next.Model = arg
		} else {
			next.Effort = strings.ToLower(arg)
		}
		if err := config.ValidateModel(current, next.Model, next.Effort); err != nil {
			return "❌ " + err.Error()
		}
	}
	if hint := b.checkGroupSelection(ctx, cfg, msg, next); hint != "" {
		return hint
	}
	room := b.room(msg.ChatID)
	room.mu.Lock()
	defer room.mu.Unlock()
	if !valid() {
		return "配置或权限已变化，未修改引擎。"
	}
	latest, err := b.store.GetGroup(msg.ChatID)
	if err != nil || groupSelection(latest) != prior {
		return "读取引擎设置失败或设置已变化，请重新核对。"
	}
	if next == prior {
		return "当前已使用 " + describe(prior) + "，会话未变。"
	}
	if latest == nil {
		latest = &store.Group{ChatID: msg.ChatID, Role: cfg.DefaultRole, Epoch: 1}
	}
	latest.Agent, latest.Model, latest.Effort = next.Agent, next.Model, next.Effort
	latest.Epoch++
	if err := b.store.UpsertGroup(latest); err != nil {
		return "保存引擎设置失败，请稍后重试。"
	}
	b.cancelRoom(msg.ChatID)
	scope := "本群"
	if msg.ChatType != "group" {
		scope = "本次私聊"
	}
	return "✅ " + scope + "已切换为 " + describe(next) + "。各引擎独立保存会话，修改模型或强度后重新开始。发 /agent default 恢复跟随。"
}
