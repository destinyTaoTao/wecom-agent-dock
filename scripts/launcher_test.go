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

func launcherShell(t *testing.T) string {
	t.Helper()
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
	return sh
}

func TestShellLaunchers(t *testing.T) {
	sh := launcherShell(t)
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
	if !strings.Contains(hints, "manage.cmd / manage.command") {
		t.Fatalf("missing manage entry hint: %s", hints)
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

// Exercise only copied launchers and stand-in management scripts. A failing
// child is intentional: the wrappers must preserve the original exit status.
var managementCases = []struct {
	entry, answer, call string
	exit                int
}{
	{"stop", "", "", 0},
	{"stop", "n", "", 0},
	{"stop", "Y", "stop", 17},
	{"autostart", "", "", 0},
	{"autostart", "1 & echo bad", "", 0},
	{"autostart", "1", "install", 18},
	{"autostart", "2", "remove", 19},
}

func checkManagementCall(t *testing.T, cmd *exec.Cmd, root, answer, call string, status int) {
	t.Helper()
	cmd.Env = append(os.Environ(), "WECOM_AGENT_DOCK_CONFIG=unrelated.yaml")
	cmd.Stdin = strings.NewReader(answer + "\n\n")
	output, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != status {
		t.Fatalf("%v %q want exit %d, got %v: %v %s", cmd.Args, answer, status, cmd.ProcessState, err, output)
	}
	trace := filepath.Join(root, "calls")
	data, err := os.ReadFile(trace)
	if string(data) != call || call == "" && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%v %q invoked %q instead of %q", cmd.Args, answer, data, call)
	}
	if call != "" {
		if err := os.Remove(trace); err != nil {
			t.Fatal(err)
		}
	}
}

func TestShellManagementLaunchers(t *testing.T) {
	sh := launcherShell(t)
	t.Chdir("..")
	root := filepath.Join(t.TempDir(), "release [中文] & !' space")
	for _, entry := range []string{"stop.command", "autostart.command", "manage.command"} {
		if err := copyPublicFile(entry, root); err != nil {
			t.Fatal(err)
		}
	}
	for _, script := range []string{"scripts/stop.sh", "scripts/install-autostart.sh", "manage.command"} {
		if out, err := exec.Command(sh, "-n", script).CombinedOutput(); err != nil {
			t.Fatalf("syntax %s: %v %s", script, err, out)
		}
	}
	if err := os.Mkdir(filepath.Join(root, "scripts"), 0700); err != nil {
		t.Fatal(err)
	}
	const fake = `#!/bin/sh
set -eu
[ "$1" = --config ] && [ "$2" = "$(pwd -P)/config.yaml" ] || exit 20
[ "$3" = --label ] && [ "$4" = com.wecom-agent-dock.agent ] || exit 21
case "$0:$#:${5:-}" in
    ./scripts/stop.sh:4:) printf stop > calls; exit 17 ;;
    ./scripts/install-autostart.sh:5:--start-now) printf install > calls; exit 18 ;;
    ./scripts/install-autostart.sh:5:--uninstall) printf remove > calls; exit 19 ;;
    *) exit 22 ;;
esac
`
	for _, file := range []string{"scripts/stop.sh", "scripts/install-autostart.sh", "scripts/run.sh", project} {
		if err := os.WriteFile(filepath.Join(root, file), []byte(fake), 0700); err != nil {
			t.Fatal(err)
		}
	}
	invoke := func(entry, answer, call string, status int) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, sh, filepath.Base(root)+"/"+entry+".command")
		cmd.Dir = filepath.Dir(root)
		checkManagementCall(t, cmd, root, answer, call, status)
	}
	invoke("stop", "Y", "", 1)
	invoke("autostart", "2", "", 1)
	for _, path := range []string{"stop.command", "autostart.command"} {
		name := filepath.Join(root, path)
		raw, err := os.ReadFile(name)
		const guard = "[ ! -t 0 ] || [ ! -t 1 ]"
		if err != nil || !strings.Contains(string(raw), guard) {
			t.Fatalf("%s missing interactive guard: %v", name, err)
		}
		if err := os.WriteFile(name, []byte(strings.Replace(string(raw), guard, "false", 1)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	invoke("autostart", "1", "", 1)
	if err := os.WriteFile(filepath.Join(root, "config.yaml"), []byte("synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range managementCases {
		invoke(tc.entry, tc.answer, tc.call, tc.exit)
	}
	// A successful install must verify readiness once. No launchctl is used.
	if err := os.WriteFile(filepath.Join(root, "scripts/install-autostart.sh"), []byte(strings.Replace(fake, "exit 18", "exit 0", 1)), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, project), []byte("#!/bin/sh\n[ \"$*\" = 'manage -wait-ready' ] && printf ready >> calls\n"), 0700); err != nil {
		t.Fatal(err)
	}
	invoke("autostart", "1", "installready", 0)
	if err := os.WriteFile(filepath.Join(root, project), []byte("#!/bin/sh\n[ \"$#\" = 1 ] && [ \"$1\" = manage ] && echo menu\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ arg, want string }{{"", "menu"}, {"--inspect", "off"}} {
		cmd := exec.Command(sh, filepath.Base(root)+"/manage.command")
		cmd.Dir = filepath.Dir(root)
		cmd.Env = append(cmd.Environ(), "HOME="+filepath.ToSlash(root))
		if tc.arg != "" {
			cmd.Args = append(cmd.Args, tc.arg)
		}
		if out, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != tc.want {
			t.Fatalf("manage.command %s: %v %s", tc.arg, err, out)
		}
	}
}
