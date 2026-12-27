package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/destinyTaoTao/wecom-agent-dock/internal/config"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/subprocess"
	"github.com/destinyTaoTao/wecom-agent-dock/internal/wecom"
)

// Keep transport and credentials available, without inheriting the checkout,
// index or transient Git settings of the shell that launched the gateway.
func managedGitEnv() []string {
	env := config.FilterBotEnv(os.Environ())
	out := env[:0]
	for _, item := range env {
		key, _, _ := strings.Cut(item, "=")
		key = strings.ToUpper(key)
		switch key {
		case "GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE", "GIT_PREFIX", "GIT_INDEX_FILE",
			"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_QUARANTINE_PATH",
			"GIT_NAMESPACE", "GIT_SHALLOW_FILE", "GIT_GRAFT_FILE", "GIT_REPLACE_REF_BASE",
			"GIT_CONFIG", "GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS", "GIT_EXEC_PATH",
			"GIT_TERMINAL_PROMPT", "GIT_ASKPASS", "GCM_INTERACTIVE":
			continue
		}
		if strings.HasPrefix(key, "GIT_CONFIG_KEY_") || strings.HasPrefix(key, "GIT_CONFIG_VALUE_") {
			continue
		}
		out = append(out, item)
	}
	return append(out, "GIT_TERMINAL_PROMPT=0", "GCM_INTERACTIVE=Never")
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	flags := []string{"--no-pager", "--no-replace-objects",
		"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "log.showSignature=false",
		"-c", "submodule.recurse=false", "-c", "maintenance.auto=false", "-c", "gc.auto=0"}
	cmd := exec.Command("git", append(flags, args...)...)
	cmd.Dir = dir
	cmd.WaitDelay = 300 * time.Millisecond
	cmd.Env = managedGitEnv()
	var stdout, stderr subprocess.Output
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := subprocess.Run(ctx, cmd); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			return "", fmt.Errorf("git: %w", err)
		}
		return "", fmt.Errorf("git: %s", wecom.RedactSecrets(msg))
	}
	if stdout.Overflow() {
		return "", errors.New("Git 输出过长，无法核实仓库状态")
	}
	return stdout.String(), nil
}
