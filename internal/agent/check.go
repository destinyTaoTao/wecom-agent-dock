package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
)

// Verify the actual CLI surface, including the separate resume subcommand.
// Never start a model or relax a missing safety flag for older binaries.
func checkFlags(ctx context.Context, st CheckStatus, command string, flags ...string) CheckStatus {
	if !st.Available {
		return st
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	args := append(strings.Fields(command), "--help")
	text, err := runBoundedLookup(ctx, st.Binary, "", args, nil, nil)
	if err != nil {
		st.Available = false
		st.Error = "无法读取 " + strings.Join(args, " ") + "，请检查 CLI 安装与版本。"
		st.hint = st.Error
		return st
	}
	return checkHelpText(st, command, text, flags...)
}

func checkHelpText(st CheckStatus, command, text string, flags ...string) CheckStatus {
	words := strings.Fields(text)
	for i, word := range words {
		// OpenCode lists aliases as "--model, -m".
		words[i] = strings.TrimSuffix(word, ",")
	}
	for _, flag := range flags {
		if !slices.Contains(words, flag) {
			st.Available = false
			st.Error = "CLI 帮助中缺少 " + strings.TrimSpace(command+" "+flag) + "，请核对版本。"
			st.hint = st.Error
			break
		}
	}
	return st
}

func profileFlags(model, effort, effortFlag string, flags ...string) []string {
	if model != "" {
		flags = append(flags, "--model")
	}
	if effort != "" {
		flags = append(flags, effortFlag)
	}
	return flags
}

// Admin DMs use the operator's CLI permission settings. They do not start
// restricted sessions, even when ordinary members are allowed to DM the bot.
func checkAdminDM(ctx context.Context, a Adapter) CheckStatus {
	switch adapter := a.(type) {
	case *CodexAdapter:
		cfg := adapter.getConfig()
		st := CheckBinaryVersion(ctx, a.Name(), cfg.Binary)
		flags := profileFlags(cfg.Model, cfg.Effort, "--config", "--json", "--skip-git-repo-check")
		mode := strings.ToLower(strings.TrimSpace(cfg.SandboxMode))
		if mode == "yolo" {
			flags = append(flags, "--dangerously-bypass-approvals-and-sandbox")
		} else if cfg.Effort == "" {
			flags = append(flags, "--config")
		}
		first := flags
		if mode == "read-only" || mode == "workspace-write" || mode == "danger-full-access" {
			first = append(first, "--sandbox")
		}
		st = checkFlags(ctx, st, "exec", first...)
		return checkFlags(ctx, st, "exec resume", flags...)
	case *ClaudeAdapter:
		cfg := adapter.getConfig()
		mode := strings.TrimSpace(cfg.PermissionMode)
		permission := "--permission-mode"
		if strings.EqualFold(mode, "bypassPermissions") || strings.EqualFold(mode, "yolo") {
			permission = "--dangerously-skip-permissions"
		}
		flags := profileFlags(cfg.Model, cfg.Effort, "--effort", "--resume", "--include-partial-messages", "--output-format", "--verbose", "--exclude-dynamic-system-prompt-sections", "--no-chrome", permission)
		return checkFlags(ctx, CheckBinaryVersion(ctx, a.Name(), cfg.Binary), "", flags...)
	case *OpenCodeAdapter:
		cfg := adapter.getConfig()
		flags := profileFlags(cfg.Model, "", "", "--auto", "--format", "--session")
		if strings.TrimSpace(cfg.AgentName) != "" {
			flags = append(flags, "--agent")
		}
		return checkFlags(ctx, CheckBinaryVersion(ctx, a.Name(), cfg.Binary), "run", flags...)
	default:
		return a.Check(ctx)
	}
}

func (a *CodexAdapter) checkNative(ctx context.Context, mode config.NativeMode, scopedDM bool) CheckStatus {
	cfg := a.getConfig()
	st := CheckBinaryVersion(ctx, a.Name(), cfg.Binary)
	if scopedDM {
		st = a.checkScoped(ctx, st)
	}
	flags := profileFlags(cfg.Model, cfg.Effort, "--config", "--json", "--skip-git-repo-check")
	if mode == config.NativeFull {
		flags = append(flags, "--dangerously-bypass-approvals-and-sandbox")
	}
	st = checkFlags(ctx, st, "exec", flags...)
	return checkFlags(ctx, st, "exec resume", flags...)
}

func (a *ClaudeAdapter) checkNative(ctx context.Context, mode config.NativeMode, scopedDM bool) CheckStatus {
	cfg := a.getConfig()
	st := CheckBinaryVersion(ctx, a.Name(), cfg.Binary)
	if scopedDM {
		st = a.checkScoped(ctx, st, false, true)
	}
	flags := profileFlags(cfg.Model, cfg.Effort, "--effort", "--resume", "--include-partial-messages", "--output-format", "--verbose")
	if mode == config.NativeFull {
		flags = append(flags, "--dangerously-skip-permissions")
	}
	return checkFlags(ctx, st, "", flags...)
}

// ScopedWarnings checks only local artifacts. Keychain credentials and
// remote model entitlements cannot be confirmed by a filesystem probe.
func ScopedWarnings(cfg *config.Config, available map[string]bool) []string {
	if cfg.NativeGroupMode() != "" && cfg.DMPolicy == config.DefaultDMPolicy {
		return nil // No login symlinks or private profile in either group or admin DM.
	}
	user, err := os.UserHomeDir()
	if err != nil {
		return []string{"无法定位用户主目录，请确认服务的运行账号。"}
	}
	has := func(path string) bool {
		st, e := os.Stat(path)
		return e == nil && st.Mode().IsRegular() && st.Size() > 0
	}
	var warnings []string
	needLinks := false
	if available["codex"] {
		root := cfg.Agents.Codex.CodexHome
		if root == "" {
			root = filepath.Join(user, ".codex")
		}
		login := has(filepath.Join(root, "auth.json"))
		needLinks = login || cfg.IsTrustedGroupMode()
		if !login && os.Getenv("OPENAI_API_KEY") == "" {
			warnings = append(warnings, "Codex 群聊未检测到 auth.json 或 OPENAI_API_KEY，请用运行账号确认登录。")
		}
	}
	if available["claude"] {
		login := has(filepath.Join(user, ".claude", ".credentials.json"))
		needLinks = needLinks || login || cfg.IsTrustedGroupMode()
		if cfg.Agents.Claude.UseModelSettings {
			if _, err := readSafeClaudeModelEnv(user, false); err != nil {
				warnings = append(warnings, "Claude Code 已启用 use_model_settings，但 "+err.Error()+"。使用 CLI 自带登录时可关闭此项。")
			}
		} else if !login && os.Getenv("ANTHROPIC_API_KEY") == "" && os.Getenv("ANTHROPIC_AUTH_TOKEN") == "" {
			warnings = append(warnings, "Claude Code 未检测到登录文件或认证环境变量。请确认系统钥匙串，使用 settings.json 的模型认证时开启 use_model_settings。")
		}
	}
	if needLinks {
		if err := checkLinks(cfg.DataDir); err != nil {
			warnings = append(warnings, err.Error())
		}
	}
	return warnings
}

func checkLinks(base string) error {
	dir, err := os.MkdirTemp(base, ".link-check-")
	if err != nil {
		return errors.New("无法在数据目录创建临时文件，请检查写入权限。")
	}
	defer os.RemoveAll(dir)
	sub := filepath.Join(dir, "directory")
	file := filepath.Join(dir, "file")
	if os.Mkdir(sub, 0700) != nil || os.WriteFile(file, nil, 0600) != nil ||
		os.Symlink("file", file+"-link") != nil || os.Symlink("directory", sub+"-link") != nil {
		return errors.New("无法在数据目录建立登录或技能引用，请核对运行账号的文件和目录符号链接权限。")
	}
	return nil
}
