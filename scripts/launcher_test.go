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

func TestShellLaunchers(t *testing.T) {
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
	root := filepath.Join(t.TempDir(), "release [中文] & space")
	for _, name := range []string{"start.command", "setup.command", "scripts/run.sh"} {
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
case "$1" in
    setup)
        [ ! -e "$3" ] || exit 10
        [ ! -e cancel ] || exit 7
        printf synthetic > "$3"
        ;;
    check)
        [ "$(cat "$3")" != invalid ] || exit 8
        ;;
    run) [ ! -f fail-run ] || exit 11 ;;
    *) exit 12 ;;
esac
`
	if err := os.WriteFile(filepath.Join(root, project), []byte(fake), 0700); err != nil {
		t.Fatal(err)
	}
	invoke := func(script string, want int) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, sh, filepath.Base(root)+"/"+script)
		cmd.Dir = filepath.Dir(root)
		cfg := ""
		if script == "start.command" {
			cfg = "unrelated.yaml"
		}
		cmd.Env = append(os.Environ(), "WECOM_AGENT_DOCK_CONFIG="+cfg)
		out, err := cmd.CombinedOutput()
		if ctx.Err() != nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want {
			t.Fatalf("%s want exit %d, got %v: %v %s", script, want, cmd.ProcessState, err, out)
		}
		return string(out)
	}
	invoke("setup.command", 1)
	invoke("start.command", 1)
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
	checkCalls := func(want string) {
		t.Helper()
		file := filepath.Join(root, "calls")
		if calls, err := os.ReadFile(file); err != nil || string(calls) != want {
			t.Fatalf("want %q, got %q (%v)", want, calls, err)
		}
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
	invoke("scripts/run.sh", 0)
	checkCalls("run\n")
	invoke("start.command", 0)
	checkCalls("check\nrun\n")
	if err := os.WriteFile(filepath.Join(root, "fail-run"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	invoke("start.command", 11)
	checkCalls("check\nrun\n")
	if err := os.Remove(filepath.Join(root, "fail-run")); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(config, []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	invoke("start.command", 8)
	checkCalls("check\n")
	if data, err := os.ReadFile(config); err != nil || string(data) != "invalid" {
		t.Fatal("launcher modified invalid existing configuration")
	}
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}

	// The test runner has no terminal. Simulate the interactive path only
	// in the isolated launcher copy, after exercising the real guard above.
	setup := filepath.Join(root, "setup.command")
	raw, err := os.ReadFile(setup)
	if err != nil {
		t.Fatal(err)
	}
	const noTTY = "[ ! -t 0 ] || [ ! -t 1 ]"
	if !strings.Contains(string(raw), noTTY) {
		t.Fatal("missing interactive guard")
	}
	if err := os.WriteFile(setup, []byte(strings.Replace(string(raw), noTTY, "false", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "cancel"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	invoke("start.command", 7)
	checkCalls("setup\n")
	if err := os.Remove(filepath.Join(root, "cancel")); err != nil {
		t.Fatal(err)
	}
	invoke("start.command", 0)
	checkCalls("setup\ncheck\nrun\n")
}
