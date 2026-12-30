package bot

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

// A single desktop serves all chats. Only a newer request for the same
// bot and service may replace a pending grant.
type grantKey struct{ bot, service string }

type pendingGrant struct {
	grant  *wecom.CLIAuthorization
	expiry *time.Timer
}

type grantState struct {
	mu      sync.Mutex
	pending map[grantKey]pendingGrant
	// /member find uses a fresh local probe for /auth contact. Remember only
	// the denial's deadline, never the keyword, result or authorization URL.
	searchUntil map[string]time.Time
	cancel      context.CancelFunc
	display     func(context.Context, []byte, chan<- bool)
	verify      func(context.Context, string, *wecom.CLIAuthorization) bool
}

func (g *grantState) reset() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, p := range g.pending {
		p.expiry.Stop()
	}
	g.pending = nil
	g.searchUntil = nil
	if g.cancel != nil {
		g.cancel()
	}
}

func (b *Bot) noteSearchGrant(cfg *config.Config, bot string, until time.Time) {
	g := &b.grants
	g.mu.Lock()
	defer g.mu.Unlock()
	if b.config() != cfg {
		return
	}
	if until.IsZero() {
		delete(g.searchUntil, bot)
		return
	}
	if g.searchUntil == nil {
		g.searchUntil = make(map[string]time.Time)
	}
	if until.After(g.searchUntil[bot]) {
		g.searchUntil[bot] = until
	}
}

// Publish a whole turn at once. A concurrent /auth must never auto-select
// just the first of several requests while the others are being recorded.
func (g *grantState) remember(bot string, grants map[string]*wecom.CLIAuthorization) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pending == nil {
		g.pending = make(map[grantKey]pendingGrant)
	}
	var services []string
	for service, grant := range grants {
		if !grant.Valid() {
			continue
		}
		services = append(services, service)
		key := grantKey{bot, service}
		if old, ok := g.pending[key]; ok {
			// A slower turn may complete after a newer authorization request.
			if !old.grant.ExpiresAt().Before(grant.ExpiresAt()) {
				continue
			}
			old.expiry.Stop()
		}
		expiry := time.AfterFunc(time.Until(grant.ExpiresAt()), func() { g.forget(key, grant) })
		g.pending[key] = pendingGrant{grant, expiry}
	}
	return services
}

func (b *Bot) grantNotice(cfg *config.Config, bot string, res *agent.TurnResult) string {
	if cfg.Access.WeComCLI == "" {
		return ""
	}
	var services []string
	if res != nil && len(res.Grants) > 0 {
		services = b.grants.remember(bot, res.Grants)
	}
	if len(services) == 0 {
		return b.contactNotice(cfg)
	}
	notice := "\n\n企微工具权限不足。"
	contact := b.positions.authRequired(cfg)
	if contact {
		notice += "通讯录当前使用后备角色。"
	}
	services = grantServices(services, contact)
	return notice + "请管理员在请求产生后 5 分钟内私聊当前机器人，每条命令单独发送。\n/auth " + strings.Join(services, "\n/auth ")
}

// Directory lookups can require consent independently of tool grants. Group
// notices only describe the current turn, while an admin can see all pending
// requests for this bot in private.
func grantServices(services []string, contact bool) []string {
	if contact && !slices.Contains(services, "contact") {
		services = append(services, "contact")
	}
	slices.Sort(services)
	return services
}

// Called with g.mu held. Only names from failed local tool calls can
// select a pending capability. Chat input is never used as a URL.
func (g *grantState) selectService(bot, service string, contact bool) (grantKey, string) {
	if service == "" {
		var options []string
		for k, p := range g.pending {
			if k.bot == bot && p.grant.Valid() {
				options = append(options, k.service)
			}
		}
		options = grantServices(options, contact || time.Now().Before(g.searchUntil[bot]))
		if len(options) > 1 {
			return grantKey{}, "有多项待授权，请在请求产生后 5 分钟内选择一项发送。\n/auth " + strings.Join(options, "\n/auth ")
		}
		if len(options) == 1 {
			service = options[0]
		}
	}
	if service == "" || service == "通讯录" {
		service = "contact"
	}
	key := grantKey{bot, service}
	if service != "contact" && !g.pending[key].grant.Valid() {
		return grantKey{}, "该服务没有有效的待授权请求。请核对机器人和服务名，过期后重新发起查询。"
	}
	return key, ""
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
	if !admin || !b.IsAdmin(msg.UserID) || msg.ChatType != "single" || msg.FromVoice || msg.HasQuote || msg.QuoteText != "" || msg.HasMedia() {
		return "仅管理员可在私聊中直接输入文字 /auth。"
	}
	arg = strings.ToLower(strings.TrimSpace(arg))
	if strings.ContainsAny(arg, "/: \t\r\n") {
		return "用法 /auth、/auth contact 或 /auth 服务名。只接受机器人检测到的授权请求。"
	}
	cfg := b.config()
	bin := cfg.Access.WeComCLI
	if bin == "" {
		return "尚未配置 access.wecom_cli，未发起授权。请在本机管理中心选 8 配置企微工具，或使用 configure 第 10 项。保存后重载或重启。"
	}
	g := &b.grants
	g.mu.Lock()
	if g.cancel != nil {
		g.mu.Unlock()
		return "已有授权检查或扫码窗口，请先完成或关闭。"
	}
	key, hint := g.selectService(msg.BotName, arg, b.positions.authRequired(cfg))
	if hint != "" {
		g.mu.Unlock()
		return hint
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
	g.cancel = cancel
	pending := g.pending[key]
	g.mu.Unlock()
	contact := key.service == "contact"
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
	grant, service := pending.grant, key.service
	if contact {
		// A new denied query supersedes older grant links. Never poll while
		// the operator is scanning, and never replay a business operation.
		lookup := b.positions.lookup
		if lookup == nil {
			lookup = lookupPosition
		}
		_, err := lookup(check, bin, msg.UserID, msg.UserID)
		if err == nil {
			b.noteSearchGrant(cfg, msg.BotName, time.Time{})
			b.positions.mu.Lock()
			if b.positions.cfg == cfg {
				b.positions.needsGrant = false
				b.positions.retryAfter = time.Time{}
			}
			b.positions.mu.Unlock()
			g.forget(key, pending.grant)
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
			g.forget(key, pending.grant)
			return "已在运行机器人的电脑上显示企微 " + service + " 授权二维码。请用企业微信扫码并核对权限。不会自动重做原操作。若未扫码就关窗，请先核实执行状态，再重新查询。"
		}
	case <-ctx.Done():
	case <-time.After(6 * time.Second):
	}
	cancel()
	return "无法在本机弹出二维码，请确认 Windows 或 macOS 图形桌面已登录，或在企微工作台的智能机器人中授权。"
}

func (g *grantState) forget(key grantKey, grant *wecom.CLIAuthorization) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if p, ok := g.pending[key]; ok && p.grant == grant {
		p.expiry.Stop()
		delete(g.pending, key)
	}
}
