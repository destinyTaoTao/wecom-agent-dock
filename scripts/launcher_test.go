package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestShellLaunchersWithoutTerminal(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil && runtime.GOOS == "windows" {
		// Git for Windows can ship sh without exposing it on PATH.
		if git, e := exec.LookPath("git"); e == nil {
			sh, err = exec.LookPath(filepath.Join(filepath.Dir(git), "..", "bin", "sh.exe"))
		}
	}
	if err != nil {
		t.Skip("no POSIX sh available")
	}
	t.Chdir("..")
	root := filepath.Join(t.TempDir(), "release folder")
	for _, name := range []string{"setup.command", "scripts/run.sh"} {
		if err := copyPublicFile(name, root); err != nil {
			t.Fatal(err)
		}
	}
	// This synthetic executable records every invocation, including attempts
	// to initialize a config in an unattended session.
	const fake = `#!/bin/sh
set -eu
printf '%s\n' "$1" >> calls
[ "$2" = -config ] && [ "$3" = "$(pwd -P)/config.yaml" ] || exit 9
`
	if err := os.WriteFile(filepath.Join(root, project), []byte(fake), 0700); err != nil {
		t.Fatal(err)
	}
	invoke := func(script string, want int) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, sh, script)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "WECOM_AGENT_DOCK_CONFIG=")
		out, err := cmd.CombinedOutput()
		if ctx.Err() != nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want {
			t.Fatalf("%s want exit %d, got %v: %v %s", script, want, cmd.ProcessState, err, out)
		}
		return string(out)
	}
	invoke("setup.command", 1)
	invoke("scripts/run.sh", 1)
	for _, name := range []string{"calls", "config.yaml"} {
		if _, err := os.Stat(filepath.Join(root, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("unexpected file from unattended launcher", name)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "config.yaml"), []byte("synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	hints := invoke("setup.command", 0)
	for _, command := range []string{"config show", "configure"} {
		if !strings.Contains(hints, "./wecom-agent-dock "+command+" -config ./config.yaml") {
			t.Fatalf("missing %s hint for existing config: %s", command, hints)
		}
	}
	if data, err := os.ReadFile(filepath.Join(root, "config.yaml")); err != nil || string(data) != "synthetic" {
		t.Fatal("setup modified an existing configuration")
	}
	invoke("scripts/run.sh", 0)
	if calls, err := os.ReadFile(filepath.Join(root, "calls")); err != nil || string(calls) != "run\n" {
		t.Fatalf("expected one run with no wizard, got %q (%v)", calls, err)
	}
}
