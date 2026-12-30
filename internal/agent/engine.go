package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/sessionkey"
)

// Engine is the single intermediate abstraction layer hiding all Agent CLI
// differences (flags, system prompt injection, JSONL formats, warm session
// pooling, stale-session recovery) from upper layers.
type Engine struct {
	mu       sync.RWMutex
	adapters map[string]Adapter
	order    []string
	pool     *SessionPool
}

func NewEngine(cfg config.AgentsConfig, poolOpts PoolOptions) *Engine {
	e := &Engine{
		adapters: make(map[string]Adapter),
		pool:     NewSessionPool(poolOpts),
	}
	e.Register(NewCodexAdapter(cfg.Codex))
	e.Register(NewClaudeAdapter(cfg.Claude))
	e.Register(NewOpenCodeAdapter(cfg.OpenCode))
	return e
}

func (e *Engine) Register(a Adapter) {
	if a == nil {
		return
	}
	name := a.Name()
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, exists := e.adapters[name]; !exists {
		e.order = append(e.order, name)
	}
	e.adapters[name] = a
}

func (e *Engine) Get(name string) (Adapter, error) {
	norm := config.NormalizeAgent(name)
	if norm == "" {
		norm = name
	}
	e.mu.RLock()
	a, ok := e.adapters[norm]
	e.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("不支持的 Agent 引擎 %q（可选：%s）", name, strings.Join(e.Names(), " / "))
	}
	return a, nil
}

// Names returns the registered adapters in stable display order.
func (e *Engine) Names() []string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return slices.Clone(e.order)
}

// ValidateGroupDefaults uses adapter declarations, including newly registered
// adapters. A missing native path must never silently switch to another policy.
func (e *Engine) ValidateGroupDefaults(cfg *config.Config) error {
	if cfg.NativeGroupMode() == "" {
		return nil
	}
	for _, bot := range cfg.Bots {
		name := override(bot.DefaultAgent, cfg.DefaultAgent)
		if !e.Capabilities(name).SupportsNativeGroup {
			return fmt.Errorf("默认引擎 %s 不支持本机原生群模式，请更改 default_agent", name)
		}
	}
	return nil
}

func (e *Engine) DisplayName(name string) string {
	if a, err := e.Get(name); err == nil {
		return a.DisplayName()
	}
	return name
}

func (e *Engine) Capabilities(name string) Capabilities {
	if a, err := e.Get(name); err == nil {
		return a.Capabilities()
	}
	return Capabilities{}
}

func (e *Engine) PoolStats() PoolStats {
	return e.pool.Stats()
}

func (e *Engine) UpdatePoolOptions(opts PoolOptions) {
	if e == nil || e.pool == nil {
		return
	}
	e.pool.UpdateOptions(opts)
}

func (e *Engine) EvictSession(sessionKey string) {
	e.pool.Evict(sessionKey)
}

func (e *Engine) EvictUser(chatID, userID string) {
	e.pool.EvictPrefix(sessionkey.User(chatID, userID))
}

func (e *Engine) EvictChat(chatID string) {
	e.pool.EvictPrefix(sessionkey.Chat(chatID))
}

func (e *Engine) RetireSessions(chatID, userID string) {
	prefix := sessionkey.Chat(chatID)
	if userID != "" {
		prefix = sessionkey.User(chatID, userID)
	}
	e.pool.evictPrefix(prefix, false)
}

func (e *Engine) EvictUserAllChats(userID string) int {
	if e == nil {
		return 0
	}
	return e.pool.EvictUserAllChats(userID)
}

// UpdateConfig hot-reloads adapter settings (model, effort, env, etc.), closes
// idle warm sessions, and marks active in-use warm sessions stale so subsequent
// turns immediately use the new config.
func (e *Engine) UpdateConfig(cfg config.AgentsConfig) {
	for _, a := range e.snapshot() {
		if reloadable, ok := a.(interface{ ApplyConfig(config.AgentsConfig) }); ok {
			reloadable.ApplyConfig(cfg)
		}
	}
	InvalidateLiveSkillCache()
	e.pool.EvictAll()
}

func (e *Engine) Close() {
	e.pool.Close()
}

func (e *Engine) snapshot() []Adapter {
	e.mu.RLock()
	list := make([]Adapter, 0, len(e.order))
	for _, name := range e.order {
		if a, ok := e.adapters[name]; ok {
			list = append(list, a)
		}
	}
	e.mu.RUnlock()

	return list
}

func (e *Engine) CheckAll(ctx context.Context) []CheckStatus {
	return e.CheckForConfig(ctx, nil)
}

type ScopeChecks struct {
	Group, AdminDM CheckStatus
	MemberDM       *CheckStatus // nil when member DMs are disabled
}

// An unavailable administrator CLI does not prevent administrative commands
// such as /pair or /reload, or ordinary group conversations.
func (c ScopeChecks) ReadyForDefault() bool {
	return c.Group.Available && (c.MemberDM == nil || c.MemberDM.Available)
}

// CheckScopes reports each CLI surface independently. In particular a native
// group and an administrator DM do not run the same command, and an engine
// that does not support native groups may still be usable in private chats.
func (e *Engine) CheckScopes(ctx context.Context, cfg *config.Config) []ScopeChecks {
	list := e.snapshot()
	out := make([]ScopeChecks, len(list))
	group := *cfg
	group.DMPolicy = config.DefaultDMPolicy
	var wg sync.WaitGroup
	for i, a := range list {
		wg.Go(func() {
			c := &out[i]
			native := group.NativeGroupMode() != ""
			if native && !a.Capabilities().SupportsNativeGroup {
				c.Group = CheckStatus{Name: a.Name(), hint: "不支持原生群"}
			} else {
				c.Group = checkAdapter(ctx, a, &group)
			}
			if cfg.DMPolicy != config.DefaultDMPolicy {
				scoped := c.Group
				if native || group.IsTrustedGroupMode() {
					scoped = a.Check(ctx)
				}
				c.MemberDM = &scoped
			}
			c.AdminDM = checkAdminDM(ctx, a)
		})
	}
	wg.Wait()
	return out
}

// Native-only installations do not depend on the flags for an isolated
// profile. A gateway accepting member DMs still needs both CLI surfaces.
func (e *Engine) CheckForConfig(ctx context.Context, cfg *config.Config) []CheckStatus {
	list := e.snapshot()
	out := make([]CheckStatus, len(list))
	var wg sync.WaitGroup
	for i, a := range list {
		wg.Go(func() {
			out[i] = checkAdapter(ctx, a, cfg)
		})
	}
	wg.Wait()
	return out
}

func checkAdapter(ctx context.Context, a Adapter, cfg *config.Config) CheckStatus {
	if claude, ok := a.(*ClaudeAdapter); ok && cfg != nil && cfg.IsTrustedGroupMode() {
		return claude.checkScoped(ctx, CheckBinaryVersion(ctx, claude.Name(), claude.getConfig().Binary), true, cfg.DMPolicy != config.DefaultDMPolicy)
	}
	if mode := cfg.NativeGroupMode(); mode != "" && a.Capabilities().SupportsNativeGroup {
		if checker, ok := a.(interface {
			checkNative(context.Context, config.NativeMode, bool) CheckStatus
		}); ok {
			return checker.checkNative(ctx, mode, cfg.DMPolicy != config.DefaultDMPolicy)
		}
	}
	return a.Check(ctx)
}

// CheckSelection probes version and help only. Include the proposed profile's
// flags without applying any changes to the live adapters or their sessions.
// A nil config selects the admin DM path, independent of group/DM policy.
func (e *Engine) CheckSelection(ctx context.Context, cfg *config.Config, s Selection) CheckStatus {
	a, err := e.Get(s.Agent)
	if err != nil || cfg.NativeGroupMode() != "" && !a.Capabilities().SupportsNativeGroup {
		return CheckStatus{Name: s.Agent}
	}
	switch adapter := a.(type) {
	case *CodexAdapter:
		c := adapter.getConfig()
		c.Model, c.Effort = override(s.Model, c.Model), override(s.Effort, c.Effort)
		a = NewCodexAdapter(c)
	case *ClaudeAdapter:
		c := adapter.getConfig()
		c.Model, c.Effort = override(s.Model, c.Model), override(s.Effort, c.Effort)
		a = NewClaudeAdapter(c)
	case *OpenCodeAdapter:
		c := adapter.getConfig()
		c.Model = override(s.Model, c.Model)
		a = NewOpenCodeAdapter(c)
	}
	if cfg == nil {
		return checkAdminDM(ctx, a)
	}
	return checkAdapter(ctx, a, cfg)
}

// RunTurn executes a turn against the selected Adapter, transparently handling:
//   - Prompt composition tailored to Adapter.Capabilities()
//   - Warm persistent session reuse (with seamless one-shot fallback)
//   - Self-healing fresh retry when a persisted thread/session expires on disk
func (e *Engine) RunTurn(ctx context.Context, req TurnRequest, onProgress ProgressFunc) (*TurnResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	adapter, err := e.turnAdapter(req.Agent)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	progressed := false
	emit := func(ev Event) {
		progressed = true
		switch ev.Kind {
		case EventStage:
			if ev.Stage != "" && onProgress != nil {
				onProgress(ev.Stage)
			}
		case EventPreview:
			if ev.Text != "" && req.OnPreview != nil {
				req.OnPreview(ev.Text)
			}
		}
	}

	// Hard security guardrail: non-admins can NEVER be elevated, regardless of
	// caller flags on TurnRequest or PromptInput.
	if !req.PromptInput.IsAdmin {
		req.AdminElevated = false
		req.PromptInput.AdminElevated = false
	} else {
		req.PromptInput.AdminElevated = req.AdminElevated
	}
	if len(req.PromptInput.DocNames) == 0 && len(req.DocNames) > 0 {
		req.PromptInput.DocNames = slices.Clone(req.DocNames)
	}

	caps := adapter.Capabilities()
	req.PromptInput.NativeGroup = req.nativeGroup()
	if req.NativeMode != "" {
		if !req.nativeGroup() || !caps.SupportsNativeGroup {
			return nil, errors.New("当前会话或引擎不支持本机原生群模式")
		}
		req.useNativeTools()
		// A hook, skill or MCP may have side effects even before the first event.
		req.NoReplay = true
	}
	if req.scoped() {
		if !caps.SupportsTrustedGroup || !req.trustedOperator() {
			req.TrustedGroup = false
			req.PromptInput.TrustedGroup = false
			req.GrantedSkills = nil
		}
		if !caps.SupportsScopedMCP {
			req.ReadOnlyMCP = nil
		}
		if len(req.PrivilegedSkills) == 0 && len(req.PromptInput.PrivilegedSkills) > 0 {
			req.PrivilegedSkills = slices.Clone(req.PromptInput.PrivilegedSkills)
		}
		if len(req.DelegableSkills) == 0 && len(req.PromptInput.DelegableSkills) > 0 {
			req.DelegableSkills = slices.Clone(req.PromptInput.DelegableSkills)
		}
		if req.trustedOperator() {
			if len(req.GrantedSkills) == 0 && len(req.PromptInput.GrantedSkills) > 0 {
				req.GrantedSkills = slices.Clone(req.PromptInput.GrantedSkills)
			}
			req.GrantedSkills = req.skillPolicy().effectiveGrantedSkills()
		} else {
			req.GrantedSkills = nil
		}
		req.PromptInput.PrivilegedSkills = req.PrivilegedSkills
		req.PromptInput.DelegableSkills = req.DelegableSkills
		req.PromptInput.GrantedSkills = req.GrantedSkills
	}

	renderPrompts := func(r *TurnRequest, isResume, ctxChanged bool) {
		in := r.PromptInput
		in.IsResume = isResume
		in.ContextChanged = ctxChanged
		in.IncludeSystemInUser = !caps.NativeSystemPrompt
		r.SystemPrompt = BuildSystemPrompt(in)
		r.UserPrompt = BuildUserPrompt(in)
	}

	execOnce := func(r TurnRequest) (*TurnResult, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// Resume by ID in a new CLI so locally installed or updated skills,
		// settings and MCP services are discovered even on a follow-up.
		if pa, ok := adapter.(PersistentAdapter); ok && !r.nativeGroup() && e.pool.Enabled() && r.SessionKey != "" {
			res, perr := e.pool.RunTurn(ctx, pa, r, emit)
			if perr == nil || ctx.Err() != nil || errors.Is(perr, ErrStaleSession) {
				return res, perr
			}
			if !errors.Is(perr, ErrNotSent) || progressed || res.hasGrants() {
				return res, fmt.Errorf("%w: %w", ErrOutcomeUnknown, perr)
			}
			slog.Warn("warm session unavailable before dispatch, falling back to one-shot",
				"agent", adapter.Name(), "session_key", r.SessionKey)
		}
		return adapter.RunOneShot(ctx, r, emit)
	}

	isResume := req.ThreadID != ""
	renderPrompts(&req, isResume, req.PromptInput.ContextChanged)

	res, err := execOnce(req)
	if err != nil && errors.Is(err, ErrStaleSession) && isResume && !progressed && !res.hasGrants() && ctx.Err() == nil && !req.NoReplay {
		slog.Warn("stale session detected in engine, retrying fresh",
			"agent", adapter.Name(), "session_key", req.SessionKey)
		e.EvictSession(req.SessionKey)
		if onProgress != nil {
			onProgress("历史会话已过期，正在开启新会话重新排查…")
		}
		req.ThreadID = ""
		renderPrompts(&req, false, true)
		res, err = execOnce(req)
	}
	if err == nil && (res == nil || res.Answer == "") {
		return res, errors.New("agent returned no answer")
	}
	return res, err
}

// Capture one immutable CLI configuration for argv, environment, warm
// fingerprint and any permitted fallback. Reload may revoke this call via
// its context, but must never change the credentials under an active call.
func (e *Engine) turnAdapter(name string) (Adapter, error) {
	a, err := e.Get(name)
	if err != nil {
		return nil, err
	}
	if s, ok := a.(interface{ snapshotForTurn() Adapter }); ok {
		return s.snapshotForTurn(), nil
	}
	return a, nil
}

func DefaultPoolOptions() PoolOptions {
	return PoolOptions{
		MaxSessions: config.DefaultMaxWarmSessions,
		IdleTTL:     10 * time.Minute,
	}
}
