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
	const stub = `param([string]$ConfigPath,[string]$TaskName,[switch]$StartNow,[switch]$Uninstall,[switch]$StopOwnedBackground,[switch]$NoPause)
$ErrorActionPreference = 'Stop'
$base = Split-Path -Parent $PSScriptRoot
if ($ConfigPath -ne (Join-Path $base 'config.yaml') -or $TaskName -ne 'WeComAgentDockAutoStart' -or $args.Count) { exit 21 }
$calls = Join-Path $base 'calls'
if ($PSCommandPath -like '*\stop.ps1' -and $NoPause -and !$StartNow -and !$Uninstall -and !$StopOwnedBackground) {
    [IO.File]::WriteAllText($calls, 'stop')
    exit 17
}
if ($PSCommandPath -like '*\install-autostart.ps1' -and $StartNow -and !$Uninstall -and !$StopOwnedBackground -and !$NoPause) {
    [IO.File]::WriteAllText($calls, 'install')
    exit 18
}
if ($PSCommandPath -like '*\install-autostart.ps1' -and $Uninstall -and $StopOwnedBackground -and !$StartNow -and !$NoPause) {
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
		invoke(tc.entry, tc.answer, tc.call, tc.exit)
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

func TestWindowsAutostartRemovePreservesForegroundInstance(t *testing.T) {
	t.Chdir("..")
	root := filepath.Join(t.TempDir(), "release [中文] & space")
	for _, file := range []string{"autostart.cmd", "scripts/manage.ps1", "scripts/stop.ps1", "scripts/install-autostart.ps1", "scripts/instance-lib.ps1"} {
		if err := copyPublicFile(file, root); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "config.yaml"), []byte("synthetic"), 0600); err != nil {
		t.Fatal(err)
	}

	// Simulate interactive console only inside isolated temp copy of manage.ps1.
	managePath := filepath.Join(root, "scripts", "manage.ps1")
	manageRaw, err := os.ReadFile(managePath)
	if err != nil {
		t.Fatal(err)
	}
	const guard = "if (-not $interactive)"
	if !strings.Contains(string(manageRaw), guard) {
		t.Fatal("missing interactive guard in manage.ps1")
	}
	manageSim := "function Read-Host { [Console]::ReadLine() }\r\nif ($false)"
	if err := os.WriteFile(managePath, []byte(strings.Replace(string(manageRaw), guard, manageSim, 1)), 0600); err != nil {
		t.Fatal(err)
	}

	// Prepend pure mock cmdlets into isolated temp copy of instance-lib.ps1 so
	// autostart.cmd choice 2 runs end-to-end with zero real OS task/process calls.
	libPath := filepath.Join(root, "scripts", "instance-lib.ps1")
	libRaw, err := os.ReadFile(libPath)
	if err != nil {
		t.Fatal(err)
	}
	mockHeader := strings.ReplaceAll(`
$script:SimStopTaskCalls = 0
function Get-ScheduledTask {
    param($TaskName, $TaskPath, $ErrorAction)
    $mode = $env:DOCK_TEST_AUTOSTART_CASE
    $r = $env:DOCK_TEST_ROOT
    switch ($mode) {
        'no_task' { throw 'No MSFT_ScheduledTask objects found' }
        'ready_fg_interactive' {
            $act = [pscustomobject]@{ Execute = 'conhost.exe'; Arguments = "--headless powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File «"$r\scripts\run.ps1«" -ConfigPath «"$r\config.yaml«""; WorkingDirectory = $r }
            return [pscustomobject]@{ Actions = @($act); State = 'Ready' }
        }
        'ready_fg_direct' {
            $act = [pscustomobject]@{ Execute = 'conhost.exe'; Arguments = "--headless powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File «"$r\scripts\run.ps1«" -ConfigPath «"$r\config.yaml«""; WorkingDirectory = $r }
            return [pscustomobject]@{ Actions = @($act); State = 'Ready' }
        }
        'foreign_task' {
            $other = 'D:\OtherInstall'
            $act = [pscustomobject]@{ Execute = 'conhost.exe'; Arguments = "--headless powershell.exe -File «"$other\scripts\run.ps1«" -ConfigPath «"$other\config.yaml«""; WorkingDirectory = $other }
            return [pscustomobject]@{ Actions = @($act); State = 'Running' }
        }
        'unknown_task' {
            $act = [pscustomobject]@{ Execute = 'conhost.exe'; Arguments = ''; WorkingDirectory = $r }
            return [pscustomobject]@{ Actions = @($act); State = 'Running' }
        }
        { $_ -in @('owned_bg_running','running_unknown_parent','running_manual','running_noninteractive') } {
            $act = [pscustomobject]@{ Execute = 'conhost.exe'; Arguments = "--headless powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File «"$r\scripts\run.ps1«" -ConfigPath «"$r\config.yaml«""; WorkingDirectory = $r }
            $st = if ($script:SimStopTaskCalls -gt 0) { 'Ready' } else { 'Running' }
            return [pscustomobject]@{ Actions = @($act); State = $st }
        }
        'owned_bg_stop_fail' {
            $act = [pscustomobject]@{ Execute = 'conhost.exe'; Arguments = "--headless powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File «"$r\scripts\run.ps1«" -ConfigPath «"$r\config.yaml«""; WorkingDirectory = $r }
            return [pscustomobject]@{ Actions = @($act); State = 'Running' }
        }
        'owned_bg_kill_fail' {
            $act = [pscustomobject]@{ Execute = 'conhost.exe'; Arguments = "--headless powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File «"$r\scripts\run.ps1«" -ConfigPath «"$r\config.yaml«""; WorkingDirectory = $r }
            $st = if ($script:SimStopTaskCalls -gt 0) { 'Ready' } else { 'Running' }
            return [pscustomobject]@{ Actions = @($act); State = $st }
        }
    }
    throw "unknown test case: $mode"
}
function Stop-ScheduledTask {
    param($TaskName, $TaskPath, $ErrorAction)
    $script:SimStopTaskCalls++
    [IO.File]::AppendAllText((Join-Path $env:DOCK_TEST_ROOT 'trace'), 'stoptask;')
    if ($env:DOCK_TEST_AUTOSTART_CASE -eq 'owned_bg_stop_fail') {
        throw 'Access is denied'
    }
}
function Unregister-ScheduledTask {
    param($TaskName, $TaskPath, $Confirm, $ErrorAction)
    [IO.File]::AppendAllText((Join-Path $env:DOCK_TEST_ROOT 'trace'), 'unreg;')
}
function Start-Sleep { param($Milliseconds) }
$script:SimKilledPids = @{}
function taskkill.exe {
    $pidIdx = [Array]::IndexOf($args, '/PID')
    $pidVal = if ($pidIdx -ge 0 -and ($pidIdx + 1) -lt $args.Count) { [int]$args[$pidIdx + 1] } else { 0 }
    [IO.File]::AppendAllText((Join-Path $env:DOCK_TEST_ROOT 'trace'), "kill:$pidVal;")
    if ($env:DOCK_TEST_AUTOSTART_CASE -in @('owned_bg_stop_fail', 'owned_bg_kill_fail')) {
        $global:LASTEXITCODE = 1
        return 'Access is denied'
    }
    $script:SimKilledPids[$pidVal] = $true
    $global:LASTEXITCODE = 0
    return 'SUCCESS'
}
function Get-CimInstance {
    param($ClassName, $Filter, $ErrorAction)
    $r = $env:DOCK_TEST_ROOT
    $mode = $env:DOCK_TEST_AUTOSTART_CASE
    $procs = @()
    if ($mode -in @('no_task', 'ready_fg_interactive', 'foreign_task', 'unknown_task')) {
        $psParent = [pscustomobject]@{
            ProcessId = 3100; ParentProcessId = 2000; Name = 'powershell.exe'; CreationDate = '20261231010000'
            CommandLine = "powershell.exe -NoProfile -ExecutionPolicy Bypass -File «"$r\scripts\run.ps1«" -InteractiveStart"
        }
        $fgBot = [pscustomobject]@{
            ProcessId = 3101; ParentProcessId = 3100; Name = 'wecom-agent-dock.exe'; CreationDate = '20261231010001'
            ExecutablePath = "$r\wecom-agent-dock.exe"
            CommandLine = "«"$r\wecom-agent-dock.exe«" run -config «"$r\config.yaml«""
        }
        if (-not $script:SimKilledPids[3101]) { $procs += @($psParent, $fgBot) }
    } elseif ($mode -in @('running_manual','running_noninteractive')) {
        $flag = if ($mode -eq 'running_noninteractive') { '-NonInteractive' } else { '' }
        $procs += [pscustomobject]@{
            ProcessId = 3100; ParentProcessId = 2000; Name = 'powershell.exe'; CreationDate = '20261231010000'
            CommandLine = "powershell.exe $flag -File «"$r\scripts\run.ps1«""
        }
        $procs += [pscustomobject]@{
            ProcessId = 3101; ParentProcessId = 3100; Name = 'wecom-agent-dock.exe'; CreationDate = '20261231010001'
            ExecutablePath = "$r\wecom-agent-dock.exe"
            CommandLine = "«"$r\wecom-agent-dock.exe«" run -config «"$r\config.yaml«""
        }
    } elseif ($mode -in @('ready_fg_direct','running_unknown_parent')) {
        $fgDirect = [pscustomobject]@{
            ProcessId = 3201; ParentProcessId = 9999; Name = 'wecom-agent-dock.exe'; CreationDate = '20261231010001'
            ExecutablePath = "$r\wecom-agent-dock.exe"
            CommandLine = "«"$r\wecom-agent-dock.exe«" run -config «"$r\config.yaml«""
        }
        if (-not $script:SimKilledPids[3201]) { $procs += $fgDirect }
    } elseif ($mode -in @('owned_bg_running', 'owned_bg_stop_fail', 'owned_bg_kill_fail')) {
        $conParent = [pscustomobject]@{
            ProcessId = 4099; ParentProcessId = 1000; Name = 'conhost.exe'; CreationDate = '20261231010000'
            CommandLine = "conhost.exe --headless powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File «"$r\scripts\run.ps1«" -ConfigPath «"$r\config.yaml«""
        }
        $psBg = [pscustomobject]@{
            ProcessId = 4100; ParentProcessId = 4099; Name = 'powershell.exe'; CreationDate = '20261231010000'
            CommandLine = "powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File «"$r\scripts\run.ps1«" -ConfigPath «"$r\config.yaml«""
        }
        $bgBot = [pscustomobject]@{
            ProcessId = 4101; ParentProcessId = 4100; Name = 'wecom-agent-dock.exe'; CreationDate = '20261231010001'
            ExecutablePath = "$r\wecom-agent-dock.exe"
            CommandLine = "«"$r\wecom-agent-dock.exe«" run -config «"$r\config.yaml«""
        }
        if (-not $script:SimKilledPids[4101]) { $procs += @($conParent, $psBg, $bgBot) }
    }
    if ($Filter -match '^ProcessId=(\d+)$') {
        $wantPid = [int]$Matches[1]
        return @($procs | Where-Object { $_.ProcessId -eq $wantPid })
    }
    return $procs
}
`, "«", "`")
	body := strings.TrimPrefix(string(libRaw), "\xef\xbb\xbf")
	if err := os.WriteFile(libPath, append([]byte{0xEF, 0xBB, 0xBF}, []byte(mockHeader+"\r\n"+body)...), 0600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		wantZero  bool
		wantTrace string
		wantText  string
	}{
		{"no_task", true, "", "未找到登录自启任务"},
		{"ready_fg_interactive", true, "unreg;", "已保留"},
		{"ready_fg_direct", true, "unreg;", "已保留"},
		{"foreign_task", false, "", "拒绝卸载"},
		{"unknown_task", false, "", "拒绝卸载"},
		{"running_unknown_parent", true, "stoptask;unreg;", "已保留"},
		{"running_manual", true, "stoptask;unreg;", "已保留"},
		{"running_noninteractive", true, "stoptask;unreg;", "已保留"},
		{"owned_bg_running", true, "stoptask;kill:4101;unreg;", "已卸载登录自启任务"},
		{"owned_bg_stop_fail", false, "stoptask;", "错误"},
		{"owned_bg_kill_fail", false, "stoptask;kill:4101;kill:4101;", "错误"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			traceFile := filepath.Join(root, "trace")
			_ = os.Remove(traceFile)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "cmd.exe", "/d", "/c", "autostart.cmd")
			cmd.Dir = root
			cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
			cmd.Env = append(os.Environ(), "DOCK_TEST_AUTOSTART_CASE="+tc.name, "DOCK_TEST_ROOT="+root)
			cmd.Stdin = strings.NewReader("2\n\n")
			out, err := cmd.CombinedOutput()
			exitZero := err == nil && cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 0
			traceBytes, _ := os.ReadFile(traceFile)
			gotTrace := string(traceBytes)
			if exitZero != tc.wantZero || gotTrace != tc.wantTrace || !strings.Contains(string(out), tc.wantText) {
				t.Fatalf("case %s: exitZero=%v (want %v), trace=%q (want %q), wantText=%q\noutput:\n%s",
					tc.name, exitZero, tc.wantZero, gotTrace, tc.wantTrace, tc.wantText, out)
			}
		})
	}
}
