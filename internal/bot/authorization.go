package bot

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

// A single desktop serves all chats. Keep only the latest tool grant per bot;
// displaying a link never re-executes the tool that produced it.
type pendingGrant struct {
	service string
	grant   *wecom.CLIAuthorization
	expiry  *time.Timer
}

type grantState struct {
	mu      sync.Mutex
	pending map[string]pendingGrant
	cancel  context.CancelFunc
	display func(context.Context, []byte, chan<- bool)
	verify  func(context.Context, string, *wecom.CLIAuthorization) bool
}

func (g *grantState) reset() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, p := range g.pending {
		p.expiry.Stop()
	}
	g.pending = nil
	if g.cancel != nil {
		g.cancel()
	}
}

func (g *grantState) remember(bot string, service string, grant *wecom.CLIAuthorization) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pending == nil {
		g.pending = make(map[string]pendingGrant)
	}
	if old, ok := g.pending[bot]; ok {
		old.expiry.Stop()
	}
	expiry := time.AfterFunc(5*time.Minute, func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.pending[bot].grant == grant {
			delete(g.pending, bot)
		}
	})
	g.pending[bot] = pendingGrant{service, grant, expiry}
}

func (b *Bot) contactNotice(cfg *config.Config) string {
	if !b.positions.authRequired(cfg) {
		return ""
	}
	return "\n\n企微通讯录权限不足，当前使用后备角色。请管理员私聊机器人发送 /auth contact。"
}

// A forwarded result can come from a different CLI profile. Verify the bot
// identifier against the local CLI instead of trusting anything in model text.
var cliBotID = regexp.MustCompile(`(?m)机器人身份[：:]\s*名字[：:][^\r\n]+\r?\nID[：:]\s*(\S+)`)

func verifyGrantOwner(ctx context.Context, bin string, grant *wecom.CLIAuthorization) bool {
	res, err := agent.RunProcessStream(ctx, "identity", false, agent.ProcessSpec{
		Binary: bin, Restricted: true, Args: []string{"identity", "whoami"},
	}, func(out io.Reader) (*agent.TurnResult, error) {
		var info struct {
			Identity string `json:"extra_identity_context"`
		}
		if err := json.NewDecoder(io.LimitReader(out, 64<<10)).Decode(&info); err != nil {
			return nil, errors.New("invalid CLI identity")
		}
		match := cliBotID.FindStringSubmatch(info.Identity)
		if len(match) != 2 || !grant.ForBot(match[1]) {
			return nil, errors.New("different CLI identity")
		}
		return &agent.TurnResult{Answer: "verified"}, nil
	})
	return err == nil && res != nil && res.Answer == "verified"
}

func (b *Bot) handleAuthorization(parent context.Context, msg *wecom.IncomingMessage, arg string, admin bool) string {
	if !admin || !b.IsAdmin(msg.UserID) || msg.ChatType != "single" || msg.FromVoice || msg.HasQuote || msg.HasMedia() {
		return "仅管理员可在私聊中直接输入文字 /auth。"
	}
	arg = strings.ToLower(strings.TrimSpace(arg))
	if arg != "" && arg != "contact" && arg != "通讯录" {
		return "用法 /auth 或 /auth contact。只接受机器人检测到的授权请求。"
	}
	cfg := b.config()
	bin := cfg.Access.WeComCLI
	if bin == "" {
		return "尚未配置 access.wecom_cli，未发起授权。"
	}
	g := &b.grants
	g.mu.Lock()
	if g.cancel != nil {
		g.mu.Unlock()
		return "已有授权检查或扫码窗口，请先完成或关闭。"
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
	g.cancel = cancel
	pending := g.pending[msg.BotName]
	g.mu.Unlock()
	contact := arg != "" || pending.service == "contact" || pending.grant == nil
	if contact {
		b.positions.probes.Lock()
	}
	launched := false
	finish := func() {
		cancel()
		if contact {
			if launched {
				b.positions.mu.Lock()
				if b.positions.cfg == cfg {
					b.positions.retryAfter = time.Time{}
				}
				b.positions.mu.Unlock()
			}
			b.positions.probes.Unlock()
		}
		g.mu.Lock()
		g.cancel = nil
		g.mu.Unlock()
	}
	defer func() {
		if !launched {
			finish()
		}
	}()
	check, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	grant, service := pending.grant, pending.service
	if contact {
		// A new denied query supersedes older grant links. Never poll while
		// the operator is scanning, and never replay a business operation.
		lookup := b.positions.lookup
		if lookup == nil {
			lookup = lookupPosition
		}
		_, err := lookup(check, bin, msg.UserID, msg.UserID)
		if err == nil {
			b.positions.mu.Lock()
			if b.positions.cfg == cfg {
				b.positions.needsGrant = false
				b.positions.retryAfter = time.Time{}
			}
			b.positions.mu.Unlock()
			if service == "contact" {
				g.forget(msg.BotName, pending.grant)
			}
			return "通讯录查询正常，无需扫码。其他权限需在相关工具返回授权请求后再发送 /auth。"
		}
		if !errors.As(err, &grant) {
			return "通讯录检查失败，未收到可用的官方授权入口。请检查本机企微 CLI 登录和网络。"
		}
		service = "通讯录"
	} else {
		verify := g.verify
		if verify == nil {
			verify = verifyGrantOwner
		}
		if !grant.Valid() || !verify(check, bin, grant) {
			return "入口已过期或无法确认属于本机企微 CLI，未弹码。请核对当前机器人及授权状态。"
		}
	}
	png, err := grant.PNG()
	if err != nil || check.Err() != nil {
		return "授权入口不可用，请重新检查。"
	}
	if b.config() != cfg || !b.IsAdmin(msg.UserID) || ctx.Err() != nil {
		return "配置或权限已变更，已取消授权。"
	}
	ready := make(chan bool, 1)
	display := g.display
	if display == nil {
		display = showAuthorization
	}
	launched = true
	go func() {
		defer finish()
		defer close(ready)
		display(ctx, png, ready)
	}()
	select {
	case ok := <-ready:
		if ok && b.config() == cfg && b.IsAdmin(msg.UserID) {
			if arg == "" || pending.service == "contact" {
				g.forget(msg.BotName, pending.grant)
			}
			return "已在运行机器人的电脑上显示企微 " + service + " 授权二维码。请用企业微信扫码并核对权限。不会自动重做原操作。"
		}
	case <-ctx.Done():
	case <-time.After(6 * time.Second):
	}
	cancel()
	return "无法在本机弹出二维码，请确认 Windows 或 macOS 图形桌面已登录，或在企微工作台的智能机器人中授权。"
}

func (g *grantState) forget(bot string, grant *wecom.CLIAuthorization) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if p, ok := g.pending[bot]; ok && p.grant == grant {
		p.expiry.Stop()
		delete(g.pending, bot)
	}
}
