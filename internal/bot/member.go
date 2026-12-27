package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

type memberAccess struct {
	role   string
	source string
	raw    bool
}

type positionEntry struct {
	role  string
	until time.Time
}

// Cache only the resulting role. No names, directory replies or CLI diagnostics
// are stored. A config reload invalidates both hits and negative results.
type positionCache struct {
	// A denied contact request invalidates the previous grant link. Keep
	// normal lookups concurrent but pause new probes while a QR is on screen.
	probes     sync.RWMutex
	mu         sync.Mutex
	cfg        *config.Config
	results    map[string]positionEntry
	retryAfter time.Time
	needsGrant bool
	lookup     func(context.Context, string, string, string) (string, error)
}

type directoryResponse struct {
	ErrCode int `json:"errcode"`
	Users   []struct {
		UserID   string `json:"userid"`
		Position string `json:"position"`
	} `json:"users"`
	Data *directoryResponse `json:"data"`
}

func exactPosition(data []byte, id string) (string, error) {
	var r directoryResponse
	if json.Unmarshal(data, &r) != nil || r.ErrCode != 0 {
		return "", errors.New("directory unavailable")
	}
	if r.Data != nil {
		if r.Data.ErrCode != 0 || len(r.Users) > 0 {
			return "", errors.New("ambiguous directory response")
		}
		r = *r.Data
	}
	found := false
	var title string
	for _, u := range r.Users {
		if u.UserID != id || id == "" {
			continue
		}
		if found {
			return "", nil
		}
		found = true
		title = strings.TrimSpace(u.Position)
	}
	return title, nil
}

func lookupPosition(ctx context.Context, bin, id, keyword string) (string, error) {
	payload, _ := json.Marshal(map[string][]string{"keywords": {keyword}})
	res, err := agent.RunProcessStream(ctx, "contact", false, agent.ProcessSpec{
		Binary: bin, Restricted: true,
		Args: []string{"contact", "users", "search", "--json", string(payload)},
	}, func(out io.Reader) (*agent.TurnResult, error) {
		raw, err := io.ReadAll(io.LimitReader(out, 1<<20))
		if err != nil {
			return nil, err
		}
		return &agent.TurnResult{Answer: string(raw)}, nil
	})
	// wecom-cli emits the structured authorization response on stdout even
	// when it exits nonzero. Never propagate its raw diagnostics.
	if res != nil {
		if grant := wecom.ParseCLIAuthorization(res.Answer); grant != nil {
			return "", grant
		}
	}
	if err != nil {
		return "", errors.New("directory lookup failed")
	}
	return exactPosition([]byte(res.Answer), id)
}

func (p *positionCache) role(ctx context.Context, cfg *config.Config, id string) string {
	a := cfg.Access
	if a.WeComCLI == "" || len(a.Positions) == 0 || id == "" {
		return ""
	}
	now := time.Now()
	p.mu.Lock()
	if p.cfg != cfg {
		p.cfg = cfg
		p.results = map[string]positionEntry{}
		p.retryAfter = time.Time{}
		p.needsGrant = false
	}
	if e, ok := p.results[id]; ok && now.Before(e.until) {
		p.mu.Unlock()
		return e.role
	}
	if now.Before(p.retryAfter) {
		p.mu.Unlock()
		return ""
	}
	p.mu.Unlock()
	if !p.probes.TryRLock() {
		return ""
	}
	defer p.probes.RUnlock()
	key := a.LookupKeywords[id]
	if key == "" {
		key = id
	}
	lookup := p.lookup
	if lookup == nil {
		lookup = lookupPosition
	}
	child, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	title, err := lookup(child, a.WeComCLI, id, key)
	if ctx.Err() != nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cfg != cfg {
		return ""
	}
	if err != nil || child.Err() != nil {
		// A missing binary or expired grant should not slow down every turn.
		if !time.Now().Before(p.retryAfter) {
			slog.Warn("directory lookup unavailable; using local fallback for one minute, verify contact permission")
		}
		p.retryAfter = time.Now().Add(time.Minute)
		var grant *wecom.CLIAuthorization
		p.needsGrant = errors.As(err, &grant)
		return ""
	}
	p.needsGrant = false
	p.retryAfter = time.Time{}
	role := a.Positions[title]
	if len(p.results) >= 1024 {
		clear(p.results)
	}
	p.results[id] = positionEntry{role, time.Now().Add(5 * time.Minute)}
	return role
}

func (p *positionCache) authRequired(cfg *config.Config) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cfg == cfg && p.needsGrant
}

func (b *Bot) member(ctx context.Context, cfg *config.Config, msg *wecom.IncomingMessage, admin bool) memberAccess {
	role, source := "admin", "管理员绑定"
	if !admin {
		role, source = b.positions.role(ctx, cfg, msg.UserID), "企微通讯录"
		if role == "" {
			role, source = cfg.Access.Users[msg.UserID], "本地配置"
		}
		if role == "" {
			role, _ = b.store.GetKV(memberKey(msg.UserID))
			source = "本地绑定"
		}
		if !config.ValidMemberRole(role) {
			role, source = "member", "默认"
		}
	}
	return memberAccess{role, source, cfg.Access.ShowOriginal(role, msg.ChatType == "group", cfg.GroupAllowsOriginal())}
}

func memberKey(id string) string { return "member_role:" + id }

// Manual bindings are a fallback when the directory cannot classify the sender.
func (b *Bot) bindMember(msg *wecom.IncomingMessage, arg string, admin bool) string {
	if !admin || msg.ChatType != "single" || msg.FromVoice || msg.HasQuote {
		return "仅管理员可在私聊中直接输入文字设置成员角色。"
	}
	args := strings.Fields(arg)
	if len(args) != 2 || len(args[0]) > 128 || (!config.ValidMemberRole(args[1]) && args[1] != "clear") {
		return "用法 /member <userid> dev|qa|pm|member|clear，仅设置本地后备角色。"
	}
	if b.IsAdmin(args[0]) {
		return "管理员身份由配置或配对决定，不能通过成员角色修改。"
	}
	role := args[1]
	if role == "clear" {
		role = ""
	}
	if err := b.store.SetKV(memberKey(args[0]), role); err != nil {
		return "成员角色保存失败。"
	}
	b.evictExecUserAllChats(args[0])
	b.sched.CancelUserAllChats(args[0])
	if b.engine != nil {
		b.engine.EvictUserAllChats(args[0])
	}
	return fmt.Sprintf("本地后备角色已更新（%s）。通讯录和配置文件优先，该设置不授予管理权或入群权限。", args[1])
}
