package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestWindowsManagementLaunchers(t *testing.T) {
	t.Chdir("..")
	root := filepath.Join(t.TempDir(), "release [中文] & !' space")
	for _, file := range []string{"stop.cmd", "autostart.cmd", "manage.cmd", "scripts/manage.ps1"} {
		if err := copyPublicFile(file, root); err != nil {
			t.Fatal(err)
		}
	}
	const stub = `param([string]$ConfigPath,[string]$TaskName,[switch]$StartNow,[switch]$Uninstall,[switch]$NoPause)
$ErrorActionPreference = 'Stop'
$base = Split-Path -Parent $PSScriptRoot
if ($ConfigPath -ne (Join-Path $base 'config.yaml') -or $TaskName -ne 'WeComAgentDockAutoStart' -or $args.Count) { exit 21 }
$calls = Join-Path $base 'calls'
if ($PSCommandPath -like '*\stop.ps1' -and $NoPause -and !$StartNow -and !$Uninstall) {
    [IO.File]::WriteAllText($calls, 'stop')
    exit 17
}
if ($PSCommandPath -like '*\install-autostart.ps1' -and $StartNow -and !$Uninstall -and !$NoPause) {
    [IO.File]::WriteAllText($calls, 'install')
    exit 18
}
if ($PSCommandPath -like '*\install-autostart.ps1' -and $Uninstall -and !$StartNow -and !$NoPause) {
    [IO.File]::WriteAllText($calls, 'remove')
    exit 19
}
exit 22
`
	for _, file := range []string{"scripts/stop.ps1", "scripts/install-autostart.ps1", "scripts/run.ps1", project + ".exe"} {
		if err := os.WriteFile(filepath.Join(root, file), []byte(stub), 0600); err != nil {
			t.Fatal(err)
		}
	}
	invoke := func(entry, answer, call string, status int) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "cmd.exe", "/d", "/c", entry+".cmd")
		cmd.Dir = root
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		checkManagementCall(t, cmd, root, answer, call, status)
	}
	invoke("stop", "Y", "", 1)
	invoke("autostart", "2", "", 1)
	invoke("manage", "", "", 1)
	// Simulate interactive input only in the test copy. No task cmdlet runs.
	name := filepath.Join(root, "scripts", "manage.ps1")
	raw, err := os.ReadFile(name)
	const guard = "if (-not $interactive)"
	if err != nil || !strings.Contains(string(raw), guard) {
		t.Fatalf("missing interactive guard: %v", err)
	}
	const simulated = `function Read-Host { [Console]::ReadLine() }
function Start-Process {
    param($FilePath,$ArgumentList,$WorkingDirectory,$WindowStyle)
    if ($FilePath -ne (Join-Path $root 'wecom-agent-dock.exe') -or $ArgumentList -ne 'manage' -or
        $WorkingDirectory -ne $root -or $WindowStyle -ne 'Normal' -or $args.Count) { throw 'unexpected invocation' }
    [IO.File]::WriteAllText((Join-Path $root 'calls'), 'menu')
}
if ($false)`
	script := strings.Replace(string(raw), guard, simulated, 1)
	if err := os.WriteFile(name, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	invoke("manage", "", "menu", 0)
	invoke("autostart", "1", "", 1)
	if err := os.WriteFile(filepath.Join(root, "config.yaml"), []byte("synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range managementCases {
		call, exit := tc.call, tc.exit
		if tc.entry == "autostart" && tc.answer == "2" {
			// Removing Windows autostart stops the owned background instance first
			// and aborts before unregistering when stop.ps1 fails.
			call, exit = "stop", 17
		}
		invoke(tc.entry, tc.answer, call, exit)
	}
	// Verify that when stop.ps1 succeeds, autostart choice 2 stops first and then uninstalls.
	stopOK := strings.Replace(strings.Replace(stub, "WriteAllText($calls, 'stop')", "AppendAllText($calls, 'stop')", 1), "exit 17", "exit 0", 1)
	uninstAppend := strings.Replace(stub, "WriteAllText($calls, 'remove')", "AppendAllText($calls, 'remove')", 1)
	if err := os.WriteFile(filepath.Join(root, "scripts/stop.ps1"), []byte(stopOK), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "scripts/install-autostart.ps1"), []byte(uninstAppend), 0600); err != nil {
		t.Fatal(err)
	}
	invoke("autostart", "2", "stopremove", 19)
	if err := os.WriteFile(filepath.Join(root, "scripts/stop.ps1"), []byte(stub), 0600); err != nil {
		t.Fatal(err)
	}
	// Simulate a successful task start and substitute just the readiness probe.
	if err := os.WriteFile(filepath.Join(root, "scripts/install-autostart.ps1"), []byte(strings.Replace(stub, "exit 18", "exit 0", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	const ready = `if (($args -join ' ') -ne 'manage -wait-ready') { exit 24 }
[IO.File]::AppendAllText((Join-Path $PSScriptRoot 'calls'), 'ready')
exit 0`
	if err := os.WriteFile(filepath.Join(root, "ready.ps1"), []byte(ready), 0600); err != nil {
		t.Fatal(err)
	}
	script = strings.Replace(script, "'wecom-agent-dock.exe') manage", "'ready.ps1') manage", 1)
	if err := os.WriteFile(name, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	invoke("autostart", "1", "installready", 0)
}

func TestWindowsManagementClassifiesNonRunCommands(t *testing.T) {
	const probe = `. .\instance-lib.ps1
foreach ($op in 'setup','configure','bots','config','projects','skills','manage') {
    if ((Parse-WeComAgentDockExeArguments -Tokens @($op,'-config','config.yaml')).Kind -ne 'NonRun') { throw $op }
}
if ((Parse-WeComAgentDockExeArguments -Tokens @('run','-config','config.yaml')).Kind -ne 'Run') { throw 'run' }`
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", probe)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("non-run classification: %v %s", err, out)
	}
}

func TestWindowsEntryPoints(t *testing.T) {
	t.Chdir("..")
	root := filepath.Join(t.TempDir(), "release [中文] & space")
	if err := os.MkdirAll(filepath.Join(root, "scripts"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"setup.cmd", "start.cmd", "scripts/start.cmd", "scripts/run.ps1", "scripts/instance-lib.ps1"} {
		if err := copyPublicFile(name, root); err != nil {
			t.Fatal(err)
		}
	}
	// Keep the real console detection but suppress the final "press Enter"
	// pause in the test copy. No real CLI, configuration or login task is used.
	lib, err := os.OpenFile(filepath.Join(root, "scripts", "instance-lib.ps1"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = lib.WriteString("\r\nfunction Read-Host { return '' }\r\n")
	if closeErr := lib.Close(); err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	fixture := filepath.Join(root, "fixture.go")
	const source = `package main
import ("os"; "path/filepath"; "strings")
func main() {
    wd, _ := os.Getwd()
    if len(os.Args) != 4 || os.Args[2] != "-config" || !strings.EqualFold(os.Args[3], filepath.Join(wd, "config.yaml")) { os.Exit(30) }
    f, err := os.OpenFile("calls", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
    if err != nil { os.Exit(31) }
    f.WriteString(os.Args[1]+" ")
    f.Close()
    switch os.Args[1] {
    case "setup":
        if _, err := os.Stat("cancel"); err == nil { os.Exit(7) }
        if err := os.WriteFile("config.yaml", []byte("synthetic"), 0600); err != nil { os.Exit(32) }
    case "check":
        if data, _ := os.ReadFile("config.yaml"); string(data) == "invalid" { os.Exit(8) }
    }
}`
	if err := os.WriteFile(fixture, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("go", "build", "-o", filepath.Join(root, project+".exe"), fixture).CombinedOutput(); err != nil {
		t.Fatalf("build fixture: %v %s", err, out)
	}
	for _, tc := range []struct {
		entry, config string
		console       bool
		exit          int
		calls         string
	}{
		{"setup.cmd", "", false, 1, ""},
		{"start.cmd", "", false, 1, ""},
		{"scripts\\start.cmd", "", false, 1, ""},
		{"setup.cmd", "existing", false, 0, ""},
		{"start.cmd", "invalid", false, 8, "check"},
		{"scripts\\start.cmd", "invalid", false, 8, "check"},
		{"scripts\\run.ps1", "existing", false, 0, "run"},
		{"setup.cmd", "", true, 0, "setup"},
		{"start.cmd", "", true, 0, "setup check run"},
		{"start.cmd", "existing", true, 0, "check run"},
		{"start.cmd", "", true, 7, "setup"},
		{"scripts\\start.cmd", "", true, 0, "setup check run"},
		{"scripts\\start.cmd", "existing", true, 0, "check run"},
		{"scripts\\start.cmd", "", true, 7, "setup"},
	} {
		t.Run(tc.entry+"-"+strconv.Itoa(tc.exit)+"-"+strconv.FormatBool(tc.console), func(t *testing.T) {
			config := filepath.Join(root, "config.yaml")
			calls := filepath.Join(root, "calls")
			result := filepath.Join(root, "result")
			for _, f := range []string{config, calls, result, filepath.Join(root, "cancel")} {
				if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
			}
			if tc.config != "" {
				if err := os.WriteFile(config, []byte(tc.config), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.exit == 7 {
				if err := os.WriteFile(filepath.Join(root, "cancel"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			args := []string{"cmd.exe", "/d", "/c", tc.entry}
			if tc.console {
				// A hidden console provides the same console handles as a double-click.
				// Conhost has its own exit code, so capture the batch return separately.
				driver := "@call " + tc.entry + "\r\n@>result echo %errorlevel%\r\n"
				if err := os.WriteFile(filepath.Join(root, "driver.cmd"), []byte(driver), 0600); err != nil {
					t.Fatal(err)
				}
				args = []string{"conhost.exe", "--headless", "cmd.exe", "/d", "/c", "driver.cmd"}
			} else if strings.HasSuffix(tc.entry, ".ps1") {
				args = []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", tc.entry}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, args[0], args[1:]...)
			cmd.Dir = root
			cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
			if tc.console {
				// Conhost exits immediately on EOF from its input stream.
				in, err := cmd.StdinPipe()
				if err != nil {
					t.Fatal(err)
				}
				defer in.Close()
			}
			out, err := cmd.CombinedOutput()
			if tc.entry == "setup.cmd" && tc.config != "" {
				for _, command := range []string{"config show", "configure"} {
					if !strings.Contains(string(out), ".\\wecom-agent-dock.exe "+command+" -config .\\config.yaml") {
						t.Fatalf("missing %s hint for existing config: %s", command, out)
					}
				}
			}
			if ctx.Err() != nil || cmd.ProcessState == nil || !tc.console && cmd.ProcessState.ExitCode() != tc.exit {
				t.Fatalf("want exit %d, got %v, %v: %s", tc.exit, cmd.ProcessState, err, out)
			}
			if tc.console {
				code, err := os.ReadFile(result)
				if err != nil || strings.TrimSpace(string(code)) != strconv.Itoa(tc.exit) {
					t.Fatalf("want exit %d, got %q, %v: %s", tc.exit, code, err, out)
				}
			}
			trace, _ := os.ReadFile(calls)
			if strings.TrimSpace(string(trace)) != tc.calls {
				t.Fatalf("want calls %q, got %q: %s", tc.calls, trace, out)
			}
			want := tc.config
			if tc.exit == 0 && strings.HasPrefix(tc.calls, "setup") {
				want = "synthetic"
			}
			got, err := os.ReadFile(config)
			if string(got) != want || (want == "" && !errors.Is(err, os.ErrNotExist)) {
				t.Fatalf("want config %q, got %q (%v)", want, got, err)
			}
		})
	}
}
