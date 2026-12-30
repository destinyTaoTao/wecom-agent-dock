package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/agent"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/store"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

type memberAccess struct {
	role   string
	source string
	raw    bool
}

func (m memberAccess) perspective(fallback string) string {
	switch m.role {
	case "dev", "qa", "pm":
		return m.role
	default:
		return fallback
	}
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
	search     func(context.Context, string, string) ([]byte, error)
}

type directoryUser struct {
	UserID   string `json:"userid"`
	Name     string `json:"name"`
	Position string `json:"position"`
}

type directoryResponse struct {
	ErrCode int                `json:"errcode"`
	Users   []directoryUser    `json:"users"`
	Data    *directoryResponse `json:"data"`
}

func directoryUsers(data []byte) ([]directoryUser, error) {
	var r directoryResponse
	if len(data) > 1<<20 || json.Unmarshal(data, &r) != nil || r.ErrCode != 0 {
		return nil, errors.New("directory unavailable")
	}
	if r.Data != nil {
		if r.Data.ErrCode != 0 || r.Data.Data != nil || r.Users != nil {
			return nil, errors.New("ambiguous directory response")
		}
		r = *r.Data
	}
	return r.Users, nil
}

func exactPosition(data []byte, id string) (string, error) {
	users, err := directoryUsers(data)
	if err != nil {
		return "", err
	}
	found := false
	var title string
	for _, u := range users {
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
	data, err := searchDirectory(ctx, bin, keyword)
	if err != nil {
		return "", err
	}
	return exactPosition(data, id)
}

func searchDirectory(ctx context.Context, bin, keyword string) ([]byte, error) {
	payload, _ := json.Marshal(map[string][]string{"keywords": {keyword}})
	res, err := agent.RunProcessStream(ctx, "contact", false, agent.ProcessSpec{
		Binary: bin, Restricted: true,
		Args: []string{"contact", "users", "search", "--json", string(payload)},
	}, func(out io.Reader) (*agent.TurnResult, error) {
		raw, err := io.ReadAll(io.LimitReader(out, (1<<20)+1))
		if err != nil || len(raw) > 1<<20 {
			return nil, errors.New("invalid directory output")
		}
		return &agent.TurnResult{Answer: string(raw)}, nil
	})
	// wecom-cli emits the structured authorization response on stdout even
	// when it exits nonzero. Never propagate its raw diagnostics.
	if res != nil {
		if grant := wecom.ParseCLIAuthorization(res.Answer); grant != nil {
			return nil, grant
		}
	}
	if err != nil || res == nil {
		return nil, errors.New("directory lookup failed")
	}
	return []byte(res.Answer), nil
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

func memberKey(id string) string { return store.MemberRolePrefix + id }

const memberIDHint = "请让对方私聊机器人发送 `/whoami`，复制 UserID 后直接填写，不要用昵称或 @ 选人。"

// A mention is only text. Never resolve names or trust earlier mentions.
// Explicit IDs are also useful before a member has sent their first message.
var memberIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_.-][a-zA-Z0-9_.@-]{0,127}$`)

func parseMemberTarget(raw string) (id string, mention bool) {
	id, mention = strings.CutPrefix(raw, "@")
	if !mention {
		id = strings.TrimPrefix(raw, "id:")
	}
	if !memberIDPattern.MatchString(id) {
		return "", false
	}
	return id, mention
}

func (b *Bot) groupMemberTarget(chat, raw string) (string, string) {
	id, mention := parseMemberTarget(raw)
	if id == "" {
		return "", "成员格式无效，未修改。" + memberIDHint
	}
	if mention {
		seen, err := b.store.HasChatSender(chat, id)
		if err != nil || !seen {
			return "", "无法在本群确认这个 @ 对应的 UserID，未修改。" + memberIDHint
		}
	}
	return id, ""
}

// Manual bindings are a fallback when the directory cannot classify the sender.
func (b *Bot) bindMember(ctx context.Context, msg *wecom.IncomingMessage, arg string, admin bool) string {
	if !admin || !b.IsAdmin(msg.UserID) || msg.ChatType != "single" || msg.FromVoice || msg.HasQuote || msg.QuoteText != "" || msg.HasMedia() {
		return "仅管理员可在私聊中直接输入文字查询成员或设置角色。"
	}
	action, keyword := splitFirstToken(arg)
	if strings.EqualFold(action, "find") {
		return b.findMembers(ctx, msg, keyword)
	}
	if strings.EqualFold(action, "list") {
		return b.memberRoles(ctx, msg, keyword)
	}
	args := strings.Fields(arg)
	if len(args) != 1 && (len(args) != 2 || (!config.ValidMemberRole(args[1]) && args[1] != "clear")) {
		return "用 /member list 查看本地后备角色，/member <userid> 查看生效角色及来源，/member find <姓名或关键词> 查通讯录。/member <userid> dev|qa|pm|member|clear 仅设置本地后备角色。账号叫 list 或 find 时请加 id: 前缀。" + memberIDHint
	}
	id, mention := parseMemberTarget(args[0])
	if id == "" || mention {
		return "未修改成员角色。" + memberIDHint
	}
	if len(args) == 1 {
		return b.memberRole(ctx, msg, id)
	}
	if b.IsAdmin(id) {
		return "管理员身份由配置或配对决定，不能通过成员角色修改。"
	}
	role := args[1]
	if role == "clear" {
		role = ""
	}
	if err := b.store.SetKV(memberKey(id), role); err != nil {
		return "成员角色保存失败。"
	}
	b.evictExecUserAllChats(id)
	b.sched.CancelUserAllChats(id)
	if b.engine != nil {
		b.engine.EvictUserAllChats(id)
	}
	return fmt.Sprintf("本地后备角色已更新（%s）。通讯录和配置文件优先，该设置不授予管理权或入群权限。", args[1])
}
