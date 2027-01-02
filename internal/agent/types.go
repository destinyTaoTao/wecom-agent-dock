package agent

import (
	"context"
	"errors"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

// ErrStaleSession indicates the stored thread/session ID can no longer be resumed.
var ErrStaleSession = errors.New("agent: stale or missing session")

var errSessionMismatch = errors.New("CLI 返回的会话不匹配，已停止续接。请核对上次操作结果，再使用 /new 开启新会话。")

// ErrNotSent is the only safe fallback signal after acquiring a session.
var ErrNotSent = errors.New("agent: prompt not sent")
var ErrOutcomeUnknown = errors.New("执行结果未确认，请先核对工具执行情况，未自动重试")

// Capabilities declares what an Agent CLI adapter natively supports so upper
// layers (bot/prompt composer) never branch on concrete CLI names.
type Capabilities struct {
	SupportsDraft        bool // accepts isolated one-shot text only, without tools
	NativeSystemPrompt   bool // supports dedicated system-prompt flag/file
	PersistentSession    bool // supports long-lived bidirectional session reuse
	SupportsWorkspaceMCP bool // mounts loopback dock_read workspace MCP in scoped turns
	SupportsScopedMCP    bool // mounts controlled read-only MCP via loopback mcp_guard in scoped turns
	RequiresNativeGroup  bool // cannot isolate native tools in a controlled group or member DM
	SupportsNativeGroup  bool // loads the CLI’s own skills, MCP and shared state without the controlled tool stack
	SupportsTrustedGroup bool // supports trusted-group local troubleshooting skills/tools in group chats
}

// GroupIssue also covers a saved room override after the global policy changes.
func (c Capabilities) GroupIssue(mode config.NativeMode) string {
	if mode != "" && !c.SupportsNativeGroup {
		return "当前引擎不支持原生群模式"
	}
	if mode == "" && c.RequiresNativeGroup {
		return "当前引擎不支持受控群模式"
	}
	return ""
}

type EventKind string

const (
	EventSessionID EventKind = "session_id"
	EventStage     EventKind = "stage"
	EventPreview   EventKind = "preview"
	EventAnswer    EventKind = "answer"
	EventUsage     EventKind = "usage"
	EventError     EventKind = "error"
)

// Event is the normalized streaming event emitted by every Adapter.
type Event struct {
	Kind      EventKind
	SessionID string
	Stage     string
	Text      string
	Model     string
	Usage     TokenUsage
	Err       error
}

type EventFunc func(Event)
type ProgressFunc func(stage string)

type TokenUsage struct {
	Cumulative   bool // True when the CLI reports running totals for the thread.
	InputTokens  int64
	OutputTokens int64
	CachedTokens int64
}

// TurnRequest is the high-level, CLI-agnostic request passed by bot to Engine.
type TurnRequest struct {
	draftRoot            string            // set only by Engine.Draft, never by chat or configuration
	NativeMode           config.NativeMode // explicit local group policy, never sourced from message text
	NativeEnvs           []string          // nil: no preference; empty: no eligible environment
	ReadOnlyMCP          map[string]config.ReadOnlyServer
	DropEnvVars          []string // env var names only (never values) stripped from scoped CLI subprocesses
	TrustedGroup         bool     // true when config group_mode=trusted grants local troubleshooting skills in company-internal chats
	AdminElevated        bool     // true only when admin explicitly runs /exec or active /takeover in a group (Engine clears for non-admins)
	TrustedQueries       map[string]config.TrustedQuery
	TrustedLarkDocsAs    string
	TrustedLarkTables    string
	StateDirs            []string // dedicated user-home subdirectories for trusted skill state
	SkillExcludePrefixes []string // optional prefixes excluded from live skill mirroring in trusted group mode
	PrivilegedSkills     []string // admin-only skill patterns (hidden in scoped mode, never delegable)
	DelegableSkills      []string // delegable skill patterns (hidden until explicitly granted)
	GrantedSkills        []string // active delegated skill names granted for this scoped turn
	DocNames             []string // optional archived docs/ filenames (synced to PromptInput.DocNames when empty)
	OnPreview            func(text string)
	Agent                string // canonical CLI name
	UserID               string // optional explicit user ID; falls back to SessionKey user segment
	SessionKey           string // "<chat_id>:<user_id>:<agent>" for warm pool lookup
	ThreadID             string // empty for fresh session, non-empty to resume
	Model                string // optional per-group override
	Effort               string
	WorkDir              string
	GroupDir             string
	ExtraDirs            []string // extra read-only business directories (related repos, multi-project worktrees, project root)
	ProtectedDirs        []string // write-protected business repo origins (never expands CLI --add-dir read scope)
	SkillDirs            []string // reference skill directories kept distinct from business ExtraDirs
	ImagePaths           []string
	FilePaths            []string
	NoReplay             bool        // Explicit continuation must never start a fresh thread.
	PromptInput          PromptInput // structured prompt material; Engine renders per adapter Capabilities
	SystemPrompt         string      // rendered by Engine before invoking Adapter
	UserPrompt           string      // rendered by Engine before invoking Adapter
}

type TurnResult struct {
	// Only the latest valid denial per detected wecom-cli service survives a turn.
	Grants map[string]*wecom.CLIAuthorization `json:"-"`
	// Counts require paired tool IDs. A return is not proof of business success.
	ToolCalls, ToolReturns, ToolFailures int
	Tools                                []string // Observed tool requests only, never tool arguments or an assertion of success.
	ThreadID                             string
	Answer                               string
	Model                                string
	Usage                                TokenUsage
	WarmHit                              bool // true when served by a reused warm session process
	ForcedExit                           bool // confirmed answer, but the CLI hung during shutdown
	confirmedResult                      bool // explicit successful terminal event with nonempty content
	observedTool                         bool // includes incomplete events without a usable audit ID
}

// Check before emitting events. Interrupted turns can be saved for /continue,
// so rejecting a mismatched ID only after a successful final frame is too late.
func (r *TurnResult) bindThread(id, requested string) bool {
	if id == "" {
		return true
	}
	if requested != "" && id != requested || r.ThreadID != "" && id != r.ThreadID {
		return false
	}
	r.ThreadID = id
	return true
}

// A tool may already have run without a usable call ID or a progress event.
func (r *TurnResult) hasToolActivity() bool {
	return r != nil && (r.observedTool || r.ToolCalls != 0 || r.ToolReturns != 0 || r.ToolFailures != 0 || len(r.Tools) != 0 || r.hasGrants())
}

type CheckStatus struct {
	Name      string `json:"name"`
	Available bool   `json:"available"`
	Binary    string `json:"binary"`
	Resolved  string `json:"resolved,omitempty"`
	Version   string `json:"version,omitempty"`
	Error     string `json:"error,omitempty"`
	hint      string // Only trusted, adapter-owned explanations. Never include CLI output.
}

func (s CheckStatus) Hint() string {
	if s.Available {
		return "可用"
	}
	if s.hint != "" {
		return s.hint
	}
	return "不可用，请核对 CLI 安装与版本"
}

type PoolStats struct {
	Enabled     bool  `json:"enabled"`
	MaxSessions int   `json:"max_sessions"`
	Current     int   `json:"current"`
	InUse       int   `json:"in_use"`
	Idle        int   `json:"idle"`
	Hits        int64 `json:"hits"`
	Misses      int64 `json:"misses"`
	Evictions   int64 `json:"evictions"`
}

// Adapter is the minimal contract any CLI agent backend must implement.
type Adapter interface {
	Name() string
	DisplayName() string
	Capabilities() Capabilities
	Check(ctx context.Context) CheckStatus
	RunOneShot(ctx context.Context, req TurnRequest, emit EventFunc) (*TurnResult, error)
}

type CheckSurface string

const (
	SurfaceGroup   CheckSurface = "group"
	SurfaceScoped  CheckSurface = "scoped"
	SurfaceAdminDM CheckSurface = "admin_dm"
)

type CredentialSpec struct {
	Env         map[string]string
	Paths       []string
	SecretFiles []string // Each file contains one opaque secret, not a configuration document.
	Warnings    []string
	NeedLinks   bool
}

// DescribedAdapter is the self-describing metadata, profile, surface-probe, and
// credential-isolation contract implemented by built-in CLI adapters so shared
// engine layers never branch on concrete CLI names. Keeping Adapter minimal
// preserves lightweight test fakes in upper packages.
type DescribedAdapter interface {
	Adapter
	Aliases() []string
	WithSelection(Selection) Adapter
	ResolveProfile(model, effort string) Profile
	ExecutionPolicy() any
	CheckScope(ctx context.Context, surface CheckSurface, cfg *config.Config) CheckStatus
	CredentialSpec(cfg *config.Config, userHome string) CredentialSpec
}

// PersistentAdapter is an optional extension for adapters that can keep a
// warm bidirectional process alive across consecutive turns of the same session.
type PersistentAdapter interface {
	Adapter
	OpenSession(ctx context.Context, req TurnRequest) (PersistentSession, error)
	SessionFingerprint(req TurnRequest) string
}

// PersistentSession represents one live, warm agent process bound to a single
// conversation thread. SendTurn calls are serialized by SessionPool.
type PersistentSession interface {
	SendTurn(ctx context.Context, req TurnRequest, emit EventFunc) (*TurnResult, error)
	Fingerprint() string
	ThreadID() string
	Alive() bool
	Close() error
}

func (r *TurnResult) recordTool(name string) {
	if name == "" || len(name) > 96 || len(r.Tools) >= 8 {
		return
	}
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.') {
			return
		}
	}
	for _, t := range r.Tools {
		if t == name {
			return
		}
	}
	r.Tools = append(r.Tools, name)
}
