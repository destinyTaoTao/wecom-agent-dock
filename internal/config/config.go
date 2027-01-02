package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	DefaultWSURL                   = "wss://openws.work.weixin.qq.com"
	DefaultAgent                   = "codex"
	DefaultRole                    = "dev"
	DefaultDMPolicy                = "admin_only"
	DefaultGroupMode               = "restricted"
	DefaultMaxGlobal               = 5
	DefaultMaxPerGroup             = 5
	DefaultMaxQueuePerUser         = 3
	DefaultQueueTimeoutSec         = 600
	DefaultTurnTimeoutSec          = 1800
	LongTurnTimeoutSec             = 3600
	MaxTimeoutSec                  = math.MaxInt64 / int64(time.Second)
	DefaultRateLimitPerMin         = 6
	DefaultSyncTTLMinutes          = 5
	DefaultCleanupTmpDays          = 7
	DefaultCleanupSessDays         = 14
	DefaultProgressInterval        = 12
	DefaultBackgroundAfter         = 300
	DefaultSessionIdleMins         = 0
	DefaultSessionMaxTurns         = 0
	DefaultMentionMode             = "always"
	DefaultMaxWarmSessions         = 5
	DefaultWarmIdleMinutes         = 10
	DefaultHealthAddr              = "127.0.0.1:18900"
	DefaultLogMaxSizeMB            = 10
	DefaultLogMaxBackups           = 3
	DefaultAdminTakeoverMaxMinutes = 15
)

type ReadOnlyServer struct {
	BearerEnv     string   `yaml:"bearer_token_env_var"`
	DisabledTools []string `yaml:"disabled_tools"`
	URL           string   `yaml:"url"`
	Tools         []string `yaml:"tools"`
	Scopes        []string `yaml:"scopes"` // optional environment/context keywords (empty = always mounted in restricted mode)
}
type Config struct {
	BotCredentialsFromEnv       bool                      `yaml:"-" json:"-"`
	LoadedFiles                 FileRevisions             `yaml:"-" json:"-"`
	RepoPatterns                []string                  `yaml:"repo_patterns"`
	Access                      AccessConfig              `yaml:"access"`
	TrustedLarkTables           string                    `yaml:"trusted_lark_tables"`
	TrustedLarkDocsAs           string                    `yaml:"trusted_lark_docs_as"`
	TrustedSkillPacks           []string                  `yaml:"trusted_skill_packs"`
	TrustedQueries              map[string]TrustedQuery   `yaml:"trusted_queries"`
	TrustedStateDirs            []string                  `yaml:"trusted_state_dirs"`
	ReadOnlySkills              map[string]string         `yaml:"read_only_skills"`
	ReadOnlySkillTriggers       map[string][]string       `yaml:"read_only_skill_triggers"` // optional keyword rules per skill (use "a+b" for AND)
	ReadOnlyMCP                 map[string]ReadOnlyServer `yaml:"read_only_mcp"`
	TrustedSkillExcludePrefixes []string                  `yaml:"trusted_skill_exclude_prefixes"` // excluded when mirroring trusted skills
	PrivilegedSkills            []string                  `yaml:"privileged_skills"`              // admin-only skill patterns (hidden in scoped mode, never delegable)
	DelegableSkills             []string                  `yaml:"delegable_skills"`               // delegable skill patterns (hidden until explicitly granted via /grant)
	TrustedDropEnvVars          []string                  `yaml:"trusted_drop_env_vars"`          // extra env var names stripped in scoped trusted turns
	AdminGroupTakeover          bool                      `yaml:"admin_group_takeover"`           // default false: allow admin /exec and /takeover in groups
	AdminTakeoverMaxMinutes     int                       `yaml:"admin_takeover_max_minutes"`     // default 15 (valid 1..60)
	DataDir                     string                    `yaml:"data_dir"`
	ProjectRoot                 string                    `yaml:"project_root"`
	Admins                      []string                  `yaml:"admins"`
	AdminDisplayName            string                    `yaml:"admin_display_name"`
	DMPolicy                    string                    `yaml:"dm_policy"`                // admin_only | allowlist | open
	GroupMode                   string                    `yaml:"group_mode"`               // restricted (default) | trusted | native | native-full
	NativeDevSIT                int                       `yaml:"native_dev_sit,omitempty"` // local SIT number for 开发环境, 0 if unset
	AllowedDMUsers              []string                  `yaml:"allowed_dm_users"`
	DefaultAgent                string                    `yaml:"default_agent"` // canonical CLI name
	DefaultRole                 string                    `yaml:"default_role"`  // dev | pm | qa
	WorkOnly                    *bool                     `yaml:"work_only"`     // default true: politely refuse non-work chatter from non-admins in group chats
	MentionMode                 string                    `yaml:"mention_mode"`  // always | detached | never
	ShowFooter                  *bool                     `yaml:"show_footer"`   // default true: compact 1-line latency/engine/hint footer
	Bots                        []BotConfig               `yaml:"bots"`
	Repos                       map[string]string         `yaml:"repos"`
	Concurrency                 ConcurrencyConfig         `yaml:"concurrency"`
	Sync                        SyncConfig                `yaml:"sync"`
	Agents                      AgentsConfig              `yaml:"agents"`
	Observability               ObservabilityConfig       `yaml:"observability"`
	Logging                     LoggingConfig             `yaml:"logging"`
}

type BotConfig struct {
	Name            string   `yaml:"name"`
	BotID           string   `yaml:"bot_id"`
	BotSecret       string   `yaml:"bot_secret"`
	CredentialsFile string   `yaml:"credentials_file"`
	WSURL           string   `yaml:"ws_url"`
	DefaultAgent    string   `yaml:"default_agent"`
	AllowFrom       []string `yaml:"allow_from"`
}

type ConcurrencyConfig struct {
	MergeWindowMS           int `yaml:"merge_window_ms"` // 0 disables screenshot + text coalescing
	MaxGlobal               int `yaml:"max_global"`
	MaxPerGroup             int `yaml:"max_per_group"`
	MaxQueuePerUser         int `yaml:"max_queue_per_user"`
	QueueTimeoutSeconds     int `yaml:"queue_timeout_seconds"`
	TurnTimeoutSeconds      int `yaml:"turn_timeout_seconds"`
	RateLimitPerMin         int `yaml:"rate_limit_per_min"`
	ProgressIntervalSeconds int `yaml:"progress_interval_seconds"`
	BackgroundAfterSeconds  int `yaml:"background_after_seconds"`
	MaxWarmSessions         int `yaml:"max_warm_sessions"` // LRU warm persistent sessions (0 disables warm pool)
	WarmIdleMinutes         int `yaml:"warm_idle_minutes"` // idle timeout before reaping a warm session process
}

type SyncConfig struct {
	TTLMinutes         int `yaml:"ttl_minutes"`
	CleanupTmpDays     int `yaml:"cleanup_tmp_days"`
	CleanupSessionDays int `yaml:"cleanup_session_days"`
	SessionIdleMinutes int `yaml:"session_idle_minutes"` // auto-start fresh session after idle timeout (0 = never expire by idle)
	SessionMaxTurns    int `yaml:"session_max_turns"`    // auto-rotate session after N turns to keep responses fast (0 = unlimited)
}

type AgentsConfig struct {
	Codex     CodexConfig     `yaml:"codex"`
	Claude    ClaudeConfig    `yaml:"claude"`
	OpenCode  OpenCodeConfig  `yaml:"opencode"`
	Pi        NativeCLIConfig `yaml:"pi"`
	DSH       NativeCLIConfig `yaml:"dsh"`
	WorkBuddy NativeCLIConfig `yaml:"workbuddy"`
	ZCode     NativeCLIConfig `yaml:"zcode"`
}

// NativeCLIConfig is shared by CLIs that run under the local account only.
type NativeCLIConfig struct {
	Binary string            `yaml:"binary"`
	Model  string            `yaml:"model,omitempty"`
	Effort string            `yaml:"effort,omitempty"`
	Env    map[string]string `yaml:"env,omitempty"`
}

func (c *AgentsConfig) NativeCLI(name string) *NativeCLIConfig {
	switch name {
	case "pi":
		return &c.Pi
	case "dsh":
		return &c.DSH
	case "workbuddy":
		return &c.WorkBuddy
	case "zcode":
		return &c.ZCode
	}
	return nil
}

type CodexConfig struct {
	Binary      string            `yaml:"binary"`
	Model       string            `yaml:"model"`
	Effort      string            `yaml:"effort"`       // none | minimal | low | medium | high | xhigh
	SandboxMode string            `yaml:"sandbox_mode"` // yolo | workspace-write | read-only (default)
	CodexHome   string            `yaml:"codex_home"`   // empty = use default ~/.codex
	ExtraArgs   []string          `yaml:"extra_args"`
	Env         map[string]string `yaml:"env"`
}

type ClaudeConfig struct {
	UseModelSettings       bool              `yaml:"use_model_settings"`
	AdminInjectReadOnlyMCP bool              `yaml:"admin_inject_read_only_mcp"` // default false: keep admin DM native MCP without auto-injecting read_only_mcp
	Binary                 string            `yaml:"binary"`
	Model                  string            `yaml:"model"`
	Effort                 string            `yaml:"effort"`          // low | medium | high | xhigh | max
	PermissionMode         string            `yaml:"permission_mode"` // bypassPermissions | dontAsk (default) | plan | auto
	ExtraArgs              []string          `yaml:"extra_args"`
	Env                    map[string]string `yaml:"env"`
}

type OpenCodeConfig struct {
	Binary    string            `yaml:"binary"`
	Model     string            `yaml:"model"` // provider/model or provider/model#variant
	AgentName string            `yaml:"agent_name"`
	ExtraArgs []string          `yaml:"extra_args"`
	Env       map[string]string `yaml:"env"`
}

type ObservabilityConfig struct {
	HealthAddr string `yaml:"health_addr"` // loopback HTTP endpoint e.g. "127.0.0.1:18900" (empty or "off" disables)
}

type LoggingConfig struct {
	Level      string `yaml:"level"` // debug | info | warn | error
	File       string `yaml:"file"`
	MaxSizeMB  int    `yaml:"max_size_mb"`
	MaxBackups int    `yaml:"max_backups"`
}

var envPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// ExpandEnvVars replaces ${VAR} placeholders using current environment values.
func ExpandEnvVars(raw []byte) []byte {
	return envPattern.ReplaceAllFunc(raw, func(match []byte) []byte {
		sub := envPattern.FindSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		if val, ok := os.LookupEnv(string(sub[1])); ok {
			return []byte(val)
		}
		return match
	})
}

// ExpandHome replaces a leading "~/" or "~\" with the current user's home dir.
func ExpandHome(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return filepath.Clean(p)
}

func boolPtr(v bool) *bool { return &v }

func (c *Config) WorkOnlyEnabled() bool {
	return c.WorkOnly == nil || *c.WorkOnly
}

func (c *Config) ShowFooterEnabled() bool {
	return c.ShowFooter == nil || *c.ShowFooter
}

func (c *Config) IsTrustedGroupMode() bool {
	return strings.EqualFold(strings.TrimSpace(c.GroupMode), "trusted")
}

func DefaultConfig() *Config {
	return &Config{
		AdminGroupTakeover:      false,
		AdminTakeoverMaxMinutes: DefaultAdminTakeoverMaxMinutes,
		DataDir:                 ExpandHome("~/.wecom-agent-dock"),
		DMPolicy:                DefaultDMPolicy,
		GroupMode:               DefaultGroupMode,
		DefaultAgent:            DefaultAgent,
		DefaultRole:             DefaultRole,
		WorkOnly:                boolPtr(true),
		MentionMode:             DefaultMentionMode,
		ShowFooter:              boolPtr(true),
		Repos:                   map[string]string{},
		Concurrency: ConcurrencyConfig{
			MergeWindowMS:           2500,
			MaxGlobal:               DefaultMaxGlobal,
			MaxPerGroup:             DefaultMaxPerGroup,
			MaxQueuePerUser:         DefaultMaxQueuePerUser,
			QueueTimeoutSeconds:     DefaultQueueTimeoutSec,
			TurnTimeoutSeconds:      DefaultTurnTimeoutSec,
			RateLimitPerMin:         DefaultRateLimitPerMin,
			ProgressIntervalSeconds: DefaultProgressInterval,
			BackgroundAfterSeconds:  DefaultBackgroundAfter,
			MaxWarmSessions:         DefaultMaxWarmSessions,
			WarmIdleMinutes:         DefaultWarmIdleMinutes,
		},
		Sync: SyncConfig{
			TTLMinutes:         DefaultSyncTTLMinutes,
			CleanupTmpDays:     DefaultCleanupTmpDays,
			CleanupSessionDays: DefaultCleanupSessDays,
			SessionIdleMinutes: DefaultSessionIdleMins,
			SessionMaxTurns:    DefaultSessionMaxTurns,
		},
		Agents: AgentsConfig{
			Codex: CodexConfig{
				Binary:      "codex",
				SandboxMode: "read-only",
			},
			Claude: ClaudeConfig{
				Binary:         "claude",
				PermissionMode: "dontAsk",
			},
			Pi:        NativeCLIConfig{Binary: "pi"},
			DSH:       NativeCLIConfig{Binary: "dsh"},
			WorkBuddy: NativeCLIConfig{Binary: "codebuddy"},
			ZCode:     NativeCLIConfig{Binary: "zcode"},
			OpenCode: OpenCodeConfig{
				Binary: "opencode",
			},
		},
		Observability: ObservabilityConfig{
			HealthAddr: DefaultHealthAddr,
		},
		Logging: LoggingConfig{
			Level:      "info",
			MaxSizeMB:  DefaultLogMaxSizeMB,
			MaxBackups: DefaultLogMaxBackups,
		},
	}
}

// LoadPolicy expands configured local packs, without opening credentials files,
// connecting to any service or touching the bot's database.
func LoadPolicy(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}
	cfg, err := Parse(raw)
	if err != nil {
		return nil, err
	}
	if cfg.NativeGroupMode() == "" {
		if err := cfg.loadSkillPacks(filepath.Dir(path)); err != nil {
			return nil, err
		}
	}
	return cfg, nil
}

func Load(path string) (*Config, error) {
	revision := fileRevision(path)
	cfg, err := LoadPolicy(path)
	if err != nil {
		return nil, err
	}
	cfg.LoadedFiles = FileRevisions{Config: revision, Credentials: cfg.credentialRevision(filepath.Dir(path))}
	for i := range cfg.Bots {
		if err := cfg.Bots[i].loadCredentials(filepath.Dir(path)); err != nil {
			return nil, fmt.Errorf("机器人 #%d 的凭据异常，%w。请在管理中心选 4 → 2 核对或恢复凭据", i+1, err)
		}
	}
	return cfg, nil
}

func Parse(raw []byte) (*Config, error) {
	cfg := DefaultConfig()
	var doc yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&doc); err != nil {
		return nil, errors.New("config: YAML 为空或格式错误")
	}
	if dec.Decode(&yaml.Node{}) != io.EOF {
		return nil, errors.New("config: 请只保留一份 YAML 配置")
	}
	// Parse the structure first. A backslash, quote, #, or embedded newline
	// from the environment must remain data, never a new YAML directive.
	cfg.BotCredentialsFromEnv = rememberBotKeys(&doc)
	expandValues(&doc)
	if err := doc.Decode(cfg); err != nil {
		// yaml.TypeError includes snippets of the input and expanded credentials.
		return nil, errors.New("config: invalid YAML field type or duplicate key")
	}
	if err := checkFields(&doc); err != nil {
		return nil, err
	}
	if err := cfg.checkModes(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.DefaultAgent) != "" && NormalizeAgent(cfg.DefaultAgent) == "" {
		return nil, errors.New("config: unknown default_agent")
	}
	for i, bot := range cfg.Bots {
		if strings.TrimSpace(bot.DefaultAgent) != "" && NormalizeAgent(bot.DefaultAgent) == "" {
			return nil, fmt.Errorf("机器人 #%d 的 default_agent 无效，请核对引擎名称", i+1)
		}
	}
	cfg.ApplyDefaults()
	if cfg.NativeGroupMode() != "" {
		cfg.selectNativeTools()
	}
	return cfg, nil
}

func (c *Config) ApplyDefaults() {
	c.Access.WeComCLI = ExpandHome(c.Access.WeComCLI)
	if strings.TrimSpace(c.DataDir) == "" {
		c.DataDir = ExpandHome("~/.wecom-agent-dock")
	} else {
		c.DataDir = ExpandHome(c.DataDir)
	}
	if strings.TrimSpace(c.ProjectRoot) != "" {
		c.ProjectRoot = ExpandHome(c.ProjectRoot)
	}
	c.DMPolicy = normalizeDMPolicy(c.DMPolicy)
	switch strings.ToLower(strings.TrimSpace(c.GroupMode)) {
	case "trusted", "restricted", string(Native), string(NativeFull):
		c.GroupMode = strings.ToLower(strings.TrimSpace(c.GroupMode))
	default:
		c.GroupMode = DefaultGroupMode
	}
	c.DefaultAgent = NormalizeAgent(c.DefaultAgent)
	if c.DefaultAgent == "" {
		c.DefaultAgent = DefaultAgent
	}
	c.DefaultRole = NormalizeRole(c.DefaultRole)
	if c.DefaultRole == "" {
		c.DefaultRole = DefaultRole
	}
	if c.WorkOnly == nil {
		c.WorkOnly = boolPtr(true)
	}
	if c.ShowFooter == nil {
		c.ShowFooter = boolPtr(true)
	}
	switch strings.ToLower(strings.TrimSpace(c.MentionMode)) {
	case "always", "detached", "never":
		c.MentionMode = strings.ToLower(strings.TrimSpace(c.MentionMode))
	default:
		c.MentionMode = DefaultMentionMode
	}
	if c.Repos == nil {
		c.Repos = map[string]string{}
	}
	for k, v := range c.Repos {
		c.Repos[k] = ExpandHome(v)
	}

	if c.Concurrency.MaxGlobal <= 0 {
		c.Concurrency.MaxGlobal = DefaultMaxGlobal
	}
	if c.Concurrency.MaxPerGroup <= 0 {
		c.Concurrency.MaxPerGroup = DefaultMaxPerGroup
	}
	if c.Concurrency.MaxPerGroup > c.Concurrency.MaxGlobal {
		c.Concurrency.MaxPerGroup = c.Concurrency.MaxGlobal
	}
	if c.Concurrency.MaxQueuePerUser <= 0 {
		c.Concurrency.MaxQueuePerUser = DefaultMaxQueuePerUser
	}
	if c.Concurrency.QueueTimeoutSeconds == 0 {
		c.Concurrency.QueueTimeoutSeconds = DefaultQueueTimeoutSec
	}
	if c.Concurrency.TurnTimeoutSeconds == 0 {
		c.Concurrency.TurnTimeoutSeconds = DefaultTurnTimeoutSec
	}
	if c.Concurrency.RateLimitPerMin <= 0 {
		c.Concurrency.RateLimitPerMin = DefaultRateLimitPerMin
	}
	if c.Concurrency.ProgressIntervalSeconds <= 0 {
		c.Concurrency.ProgressIntervalSeconds = DefaultProgressInterval
	}
	if c.Concurrency.BackgroundAfterSeconds == 0 {
		c.Concurrency.BackgroundAfterSeconds = DefaultBackgroundAfter
	}
	if c.Concurrency.MaxWarmSessions < 0 {
		c.Concurrency.MaxWarmSessions = DefaultMaxWarmSessions
	}
	if c.Concurrency.WarmIdleMinutes <= 0 {
		c.Concurrency.WarmIdleMinutes = DefaultWarmIdleMinutes
	}

	if c.Sync.TTLMinutes < 0 {
		c.Sync.TTLMinutes = DefaultSyncTTLMinutes
	}
	if c.Sync.CleanupTmpDays <= 0 {
		c.Sync.CleanupTmpDays = DefaultCleanupTmpDays
	}
	if c.Sync.CleanupSessionDays <= 0 {
		c.Sync.CleanupSessionDays = DefaultCleanupSessDays
	}
	if c.Sync.SessionIdleMinutes < 0 {
		c.Sync.SessionIdleMinutes = DefaultSessionIdleMins
	}
	if c.Sync.SessionMaxTurns < 0 {
		c.Sync.SessionMaxTurns = DefaultSessionMaxTurns
	}

	if strings.TrimSpace(c.Agents.Codex.Binary) == "" {
		c.Agents.Codex.Binary = "codex"
	}
	if strings.TrimSpace(c.Agents.Codex.SandboxMode) == "" {
		c.Agents.Codex.SandboxMode = "read-only"
	}
	if strings.TrimSpace(c.Agents.Codex.CodexHome) != "" {
		c.Agents.Codex.CodexHome = ExpandHome(c.Agents.Codex.CodexHome)
	}
	if strings.TrimSpace(c.Agents.Claude.Binary) == "" {
		c.Agents.Claude.Binary = "claude"
	}
	if strings.TrimSpace(c.Agents.Claude.PermissionMode) == "" {
		c.Agents.Claude.PermissionMode = "dontAsk"
	}
	for agent, binary := range map[*NativeCLIConfig]string{
		&c.Agents.Pi: "pi", &c.Agents.DSH: "dsh", &c.Agents.WorkBuddy: "codebuddy", &c.Agents.ZCode: "zcode",
	} {
		if strings.TrimSpace(agent.Binary) == "" {
			agent.Binary = binary
		}
	}
	if strings.TrimSpace(c.Agents.OpenCode.Binary) == "" {
		c.Agents.OpenCode.Binary = "opencode"
	}
	if strings.TrimSpace(c.Logging.Level) == "" {
		c.Logging.Level = "info"
	}
	if strings.TrimSpace(c.Logging.File) != "" {
		c.Logging.File = ExpandHome(c.Logging.File)
	}
	if c.Logging.MaxSizeMB <= 0 {
		c.Logging.MaxSizeMB = DefaultLogMaxSizeMB
	}
	if c.Logging.MaxBackups <= 0 {
		c.Logging.MaxBackups = DefaultLogMaxBackups
	}
	if strings.EqualFold(strings.TrimSpace(c.Observability.HealthAddr), "off") {
		c.Observability.HealthAddr = ""
	}

	for i := range c.Bots {
		if strings.TrimSpace(c.Bots[i].Name) == "" {
			c.Bots[i].Name = fmt.Sprintf("bot-%d", i+1)
		}
		if strings.TrimSpace(c.Bots[i].WSURL) == "" {
			c.Bots[i].WSURL = DefaultWSURL
		}
		if a := NormalizeAgent(c.Bots[i].DefaultAgent); a != "" {
			c.Bots[i].DefaultAgent = a
		} else {
			c.Bots[i].DefaultAgent = c.DefaultAgent
		}
	}
}

var (
	validMCPNamePattern    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,63}$`)
	validSkillPatternRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}\*?$`)
	validEnvVarNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
)

// ValidSkillPattern reports whether pattern is a valid exact skill name or a
// trailing-wildcard prefix pattern (e.g. "ops-git-*"). Empty strings, lone
// "*", internal wildcards, path separators, dot-dot segments, and leading dots
// are rejected.
func ValidSkillPattern(pattern string) bool {
	if pattern == "" || strings.Contains(pattern, "..") {
		return false
	}
	return validSkillPatternRe.MatchString(pattern)
}

// MatchSkillPattern checks whether skill name matches any valid pattern in
// patterns (case-insensitive exact match or trailing "*" prefix match).
// Invalid skill names or invalid patterns never match.
func MatchSkillPattern(name string, patterns []string) bool {
	if name == "" || len(patterns) == 0 || strings.TrimSpace(name) != name ||
		strings.HasPrefix(name, ".") || strings.Contains(name, "..") || strings.ContainsAny(name, `/\*`) {
		return false
	}
	lowName := strings.ToLower(name)
	for _, pat := range patterns {
		if !ValidSkillPattern(pat) {
			continue
		}
		lowPat := strings.ToLower(pat)
		if strings.HasSuffix(lowPat, "*") {
			if strings.HasPrefix(lowName, lowPat[:len(lowPat)-1]) {
				return true
			}
		} else if lowName == lowPat {
			return true
		}
	}
	return false
}

// SkillExcluded supports both the original bare prefixes and documented
// trailing stars. An exclusion always takes precedence over a grant.
func SkillExcluded(name string, prefixes []string) bool {
	name = strings.ToLower(name)
	for _, raw := range prefixes {
		p := strings.ToLower(strings.TrimSpace(raw))
		if p != "" && strings.HasPrefix(name, strings.TrimSuffix(p, "*")) {
			return true
		}
	}
	return false
}

// ValidEnvVarName reports whether name is a valid environment variable identifier.
func ValidEnvVarName(name string) bool {
	return validEnvVarNamePattern.MatchString(name)
}

func validMCPServerName(name string) bool {
	return validMCPNamePattern.MatchString(name) && !strings.Contains(name, "__")
}

// AllowedBearer restricts an MCP server's bearer token variable to a
// server-scoped name derived from the server identifier, preventing unrelated
// secrets (such as bot credentials or another server's token) from being
// exposed to restricted agent subprocesses.
func AllowedBearer(name, key string) bool {
	if !validMCPServerName(name) || key == "" {
		return false
	}
	prefix := strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
	switch key {
	case prefix + "_TOKEN", prefix + "_MCP_TOKEN", prefix + "_API_TOKEN", prefix + "_BEARER_TOKEN":
		return true
	default:
		return false
	}
}

// ReadOnlyMCPBearerEnvVars returns deduplicated, sorted bearer token environment
// variable names across all configured read_only_mcp servers (names only, never values),
// used to strip upstream credentials from scoped CLI subprocess environments even when
// a server is unselected or no MCP is mounted for the current turn.
func (c *Config) ReadOnlyMCPBearerEnvVars() []string {
	if c == nil || len(c.ReadOnlyMCP) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(c.ReadOnlyMCP))
	out := make([]string, 0, len(c.ReadOnlyMCP))
	for _, srv := range c.ReadOnlyMCP {
		k := strings.TrimSpace(srv.BearerEnv)
		if k == "" {
			continue
		}
		norm := strings.ToUpper(k)
		if _, ok := seen[norm]; ok {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, k)
	}
	slicesSortStrings(out)
	return out
}

func slicesSortStrings(ss []string) {
	for i := 1; i < len(ss); i++ {
		for j := i; j > 0 && ss[j] < ss[j-1]; j-- {
			ss[j], ss[j-1] = ss[j-1], ss[j]
		}
	}
}

// SelectReadOnlyMCP filters configured read-only MCP servers for a restricted
// turn: servers without scopes are always included; scoped servers are included
// when any scope token matches the group context/branch or current question.
func (c *Config) SelectReadOnlyMCP(contextText, questionText string) map[string]ReadOnlyServer {
	if len(c.ReadOnlyMCP) == 0 {
		return nil
	}
	haystack := strings.ToLower(contextText + "\n" + questionText)
	out := make(map[string]ReadOnlyServer, len(c.ReadOnlyMCP))
	for name, srv := range c.ReadOnlyMCP {
		if len(srv.Scopes) == 0 {
			out[name] = srv
			continue
		}
		for _, sc := range srv.Scopes {
			if MatchesScopeToken(haystack, strings.ToLower(strings.TrimSpace(sc))) {
				out[name] = srv
				break
			}
		}
	}
	return out
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

// MatchesScopeToken checks whether tokenLower appears in haystackLower with
// ASCII alphanumeric word boundaries so tokens like "sit1" never match "sit10".
func MatchesScopeToken(haystackLower, tokenLower string) bool {
	return ScopeIndex(haystackLower, tokenLower) >= 0
}

// ScopeIndex returns the first matching whole scope token in a lower-case string.
func ScopeIndex(haystackLower, tokenLower string) int {
	if tokenLower == "" || haystackLower == "" {
		return -1
	}
	startAlphaNum := isASCIIAlphaNum(tokenLower[0])
	endAlphaNum := isASCIIAlphaNum(tokenLower[len(tokenLower)-1])
	offset := 0
	for offset <= len(haystackLower)-len(tokenLower) {
		idx := strings.Index(haystackLower[offset:], tokenLower)
		if idx < 0 {
			return -1
		}
		pos := offset + idx
		beforeOK := !startAlphaNum || pos == 0 || !isASCIIAlphaNum(haystackLower[pos-1])
		end := pos + len(tokenLower)
		afterOK := !endAlphaNum || end == len(haystackLower) || !isASCIIAlphaNum(haystackLower[end])
		if beforeOK && afterOK {
			return pos
		}
		offset = pos + 1
	}
	return -1
}

func (c *Config) ValidateForRun() error {
	return c.validateForRun(nil)
}

func (c *Config) validateForRun(pendingRepair map[int]bool) error {
	if err := c.Agents.validateModels(); err != nil {
		return err
	}
	if err := c.validateTrustedQueries(); err != nil {
		return err
	}
	if err := c.validateAccess(); err != nil {
		return err
	}
	if c.AdminTakeoverMaxMinutes < 1 || c.AdminTakeoverMaxMinutes > 60 {
		return errors.New("config: admin_takeover_max_minutes must be 1..60")
	}
	for _, prefix := range c.TrustedSkillExcludePrefixes {
		if prefix != "*" && !ValidSkillPattern(prefix) {
			return fmt.Errorf("config: invalid trusted_skill_exclude_prefixes entry %q", prefix)
		}
	}
	for _, pat := range c.PrivilegedSkills {
		if !ValidSkillPattern(pat) {
			return fmt.Errorf("config: invalid privileged_skills pattern %q", pat)
		}
	}
	for _, pat := range c.DelegableSkills {
		if !ValidSkillPattern(pat) {
			return fmt.Errorf("config: invalid delegable_skills pattern %q", pat)
		}
	}
	for _, envName := range c.TrustedDropEnvVars {
		if !ValidEnvVarName(envName) {
			return fmt.Errorf("config: invalid trusted_drop_env_vars entry %q", envName)
		}
	}
	seenAliases := map[string]bool{}
	for alias, dir := range c.Repos {
		key := strings.ToLower(strings.TrimSpace(alias))
		if key == "" || seenAliases[key] || strings.TrimSpace(dir) == "" || key != strings.ToLower(alias) || !filepath.IsLocal(key) || strings.ContainsAny(key, "/\\:") || strings.HasPrefix(key, ".") {
			return errors.New("config: repos requires unique local aliases and non-empty paths")
		}
		seenAliases[key] = true
	}
	for _, pattern := range c.RepoPatterns {
		if !strings.Contains(pattern, "{name}") || !filepath.IsLocal(pattern) {
			return errors.New("config: repo_patterns requires relative paths containing {name}")
		}
	}
	if n := c.Concurrency.QueueTimeoutSeconds; n < 0 || int64(n) > MaxTimeoutSec {
		return errors.New("config: invalid concurrency.queue_timeout_seconds")
	}
	if n := c.Concurrency.TurnTimeoutSeconds; n < 0 || int64(n) > MaxTimeoutSec {
		return errors.New("config: invalid concurrency.turn_timeout_seconds")
	}
	if n := c.Concurrency.BackgroundAfterSeconds; n < 0 || n > 540 {
		return errors.New("config: background_after_seconds 必须在 1~540 秒之间，0 使用默认值")
	}
	if c.Concurrency.MergeWindowMS < 0 || c.Concurrency.MergeWindowMS > 3000 {
		return errors.New("config: merge_window_ms must be 0..3000")
	}
	if addr := strings.TrimSpace(c.Observability.HealthAddr); addr != "" && !strings.EqualFold(addr, "off") {
		host, port, err := net.SplitHostPort(addr)
		if err != nil || strings.TrimSpace(port) == "" {
			return fmt.Errorf("config: invalid observability.health_addr %q: must be host:port", c.Observability.HealthAddr)
		}
		if host != "127.0.0.1" && host != "localhost" && host != "::1" {
			return fmt.Errorf("config: observability.health_addr %q must bind to loopback (127.0.0.1 / localhost / ::1)", c.Observability.HealthAddr)
		}
	}
	if len(c.Bots) == 0 {
		return errors.New("配置中 bots 至少需要一个机器人")
	}
	for name, description := range c.ReadOnlySkills {
		if !filepath.IsLocal(name) || strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789_-") != "" || strings.TrimSpace(description) == "" {
			return errors.New("config: invalid read_only_skills entry")
		}
		root := filepath.Join(c.DataDir, "skills", name)
		for _, path := range []string{filepath.Dir(root), root, filepath.Join(root, "SKILL.md")} {
			info, err := os.Lstat(path)
			if err != nil || info.Mode()&os.ModeSymlink != 0 || (path == filepath.Join(root, "SKILL.md") && !info.Mode().IsRegular()) {
				return fmt.Errorf("config: invalid or missing local skill %s", name)
			}
		}
	}
	for name, patterns := range c.ReadOnlySkillTriggers {
		if !filepath.IsLocal(name) || strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789_-") != "" {
			return errors.New("config: invalid read_only_skill_triggers entry")
		}
		for _, p := range patterns {
			if strings.TrimSpace(p) == "" {
				return errors.New("config: empty read_only_skill_triggers pattern")
			}
		}
	}
	for name, server := range c.ReadOnlyMCP {
		if err := server.Validate(name); err != nil {
			return err
		}
	}
	seenName := make(map[string]bool)
	seenID := make(map[string]bool, len(c.Bots))
	for i, b := range c.Bots {
		if b.WSURL != "" && !validEndpoint(b.WSURL, "ws") {
			return fmt.Errorf("机器人 #%d 的 ws_url 需要 WSS 长连接地址，仅回环地址可使用 WS", i+1)
		}
		if seenName[b.Name] {
			return fmt.Errorf("机器人 #%d 的显示名重复，请在管理中心选 4 → 1 修改", i+1)
		}
		seenName[b.Name] = true
		if pendingRepair[i] {
			continue
		}
		if strings.TrimSpace(b.BotID) == "" || envPattern.MatchString(b.BotID) {
			return fmt.Errorf("机器人 #%d 未填写 bot_id 或环境变量未生效，请核对配置来源", i+1)
		}
		if strings.TrimSpace(b.BotSecret) == "" || envPattern.MatchString(b.BotSecret) {
			return fmt.Errorf("机器人 #%d 未填写 bot_secret 或环境变量未生效，请核对配置来源", i+1)
		}
		if seenID[b.BotID] {
			return fmt.Errorf("机器人 #%d 的 bot_id 重复，请在管理中心选 4 → 2 核对凭据", i+1)
		}
		seenID[b.BotID] = true
	}
	return nil
}

func (c *Config) ResolveRepoAlias(alias string) (string, bool) {
	trimmed := strings.TrimSpace(alias)
	if trimmed == "" {
		return "", false
	}
	for k, v := range c.Repos {
		if strings.EqualFold(k, trimmed) {
			return v, true
		}
	}
	if c.ProjectRoot != "" && filepath.IsLocal(trimmed) && !strings.ContainsAny(trimmed, `/\:`) && !strings.HasPrefix(trimmed, ".") {
		candidates := []string{filepath.Join(c.ProjectRoot, trimmed)}
		for _, pattern := range c.RepoPatterns {
			rel := strings.ReplaceAll(pattern, "{name}", trimmed)
			if filepath.IsLocal(rel) {
				candidates = append(candidates, filepath.Join(c.ProjectRoot, rel))
			}
		}
		for _, cand := range candidates {
			if info, err := os.Lstat(cand); err == nil && info.IsDir() && info.Mode()&(os.ModeSymlink|os.ModeIrregular) == 0 {
				root, e1 := filepath.EvalSymlinks(c.ProjectRoot)
				real, e2 := filepath.EvalSymlinks(cand)
				if e1 != nil || e2 != nil {
					continue
				}
				if rel, e := filepath.Rel(root, real); e == nil && filepath.IsLocal(rel) && rel != "." {
					return filepath.Clean(cand), true
				}
			}
		}
	}
	return "", false
}

func NormalizeAgent(raw string) string {
	name := strings.ToLower(strings.TrimSpace(raw))
	switch name {
	case "codex", "gpt":
		return "codex"
	case "claude", "claude-code", "claudecode", "cc":
		return "claude"
	case "pi", "dsh", "zcode":
		return name
	case "workbuddy", "codebuddy":
		return "workbuddy"
	case "opencode", "oc":
		return "opencode"
	default:
		return ""
	}
}

func NormalizeRole(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "dev", "tech", "研发", "技术":
		return "dev"
	case "pm", "product", "产品", "业务":
		return "pm"
	case "qa", "test", "测试":
		return "qa"
	default:
		return ""
	}
}

func normalizeDMPolicy(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "open", "allowlist", "admin_only":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return DefaultDMPolicy
	}
}

// Validate performs the same local server checks for diagnostics and startup.
// It never opens an upstream connection.
func (server ReadOnlyServer) Validate(name string) error {
	if !validMCPServerName(name) || strings.EqualFold(name, "dock_read") {
		return errors.New("config: invalid read_only_mcp server name")
	}
	if !validEndpoint(server.URL, "http") || len(server.Tools) == 0 {
		return fmt.Errorf("config: read_only_mcp.%s 需要 HTTPS 地址和明确的工具列表，仅回环地址可使用 HTTP", name)
	}
	if k := server.BearerEnv; k != "" && (!AllowedBearer(name, k) || strings.TrimSpace(os.Getenv(k)) == "") {
		return errors.New("config: unsupported or missing read_only_mcp bearer environment variable")
	}
	for _, sc := range server.Scopes {
		if strings.TrimSpace(sc) == "" {
			return errors.New("config: empty read_only_mcp scope")
		}
	}
	for _, tool := range server.Tools {
		if UnsafeMCPTool(tool) {
			return fmt.Errorf("config: %s contains a tool that is not allowed in read_only_mcp", name)
		}
	}
	seenTools := map[string]bool{}
	for _, tool := range append(append([]string{}, server.Tools...), server.DisabledTools...) {
		if seenTools[tool] {
			return errors.New("config: duplicate or conflicting MCP tool")
		}
		seenTools[tool] = true
		if tool == "" || strings.Contains(tool, "__") || strings.Trim(tool, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") != "" {
			return errors.New("config: exact MCP tool names required")
		}
	}

	return nil
}
