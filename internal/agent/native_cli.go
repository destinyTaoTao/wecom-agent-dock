package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

// These CLIs have a one-shot local mode, but no equivalent of our isolated
// workspace/MCP policy. Never use a local invocation as a scoped fallback.
type nativeCLI struct {
	name, label string
	cfg         atomic.Pointer[config.NativeCLIConfig]
}

var _ DescribedAdapter = (*nativeCLI)(nil)

func newNativeCLI(name, label string, cfg config.NativeCLIConfig) *nativeCLI {
	a := &nativeCLI{name: name, label: label}
	a.cfg.Store(&cfg)
	return a
}

func (a *nativeCLI) Name() string        { return a.name }
func (a *nativeCLI) DisplayName() string { return a.label }
func (a *nativeCLI) Aliases() []string {
	if a.name == "workbuddy" {
		return []string{"codebuddy"}
	}
	return nil
}

func (a *nativeCLI) Capabilities() Capabilities {
	return Capabilities{
		SupportsNativeGroup: true, RequiresNativeGroup: true,
		SupportsDraft: a.name == "pi" || a.name == "workbuddy",
	}
}

func (a *nativeCLI) ApplyConfig(c config.AgentsConfig) {
	a.cfg.Store(c.NativeCLI(a.name))
}

func (a *nativeCLI) snapshotForTurn() Adapter { return newNativeCLI(a.name, a.label, *a.cfg.Load()) }

func (a *nativeCLI) WithSelection(s Selection) Adapter {
	c := *a.cfg.Load()
	c.Model, c.Effort = override(s.Model, c.Model), override(s.Effort, c.Effort)
	return newNativeCLI(a.name, a.label, c)
}

func (a *nativeCLI) ResolveProfile(model, effort string) Profile {
	c := a.cfg.Load()
	return Profile{Model: override(model, c.Model), Effort: override(effort, c.Effort), AdminMode: "本机原生配置"}
}

func (a *nativeCLI) ExecutionPolicy() any {
	c := *a.cfg.Load()
	c.Model, c.Effort = "", ""
	return c
}

func (a *nativeCLI) CredentialSpec(_ *config.Config, home string) CredentialSpec {
	c := a.cfg.Load()
	spec := CredentialSpec{Env: c.Env}
	switch a.name {
	case "pi":
		for _, p := range []string{filepath.Join(home, ".pi", "agent"), os.Getenv("PI_CODING_AGENT_DIR"), c.Env["PI_CODING_AGENT_DIR"]} {
			spec.Paths = appendCredentialFiles(spec.Paths, p, "auth.json", "models.json", "mcp.json")
		}
	case "dsh":
		for _, p := range []string{filepath.Join(home, ".dsh"), os.Getenv("DSH_HOME"), c.Env["DSH_HOME"]} {
			spec.Paths = appendCredentialFiles(spec.Paths, p, ".credentials.yaml")
		}
	case "workbuddy":
		spec.Paths = appendCredentialFiles(nil, home, ".codebuddy/models.json", ".codebuddy/settings.json", ".codebuddy/.credentials.json", ".codebuddy/.mcp.json")
	case "zcode":
		spec.Paths = appendCredentialFiles(nil, home, ".zcode/v2/provider_config.json", ".zcode/config.json", ".agents/mcp.json")
		for _, p := range []string{zcodeProviderPath(home, c.Env), os.Getenv("ZCODE_PERSONAL_PROVIDER_CONFIG_FILE"), c.Env["ZCODE_PERSONAL_PROVIDER_CONFIG_FILE"]} {
			if filepath.IsAbs(p) {
				spec.Paths = append(spec.Paths, p)
			}
		}
	}
	return spec
}

const nativeOnlyHint = "仅支持本机原生群和管理员会话，无法用于受控群或普通成员私聊"

func (a *nativeCLI) Check(ctx context.Context) CheckStatus {
	return a.CheckScope(ctx, SurfaceAdminDM, nil)
}

func (a *nativeCLI) CheckScope(ctx context.Context, surface CheckSurface, cfg *config.Config) CheckStatus {
	c := *a.cfg.Load()
	var mode config.NativeMode
	if surface == SurfaceGroup && cfg != nil && (cfg.DMPolicy == "" || cfg.DMPolicy == config.DefaultDMPolicy) {
		mode = cfg.NativeGroupMode()
	}
	if surface != SurfaceAdminDM && !mode.Valid() {
		return CheckStatus{Name: a.name, Binary: c.Binary, Error: nativeOnlyHint, hint: nativeOnlyHint}
	}
	st := CheckBinaryVersion(ctx, a.name, c.Binary)
	if !st.Available {
		return st
	}
	if err := config.ValidateModel(a.name, c.Model, c.Effort); err != nil {
		st.Available = false
		st.Error = err.Error()
		st.hint = st.Error
		return st
	}
	cmd := ""
	if a.name == "dsh" {
		cmd = "--profile headless"
		if c.Model != "" {
			st = checkFlags(ctx, st, "", "--patch")
		}
	}
	args := a.args(TurnRequest{ThreadID: "probe", GroupDir: "probe", NativeMode: mode, Model: c.Model, Effort: c.Effort}, "")
	return checkFlags(ctx, st, cmd, extractCheckFlags(args)...)
}

// Never pass a user message as an argument. Pi accepts session file names as
// well as IDs, so only the exact IDs returned by the four protocols are safe.
var cliSessionID = regexp.MustCompile(`^[a-fA-F0-9]{8}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{12}$`)

func validNativeSession(name, id string) bool {
	prefix := ""
	switch name {
	case "dsh":
		prefix = "session-"
	case "zcode":
		prefix = "sess_"
	}
	rest, ok := strings.CutPrefix(id, prefix)
	return ok && cliSessionID.MatchString(rest)
}

func (a *nativeCLI) args(r TurnRequest, file string) []string {
	full := r.NativeMode == config.NativeFull
	var args []string
	add := func(flag, value string) {
		if value != "" {
			args = append(args, flag, value)
		}
	}
	switch a.name {
	case "pi":
		args = []string{"--mode", "json", "--print"}
		add("--session", r.ThreadID)
		add("--model", r.Model)
		add("--thinking", r.Effort)
		if r.draftRoot != "" {
			return append(args, "--no-session", "--no-tools", "--no-mcp", "--no-extensions", "--no-skills", "--no-prompt-templates", "--no-context-files", "--no-approve", "--offline")
		}
		if full {
			args = append(args, "--approve")
		}
		for _, p := range append(append([]string{}, r.ImagePaths...), r.FilePaths...) {
			if p != "" {
				args = append(args, "@"+p)
			}
		}
	case "dsh":
		args = []string{"--profile", "headless"}
		add("--patch", file)
		args = append(args, "--json", "--approval-policy", "never")
		add("--session-id", r.ThreadID)
		if full {
			add("--permission-mode", "danger-full-access")
		}
		args = append(args, "-")
	case "workbuddy":
		args = []string{"--print", "--output-format", "stream-json", "--verbose", "--include-partial-messages"}
		add("--resume", r.ThreadID)
		add("--model", r.Model)
		add("--effort", r.Effort)
		if r.draftRoot != "" {
			return append(args, "--tools", "", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--no-session-persistence", "--setting-sources", "user", "--permission-mode", "dontAsk")
		}
		args = appendCLIDirs(args, r.WorkDir, append([]string{r.GroupDir}, r.ExtraDirs...))
		if full {
			args = append(args, "--dangerously-skip-permissions")
		}
	case "zcode":
		mode := "guarded"
		if full {
			mode = "yolo"
		}
		args = []string{"--json", "--mode", mode, "--prompt", "请将本轮第一个文本附件的完整内容作为本轮请求，遵循其中的要求直接答复。", "--attach", file}
		add("--resume", r.ThreadID)
		for _, p := range r.ImagePaths {
			add("--attach", p)
		}
		for _, p := range r.FilePaths {
			add("--attach", p)
		}
	}
	return args
}

// ZCode accepts only --prompt or --attach. DSH takes model settings via an
// invocation-local profile overlay. Neither should persist in the workspace.
func (a *nativeCLI) inputFile(r TurnRequest) (string, error) {
	var raw []byte
	var pattern string
	switch {
	case a.name == "zcode":
		pattern = "dock-request-*.txt"
		raw = []byte(r.UserPrompt)
	case a.name == "dsh" && r.Model != "":
		pattern = "dock-profile-*.json"
		provider, model, _ := strings.Cut(r.Model, "/")
		fields := map[string]string{"provider": provider, "model": model}
		if r.Effort != "" {
			fields["reasoningEffort"] = r.Effort
		}
		raw, _ = json.Marshal([]any{map[string]any{"id": "agent-default-model", "config": fields}})
	default:
		return "", nil
	}
	f, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", err
	}
	_, err = f.Write(raw)
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func zcodeProviderPath(home string, env map[string]string) string {
	base := override(env["ZCODE_DATA_BASE_DIR"], override(os.Getenv("ZCODE_DATA_BASE_DIR"), home))
	return filepath.Join(base, ".zcode", "v2", "provider_config.json")
}

// The desktop distribution puts the bundled provider catalog beside glm/.
// Standalone ZCode packages discover their own catalog.
func zcodeEnv(c config.NativeCLIConfig) map[string]string {
	const builtin = "ZCODE_BUILTIN_PROVIDER_CONFIG_FILE"
	const personal = "ZCODE_PERSONAL_PROVIDER_CONFIG_FILE"
	if !filepath.IsAbs(c.Binary) || !strings.EqualFold(filepath.Base(c.Binary), "zcode.cjs") || os.Getenv(builtin) != "" || c.Env[builtin] != "" {
		return c.Env
	}
	path := filepath.Join(filepath.Dir(c.Binary), "..", "config", "provider", "zcode-builtin.json")
	if !hasRegularNonEmptyFile(path) {
		return c.Env
	}
	env := map[string]string{builtin: path}
	if c.Env[personal] == "" && os.Getenv(personal) == "" {
		home, _ := os.UserHomeDir()
		env[personal] = zcodeProviderPath(home, c.Env)
	}
	maps.Copy(env, c.Env)
	return env
}

// DraftTurn is the only caller allowed to opt into the isolated, text-only
// path. Do not import user settings, extensions, MCP or custom provider files.
func (a *nativeCLI) draftEnv(r TurnRequest) (map[string]string, error) {
	env := map[string]string{}
	switch a.name {
	case "pi":
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		auth := filepath.Join(home, ".pi", "agent", "auth.json")
		// Pi also accepts shell commands in place of static API keys.
		var providers map[string]struct{ Key string }
		if _, err := os.Lstat(auth); !os.IsNotExist(err) {
			if json.Unmarshal(readModelFile(auth), &providers) != nil {
				return nil, errDraftUnavailable
			}
			for _, v := range providers {
				if strings.HasPrefix(strings.TrimSpace(v.Key), "!") {
					return nil, errDraftUnavailable
				}
			}
		}
		dir, err := r.privateHome("pi", "auth.json", auth)
		if err != nil {
			return nil, err
		}
		env["PI_CODING_AGENT_DIR"] = dir
	case "workbuddy":
		for _, key := range []string{"CODEBUDDY_API_KEY", "CODEBUDDY_AUTH_TOKEN", "CODEBUDDY_INTERNET_ENVIRONMENT", "CODEBUDDY_BASE_URL"} {
			if value := os.Getenv(key); value != "" {
				env[key] = value
			}
		}
		if env["CODEBUDDY_API_KEY"] == "" && env["CODEBUDDY_AUTH_TOKEN"] == "" {
			return nil, errors.New("WorkBuddy Code login required for isolated API access")
		}
	default:
		return nil, errDraftUnavailable
	}
	return env, r.isolateDraftEnv(env, r.WorkDir)
}

func (a *nativeCLI) RunOneShot(ctx context.Context, r TurnRequest, emit EventFunc) (*TurnResult, error) {
	if r.draftRoot != "" {
		if !a.Capabilities().SupportsDraft || !r.scoped() || r.NativeMode != "" || r.ThreadID != "" {
			return nil, errDraftUnavailable
		}
	} else if r.scoped() || (r.NativeMode != "" && !r.nativeGroup()) {
		return nil, errors.New(nativeOnlyHint)
	}
	if r.ThreadID != "" && !validNativeSession(a.name, r.ThreadID) {
		return nil, ErrStaleSession
	}
	c := *a.cfg.Load()
	r.Model, r.Effort = override(r.Model, c.Model), override(r.Effort, c.Effort)
	if err := config.ValidateModel(a.name, r.Model, r.Effort); err != nil {
		return nil, err
	}
	file, err := a.inputFile(r)
	if err != nil {
		return nil, err
	}
	if file != "" {
		defer os.Remove(file)
	}
	spec := ProcessSpec{
		Binary: c.Binary, Args: a.args(r, file), WorkDir: r.WorkDir, Stdin: r.UserPrompt,
		ExtraEnv: c.Env, DropEnv: r.droppedEnvVars("CLAUDECODE", "WECOM_BOT_SECRET", "WECOM_BOT_ID"),
		StaleErrorCheck: func(message, stderr string) bool {
			// Only a missing ID for this exact turn is a stale session.
			text := message + " " + stderr
			switch a.name {
			case "pi":
				return strings.Contains(text, "No session found matching '"+r.ThreadID+"'")
			case "dsh":
				return strings.Contains(text, "session \""+r.ThreadID+"\" does not exist")
			case "workbuddy":
				return strings.Contains(text, "No conversation found with session ID: "+r.ThreadID)
			case "zcode":
				return strings.Contains(text, "Session not found: "+r.ThreadID)
			}
			return false
		},
		resultExitGrace: 8 * time.Second,
	}
	if r.draftRoot != "" {
		spec.Restricted = true
		spec.ExtraEnv, err = a.draftEnv(r)
		if err != nil {
			return nil, err
		}
	}
	if a.name == "zcode" {
		spec.Stdin = ""
		spec.ExtraEnv = zcodeEnv(c)
	}
	res, err := RunProcessStream(ctx, a.name, r.ThreadID != "", spec, func(stdout io.Reader) (*TurnResult, error) {
		return parseNativeCLI(a.name, stdout, r.ThreadID, emit)
	})
	if res != nil && res.Model == "" {
		res.Model = r.Model
	}
	return res, err
}
