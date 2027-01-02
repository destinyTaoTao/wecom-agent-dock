package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/subprocess"
)

var _ DescribedAdapter = (*ClaudeAdapter)(nil)

type ClaudeAdapter struct {
	mu        sync.RWMutex
	cfg       config.ClaudeConfig
	codexHome string
}

func NewClaudeAdapter(cfg config.ClaudeConfig) *ClaudeAdapter {
	return &ClaudeAdapter{cfg: cfg}
}

func (a *ClaudeAdapter) getConfig() config.ClaudeConfig {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.cfg
}

func (a *ClaudeAdapter) getState() (config.ClaudeConfig, string) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.cfg, a.codexHome
}

func (a *ClaudeAdapter) ApplyConfig(cfg config.AgentsConfig) {
	a.mu.Lock()
	a.cfg = cfg.Claude
	a.codexHome = cfg.Codex.CodexHome
	a.mu.Unlock()
}

func (a *ClaudeAdapter) snapshotForTurn() Adapter {
	cfg, codexHome := a.getState()
	return &ClaudeAdapter{cfg: cfg, codexHome: codexHome}
}

func (a *ClaudeAdapter) UpdateConfig(cfg config.ClaudeConfig) {
	a.mu.Lock()
	a.cfg = cfg
	a.mu.Unlock()
}

func (a *ClaudeAdapter) Name() string        { return "claude" }
func (a *ClaudeAdapter) DisplayName() string { return "Claude Code" }
func (a *ClaudeAdapter) Aliases() []string   { return []string{"claude-code", "claudecode", "cc"} }

func (a *ClaudeAdapter) WithSelection(s Selection) Adapter {
	cfg, codexHome := a.getState()
	cfg.Model, cfg.Effort = override(s.Model, cfg.Model), override(s.Effort, cfg.Effort)
	return &ClaudeAdapter{cfg: cfg, codexHome: codexHome}
}

func (a *ClaudeAdapter) ResolveProfile(model, effort string) Profile {
	cfg := a.getConfig()
	mode := override(cfg.PermissionMode, "dontAsk")
	adminMode := fmt.Sprintf("`%s` · 本机原生 MCP", mode)
	if cfg.AdminInjectReadOnlyMCP {
		adminMode += " + 附加 read_only_mcp"
	}
	return Profile{
		Model:             override(model, cfg.Model),
		Effort:            override(effort, cfg.Effort),
		AdminMode:         adminMode,
		InjectReadOnlyMCP: cfg.AdminInjectReadOnlyMCP,
	}
}

func (a *ClaudeAdapter) ExecutionPolicy() any {
	c, codexHome := a.getState()
	c.Model, c.Effort = "", ""
	if home := strings.TrimSpace(codexHome); home != "" {
		return struct {
			Claude    config.ClaudeConfig
			CodexHome string
		}{
			Claude:    c,
			CodexHome: home,
		}
	}
	return c
}

func (a *ClaudeAdapter) Capabilities() Capabilities {
	return Capabilities{
		SupportsDraft:        true,
		NativeSystemPrompt:   true,
		PersistentSession:    true,
		SupportsWorkspaceMCP: true,
		SupportsScopedMCP:    true,
		SupportsTrustedGroup: true,
		SupportsNativeGroup:  true,
	}
}

func (a *ClaudeAdapter) Check(ctx context.Context) CheckStatus {
	return a.CheckScope(ctx, SurfaceScoped, nil)
}

func (a *ClaudeAdapter) CheckScope(ctx context.Context, surface CheckSurface, cfg *config.Config) CheckStatus {
	acfg := a.getConfig()
	st := CheckBinaryVersion(ctx, a.Name(), acfg.Binary)
	switch surface {
	case SurfaceAdminDM:
		flags := extractCheckFlags(a.coreArgs(acfg, TurnRequest{ThreadID: "probe", PromptInput: PromptInput{IsAdmin: true}}, "", false, false))
		return checkFlags(ctx, st, "", flags...)
	case SurfaceGroup:
		if cfg != nil {
			if mode := cfg.NativeGroupMode(); mode != "" {
				var raw []string
				if cfg.DMPolicy != config.DefaultDMPolicy {
					raw = append(raw, a.coreArgs(acfg, TurnRequest{ThreadID: "probe", PromptInput: PromptInput{IsGroup: true}}, "", false, false)...)
				}
				raw = append(raw, a.coreArgs(acfg, TurnRequest{ThreadID: "probe", NativeMode: mode, PromptInput: PromptInput{IsGroup: true}}, "", false, false)...)
				return checkFlags(ctx, st, "", extractCheckFlags(raw)...)
			}
			if cfg.IsTrustedGroupMode() {
				raw := a.coreArgs(acfg, TurnRequest{ThreadID: "probe", TrustedGroup: true, PromptInput: PromptInput{IsGroup: true, TrustedGroup: true}}, "", false, false)
				if cfg.DMPolicy != config.DefaultDMPolicy {
					raw = append(raw, a.coreArgs(acfg, TurnRequest{ThreadID: "probe", PromptInput: PromptInput{IsGroup: true}}, "", false, false)...)
				}
				return checkFlags(ctx, st, "", extractCheckFlags(raw)...)
			}
		}
		fallthrough
	default:
		flags := extractCheckFlags(a.coreArgs(acfg, TurnRequest{ThreadID: "probe", PromptInput: PromptInput{IsGroup: true}}, "", false, false))
		return checkFlags(ctx, st, "", flags...)
	}
}

func (a *ClaudeAdapter) CredentialSpec(cfg *config.Config, userHome string) CredentialSpec {
	acfg := a.getConfig()
	var paths []string
	if userHome != "" {
		paths = appendCredentialFiles(paths, filepath.Join(userHome, ".claude"), "settings.json", ".credentials.json")
	}
	paths = appendCredentialFiles(paths, os.Getenv("CLAUDE_CONFIG_DIR"), "settings.json", ".credentials.json")
	for name, home := range acfg.Env {
		if envKeyNorm(name) == "CLAUDE_CONFIG_DIR" {
			paths = appendCredentialFiles(paths, home, "settings.json", ".credentials.json")
		}
	}
	spec := CredentialSpec{Env: acfg.Env, Paths: paths}
	if cfg != nil && userHome != "" {
		login := hasRegularNonEmptyFile(filepath.Join(userHome, ".claude", ".credentials.json"))
		spec.NeedLinks = login || cfg.IsTrustedGroupMode()
		if acfg.UseModelSettings {
			if _, err := readSafeClaudeModelEnv(userHome, false); err != nil {
				spec.Warnings = append(spec.Warnings, "Claude Code 已启用 use_model_settings，但 "+err.Error()+"。使用 CLI 自带登录时可关闭此项。")
			}
		} else if !login && os.Getenv("ANTHROPIC_API_KEY") == "" && os.Getenv("ANTHROPIC_AUTH_TOKEN") == "" {
			spec.Warnings = append(spec.Warnings, "Claude Code 未检测到登录文件或认证环境变量。请确认系统钥匙串，使用 settings.json 的模型认证时开启 use_model_settings。")
		}
	}
	return spec
}

func (a *ClaudeAdapter) effectiveModel(req TurnRequest) string {
	if m := strings.TrimSpace(req.Model); m != "" {
		return m
	}
	return strings.TrimSpace(a.getConfig().Model)
}

func (a *ClaudeAdapter) buildBaseArgs(req TurnRequest, promptFile string, bidirectional bool) []string {
	return a.buildBaseArgsWithMCP(req, promptFile, "", bidirectional)
}

func (a *ClaudeAdapter) coreArgs(cfg config.ClaudeConfig, req TurnRequest, mcpFile string, bidirectional, includeMCP bool) []string {
	args := []string{
		"-p",
		"--output-format", "stream-json",
		"--include-partial-messages",
		"--verbose",
	}
	if !req.nativeGroup() {
		args = append(args, "--no-chrome", "--exclude-dynamic-system-prompt-sections")
	}
	if bidirectional {
		args = append(args, "--input-format", "stream-json")
	}

	permMode := strings.TrimSpace(cfg.PermissionMode)
	if req.nativeGroup() {
		if req.NativeMode == config.NativeFull {
			args = append(args, "--dangerously-skip-permissions")
		}
	} else if req.scoped() {
		args = append(args, "--strict-mcp-config", "--permission-mode", "dontAsk", "--permission-prompts", "none")
		if req.draftRoot != "" {
			args = append(args, "--tools", "", "--no-session-persistence")
		} else {
			args = append(args, "--tools", strings.Join(req.claudeReadTools(), ","))
		}
		if req.restricted() {
			args = append(args, "--restricted", "--disable-slash-commands")
		} else {
			// --restricted also removes native skills. Source only the isolated
			// user settings and never run project hooks or ambient plugins.
			args = append(args, "--setting-sources", "user", "--settings", "{\"disableAllHooks\":true,\"permissions\":{\"blockReadsOutsideWorkingDirectories\":true}}")
		}
		if includeMCP && req.draftRoot == "" {
			args = append(args, req.claudeMCPArgs(mcpFile)...)
		}
	} else {
		if permMode == "" {
			permMode = "dontAsk"
		}
		if strings.EqualFold(permMode, "bypassPermissions") || strings.EqualFold(permMode, "yolo") {
			args = append(args, "--dangerously-skip-permissions")
		} else {
			args = append(args, "--permission-mode", permMode)
		}
		if includeMCP && len(req.ReadOnlyMCP) > 0 {
			mcpRef := strings.TrimSpace(mcpFile)
			if mcpRef == "" {
				if raw, ok := req.claudeMCPJSON(); ok {
					mcpRef = string(raw)
				}
			}
			if mcpRef != "" {
				args = append(args, "--mcp-config", mcpRef)
			}
		}
	}

	if strings.TrimSpace(req.ThreadID) != "" {
		args = append(args, "--resume", req.ThreadID)
	}
	if model := override(req.Model, cfg.Model); model != "" {
		args = append(args, "--model", model)
	}
	if effort := override(req.Effort, cfg.Effort); effort != "" {
		args = append(args, "--effort", effort)
	}
	return args
}

func (a *ClaudeAdapter) buildBaseArgsWithMCP(req TurnRequest, promptFile, mcpFile string, bidirectional bool) []string {
	cfg, codexHome := a.getState()
	args := a.coreArgs(cfg, req, mcpFile, bidirectional, true)

	addDirs := append(append([]string{req.GroupDir}, req.ExtraDirs...), req.SkillDirs...)
	if req.nativeGroup() {
		// Grant access to group docs/attachments and extra bound repos without
		// injecting staged SkillDirs (native CLIs discover host skills themselves).
		addDirs = append([]string{req.GroupDir}, req.ExtraDirs...)
	} else if req.scoped() {
		addDirs = nil
		if req.trustedOperator() {
			addDirs = req.trustedSkillAddDirsFrom(codexHome)
		}
	}
	args = appendCLIDirs(args, req.WorkDir, addDirs)
	if promptFile != "" {
		args = append(args, "--append-system-prompt-file", promptFile)
	}
	if !req.scoped() && !req.nativeGroup() {
		args = append(args, cfg.ExtraArgs...)
	}
	return args
}

func appendCLIDirs(args []string, work string, addDirs []string) []string {
	seenDirs := map[string]bool{strings.ToLower(work): true}
	for _, d := range addDirs {
		d = strings.TrimSpace(d)
		if d != "" && !seenDirs[strings.ToLower(d)] {
			args = append(args, "--add-dir", d)
			seenDirs[strings.ToLower(d)] = true
		}
	}
	return args
}

func (a *ClaudeAdapter) buildEnv(req TurnRequest) (map[string]string, error) {
	cfg, codexHome := a.getState()
	overrides := map[string]string{}
	if req.restricted() {
		user, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		home, err := req.privateHome("claude", ".credentials.json", filepath.Join(user, ".claude", ".credentials.json"))
		if err != nil {
			return nil, err
		}
		overrides["CLAUDE_CONFIG_DIR"] = home
		req.addMCPEnv(overrides)
		if cfg.UseModelSettings {
			if err := addModelEnv(user, overrides); err != nil {
				return nil, err
			}
		}
	} else if req.trustedOperator() {
		user, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		home, err := req.claudeTrustedHomeFrom(codexHome)
		if err != nil {
			return nil, err
		}
		overrides["CLAUDE_CONFIG_DIR"] = home
		if cfg.UseModelSettings {
			if err := addTrustedModelEnv(user, overrides); err != nil {
				return nil, err
			}
		}
	} else if !req.scoped() {
		for k, v := range cfg.Env {
			if !strings.EqualFold(k, "CLAUDECODE") {
				overrides[k] = v
			}
		}
		req.addMCPEnv(overrides)
	}
	if req.scoped() {
		overrides["CLAUDE_CODE_DISABLE_AUTO_MEMORY"] = "1"
		overrides["CLAUDE_CODE_DISABLE_BACKGROUND_TASKS"] = "1"
		overrides["CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"] = "1"
		for _, key := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL", "CLAUDE_CODE_GIT_BASH_PATH"} {
			if value := os.Getenv(key); value != "" && (!cfg.UseModelSettings || key == "CLAUDE_CODE_GIT_BASH_PATH") {
				overrides[key] = value
			}
		}
	}
	return overrides, nil
}

func writeClaudePromptFile(systemPrompt string) (string, error) {
	if strings.TrimSpace(systemPrompt) == "" {
		return "", nil
	}
	f, err := os.CreateTemp("", "wecom-agent-dock-claude-sys-*.md")
	if err != nil {
		return "", err
	}
	if _, err := f.WriteString(systemPrompt); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// RunOneShot executes a single turn via `claude -p --output-format stream-json`.
func (a *ClaudeAdapter) RunOneShot(ctx context.Context, req TurnRequest, emit EventFunc) (*TurnResult, error) {
	cfg, codexHome := a.getState()
	stopMCP, err := req.guardScopedTools(codexHome)
	if err != nil {
		return nil, err
	}
	defer stopMCP()
	env, err := a.buildEnv(req)
	if err != nil {
		return nil, err
	}
	if req.scoped() {
		req.WorkDir, err = isolatedWorkDir(env["CLAUDE_CONFIG_DIR"])
		if err != nil {
			return nil, err
		}
	}
	if err := req.isolateDraftEnv(env, req.WorkDir); err != nil {
		return nil, err
	}
	mcpFile := ""
	if len(req.ReadOnlyMCP) > 0 {
		mcpFile, err = req.writeClaudeMCPFile(env["CLAUDE_CONFIG_DIR"])
		if err != nil {
			return nil, err
		}
	}
	promptFile, err := writeClaudePromptFile(req.SystemPrompt)
	if err != nil {
		return nil, err
	}
	if promptFile != "" {
		defer os.Remove(promptFile)
	}
	model := a.effectiveModel(req)
	res, err := RunProcessStream(ctx, a.Name(), req.ThreadID != "", ProcessSpec{
		resultExitGrace: 8 * time.Second,
		Restricted:      req.scoped(),
		Binary:          cfg.Binary,
		Args:            a.buildBaseArgsWithMCP(req, promptFile, mcpFile, false),
		WorkDir:         req.WorkDir,
		Stdin:           req.UserPrompt,
		DropEnv:         req.droppedEnvVars("CLAUDECODE", "WECOM_BOT_SECRET", "WECOM_BOT_ID"),
		ExtraEnv:        env,
		StaleErrorCheck: isStaleClaudeError,
	}, func(stdout io.Reader) (*TurnResult, error) {
		return parseClaudeStreamJSON(stdout, req.ThreadID, emit)
	})
	if res != nil && res.Model == "" {
		res.Model = model
	}
	return res, err
}

// SessionFingerprint changes whenever workspace, model, or security/policy rules
// change so SessionPool automatically recycles the warm process cleanly without
// unnecessary misses on role-only switches (delivered via resumed user prompt).
func (a *ClaudeAdapter) SessionFingerprint(req TurnRequest) string {
	cfg, codexHome := a.getState()
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = strings.TrimSpace(cfg.Model)
	}
	effort := override(req.Effort, cfg.Effort)

	h := sha256.New()
	writeBool := func(b bool) {
		if b {
			h.Write([]byte{1})
		} else {
			h.Write([]byte{0})
		}
	}
	writeSortedSlice := func(items []string, lower bool) {
		norm := make([]string, 0, len(items))
		for _, item := range items {
			t := strings.TrimSpace(item)
			if t == "" {
				continue
			}
			if lower {
				t = strings.ToLower(t)
			}
			norm = append(norm, t)
		}
		slices.Sort(norm)
		fmt.Fprintf(h, "%d\x00", len(norm))
		for _, item := range norm {
			h.Write([]byte(item))
			h.Write([]byte{0})
		}
	}

	writeBool(req.restricted())
	writeBool(req.trustedOperator())
	writeBool(req.scoped())
	writeBool(req.adminElevated())
	writeBool(req.TrustedGroup)
	writeBool(req.PromptInput.IsAdmin)
	h.Write([]byte(strings.ToLower(req.WorkDir)))
	h.Write([]byte{0})
	h.Write([]byte(model))
	h.Write([]byte{0})
	h.Write([]byte(effort))
	h.Write([]byte{0})
	h.Write([]byte(strings.TrimSpace(cfg.Binary)))
	h.Write([]byte{0})
	if req.scoped() {
		h.Write([]byte(strings.TrimSpace(codexHome)))
	}
	h.Write([]byte{0})
	h.Write([]byte(strings.TrimSpace(cfg.PermissionMode)))
	h.Write([]byte{0})
	writeBool(cfg.UseModelSettings)
	writeBool(cfg.AdminInjectReadOnlyMCP)
	h.Write([]byte{0})
	fmt.Fprintf(h, "%d\x00", len(cfg.ExtraArgs))
	for _, arg := range cfg.ExtraArgs {
		h.Write([]byte(arg))
		h.Write([]byte{0})
	}
	envKeys := make([]string, 0, len(cfg.Env))
	for k := range cfg.Env {
		envKeys = append(envKeys, k)
	}
	slices.Sort(envKeys)
	fmt.Fprintf(h, "%d\x00", len(envKeys))
	for _, k := range envKeys {
		h.Write([]byte(k))
		h.Write([]byte{'='})
		h.Write([]byte(cfg.Env[k]))
		h.Write([]byte{0})
	}
	h.Write([]byte(req.GroupDir))
	h.Write([]byte{0})
	sysPrompt := req.SystemPrompt
	if sysPrompt != "" && sysPrompt == BuildSystemPrompt(req.PromptInput) {
		in := req.PromptInput
		in.Role = ""
		sysPrompt = BuildSystemPrompt(in)
	}
	h.Write([]byte(sysPrompt))
	h.Write([]byte{0})
	policy, _ := json.Marshal([]any{req.ReadOnlyMCP, req.TrustedLarkDocsAs, req.TrustedLarkTables, req.TrustedQueries})
	h.Write(policy)
	h.Write([]byte{0})
	// Include only dropped variable names (never values) so credential-isolation
	// changes on /reload force a fresh warm process instead of reusing stale env.
	h.Write([]byte(strings.Join(req.droppedEnvVars(), "\x00")))
	h.Write([]byte{0})
	writeSortedSlice(req.StateDirs, false)
	writeSortedSlice(req.SkillExcludePrefixes, true)
	writeSortedSlice(req.PrivilegedSkills, true)
	writeSortedSlice(req.DelegableSkills, true)
	writeSortedSlice(req.GrantedSkills, true)
	writeSortedSlice(req.ExtraDirs, false)
	writeSortedSlice(req.SkillDirs, false)
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// OpenSession launches a warm bidirectional `claude -p --input-format stream-json --output-format stream-json` process.
func (a *ClaudeAdapter) OpenSession(ctx context.Context, req TurnRequest) (PersistentSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cfg, codexHome := a.getState()
	fingerprint := a.SessionFingerprint(req)
	exe, prefix, err := ResolveCommand(cfg.Binary)
	if err != nil {
		return nil, fmt.Errorf("claude binary not found (%s): %w", cfg.Binary, err)
	}
	active := &turnResources{}
	stopMCP, err := req.guardSessionTools(codexHome, active)
	if err != nil {
		return nil, err
	}
	owned := false
	defer func() {
		if !owned {
			stopMCP()
		}
	}()
	env, err := a.buildEnv(req)
	if err != nil {
		return nil, err
	}
	if req.scoped() {
		req.WorkDir, err = isolatedWorkDir(env["CLAUDE_CONFIG_DIR"])
		if err != nil {
			return nil, err
		}
	}
	mcpFile := ""
	if len(req.ReadOnlyMCP) > 0 {
		mcpFile, err = req.writeClaudeMCPFile(env["CLAUDE_CONFIG_DIR"])
		if err != nil {
			return nil, err
		}
	}
	promptFile, err := writeClaudePromptFile(req.SystemPrompt)
	if err != nil {
		return nil, err
	}
	args := append(append([]string{}, prefix...), a.buildBaseArgsWithMCP(req, promptFile, mcpFile, true)...)

	cmd := exec.Command(exe, args...)
	if req.WorkDir != "" {
		cmd.Dir = req.WorkDir
	}
	cmd.Env = processEnv(req.scoped(), req.droppedEnvVars("CLAUDECODE", "WECOM_BOT_SECRET", "WECOM_BOT_ID"), env)
	cmd.WaitDelay = 2 * time.Second

	stdin, err := cmd.StdinPipe()
	if err != nil {
		if promptFile != "" {
			_ = os.Remove(promptFile)
		}
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		if promptFile != "" {
			_ = os.Remove(promptFile)
		}
		return nil, err
	}
	var stderrBuf subprocess.Output
	cmd.Stderr = &stderrBuf

	if err := ctx.Err(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		if promptFile != "" {
			_ = os.Remove(promptFile)
		}
		return nil, err
	}
	guard, err := subprocess.Start(cmd)
	if err != nil {
		_ = stdin.Close()
		if promptFile != "" {
			_ = os.Remove(promptFile)
		}
		return nil, fmt.Errorf("start warm claude: %w", err)
	}

	s := &claudePersistentSession{
		resources:    active,
		cmd:          cmd,
		guard:        guard,
		stdin:        stdin,
		stderrBuf:    &stderrBuf,
		promptFile:   promptFile,
		fingerprint:  fingerprint,
		stopMCP:      stopMCP,
		defaultModel: a.effectiveModel(req),
		lines:        make(chan []byte, 4),
		eofCh:        make(chan struct{}),
		stopCh:       make(chan struct{}),
	}
	s.alive.Store(true)
	if req.ThreadID != "" {
		s.threadID.Store(req.ThreadID)
	}

	owned = true
	go s.readStdout(stdout)
	return s, nil
}

type claudePersistentSession struct {
	resources    *turnResources
	stopMCP      func()
	cmd          *exec.Cmd
	guard        *subprocess.Guard
	stdin        io.WriteCloser
	stderrBuf    *subprocess.Output
	readErr      error // published by closing eofCh
	promptFile   string
	fingerprint  string
	defaultModel string

	turnMu    sync.Mutex
	lines     chan []byte
	eofCh     chan struct{}
	stopCh    chan struct{}
	alive     atomic.Bool
	threadID  atomic.Value // string
	closeOnce sync.Once
}

func (s *claudePersistentSession) Fingerprint() string { return s.fingerprint }
func (s *claudePersistentSession) Alive() bool         { return s.alive.Load() }
func (s *claudePersistentSession) ThreadID() string {
	v, _ := s.threadID.Load().(string)
	return v
}

func (s *claudePersistentSession) readStdout(stdout io.ReadCloser) {
	defer func() {
		s.alive.Store(false)
		if s.stopMCP != nil {
			s.stopMCP()
		}
		_ = s.cmd.Wait()
		close(s.eofCh)
		s.guard.Close()
		if s.promptFile != "" {
			_ = os.Remove(s.promptFile)
		}
	}()
	s.readErr = ReadJSONLines(stdout, func(line []byte) bool {
		select {
		case s.lines <- slices.Clone(line):
			return false
		case <-s.stopCh:
			return true
		}
	})
	if s.readErr != nil {
		s.guard.Kill()
	}
}

func (s *claudePersistentSession) SendTurn(ctx context.Context, req TurnRequest, emit EventFunc) (*TurnResult, error) {
	s.turnMu.Lock()
	defer s.turnMu.Unlock()
	if s.resources != nil {
		s.resources.set(req)
		defer s.resources.clear()
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !s.alive.Load() {
		return nil, ErrNotSent
	}

	envelope := map[string]any{
		"type": "user",
		"message": map[string]any{
			"role":    "user",
			"content": req.UserPrompt,
		},
	}
	payload, err := json.Marshal(envelope)
	if err != nil {
		return nil, err
	}
	payload = append(payload, '\n')
	stop := context.AfterFunc(ctx, s.guard.Kill)
	defer stop()
	if n, err := s.stdin.Write(payload); err != nil {
		_ = s.Close()
		if n == 0 {
			return nil, fmt.Errorf("%w: %w", ErrNotSent, err)
		}
		return nil, fmt.Errorf("write warm claude stdin: %w", err)
	}

	dec := &claudeTurnDecoder{
		requestedID: req.ThreadID,
		res: &TurnResult{
			ThreadID: s.ThreadID(),
			Model:    s.defaultModel,
		},
		emit: emit,
	}

	stale := func(message string) bool {
		return s.ThreadID() != "" && dec.res.Answer == "" && !dec.res.hasToolActivity() && isStaleClaudeError(message, "")
	}
	for {
		var line []byte
		select {
		case <-ctx.Done():
			dec.clearTransient()
			_ = s.Close()
			return dec.res, ctx.Err()
		case line = <-s.lines:
		case <-s.eofCh:
			// EOF may race the terminal frame. Decode buffered lines exactly as
			// live ones before interpreting the exit status.
			select {
			case line = <-s.lines:
			default:
				dec.finalize()
				if s.readErr != nil {
					return dec.res, s.readErr
				}
				stderrMsg := strings.TrimSpace(s.stderrBuf.String())
				if stale(stderrMsg) {
					return nil, fmt.Errorf("%w: %s", ErrStaleSession, sanitizeDiagnosticText(stderrMsg, 400))
				}
				if safeStderr := sanitizeDiagnosticText(stderrMsg, 400); safeStderr != "" {
					return dec.res, fmt.Errorf("warm claude exited unexpectedly: %s", safeStderr)
				}
				return dec.res, errors.New("warm claude exited before result")
			}
		}
		done, err := dec.consume(line)
		if dec.res.ThreadID != "" {
			s.threadID.Store(dec.res.ThreadID)
		}
		if !done {
			continue
		}
		if err != nil {
			if stale(err.Error()) {
				return nil, fmt.Errorf("%w: %v", ErrStaleSession, err)
			}
			return dec.res, err
		}
		if strings.TrimSpace(dec.res.Answer) == "" {
			return dec.res, errors.New("claude returned empty answer")
		}
		return dec.res, nil
	}
}

func (s *claudePersistentSession) Close() error {
	s.closeOnce.Do(func() {
		s.alive.Store(false)
		close(s.stopCh)
		s.guard.Kill()
		_ = s.stdin.Close()
	})
	return nil
}

var (
	reClaudePEMBegin = regexp.MustCompile(`(?i)-----BEGIN [A-Z0-9 ]*PRIVATE KEY[A-Z0-9 ]*-----`)
	reClaudePEMEnd   = regexp.MustCompile(`(?i)-----END [A-Z0-9 ]*PRIVATE KEY[A-Z0-9 ]*-----`)
)

const pemPlaceholder = "[REDACTED_PRIVATE_KEY]"

// pemParseState holds ONLY the PEM boundary parser state across a turn,
// separated from the displayed preview buffer so tool resets clear old prose
// without losing active key masking or partial BEGIN/END header fragments.
type pemParseState struct {
	inPEM           bool
	pending         string // bounded (<=96B) trailing potential BEGIN/END header fragment
	pendingCarryLen int    // prefix bytes in pending carried from before a tool reset
}

// pemStreamRedactor separates displayed preview text from turn-level PEM parser
// state so tool_use resets clear old prose without dropping active key masking
// or split markers until a matching END marker closes the block.
type pemStreamRedactor struct {
	state              pemParseState
	emittedPlaceholder bool
	sawPEM             bool
	visible            strings.Builder
	rawSegmentBytes    int
}

func (p *pemStreamRedactor) write(chunk string) {
	if chunk == "" {
		return
	}
	p.rawSegmentBytes += len(chunk)
	carriedLen := p.state.pendingCarryLen
	buf := p.state.pending + chunk
	p.state.pending = ""
	p.state.pendingCarryLen = 0

	for len(buf) > 0 {
		if !p.state.inPEM {
			if loc := reClaudePEMBegin.FindStringIndex(buf); loc != nil {
				if loc[0] > carriedLen {
					p.visible.WriteString(buf[carriedLen:loc[0]])
				}
				p.visible.WriteString(pemPlaceholder)
				p.state.inPEM = true
				p.emittedPlaceholder = true
				p.sawPEM = true
				carriedLen = 0
				buf = buf[loc[1]:]
				continue
			}
			if hold := potentialPEMMarkerStart(buf, "-----BEGIN "); hold >= 0 {
				if hold >= carriedLen {
					p.visible.WriteString(buf[carriedLen:hold])
					p.state.pending = buf[hold:]
					p.state.pendingCarryLen = 0
				} else {
					p.state.pending = buf[hold:]
					p.state.pendingCarryLen = carriedLen - hold
				}
				return
			}
			if carriedLen < len(buf) {
				p.visible.WriteString(buf[carriedLen:])
			}
			return
		}

		// Inside an unclosed PRIVATE KEY block: never emit body characters.
		carriedLen = 0
		if !p.emittedPlaceholder {
			p.visible.WriteString(pemPlaceholder)
			p.emittedPlaceholder = true
		}
		if loc := reClaudePEMEnd.FindStringIndex(buf); loc != nil {
			p.state.inPEM = false
			p.emittedPlaceholder = false
			buf = buf[loc[1]:]
			continue
		}
		if hold := potentialPEMMarkerStart(buf, "-----END "); hold >= 0 {
			p.state.pending = buf[hold:]
			p.state.pendingCarryLen = 0
			return
		}
		return
	}
}

func (p *pemStreamRedactor) resetVisibleForTool() {
	p.visible.Reset()
	p.rawSegmentBytes = 0
	p.emittedPlaceholder = false
	if !p.state.inPEM {
		p.state.pendingCarryLen = len(p.state.pending)
	} else {
		p.state.pendingCarryLen = 0
	}
}

func (p *pemStreamRedactor) readyForPreview() bool {
	return p.visible.Len() > 0 && (p.rawSegmentBytes >= 24 || p.visible.Len() >= 24)
}

func (p *pemStreamRedactor) previewText() string {
	return p.visible.String()
}

func potentialPEMMarkerStart(s, keyword string) int {
	start := 0
	if idx := strings.LastIndexAny(s, "\r\n"); idx >= 0 {
		start = idx + 1
	}
	if len(s)-start > 96 {
		start = len(s) - 96
	}
	for i := start; i < len(s); i++ {
		if s[i] != '-' {
			continue
		}
		tail := strings.ToUpper(s[i:])
		if len(tail) < len(keyword) {
			if strings.HasPrefix(keyword, tail) {
				return i
			}
			continue
		}
		if strings.HasPrefix(tail, keyword) && validPEMHeaderTail(tail[len(keyword):]) {
			return i
		}
	}
	return -1
}

func validPEMHeaderTail(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == ' ' || c == '-') {
			return false
		}
	}
	return true
}

func sanitizePEMTextWithState(text string, start pemParseState) string {
	if text == "" {
		return ""
	}
	r := pemStreamRedactor{state: start}
	r.write(text)
	if !r.state.inPEM && r.state.pending != "" {
		if r.state.pendingCarryLen < len(r.state.pending) {
			r.visible.WriteString(r.state.pending[r.state.pendingCarryLen:])
		}
		r.state.pending = ""
		r.state.pendingCarryLen = 0
	} else if r.state.inPEM && !r.emittedPlaceholder {
		r.visible.WriteString(pemPlaceholder)
	}
	return r.visible.String()
}

func sanitizePEMText(text string, startInPEM bool) string {
	return sanitizePEMTextWithState(text, pemParseState{inPEM: startInPEM})
}

func endsWithWhitespace(s string) bool {
	if s == "" {
		return false
	}
	r, _ := utf8.DecodeLastRuneInString(s)
	return unicode.IsSpace(r)
}

func startsWithWhitespace(s string) bool {
	if s == "" {
		return false
	}
	r, _ := utf8.DecodeRuneInString(s)
	return unicode.IsSpace(r)
}

func advancePEMState(start pemParseState, s string) pemParseState {
	if s == "" {
		return start
	}
	r := pemStreamRedactor{state: start}
	r.write(s)
	return r.state
}

type textBlockRecord struct {
	startState pemParseState
	raw        string
	safe       string
}

func sanitizeTextBlocksDetailed(blocks []string, start pemParseState) (safe, rawConcat, rawJoined string, blockRecs []textBlockRecord, hasContent bool) {
	r := pemStreamRedactor{state: start}
	var concatBuf, joinedBuf strings.Builder
	hasRawNonBlank := false
	prevEndedSpace := false
	hasPrev := false
	nonEmptyCount := 0
	for _, b := range blocks {
		if b != "" {
			nonEmptyCount++
		}
	}

	for _, b := range blocks {
		if b == "" {
			continue
		}
		if strings.TrimSpace(b) != "" {
			hasRawNonBlank = true
		}
		if hasPrev && !r.state.inPEM && r.state.pending == "" && !prevEndedSpace && !startsWithWhitespace(b) {
			r.write("\n\n")
			joinedBuf.WriteString("\n\n")
		}
		blkStart := r.state
		r.write(b)
		concatBuf.WriteString(b)
		joinedBuf.WriteString(b)
		if nonEmptyCount > 1 && strings.TrimSpace(b) != "" {
			blkSafe := strings.TrimSpace(sanitizePEMTextWithState(b, blkStart))
			blockRecs = append(blockRecs, textBlockRecord{
				startState: blkStart,
				raw:        b,
				safe:       blkSafe,
			})
		}
		hasPrev = true
		prevEndedSpace = endsWithWhitespace(b)
	}
	if !r.state.inPEM && r.state.pending != "" {
		if r.state.pendingCarryLen < len(r.state.pending) {
			r.visible.WriteString(r.state.pending[r.state.pendingCarryLen:])
		}
		r.state.pending = ""
		r.state.pendingCarryLen = 0
	} else if r.state.inPEM && !r.emittedPlaceholder && hasRawNonBlank {
		r.visible.WriteString(pemPlaceholder)
	}
	if !hasRawNonBlank {
		return "", "", "", nil, false
	}
	return strings.TrimSpace(r.visible.String()), concatBuf.String(), joinedBuf.String(), blockRecs, true
}

func sanitizeTextBlocksWithState(blocks []string, start pemParseState) (string, bool) {
	safe, _, _, _, ok := sanitizeTextBlocksDetailed(blocks, start)
	return safe, ok
}

func isSubagentEvent(evt map[string]any) bool {
	v, ok := evt["parent_tool_use_id"]
	if !ok || v == nil {
		return false
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s) != ""
	}
	return true
}

func trimTrailingNewlines(s string) string {
	return strings.TrimRight(s, "\r\n")
}

func normalizeLineEndings(s string) string {
	return strings.ReplaceAll(s, "\r\n", "\n")
}

func sameReplayText(streamed, replayed string) bool {
	if streamed == replayed {
		return true
	}
	ns := normalizeLineEndings(streamed)
	nr := normalizeLineEndings(replayed)
	if ns == nr {
		return true
	}
	ts := trimTrailingNewlines(ns)
	tr := trimTrailingNewlines(nr)
	return ts != "" && ts == tr
}

func trimmedNewlineLen(s string) int {
	return len(trimTrailingNewlines(normalizeLineEndings(s)))
}

func nonEmptyBlocks(blocks []string) []string {
	var out []string
	for _, b := range blocks {
		if b != "" {
			out = append(out, b)
		}
	}
	return out
}

func matchChunkAt(text string, pos int, chunk string) (int, bool) {
	ti, ci := pos, 0
	for ci < len(chunk) {
		if ti >= len(text) {
			return 0, false
		}
		if chunk[ci] == '\r' && ci+1 < len(chunk) && chunk[ci+1] == '\n' {
			if text[ti] == '\r' && ti+1 < len(text) && text[ti+1] == '\n' {
				ti += 2
				ci += 2
				continue
			}
			if text[ti] == '\n' {
				ti++
				ci += 2
				continue
			}
			return 0, false
		}
		if chunk[ci] == '\n' {
			if text[ti] == '\r' && ti+1 < len(text) && text[ti+1] == '\n' {
				ti += 2
				ci++
				continue
			}
			if text[ti] == '\n' {
				ti++
				ci++
				continue
			}
			return 0, false
		}
		if text[ti] != chunk[ci] {
			return 0, false
		}
		ti++
		ci++
	}
	return ti, true
}

var replayChunkSeps = []string{"", "\n", "\r\n", "\n\n", "\r\n\r\n"}

func matchChunksExact(text string, chunks []string) ([]string, bool) {
	if len(chunks) == 0 {
		return nil, false
	}
	seps := make([]string, len(chunks)-1)
	type visitKey struct {
		idx int
		pos int
	}
	failed := make(map[visitKey]struct{})
	var dfs func(idx, pos int) bool
	dfs = func(idx, pos int) bool {
		if idx > 0 {
			if _, seen := failed[visitKey{idx: idx, pos: pos}]; seen {
				return false
			}
		}
		nextPos, ok := matchChunkAt(text, pos, chunks[idx])
		if !ok {
			if idx > 0 {
				failed[visitKey{idx: idx, pos: pos}] = struct{}{}
			}
			return false
		}
		if idx == len(chunks)-1 {
			return nextPos == len(text)
		}
		for _, sep := range replayChunkSeps {
			if sep != "" && !strings.HasPrefix(text[nextPos:], sep) {
				continue
			}
			seps[idx] = sep
			if dfs(idx+1, nextPos+len(sep)) {
				return true
			}
		}
		if idx > 0 {
			failed[visitKey{idx: idx, pos: pos}] = struct{}{}
		}
		return false
	}
	if dfs(0, 0) {
		return seps, true
	}
	return nil, false
}

func matchChunksWithWhitespace(text string, chunks []string) ([]string, bool) {
	if len(chunks) == 0 {
		return nil, false
	}
	if seps, ok := matchChunksExact(text, chunks); ok {
		return seps, true
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil, false
	}
	adj := make([]string, len(chunks))
	copy(adj, chunks)
	if len(adj) == 1 {
		adj[0] = strings.TrimSpace(adj[0])
	} else {
		adj[0] = strings.TrimLeftFunc(adj[0], unicode.IsSpace)
		adj[len(adj)-1] = strings.TrimRightFunc(adj[len(adj)-1], unicode.IsSpace)
	}
	if seps, ok := matchChunksExact(trimmed, adj); ok {
		return seps, true
	}
	// Some result renderers trim each assistant block before joining it.
	// Use the adjusted blocks only for recognition. sanitizeRawChunks must
	// still see the original bytes on both sides of a split PEM marker.
	for i, chunk := range chunks {
		adj[i] = strings.TrimSpace(chunk)
	}
	return matchChunksExact(trimmed, adj)
}

func pendingContinuesPEM(st pemParseState, nextChunk string) bool {
	if st.inPEM {
		return true
	}
	if st.pending == "" || nextChunk == "" {
		return false
	}
	combined := st.pending + nextChunk
	if loc := reClaudePEMBegin.FindStringIndex(combined); loc != nil && loc[0] < len(st.pending) {
		return true
	}
	if hold := potentialPEMMarkerStart(combined, "-----BEGIN "); hold >= 0 && hold < len(st.pending) {
		return true
	}
	return false
}

// sanitizeRawChunks replays original recorded chunks in order from startState,
// preserving cross-chunk PEM headers and unclosed blocks while restoring display
// separators only between safe non-PEM text chunks.
func sanitizeRawChunks(chunks []string, start pemParseState, seps []string) string {
	if len(chunks) == 0 {
		return ""
	}
	r := pemStreamRedactor{state: start}
	hasRawNonBlank := false
	for i, chunk := range chunks {
		if chunk == "" {
			continue
		}
		if strings.TrimSpace(chunk) != "" {
			hasRawNonBlank = true
		}
		if i > 0 && i-1 < len(seps) {
			sep := seps[i-1]
			if sep != "" && !r.state.inPEM && !pendingContinuesPEM(r.state, chunk) {
				r.write(sep)
			}
		}
		r.write(chunk)
	}
	if !r.state.inPEM && r.state.pending != "" {
		if r.state.pendingCarryLen < len(r.state.pending) {
			r.visible.WriteString(r.state.pending[r.state.pendingCarryLen:])
		}
		r.state.pending = ""
		r.state.pendingCarryLen = 0
	} else if r.state.inPEM && !r.emittedPlaceholder && hasRawNonBlank {
		r.visible.WriteString(pemPlaceholder)
	}
	return r.visible.String()
}

// streamedTextRun tracks one top-level streamed text run (strictly turn-scoped
// and wiped on finalize) so full `assistant` replays — whether bundled with
// tool_use, split into separate messages, carrying trailing newline diffs,
// duplicated, or arriving after tool_result — reuse the original PEM starting
// state without re-advancing the stream parser.
type streamedTextRun struct {
	messageID    string
	startState   pemParseState
	raw          string
	safe         string
	closedByTool bool
	toolID       string
	segID        int
	matched      bool
}

// textSegmentRecord correlates a top-level text segment's original PEM parse
// starting state, sanitized text, and turn-local raw blocks (wiped on finalize)
// so a non-empty `result` replaying earlier segments preserves the original
// parse state even when display line breaks are inserted between segments.
type textSegmentRecord struct {
	id         int
	messageID  string
	startState pemParseState
	rawBlocks  []string
	rawConcat  string
	rawJoined  string
	safe       string
	blocks     []textBlockRecord
}

type streamMatchResult struct {
	matched        bool
	isDuplicate    bool
	startState     pemParseState
	origRawBlocks  []string
	origSafe       string
	replaceSegIDs  []int
	matchedRunIdxs []int
	splitHandled   bool
}

// claudeTurnDecoder parses Claude stream-json events uniformly for both one-shot and warm modes.
type claudeTurnDecoder struct {
	requestedID        string
	fixedSession       bool
	replacementID      string
	pendingTools       map[string]bool
	cliServices        map[string]string
	streamedToolIDs    map[string]bool
	streamedToolCount  int
	res                *TurnResult
	emit               EventFunc
	lastAssistantSafe  string
	resultTextRaw      string
	hasResultText      bool
	resultErrRaw       string
	hasResultErr       bool
	resultErr          error
	finalized          bool
	pem                pemStreamRedactor
	segmentStartState  pemParseState
	currentStreamMsgID string
	activeStreamRun    *streamedTextRun
	activeText         strings.Builder // owned by decoder, never copied with run snapshots
	streamedRuns       []streamedTextRun
	textSegments       []textSegmentRecord
	nextSegID          int
	capturedSafePrefix bool
	preToolSafePrefix  string
	lastPreviewAt      time.Time
	thinkingEmitted    bool
}

func (d *claudeTurnDecoder) feedPEM(txt string) {
	if txt == "" {
		return
	}
	wasInPEM := d.pem.state.inPEM
	d.pem.write(txt)
	if !wasInPEM && d.pem.state.inPEM && !d.capturedSafePrefix {
		d.capturedSafePrefix = true
		v := d.pem.visible.String()
		if idx := strings.Index(v, pemPlaceholder); idx >= 0 {
			d.preToolSafePrefix = v[:idx]
		}
	}
}

func (d *claudeTurnDecoder) resetPreviewForTool() {
	if !d.capturedSafePrefix && !d.pem.state.inPEM && d.pem.state.pending != "" {
		d.capturedSafePrefix = true
		d.preToolSafePrefix = d.pem.visible.String()
	}
	d.pem.resetVisibleForTool()
	d.segmentStartState = d.pem.state
}

func (d *claudeTurnDecoder) appendTextSegment(rec textSegmentRecord) int {
	d.nextSegID++
	rec.id = d.nextSegID
	const maxTrackedSegments = 64
	if len(d.textSegments) >= maxTrackedSegments {
		d.textSegments = append(d.textSegments[:0], d.textSegments[1:]...)
	}
	d.textSegments = append(d.textSegments, rec)
	return rec.id
}

func (d *claudeTurnDecoder) upsertTextSegment(replaceIDs []int, rec textSegmentRecord) int {
	if len(replaceIDs) == 0 {
		return d.appendTextSegment(rec)
	}
	idSet := make(map[int]struct{}, len(replaceIDs))
	for _, id := range replaceIDs {
		if id > 0 {
			idSet[id] = struct{}{}
		}
	}
	if len(idSet) == 0 {
		return d.appendTextSegment(rec)
	}
	d.nextSegID++
	rec.id = d.nextSegID
	replaced := false
	out := d.textSegments[:0]
	for _, existing := range d.textSegments {
		if _, match := idSet[existing.id]; match {
			if !replaced {
				out = append(out, rec)
				replaced = true
			}
			continue
		}
		out = append(out, existing)
	}
	d.textSegments = out
	if !replaced {
		return d.appendTextSegment(rec)
	}
	return rec.id
}

func (d *claudeTurnDecoder) splitTextSegment(oldID int, firstRec, remainderRec textSegmentRecord) int {
	d.nextSegID++
	firstRec.id = d.nextSegID
	d.nextSegID++
	remainderRec.id = d.nextSegID

	if oldID > 0 {
		for i, existing := range d.textSegments {
			if existing.id == oldID {
				updated := make([]textSegmentRecord, 0, len(d.textSegments)+1)
				updated = append(updated, d.textSegments[:i]...)
				if firstRec.rawConcat != "" {
					updated = append(updated, firstRec)
				}
				if remainderRec.rawConcat != "" {
					updated = append(updated, remainderRec)
				}
				updated = append(updated, d.textSegments[i+1:]...)
				d.textSegments = updated
				if remainderRec.rawConcat == "" {
					return 0
				}
				return remainderRec.id
			}
		}
	}
	if firstRec.rawConcat != "" {
		d.appendTextSegment(firstRec)
	}
	if remainderRec.rawConcat != "" {
		return d.appendTextSegment(remainderRec)
	}
	return 0
}

func (d *claudeTurnDecoder) appendStreamedRun(run streamedTextRun) int {
	const maxTrackedStreamRuns = 64
	if len(d.streamedRuns) >= maxTrackedStreamRuns {
		d.streamedRuns = append(d.streamedRuns[:0], d.streamedRuns[1:]...)
	}
	d.streamedRuns = append(d.streamedRuns, run)
	return len(d.streamedRuns) - 1
}

func (d *claudeTurnDecoder) closeActiveStreamRun(closedByTool bool, toolID string) {
	if d.activeStreamRun == nil {
		return
	}
	run := *d.activeStreamRun
	d.activeStreamRun = nil
	d.activeText.Reset()
	run.closedByTool = closedByTool
	run.toolID = toolID
	if run.raw == "" {
		return
	}
	if safe, rawConcat, rawJoined, blkRecs, hasContent := sanitizeTextBlocksDetailed([]string{run.raw}, run.startState); hasContent {
		run.safe = safe
		run.segID = d.appendTextSegment(textSegmentRecord{
			messageID:  run.messageID,
			startState: run.startState,
			rawBlocks:  []string{run.raw},
			rawConcat:  rawConcat,
			rawJoined:  rawJoined,
			safe:       safe,
			blocks:     blkRecs,
		})
	}
	d.appendStreamedRun(run)
}

// matchStreamedRun matches a full `assistant` text run against turn-scoped
// top-level streamed runs (unmatched or already-matched duplicates), returning
// the original PEM startState, original raw chunks, segment IDs to replace, and
// duplicate status.
func (d *claudeTurnDecoder) matchStreamedRun(msgID string, runBlocks []string, nextToolID string) streamMatchResult {
	joined := strings.Join(runBlocks, "")
	if joined == "" {
		return streamMatchResult{}
	}
	targetTrimLen := trimmedNewlineLen(joined)
	nRuns := len(d.streamedRuns)
	hasActive := d.activeStreamRun != nil && d.activeStreamRun.raw != ""
	total := nRuns
	if hasActive {
		total++
	}
	candAt := func(idx int) streamedTextRun {
		if idx < nRuns {
			return d.streamedRuns[idx]
		}
		return *d.activeStreamRun
	}
	msgCompat := func(runMsgID string) bool {
		return runMsgID == "" || msgID == "" || runMsgID == msgID
	}
	collectSegIDs := func(lo, hi int) []int {
		var ids []int
		for k := lo; k <= hi; k++ {
			if id := candAt(k).segID; id > 0 {
				ids = append(ids, id)
			}
		}
		return ids
	}
	collectRaws := func(lo, hi int) []string {
		out := make([]string, 0, hi-lo+1)
		for k := lo; k <= hi; k++ {
			if raw := candAt(k).raw; raw != "" {
				out = append(out, raw)
			}
		}
		return out
	}
	markRangeMatched := func(lo, hi int) []int {
		idxs := make([]int, 0, hi-lo+1)
		for k := lo; k <= hi; k++ {
			if k < nRuns {
				d.streamedRuns[k].matched = true
				idxs = append(idxs, k)
			}
		}
		if hi >= nRuns && d.activeStreamRun != nil {
			run := *d.activeStreamRun
			d.activeStreamRun = nil
			d.activeText.Reset()
			run.matched = true
			idxs = append(idxs, d.appendStreamedRun(run))
		}
		return idxs
	}

	lastMatchedIdx := -1
	for i := nRuns - 1; i >= 0; i-- {
		if d.streamedRuns[i].matched {
			lastMatchedIdx = i
			break
		}
	}

	if total > 0 {
		// 1. Prefer exact tool-boundary match on unmatched runs when the assistant
		// message bundles this text immediately before a specific tool_use ID.
		if nextToolID != "" {
			for j := 0; j < nRuns; j++ {
				cj := d.streamedRuns[j]
				if cj.matched || !cj.closedByTool || cj.toolID != nextToolID || !msgCompat(cj.messageID) {
					continue
				}
				for i := j; i >= 0; i-- {
					if d.streamedRuns[i].matched || !msgCompat(d.streamedRuns[i].messageID) {
						break
					}
					if i < j && d.streamedRuns[i].closedByTool {
						break
					}
					var sb strings.Builder
					for k := i; k <= j; k++ {
						sb.WriteString(d.streamedRuns[k].raw)
					}
					if sameReplayText(sb.String(), joined) {
						st := d.streamedRuns[i].startState
						raws := collectRaws(i, j)
						ids := collectSegIDs(i, j)
						idxs := markRangeMatched(i, j)
						return streamMatchResult{
							matched:        true,
							startState:     st,
							origRawBlocks:  raws,
							replaceSegIDs:  ids,
							matchedRunIdxs: idxs,
						}
					}
					if trimmedNewlineLen(sb.String()) > targetTrimLen {
						break
					}
				}
			}
		}

		// 2. When streaming is currently open and this text is not paired with a
		// tool_use, prefer matching the active streamed run (or contiguous unmatched
		// suffix ending at it).
		if hasActive && nextToolID == "" {
			last := total - 1
			if msgCompat(d.activeStreamRun.messageID) {
				for i := last; i >= 0; i-- {
					if i < nRuns && (d.streamedRuns[i].matched || d.streamedRuns[i].closedByTool || !msgCompat(d.streamedRuns[i].messageID)) {
						break
					}
					var sb strings.Builder
					for k := i; k <= last; k++ {
						sb.WriteString(candAt(k).raw)
					}
					if sameReplayText(sb.String(), joined) {
						st := candAt(i).startState
						raws := collectRaws(i, last)
						ids := collectSegIDs(i, last)
						idxs := markRangeMatched(i, last)
						return streamMatchResult{
							matched:        true,
							startState:     st,
							origRawBlocks:  raws,
							replaceSegIDs:  ids,
							matchedRunIdxs: idxs,
						}
					}
					if trimmedNewlineLen(sb.String()) > targetTrimLen {
						break
					}
				}
				if len(joined) < len(d.activeStreamRun.raw) && strings.HasPrefix(d.activeStreamRun.raw, joined) {
					st := d.activeStreamRun.startState
					runMsgID := d.activeStreamRun.messageID
					d.activeStreamRun.startState = advancePEMState(st, joined)
					d.activeStreamRun.raw = d.activeStreamRun.raw[len(joined):]
					d.activeText.Reset()
					d.activeText.WriteString(d.activeStreamRun.raw)
					idx := d.appendStreamedRun(streamedTextRun{
						messageID:  runMsgID,
						startState: st,
						raw:        joined,
						matched:    true,
					})
					return streamMatchResult{
						matched:        true,
						startState:     st,
						origRawBlocks:  runBlocks,
						matchedRunIdxs: []int{idx},
					}
				}
			}
		}

		// 3. Match unmatched closed streamed runs in FIFO order (covers separate
		// text-only assistant replay after streamed tool_use, trailing-LF diffs,
		// delayed replay after tool_result, and multi-block replay).
		for i := 0; i < nRuns; i++ {
			ci := d.streamedRuns[i]
			if ci.matched || !msgCompat(ci.messageID) {
				continue
			}
			// Without an explicit matching messageID, skip stale runs strictly before
			// an already-matched later run so old tokens never hijack later turns.
			if (msgID == "" || ci.messageID != msgID) && i <= lastMatchedIdx {
				continue
			}
			var sb strings.Builder
			for j := i; j < nRuns; j++ {
				cj := d.streamedRuns[j]
				if cj.matched || !msgCompat(cj.messageID) {
					break
				}
				if j > i && d.streamedRuns[j-1].closedByTool {
					break
				}
				sb.WriteString(cj.raw)
				if sameReplayText(sb.String(), joined) {
					// Guard against matching an unmatched pre-END short token from a
					// strictly earlier closed tool step once PEM has already closed.
					if msgID == "" && j < nRuns-1 && cj.closedByTool && ci.startState.inPEM && !d.pem.state.inPEM {
						break
					}
					st := ci.startState
					raws := collectRaws(i, j)
					ids := collectSegIDs(i, j)
					idxs := markRangeMatched(i, j)
					return streamMatchResult{
						matched:        true,
						startState:     st,
						origRawBlocks:  raws,
						replaceSegIDs:  ids,
						matchedRunIdxs: idxs,
					}
				}
				if trimmedNewlineLen(sb.String()) > targetTrimLen {
					break
				}
			}
		}

		// 4. Prefix split on the earliest eligible unmatched pending run when a
		// single streamed run without content_block boundaries is replayed across
		// multiple assistant messages.
		if !hasActive {
			for i := lastMatchedIdx + 1; i < nRuns; i++ {
				if d.streamedRuns[i].matched {
					continue
				}
				if msgCompat(d.streamedRuns[i].messageID) &&
					len(joined) < len(d.streamedRuns[i].raw) && strings.HasPrefix(d.streamedRuns[i].raw, joined) {
					st := d.streamedRuns[i].startState
					oldSegID := d.streamedRuns[i].segID
					runMsgID := d.streamedRuns[i].messageID
					remStart := advancePEMState(st, joined)
					remRaw := d.streamedRuns[i].raw[len(joined):]
					d.streamedRuns[i].startState = remStart
					d.streamedRuns[i].raw = remRaw

					var firstRec, remRec textSegmentRecord
					if safe, rc, rj, br, ok := sanitizeTextBlocksDetailed(runBlocks, st); ok {
						firstRec = textSegmentRecord{messageID: runMsgID, startState: st, rawBlocks: nonEmptyBlocks(runBlocks), rawConcat: rc, rawJoined: rj, safe: safe, blocks: br}
					}
					if safe, rc, rj, br, ok := sanitizeTextBlocksDetailed([]string{remRaw}, remStart); ok {
						remRec = textSegmentRecord{messageID: runMsgID, startState: remStart, rawBlocks: []string{remRaw}, rawConcat: rc, rawJoined: rj, safe: safe, blocks: br}
					}
					d.streamedRuns[i].segID = d.splitTextSegment(oldSegID, firstRec, remRec)
					d.streamedRuns[i].safe = remRec.safe
					return streamMatchResult{
						matched:       true,
						startState:    st,
						origRawBlocks: runBlocks,
						splitHandled:  true,
					}
				}
				break
			}
		}
	}

	// 5. Detect duplicate replay of an already-matched streamed run or recorded
	// assistant text segment without re-advancing PEM state.
	// 5a. Exact non-empty message ID match anywhere in this turn.
	if msgID != "" {
		for j := nRuns - 1; j >= 0; j-- {
			if !d.streamedRuns[j].matched || d.streamedRuns[j].messageID != msgID {
				continue
			}
			for i := j; i >= 0; i-- {
				if !d.streamedRuns[i].matched || d.streamedRuns[i].messageID != msgID {
					break
				}
				if i < j && d.streamedRuns[i].closedByTool {
					break
				}
				var sb strings.Builder
				for k := i; k <= j; k++ {
					sb.WriteString(d.streamedRuns[k].raw)
				}
				if sameReplayText(sb.String(), joined) {
					origSafe := d.streamedRuns[j].safe
					if origSafe == "" {
						origSafe = strings.TrimSpace(sanitizeRawChunks(collectRaws(i, j), d.streamedRuns[i].startState, nil))
					}
					return streamMatchResult{
						matched:     true,
						isDuplicate: true,
						startState:  d.streamedRuns[i].startState,
						origSafe:    origSafe,
					}
				}
				if trimmedNewlineLen(sb.String()) > targetTrimLen {
					break
				}
			}
		}
		for i := len(d.textSegments) - 1; i >= 0; i-- {
			seg := d.textSegments[i]
			if seg.messageID == msgID && (sameReplayText(seg.rawConcat, joined) || sameReplayText(seg.rawJoined, joined)) {
				return streamMatchResult{
					matched:     true,
					isDuplicate: true,
					startState:  seg.startState,
					origSafe:    seg.safe,
				}
			}
		}
	}

	// 5b. Without message ID, detect duplicate replay by exact tool boundary or
	// immediate repeat of the latest text segment (never matching stale earlier
	// segments superseded by later prose).
	if msgID == "" && !hasActive {
		if nextToolID != "" {
			for j := nRuns - 1; j >= 0; j-- {
				cj := d.streamedRuns[j]
				if !cj.matched || !cj.closedByTool || cj.toolID != nextToolID || cj.messageID != "" {
					continue
				}
				for i := j; i >= 0; i-- {
					if !d.streamedRuns[i].matched || d.streamedRuns[i].messageID != "" {
						break
					}
					if i < j && d.streamedRuns[i].closedByTool {
						break
					}
					var sb strings.Builder
					for k := i; k <= j; k++ {
						sb.WriteString(d.streamedRuns[k].raw)
					}
					if sameReplayText(sb.String(), joined) {
						origSafe := cj.safe
						if origSafe == "" {
							origSafe = strings.TrimSpace(sanitizeRawChunks(collectRaws(i, j), d.streamedRuns[i].startState, nil))
						}
						return streamMatchResult{
							matched:     true,
							isDuplicate: true,
							startState:  d.streamedRuns[i].startState,
							origSafe:    origSafe,
						}
					}
					if trimmedNewlineLen(sb.String()) > targetTrimLen {
						break
					}
				}
			}
		}
		if n := len(d.textSegments); n > 0 {
			last := d.textSegments[n-1]
			if last.messageID == "" && (sameReplayText(last.rawConcat, joined) || sameReplayText(last.rawJoined, joined)) {
				return streamMatchResult{
					matched:     true,
					isDuplicate: true,
					startState:  last.startState,
					origSafe:    last.safe,
				}
			}
		}
	}

	return streamMatchResult{}
}

func (d *claudeTurnDecoder) resolveResultText(text string) string {
	if text == "" {
		return ""
	}
	trimmed := strings.TrimSpace(text)

	if n := len(d.textSegments); n > 0 {
		last := d.textSegments[n-1]
		if seps, ok := matchChunksWithWhitespace(text, last.rawBlocks); ok {
			return sanitizeRawChunks(last.rawBlocks, last.startState, seps)
		}
		if text == last.rawConcat || text == last.rawJoined ||
			sameReplayText(last.rawConcat, text) || sameReplayText(last.rawJoined, text) ||
			(trimmed != "" && (trimmed == strings.TrimSpace(last.rawConcat) || trimmed == strings.TrimSpace(last.rawJoined))) {
			return last.safe
		}
		for i := len(last.blocks) - 1; i >= 0; i-- {
			blk := last.blocks[i]
			if sameReplayText(blk.raw, text) || (trimmed != "" && trimmed == strings.TrimSpace(blk.raw)) {
				return blk.safe
			}
		}
		if n > 1 {
			for i := n - 2; i >= 0; i-- {
				var chunks []string
				for k := i; k < n; k++ {
					chunks = append(chunks, d.textSegments[k].rawBlocks...)
				}
				if seps, ok := matchChunksWithWhitespace(text, chunks); ok {
					return sanitizeRawChunks(chunks, d.textSegments[i].startState, seps)
				}
			}
		}
	}

	return d.sanitizeFinalText(text)
}

func (d *claudeTurnDecoder) sanitizeFinalText(text string) string {
	if text == "" {
		return ""
	}
	start := d.segmentStartState
	if start.inPEM {
		beginLoc := reClaudePEMBegin.FindStringIndex(text)
		endLoc := reClaudePEMEnd.FindStringIndex(text)
		if beginLoc != nil && (endLoc == nil || beginLoc[0] < endLoc[0]) &&
			d.preToolSafePrefix != "" && strings.HasPrefix(text, d.preToolSafePrefix) {
			return sanitizePEMText(text, false)
		}
		return sanitizePEMTextWithState(text, start)
	}
	if start.pending != "" {
		if reClaudePEMBegin.MatchString(text) &&
			((d.preToolSafePrefix != "" && strings.HasPrefix(text, d.preToolSafePrefix)) ||
				strings.HasPrefix(strings.ToUpper(strings.TrimLeft(text, " \t\r\n")), "-----BEGIN ")) {
			return sanitizePEMText(text, false)
		}
		return sanitizePEMTextWithState(text, start)
	}
	beginLoc := reClaudePEMBegin.FindStringIndex(text)
	endLoc := reClaudePEMEnd.FindStringIndex(text)
	if d.pem.sawPEM && endLoc != nil && (beginLoc == nil || endLoc[0] < beginLoc[0]) {
		return sanitizePEMText(text, true)
	}
	if beginLoc != nil {
		return sanitizePEMText(text, false)
	}
	return text
}

func (d *claudeTurnDecoder) consume(line []byte) (done bool, err error) {
	var evt map[string]any
	if json.Unmarshal(line, &evt) != nil {
		return false, nil
	}
	isSubagent := isSubagentEvent(evt)
	if !isSubagent {
		if sid, ok := evt["session_id"].(string); ok && sid != "" {
			switch {
			case d.fixedSession && !d.res.bindThread(sid, d.requestedID):
				d.clearTransient()
				d.res = &TurnResult{}
				d.finalized, d.resultErr = true, errSessionMismatch
				return true, d.resultErr
			case d.requestedID != "" && sid != d.requestedID:
				// Claude may rotate the main session. Trust the replacement only
				// after a successful main result, never on a preview or early EOF.
				d.emit = nil
				d.res.ThreadID, d.replacementID = "", sid
			default:
				d.res.ThreadID, d.replacementID = sid, ""
			}
		}
	}
	kind, _ := evt["type"].(string)
	switch kind {
	case "error":
		// Some stream-json CLIs report a rejected resume as a single error
		// frame and still exit successfully, without a result frame.
		if msg, ok := evt["error"].(string); ok && !isSubagent && !d.res.observedTool && strings.HasPrefix(msg, "No conversation found with session ID:") {
			d.hasResultErr, d.resultErrRaw = true, msg
			d.finalize()
			return true, d.finalErr()
		}
	case "stream_event":
		// Only stream top-level assistant prose (never subagent text).
		if isSubagent {
			return false, nil
		}
		ev, _ := evt["event"].(map[string]any)
		evType, _ := ev["type"].(string)
		switch evType {
		case "message_start":
			d.closeActiveStreamRun(false, "")
			if msg, _ := ev["message"].(map[string]any); msg != nil {
				d.currentStreamMsgID, _ = msg["id"].(string)
			} else {
				d.currentStreamMsgID = ""
			}
		case "message_stop":
			d.closeActiveStreamRun(false, "")
			d.currentStreamMsgID = ""
		case "content_block_stop":
			d.closeActiveStreamRun(false, "")
		case "content_block_start":
			if cb, _ := ev["content_block"].(map[string]any); cb != nil {
				if cb["type"] == "tool_use" {
					d.res.observedTool = true
					toolID, _ := cb["id"].(string)
					d.closeActiveStreamRun(true, toolID)
					if toolID != "" {
						if d.streamedToolIDs == nil {
							d.streamedToolIDs = make(map[string]bool)
						}
						d.streamedToolIDs[toolID] = true
					}
					d.streamedToolCount++
					d.resetPreviewForTool()
				} else {
					d.closeActiveStreamRun(false, "")
				}
			}
		case "content_block_delta":
			if delta, _ := ev["delta"].(map[string]any); delta != nil && delta["type"] == "text_delta" {
				if txt, _ := delta["text"].(string); txt != "" {
					if d.activeStreamRun == nil {
						d.activeStreamRun = &streamedTextRun{
							messageID:  d.currentStreamMsgID,
							startState: d.pem.state,
						}
					}
					d.activeText.WriteString(txt)
					d.activeStreamRun.raw = d.activeText.String()
					d.feedPEM(txt)
					if d.emit != nil && d.pem.readyForPreview() && time.Since(d.lastPreviewAt) >= 400*time.Millisecond {
						d.lastPreviewAt = time.Now()
						d.emit(Event{Kind: EventPreview, Text: d.pem.previewText()})
					}
				}
			}
		}
	case "system":
		if isSubagent {
			return false, nil
		}
		if m, ok := evt["model"].(string); ok && m != "" {
			d.res.Model = m
		}
		if sub, _ := evt["subtype"].(string); sub == "thinking_tokens" && d.emit != nil && !d.thinkingEmitted {
			d.thinkingEmitted = true
			d.emit(Event{Kind: EventStage, Stage: "💭 正在分析推理中"})
		}
	case "user":
		msg, _ := evt["message"].(map[string]any)
		content, _ := msg["content"].([]any)
		hasToolResult := false
		for _, item := range content {
			part, _ := item.(map[string]any)
			if part["type"] != "tool_result" {
				continue
			}
			// A result alone disqualifies a draft, even without a matching call to count.
			d.res.observedTool = true
			hasToolResult = true
			id, _ := part["tool_use_id"].(string)
			if !d.pendingTools[id] {
				continue
			}
			d.pendingTools[id] = false
			if failed, _ := part["is_error"].(bool); failed {
				d.res.recordCLIError(d.cliServices[id], part["content"])
				d.res.ToolFailures++
			} else {
				d.res.ToolReturns++
			}
			delete(d.cliServices, id)
		}
		if !isSubagent && hasToolResult {
			d.closeActiveStreamRun(false, "")
		}
	case "assistant":
		if msg, ok := evt["message"].(map[string]any); ok {
			msgID := ""
			if !isSubagent {
				msgID, _ = msg["id"].(string)
				if m, ok := msg["model"].(string); ok && m != "" {
					d.res.Model = m
				}
			}
			if content, ok := msg["content"].([]any); ok {
				var runBlocks []string
				fedUnstreamedInMsg := false
				flushRun := func(nextToolID string) {
					if len(runBlocks) == 0 {
						return
					}
					m := d.matchStreamedRun(msgID, runBlocks, nextToolID)
					if m.matched && m.isDuplicate {
						// A late duplicate must never supersede a newer primary answer.
						if d.lastAssistantSafe == "" && m.origSafe != "" {
							d.lastAssistantSafe = m.origSafe
						}
						runBlocks = runBlocks[:0]
						return
					}
					var runStart pemParseState
					var sanitizeBlocks []string
					if m.matched {
						runStart = m.startState
						if strings.Join(runBlocks, "") == strings.Join(m.origRawBlocks, "") {
							sanitizeBlocks = runBlocks
						} else {
							sanitizeBlocks = m.origRawBlocks
						}
					} else {
						d.closeActiveStreamRun(false, "")
						runStart = d.pem.state
						if !runStart.inPEM && runStart.pending == "" && d.pem.sawPEM {
							combined := strings.Join(runBlocks, "")
							beginLoc := reClaudePEMBegin.FindStringIndex(combined)
							endLoc := reClaudePEMEnd.FindStringIndex(combined)
							if endLoc != nil && (beginLoc == nil || endLoc[0] < beginLoc[0]) {
								runStart = pemParseState{inPEM: true}
								d.pem.state = runStart
							}
						}
						for _, blk := range runBlocks {
							d.feedPEM(blk)
						}
						sanitizeBlocks = runBlocks
						fedUnstreamedInMsg = true
					}
					if safe, rawConcat, rawJoined, blkRecs, hasContent := sanitizeTextBlocksDetailed(sanitizeBlocks, runStart); hasContent {
						d.lastAssistantSafe = safe
						if !m.splitHandled {
							segID := d.upsertTextSegment(m.replaceSegIDs, textSegmentRecord{
								messageID:  msgID,
								startState: runStart,
								rawBlocks:  nonEmptyBlocks(sanitizeBlocks),
								rawConcat:  rawConcat,
								rawJoined:  rawJoined,
								safe:       safe,
								blocks:     blkRecs,
							})
							for _, idx := range m.matchedRunIdxs {
								if idx >= 0 && idx < len(d.streamedRuns) {
									d.streamedRuns[idx].segID = segID
									d.streamedRuns[idx].safe = safe
								}
							}
						}
					}
					runBlocks = runBlocks[:0]
				}

				for _, item := range content {
					cm, ok := item.(map[string]any)
					if !ok {
						continue
					}
					switch cm["type"] {
					case "tool_use":
						d.res.observedTool = true
						toolID, _ := cm["id"].(string)
						duplicateTool := false
						if toolID != "" {
							_, duplicateTool = d.pendingTools[toolID]
						}
						if !isSubagent {
							flushRun(toolID)
							toolWasStreamed := false
							if toolID != "" && d.streamedToolIDs[toolID] {
								delete(d.streamedToolIDs, toolID)
								toolWasStreamed = true
								if d.streamedToolCount > 0 {
									d.streamedToolCount--
								}
							} else if toolID == "" && d.streamedToolCount > 0 {
								d.streamedToolCount--
								toolWasStreamed = true
							}
							if !duplicateTool && (!toolWasStreamed || fedUnstreamedInMsg) {
								d.closeActiveStreamRun(true, toolID)
								d.resetPreviewForTool()
								fedUnstreamedInMsg = false
							}
							d.thinkingEmitted = false
						}
						name, _ := cm["name"].(string)
						d.res.recordTool(name)
						if toolID != "" {
							if d.pendingTools == nil {
								d.pendingTools = make(map[string]bool)
							}
							if !duplicateTool {
								d.pendingTools[toolID] = true
								if svc := cliService(name, cm["input"]); svc != "" {
									if d.cliServices == nil {
										d.cliServices = make(map[string]string)
									}
									d.cliServices[toolID] = svc
								}
								d.res.ToolCalls++
							}
						}
						if !isSubagent && !duplicateTool && d.emit != nil {
							rawIn, _ := json.Marshal(cm["input"])
							d.emit(Event{Kind: EventStage, Stage: FriendlyToolStage(name, string(rawIn))})
						}
					case "thinking":
						if !isSubagent && d.emit != nil {
							d.emit(Event{Kind: EventStage, Stage: "💭 正在分析推理并整理结论"})
						}
					case "text":
						if !isSubagent {
							if txt, ok := cm["text"].(string); ok && txt != "" {
								runBlocks = append(runBlocks, txt)
							}
						}
					}
				}
				if !isSubagent {
					flushRun("")
					if d.pem.state.inPEM || d.pem.state.pending == "" {
						d.segmentStartState = d.pem.state
					}
				}
			}
		}
	case "result":
		if isSubagent {
			return false, nil
		}
		if usage, ok := evt["usage"].(map[string]any); ok {
			d.res.Usage.InputTokens = jsonInt64(usage["input_tokens"])
			d.res.Usage.OutputTokens = jsonInt64(usage["output_tokens"])
			d.res.Usage.CachedTokens = jsonInt64(usage["cache_read_input_tokens"]) + jsonInt64(usage["cache_creation_input_tokens"])
		}
		isErr, hasErrorFlag := evt["is_error"].(bool)
		subtype, _ := evt["subtype"].(string)
		if strings.HasPrefix(subtype, "error") {
			isErr = true
		}
		if t, ok := evt["result"].(string); ok {
			if isErr {
				d.hasResultErr = true
				d.resultErrRaw = t
			} else if strings.TrimSpace(t) != "" {
				d.hasResultText = true
				d.resultTextRaw = t
			}
		}
		if isErr {
			d.hasResultErr = true
			if strings.TrimSpace(d.resultErrRaw) == "" {
				if errs, ok := evt["errors"].([]any); ok {
					var parts []string
					for _, item := range errs {
						if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
							parts = append(parts, strings.TrimSpace(s))
						}
					}
					if len(parts) > 0 {
						d.resultErrRaw = strings.Join(parts, "; ")
					}
				}
			}
		}
		d.finalize()
		if d.replacementID != "" && !d.hasResultErr && d.res.Answer != "" {
			d.res.ThreadID = d.replacementID
		}
		// Legacy CLIs can omit fields on a normal exit. Only an explicit
		// success may survive forced cleanup of a stalled one-shot process.
		d.res.confirmedResult = subtype == "success" && hasErrorFlag && !isErr &&
			d.hasResultText && !d.hasResultErr && d.res.Answer != ""
		return true, d.finalErr()
	}
	return false, nil
}

func (d *claudeTurnDecoder) clearTransient() {
	d.resultTextRaw = ""
	d.resultErrRaw = ""
	d.activeStreamRun = nil
	d.activeText.Reset()
	d.streamedRuns = nil
	d.textSegments = nil
	d.preToolSafePrefix = ""
}

func (d *claudeTurnDecoder) finalize() {
	if d.finalized {
		return
	}
	d.finalized = true
	d.closeActiveStreamRun(false, "")
	if d.hasResultText {
		d.res.Answer = strings.TrimSpace(d.resolveResultText(d.resultTextRaw))
	} else {
		d.res.Answer = d.lastAssistantSafe
	}
	if d.hasResultErr {
		cleanedErr := strings.TrimSpace(d.resolveResultText(d.resultErrRaw))
		if cleanedErr == "" {
			cleanedErr = "claude returned error result"
		}
		d.resultErr = errors.New(cleanedErr)
	}
	d.clearTransient()
}

func (d *claudeTurnDecoder) finalErr() error {
	if d.resultErr != nil {
		return d.resultErr
	}
	return nil
}

func parseClaudeStreamJSON(r io.Reader, initialSessionID string, emit EventFunc) (*TurnResult, error) {
	dec := &claudeTurnDecoder{
		requestedID: initialSessionID,
		res:         &TurnResult{ThreadID: initialSessionID},
		emit:        emit,
	}
	return dec.readOneShot(r)
}

func (dec *claudeTurnDecoder) readOneShot(r io.Reader) (*TurnResult, error) {
	var completed bool
	if err := ReadJSONLines(r, func(line []byte) bool {
		completed, _ = dec.consume(line)
		return completed
	}); err != nil {
		dec.clearTransient()
		return dec.res, err
	}
	if !completed {
		dec.finalize()
		return dec.res, errors.New("claude exited before result")
	}
	dec.finalize()
	return dec.res, dec.finalErr()
}

func isStaleClaudeError(a, b string) bool {
	s := strings.ToLower(a + " " + b)
	return strings.Contains(s, "no conversation found") ||
		strings.Contains(s, "session not found") ||
		strings.Contains(s, "invalid session") ||
		strings.Contains(s, "could not find session")
}
