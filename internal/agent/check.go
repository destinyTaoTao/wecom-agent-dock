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

// extractCheckFlags derives unique long CLI flags from an adapter's actual
// runtime argument builder so `check` verification and turn execution stay
// single-sourced without duplicate flag lists.
func extractCheckFlags(args []string) []string {
	var flags []string
	add := func(f string) {
		if !slices.Contains(flags, f) {
			flags = append(flags, f)
		}
	}
	for _, arg := range args {
		switch {
		case arg == "--":
			return flags
		case arg == "-c":
			add("--config")
		case strings.HasPrefix(arg, "--") && len(arg) > 2:
			flag, _, _ := strings.Cut(arg, "=")
			add(flag)
		}
	}
	return flags
}

func hasRegularNonEmptyFile(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular() && st.Size() > 0
}

// ScopedWarnings checks only local artifacts. Keychain credentials and
// remote model entitlements cannot be confirmed by a filesystem probe.
func ScopedWarnings(cfg *config.Config, available map[string]bool) []string {
	if cfg == nil || (cfg.NativeGroupMode() != "" && cfg.DMPolicy == config.DefaultDMPolicy) {
		return nil // No login symlinks or private profile in either group or admin DM.
	}
	user, err := os.UserHomeDir()
	if err != nil {
		return []string{"无法定位用户主目录，请确认服务的运行账号。"}
	}
	var warnings []string
	needLinks := false
	for _, a := range builtinAdapters(cfg.Agents) {
		if !available[a.Name()] {
			continue
		}
		da, ok := a.(interface {
			CredentialSpec(*config.Config, string) CredentialSpec
		})
		if !ok {
			continue
		}
		spec := da.CredentialSpec(cfg, user)
		warnings = append(warnings, spec.Warnings...)
		needLinks = needLinks || spec.NeedLinks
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
