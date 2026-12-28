package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// psBacktick expands '«' into PowerShell backtick ('`') so PowerShell scripts
// can stay inside readable Go raw strings without backtick quoting conflicts.
func psBacktick(s string) string {
	return strings.ReplaceAll(s, "«", "`")
}

func runPowerShellScript(t *testing.T, script string, envExtra ...string) (string, int) {
	t.Helper()
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", psBacktick(script))
	cmd.Env = append(os.Environ(), envExtra...)
	out, err := cmd.CombinedOutput()
	rc := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			rc = ee.ExitCode()
		} else {
			t.Fatalf("failed to run powershell.exe: %v\noutput:\n%s", err, string(out))
		}
	}
	return string(out), rc
}

func repoRootFromCmdDir(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(filepath.Join(wd, "..", ".."))
}

// P2-03 Round 6: isolated, zero-side-effect tests for Windows task ownership,
// process target matching, stop verification/recheck failures, autostart uninstall
// & overwrite guards, and stop.cmd exit-code passthrough. Never invokes real
// ScheduledTask, CIM, or taskkill operations.
func TestWindowsScriptsOwnershipAndStopVerification(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows PowerShell scripts test")
	}
	repoRoot := repoRootFromCmdDir(t)
	libPath := filepath.Join(repoRoot, "scripts", "instance-lib.ps1")

	t.Run("task_ownership_and_process_target_matrix", func(t *testing.T) {
		ps := `
$ErrorActionPreference = 'Stop'
. '` + strings.ReplaceAll(libPath, "'", "''") + `'

function Assert-Eq($actual, $expected, $label) {
    if ($actual -ne $expected) {
        throw "ASSERT FAILED [$label]: got='$actual' want='$expected'"
    }
}

$rootA = 'D:\Synthetic A'
$rootB = 'D:\Fake B'

# 1. Task ownership matrix
$tDefault = [pscustomobject]@{ Actions = @([pscustomobject]@{ Execute = 'C:\Windows\System32\conhost.exe'; Arguments = "--headless powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File «"$rootA\scripts\run.ps1«" -ConfigPath «".\config.yaml«""; WorkingDirectory = $rootA }) }
Assert-Eq (Test-WeComAgentDockTaskOwnership -Task $tDefault -RepoRoot $rootA -ConfigPath '.\config.yaml').Ownership 'Owned' 'default-relative'

$tAbs = [pscustomobject]@{ Actions = @([pscustomobject]@{ Execute = 'conhost.exe'; Arguments = "--headless powershell.exe -File «"$rootA\scripts\run.ps1«" -ConfigPath «"$rootA\config.yaml«""; WorkingDirectory = $rootA }) }
Assert-Eq (Test-WeComAgentDockTaskOwnership -Task $tAbs -RepoRoot $rootA -ConfigPath '.\config.yaml').Ownership 'Owned' 'default-absolute-with-spaces'

$tLegacyNoCfg = [pscustomobject]@{ Actions = @([pscustomobject]@{ Execute = 'powershell.exe'; Arguments = "-NoProfile -File «"$rootA\scripts\run.ps1«""; WorkingDirectory = $rootA }) }
Assert-Eq (Test-WeComAgentDockTaskOwnership -Task $tLegacyNoCfg -RepoRoot $rootA -ConfigPath '.\config.yaml').Ownership 'Owned' 'legacy-no-configpath-default'
Assert-Eq (Test-WeComAgentDockTaskOwnership -Task $tLegacyNoCfg -RepoRoot $rootA -ConfigPath 'other.yaml').Ownership 'Foreign' 'legacy-no-configpath-vs-other'

$tOtherCfg = [pscustomobject]@{ Actions = @([pscustomobject]@{ Execute = 'conhost.exe'; Arguments = "--headless powershell.exe -File «"$rootA\scripts\run.ps1«" -ConfigPath «"other.yaml«""; WorkingDirectory = $rootA }) }
Assert-Eq (Test-WeComAgentDockTaskOwnership -Task $tOtherCfg -RepoRoot $rootA -ConfigPath '.\config.yaml').Ownership 'Foreign' 'same-dir-other-config'
Assert-Eq (Test-WeComAgentDockTaskOwnership -Task $tOtherCfg -RepoRoot $rootA -ConfigPath 'other.yaml').Ownership 'Owned' 'same-dir-other-config-targeted'

$tForeign = [pscustomobject]@{ Actions = @([pscustomobject]@{ Execute = 'conhost.exe'; Arguments = "--headless powershell.exe -File «"$rootB\scripts\run.ps1«" -ConfigPath «".\config.yaml«""; WorkingDirectory = $rootB }) }
Assert-Eq (Test-WeComAgentDockTaskOwnership -Task $tForeign -RepoRoot $rootA -ConfigPath '.\config.yaml').Ownership 'Foreign' 'foreign-dir'

$tCheck = [pscustomobject]@{ Actions = @([pscustomobject]@{ Execute = "$rootA\wecom-agent-dock.exe"; Arguments = 'check'; WorkingDirectory = $rootA }) }
Assert-Eq (Test-WeComAgentDockTaskOwnership -Task $tCheck -RepoRoot $rootA -ConfigPath '.\config.yaml').Ownership 'Foreign' 'direct-exe-check'

$tDirectAbs = [pscustomobject]@{ Actions = @([pscustomobject]@{ Execute = "$rootA\wecom-agent-dock.exe"; Arguments = "run -config «"$rootA\config.yaml«""; WorkingDirectory = $rootA }) }
Assert-Eq (Test-WeComAgentDockTaskOwnership -Task $tDirectAbs -RepoRoot $rootA -ConfigPath '.\config.yaml').Ownership 'Owned' 'direct-exe-abs'

$tDirectRel = [pscustomobject]@{ Actions = @([pscustomobject]@{ Execute = "$rootA\wecom-agent-dock.exe"; Arguments = 'run -config ".\config.yaml"'; WorkingDirectory = $rootA }) }
Assert-Eq (Test-WeComAgentDockTaskOwnership -Task $tDirectRel -RepoRoot $rootA -ConfigPath '.\config.yaml').Ownership 'Owned' 'direct-exe-rel-with-wd'

$tDirectRelNoWD = [pscustomobject]@{ Actions = @([pscustomobject]@{ Execute = "$rootA\wecom-agent-dock.exe"; Arguments = 'run -config ".\config.yaml"'; WorkingDirectory = '' }) }
Assert-Eq (Test-WeComAgentDockTaskOwnership -Task $tDirectRelNoWD -RepoRoot $rootA -ConfigPath '.\config.yaml').Ownership 'Unknown' 'direct-exe-rel-no-wd'

$tDirectNoCfg = [pscustomobject]@{ Actions = @([pscustomobject]@{ Execute = "$rootA\wecom-agent-dock.exe"; Arguments = 'run'; WorkingDirectory = $rootA }) }
Assert-Eq (Test-WeComAgentDockTaskOwnership -Task $tDirectNoCfg -RepoRoot $rootA -ConfigPath '.\config.yaml').Ownership 'Unknown' 'direct-exe-omitted-config'

$tDupCfg = [pscustomobject]@{ Actions = @([pscustomobject]@{ Execute = 'conhost.exe'; Arguments = "--headless powershell.exe -File «"$rootA\scripts\run.ps1«" -ConfigPath «"config.yaml«" -ConfigPath «"other.yaml«""; WorkingDirectory = $rootA }) }
Assert-Eq (Test-WeComAgentDockTaskOwnership -Task $tDupCfg -RepoRoot $rootA -ConfigPath '.\config.yaml').Ownership 'Unknown' 'duplicate-configpath'

$tUnknown = [pscustomobject]@{ Actions = @([pscustomobject]@{ Execute = 'conhost.exe'; Arguments = ''; WorkingDirectory = $rootA }) }
Assert-Eq (Test-WeComAgentDockTaskOwnership -Task $tUnknown -RepoRoot $rootA -ConfigPath '.\config.yaml').Ownership 'Unknown' 'unknown-empty-args'

$tMultiMixed = [pscustomobject]@{ Actions = @($tDefault.Actions[0], $tForeign.Actions[0]) }
Assert-Eq (Test-WeComAgentDockTaskOwnership -Task $tMultiMixed -RepoRoot $rootA -ConfigPath '.\config.yaml').Ownership 'Unknown' 'multi-action-A-and-B'

$tMultiForeign = [pscustomobject]@{ Actions = @($tForeign.Actions[0], $tOtherCfg.Actions[0]) }
Assert-Eq (Test-WeComAgentDockTaskOwnership -Task $tMultiForeign -RepoRoot $rootA -ConfigPath '.\config.yaml').Ownership 'Foreign' 'multi-action-all-foreign'

# 2. Process target matrix
$parentGood = [pscustomobject]@{ ProcessId = 100; Name = 'powershell.exe'; CreationDate = '20261224100000.000000+480'; CommandLine = "powershell.exe -NoProfile -File «"$rootA\scripts\run.ps1«" -ConfigPath «".\config.yaml«"" }
$parentReused = [pscustomobject]@{ ProcessId = 101; Name = 'powershell.exe'; CreationDate = '20261224120000.000000+480'; CommandLine = "powershell.exe -NoProfile -File «"$rootA\scripts\run.ps1«" -ConfigPath «".\config.yaml«"" }
$pmap = @{ 100 = $parentGood; 101 = $parentReused }

$pAbs = [pscustomobject]@{ ProcessId = 201; ParentProcessId = 999; Name = 'wecom-agent-dock.exe'; ExecutablePath = "$rootA\wecom-agent-dock.exe"; CreationDate = '20261224110000.000000+480'; CommandLine = "«"$rootA\wecom-agent-dock.exe«" run -config «"$rootA\config.yaml«"" }
Assert-Eq (Test-WeComAgentDockProcessTarget -ProcessInfo $pAbs -RepoRoot $rootA -ConfigPath '.\config.yaml' -ParentMap @{}).Status 'Match' 'proc-abs-match'

$pAbsOther = [pscustomobject]@{ ProcessId = 202; ParentProcessId = 999; Name = 'wecom-agent-dock.exe'; ExecutablePath = "$rootA\wecom-agent-dock.exe"; CreationDate = '20261224110000.000000+480'; CommandLine = "«"$rootA\wecom-agent-dock.exe«" run -config «"$rootA\other.yaml«"" }
Assert-Eq (Test-WeComAgentDockProcessTarget -ProcessInfo $pAbsOther -RepoRoot $rootA -ConfigPath '.\config.yaml' -ParentMap @{}).Status 'OtherConfig' 'proc-abs-other-config'

$pRelTrusted = [pscustomobject]@{ ProcessId = 203; ParentProcessId = 100; Name = 'wecom-agent-dock.exe'; ExecutablePath = "$rootA\wecom-agent-dock.exe"; CreationDate = '20261224110000.000000+480'; CommandLine = "«"$rootA\wecom-agent-dock.exe«" run -config .\config.yaml" }
Assert-Eq (Test-WeComAgentDockProcessTarget -ProcessInfo $pRelTrusted -RepoRoot $rootA -ConfigPath '.\config.yaml' -ParentMap $pmap).Status 'Match' 'proc-rel-trusted-parent'

$pRelNoParent = [pscustomobject]@{ ProcessId = 204; ParentProcessId = 999; Name = 'wecom-agent-dock.exe'; ExecutablePath = "$rootA\wecom-agent-dock.exe"; CreationDate = '20261224110000.000000+480'; CommandLine = "«"$rootA\wecom-agent-dock.exe«" run -config .\config.yaml" }
Assert-Eq (Test-WeComAgentDockProcessTarget -ProcessInfo $pRelNoParent -RepoRoot $rootA -ConfigPath '.\config.yaml' -ParentMap @{}).Status 'Ambiguous' 'proc-rel-no-parent'

$pRelReusedParent = [pscustomobject]@{ ProcessId = 205; ParentProcessId = 101; Name = 'wecom-agent-dock.exe'; ExecutablePath = "$rootA\wecom-agent-dock.exe"; CreationDate = '20261224110000.000000+480'; CommandLine = "«"$rootA\wecom-agent-dock.exe«" run -config .\config.yaml" }
Assert-Eq (Test-WeComAgentDockProcessTarget -ProcessInfo $pRelReusedParent -RepoRoot $rootA -ConfigPath '.\config.yaml' -ParentMap $pmap).Status 'Ambiguous' 'proc-rel-reused-parent'

$pNoCfg = [pscustomobject]@{ ProcessId = 206; ParentProcessId = 100; Name = 'wecom-agent-dock.exe'; ExecutablePath = "$rootA\wecom-agent-dock.exe"; CreationDate = '20261224110000.000000+480'; CommandLine = "«"$rootA\wecom-agent-dock.exe«" run" }
Assert-Eq (Test-WeComAgentDockProcessTarget -ProcessInfo $pNoCfg -RepoRoot $rootA -ConfigPath '.\config.yaml' -ParentMap $pmap).Status 'Ambiguous' 'proc-omitted-config'

$pDupCfg = [pscustomobject]@{ ProcessId = 207; ParentProcessId = 100; Name = 'wecom-agent-dock.exe'; ExecutablePath = "$rootA\wecom-agent-dock.exe"; CreationDate = '20261224110000.000000+480'; CommandLine = "«"$rootA\wecom-agent-dock.exe«" run -config «"$rootA\config.yaml«" -config «"$rootA\other.yaml«"" }
Assert-Eq (Test-WeComAgentDockProcessTarget -ProcessInfo $pDupCfg -RepoRoot $rootA -ConfigPath '.\config.yaml' -ParentMap $pmap).Status 'Ambiguous' 'proc-duplicate-config'

$pCheck = [pscustomobject]@{ ProcessId = 208; ParentProcessId = 999; Name = 'wecom-agent-dock.exe'; ExecutablePath = "$rootA\wecom-agent-dock.exe"; CreationDate = '20261224110000.000000+480'; CommandLine = "«"$rootA\wecom-agent-dock.exe«" check -config «"$rootA\config.yaml«"" }
Assert-Eq (Test-WeComAgentDockProcessTarget -ProcessInfo $pCheck -RepoRoot $rootA -ConfigPath '.\config.yaml' -ParentMap @{}).Status 'NonRunSubcommand' 'proc-check'

$pStats = [pscustomobject]@{ ProcessId = 209; ParentProcessId = 999; Name = 'wecom-agent-dock.exe'; ExecutablePath = "$rootA\wecom-agent-dock.exe"; CreationDate = '20261224110000.000000+480'; CommandLine = "«"$rootA\wecom-agent-dock.exe«" stats -days 7" }
Assert-Eq (Test-WeComAgentDockProcessTarget -ProcessInfo $pStats -RepoRoot $rootA -ConfigPath '.\config.yaml' -ParentMap @{}).Status 'NonRunSubcommand' 'proc-stats'

$pSkills = [pscustomobject]@{ ProcessId = 210; ParentProcessId = 999; Name = 'wecom-agent-dock.exe'; ExecutablePath = "$rootA\wecom-agent-dock.exe"; CreationDate = '20261224110000.000000+480'; CommandLine = "«"$rootA\wecom-agent-dock.exe«" skills -config «"$rootA\config.yaml«"" }
Assert-Eq (Test-WeComAgentDockProcessTarget -ProcessInfo $pSkills -RepoRoot $rootA -ConfigPath '.\config.yaml' -ParentMap @{}).Status 'NonRunSubcommand' 'proc-skills'

Write-Output 'MATRIX_OK'
`
		out, rc := runPowerShellScript(t, ps)
		if rc != 0 || !strings.Contains(out, "MATRIX_OK") {
			t.Fatalf("matrix test failed (rc=%d):\n%s", rc, out)
		}
	})

	t.Run("stop_and_autostart_core_hooks", func(t *testing.T) {
		ps := `
$ErrorActionPreference = 'Stop'
. '` + strings.ReplaceAll(libPath, "'", "''") + `'

function Assert-Eq($actual, $expected, $label) {
    if ($actual -ne $expected) {
        throw "ASSERT FAILED [$label]: got='$actual' want='$expected'"
    }
}

$rootA = 'D:\Synthetic A'
$rootB = 'D:\Fake B'

function New-Task($kind, $state) {
    switch ($kind) {
        'normal'   { $act = [pscustomobject]@{ Execute = 'conhost.exe'; Arguments = "--headless powershell.exe -File «"$rootA\scripts\run.ps1«" -ConfigPath «".\config.yaml«""; WorkingDirectory = $rootA } }
        'foreign'  { $act = [pscustomobject]@{ Execute = 'conhost.exe'; Arguments = "--headless powershell.exe -File «"$rootB\scripts\run.ps1«" -ConfigPath «".\config.yaml«""; WorkingDirectory = $rootB } }
        'othercfg' { $act = [pscustomobject]@{ Execute = 'conhost.exe'; Arguments = "--headless powershell.exe -File «"$rootA\scripts\run.ps1«" -ConfigPath «"other.yaml«""; WorkingDirectory = $rootA } }
        'check'    { $act = [pscustomobject]@{ Execute = "$rootA\wecom-agent-dock.exe"; Arguments = 'check'; WorkingDirectory = $rootA } }
        'unknown'  { $act = [pscustomobject]@{ Execute = 'conhost.exe'; Arguments = ''; WorkingDirectory = $rootA } }
        'multi'    {
            $a1 = [pscustomobject]@{ Execute = 'conhost.exe'; Arguments = "--headless powershell.exe -File «"$rootA\scripts\run.ps1«" -ConfigPath «".\config.yaml«""; WorkingDirectory = $rootA }
            $a2 = [pscustomobject]@{ Execute = 'conhost.exe'; Arguments = "--headless powershell.exe -File «"$rootB\scripts\run.ps1«" -ConfigPath «".\config.yaml«""; WorkingDirectory = $rootB }
            return [pscustomobject]@{ Actions = @($a1, $a2); State = $state }
        }
    }
    return [pscustomobject]@{ Actions = @($act); State = $state }
}

# 1. Stop scenarios matching Section 6 table + timeout
$stopMatrix = @(
    @{ Name = 'normal';         WantExit = 0; WantStop = $true  },
    @{ Name = 'foreign';        WantExit = 0; WantStop = $false },
    @{ Name = 'othercfg';       WantExit = 0; WantStop = $false },
    @{ Name = 'check';          WantExit = 0; WantStop = $false },
    @{ Name = 'unknown';        WantExit = 2; WantStop = $false },
    @{ Name = 'multi';          WantExit = 2; WantStop = $false },
    @{ Name = 'denied-first';   WantExit = 5; WantStop = $false },
    @{ Name = 'denied-recheck'; WantExit = 5; WantStop = $true  },
    @{ Name = 'timeout-task';   WantExit = 3; WantStop = $true  }
)
foreach ($tc in $stopMatrix) {
    $reads = [ref]0
    $stopCalled = [ref]$false
    $hooks = @{
        GetTask = {
            param($n)
            $reads.Value++
            if ($tc.Name -eq 'denied-first' -or ($tc.Name -eq 'denied-recheck' -and $reads.Value -gt 1)) {
                throw 'Access is denied'
            }
            $kind = if ($tc.Name -in @('denied-recheck', 'timeout-task')) { 'normal' } else { $tc.Name }
            $st = if ($reads.Value -eq 1 -or $tc.Name -eq 'timeout-task') { 'Running' } else { 'Ready' }
            return (New-Task $kind $st)
        }
        StopTask = { param($n) $stopCalled.Value = $true }
        GetProcesses = { return @() }
        GetProcessById = { param($p) return $null }
        KillProcess = { param($a) throw 'unexpected kill' }
        SleepMs = { param($ms) Start-Sleep -Milliseconds 10 }
    }
    $r = Invoke-WeComAgentDockStopCore -RepoRoot $rootA -ConfigPath '.\config.yaml' -TimeoutSeconds 1 -Hooks $hooks
    Assert-Eq $r.ExitCode $tc.WantExit "stop-$($tc.Name)-exit"
    Assert-Eq $stopCalled.Value $tc.WantStop "stop-$($tc.Name)-called"
    if ($tc.Name -eq 'denied-recheck') {
        $joinedOut = ($r.Stdout -join "«n")
        $joinedErr = ($r.Stderr -join "«n")
        if ($joinedOut -match '已停止') { throw "denied-recheck falsely reported stopped: $joinedOut" }
        if ($joinedErr -notmatch '复查') { throw "denied-recheck missing recheck failure detail: $joinedErr" }
    }
}

# 2. PID reuse protection: target PID changes CreationDate before kill -> KillProcess must NOT be called
$killCalls = [ref]0
$snapReads = [ref]0
$reuseHooks = @{
    GetTask = { param($n) throw 'No MSFT_ScheduledTask objects found' }
    GetProcesses = {
        $snapReads.Value++
        if ($snapReads.Value -eq 1) {
            return @([pscustomobject]@{ ProcessId = 500; ParentProcessId = 1; Name = 'wecom-agent-dock.exe'; ExecutablePath = "$rootA\wecom-agent-dock.exe"; CreationDate = '20261224100000'; CommandLine = "«"$rootA\wecom-agent-dock.exe«" run -config «"$rootA\config.yaml«"" })
        }
        return @()
    }
    GetProcessById = {
        param($p)
        return [pscustomobject]@{ ProcessId = 500; Name = 'notepad.exe'; ExecutablePath = 'C:\Windows\notepad.exe'; CreationDate = '20261224100500' }
    }
    KillProcess = { param($a) $killCalls.Value++; return [pscustomobject]@{ ExitCode = 0; Output = '' } }
    SleepMs = { param($ms) }
}
$rReuse = Invoke-WeComAgentDockStopCore -RepoRoot $rootA -ConfigPath '.\config.yaml' -TimeoutSeconds 1 -Hooks $reuseHooks
Assert-Eq $rReuse.ExitCode 0 'pid-reuse-exit'
Assert-Eq $killCalls.Value 0 'pid-reuse-no-kill'

# 3. Recheck sees unreadable process ExecutablePath -> must fail with exit 5 (never report stopped)
$snapCount = [ref]0
$killed = [ref]$false
$unreadableHooks = @{
    GetTask = { param($n) throw 'No MSFT_ScheduledTask objects found' }
    GetProcesses = {
        $snapCount.Value++
        if ($snapCount.Value -eq 1) {
            return @([pscustomobject]@{ ProcessId = 600; ParentProcessId = 1; Name = 'wecom-agent-dock.exe'; ExecutablePath = "$rootA\wecom-agent-dock.exe"; CreationDate = '20261224100000'; CommandLine = "«"$rootA\wecom-agent-dock.exe«" run -config «"$rootA\config.yaml«"" })
        }
        return @([pscustomobject]@{ ProcessId = 600; ParentProcessId = 1; Name = 'wecom-agent-dock.exe'; ExecutablePath = ''; CreationDate = '20261224100000'; CommandLine = '' })
    }
    GetProcessById = {
        param($p)
        if ($killed.Value) { return $null }
        return [pscustomobject]@{ ProcessId = 600; ParentProcessId = 1; Name = 'wecom-agent-dock.exe'; ExecutablePath = "$rootA\wecom-agent-dock.exe"; CreationDate = '20261224100000'; CommandLine = "«"$rootA\wecom-agent-dock.exe«" run -config «"$rootA\config.yaml«"" }
    }
    KillProcess = { param($a) $killed.Value = $true; return [pscustomobject]@{ ExitCode = 0; Output = '' } }
    SleepMs = { param($ms) Start-Sleep -Milliseconds 10 }
}
$rUnreadable = Invoke-WeComAgentDockStopCore -RepoRoot $rootA -ConfigPath '.\config.yaml' -TimeoutSeconds 1 -Hooks $unreadableHooks
Assert-Eq $rUnreadable.ExitCode 5 'recheck-unreadable-proc-exit'

# 4. Autostart uninstall & overwrite matrix
foreach ($mode in 'uninstall', 'overwrite') {
    foreach ($kind in 'normal', 'foreign', 'othercfg', 'check', 'unknown', 'multi') {
        $actCalled = [ref]$false
        $regSpec = [ref]$null
        $startCalled = [ref]$false
        $hooks = @{
            GetTask = { param($n) return (New-Task $kind 'Ready') }
            UnregisterTask = { param($n) $actCalled.Value = $true }
            RegisterTask = { param($spec) $actCalled.Value = $true; $regSpec.Value = $spec }
            StartTask = { param($n) $startCalled.Value = $true }
            TestConfigExists = { param($p) return $true }
        }
        if ($mode -eq 'uninstall') {
            $r = Invoke-WeComAgentDockAutostartCore -RepoRoot $rootA -ConfigPath '.\config.yaml' -Uninstall -Hooks $hooks
        } else {
            $r = Invoke-WeComAgentDockAutostartCore -RepoRoot $rootA -ConfigPath '.\config.yaml' -StartNow -Hooks $hooks
        }
        $wantExit = if ($kind -eq 'normal') { 0 } else { 1 }
        $wantCalled = ($kind -eq 'normal')
        Assert-Eq $r.ExitCode $wantExit "autostart-$mode-$kind-exit"
        Assert-Eq $actCalled.Value $wantCalled "autostart-$mode-$kind-called"
        if ($mode -eq 'overwrite' -and $kind -eq 'normal') {
            Assert-Eq $startCalled.Value $true 'autostart-startnow-called'
            if ($regSpec.Value.Argument -notmatch [regex]::Escape("-ConfigPath «"$rootA\config.yaml«"")) {
                throw "autostart did not embed absolute config path: $($regSpec.Value.Argument)"
            }
        }
    }
}

Write-Output 'HOOKS_OK'
`
		out, rc := runPowerShellScript(t, ps)
		if rc != 0 || !strings.Contains(out, "HOOKS_OK") {
			t.Fatalf("hooks test failed (rc=%d):\n%s", rc, out)
		}
	})

	t.Run("stop_pid_reuse_subsecond_lookup_missing_and_preforce_checks", func(t *testing.T) {
		ps := `
$ErrorActionPreference = 'Stop'
. '` + strings.ReplaceAll(libPath, "'", "''") + `'

function Assert-Eq($actual, $expected, $label) {
    if ($actual -ne $expected) {
        throw "ASSERT FAILED [$label]: got='$actual' want='$expected'"
    }
}

$rootA = 'D:\Synthetic A'
$started = [datetime]'2026-12-24T23:05:01.100'
$original = [pscustomobject]@{
    ProcessId       = 501
    ParentProcessId = 700
    Name            = 'wecom-agent-dock.exe'
    ExecutablePath  = "$rootA\wecom-agent-dock.exe"
    CommandLine     = "«"$rootA\wecom-agent-dock.exe«" run -config «"$rootA\config.yaml«""
    CreationDate    = $started
}

# Manual relative -config without trusted parent stays Ambiguous.
$relative = $original.PSObject.Copy()
$relative.CommandLine = "«"$rootA\wecom-agent-dock.exe«" run -config .\config.yaml"
Assert-Eq (Test-WeComAgentDockProcessTarget -ProcessInfo $relative -RepoRoot $rootA -ConfigPath '.\config.yaml' -ParentMap @{}).Status 'Ambiguous' 'manual-relative-ambiguous'

foreach ($relativeConfig in @('D:config.yaml','\Synthetic A\config.yaml')) {
    $relative.CommandLine = "«"$rootA\wecom-agent-dock.exe«" run -config «"$relativeConfig«""
    Assert-Eq (Test-WeComAgentDockProcessTarget -ProcessInfo $relative -RepoRoot $rootA -ConfigPath '.\config.yaml' -ParentMap @{}).Status 'Ambiguous' 'partially-qualified-config'
}
Assert-Eq (ConvertTo-NormalizedWindowsPath -Path '\\server\share\cfg.yaml') '\\server\share\cfg.yaml' 'unc'
# 1. Core Round 7 matrix: missing-still-alive, missing-already-exited, reused-ms, reused-sec, normal,
#    same-tick command changed to stats / other config, pre-graceful access denied.
$cases = @(
    @{ Id = 'missing-alive';  WantExit = 5; WantSnap = 2; WantKill = 0; ErrMatch = '按 PID 复核返回空' },
    @{ Id = 'missing-exited'; WantExit = 0; WantSnap = 2; WantKill = 0; OutMatch = '已退出' },
    @{ Id = 'reused-ms';      WantExit = 0; WantSnap = 2; WantKill = 0; OutMatch = '跳过 PID 501' },
    @{ Id = 'reused-sec';     WantExit = 0; WantSnap = 2; WantKill = 0; OutMatch = '跳过 PID 501' },
    @{ Id = 'cmd-stats';      WantExit = 0; WantSnap = 2; WantKill = 0; OutMatch = '非运行子命令' },
    @{ Id = 'cmd-othercfg';   WantExit = 0; WantSnap = 2; WantKill = 0; OutMatch = '其他配置' },
    @{ Id = 'lookup-denied';  WantExit = 5; WantSnap = 1; WantKill = 0; ErrMatch = 'Access is denied' },
    @{ Id = 'normal';         WantExit = 0; WantSnap = 2; WantKill = 1; OutMatch = '已停止当前目录' }
)
foreach ($tc in $cases) {
    $observed = $original.PSObject.Copy()
    switch ($tc.Id) {
        'reused-ms'    { $observed.CreationDate = $started.AddMilliseconds(150); $observed.CommandLine = "«"$rootA\wecom-agent-dock.exe«" check" }
        'reused-sec'   { $observed.CreationDate = $started.AddSeconds(1); $observed.CommandLine = "«"$rootA\wecom-agent-dock.exe«" check" }
        'cmd-stats'    { $observed.CommandLine = "«"$rootA\wecom-agent-dock.exe«" stats -days 7" }
        'cmd-othercfg' { $observed.CommandLine = "«"$rootA\wecom-agent-dock.exe«" run -config «"$rootA\other.yaml«"" }
    }
    $c = [pscustomobject]@{ snap = 0; byid = 0; kill = 0 }
    $hooks = @{
        GetTask = { param($n) throw 'No MSFT_ScheduledTask objects found' }
        StopTask = { throw 'unexpected stop task' }
        GetProcesses = {
            $c.snap++
            if ($c.snap -eq 1 -or $tc.Id -eq 'missing-alive') { return @($original) }
            return @()
        }
        GetProcessById = {
            param($p)
            $c.byid++
            if ($tc.Id -eq 'lookup-denied') { throw 'Access is denied' }
            if ($tc.Id -eq 'missing-alive' -or $tc.Id -eq 'missing-exited' -or $c.kill -gt 0) { return $null }
            return $observed
        }
        KillProcess = { param($a) $c.kill++; return [pscustomobject]@{ ExitCode = 0; Output = '' } }
        SleepMs = { param($ms) }
    }
    $res = Invoke-WeComAgentDockStopCore -RepoRoot $rootA -ConfigPath '.\config.yaml' -TimeoutSeconds 1 -Hooks $hooks
    Assert-Eq $res.ExitCode $tc.WantExit "$($tc.Id)-exit"
    Assert-Eq $c.snap $tc.WantSnap "$($tc.Id)-snap"
    Assert-Eq $c.kill $tc.WantKill "$($tc.Id)-kill"
    $outStr = ($res.Stdout -join ' ')
    $errStr = ($res.Stderr -join ' ')
    if ($tc.ContainsKey('OutMatch') -and ($outStr -notmatch $tc.OutMatch)) {
        throw "ASSERT FAILED [$($tc.Id)-stdout]: '$outStr' did not match '$($tc.OutMatch)'"
    }
    if ($tc.ContainsKey('ErrMatch') -and ($errStr -notmatch $tc.ErrMatch)) {
        throw "ASSERT FAILED [$($tc.Id)-stderr]: '$errStr' did not match '$($tc.ErrMatch)'"
    }
}

# 2. Pre-force-kill identity & access verification: graceful kill runs once (kill=1),
#    then before force kill the PID is reused / switched to stats / other config / access denied ->
#    force kill (/F) must NEVER be invoked (kill remains 1).
$preForceCases = @(
    @{ Id = 'force-reused-ms'; WantExit = 0; WantKill = 1; OutMatch = '跳过强制终止' },
    @{ Id = 'force-stats';     WantExit = 0; WantKill = 1; OutMatch = '跳过强制终止' },
    @{ Id = 'force-othercfg';  WantExit = 0; WantKill = 1; OutMatch = '跳过强制终止' },
    @{ Id = 'force-denied';    WantExit = 5; WantKill = 1; ErrMatch = 'Access is denied' },
    @{ Id = 'force-unreadable-exe'; WantExit = 5; WantKill = 1; ErrMatch = '拒绝终止' }
)
foreach ($tc in $preForceCases) {
    $c = [pscustomobject]@{ snap = 0; byid = 0; kill = 0; forceCalled = $false }
    $hooks = @{
        GetTask = { param($n) throw 'No MSFT_ScheduledTask objects found' }
        GetProcesses = {
            $c.snap++
            if ($c.snap -eq 1) { return @($original) }
            return @()
        }
        GetProcessById = {
            param($p)
            $c.byid++
            if ($c.kill -eq 0) {
                return $original
            }
            if ($tc.Id -eq 'force-denied') {
                throw 'Access is denied'
            }
            $mut = $original.PSObject.Copy()
            switch ($tc.Id) {
                'force-reused-ms'      { $mut.CreationDate = $started.AddMilliseconds(150); $mut.CommandLine = "«"$rootA\wecom-agent-dock.exe«" check" }
                'force-stats'          { $mut.CommandLine = "«"$rootA\wecom-agent-dock.exe«" stats -days 7" }
                'force-othercfg'       { $mut.CommandLine = "«"$rootA\wecom-agent-dock.exe«" run -config «"$rootA\other.yaml«"" }
                'force-unreadable-exe' { $mut.ExecutablePath = '' }
            }
            return $mut
        }
        KillProcess = {
            param($a)
            $c.kill++
            if ($a -contains '/F') { $c.forceCalled = $true }
            # Return non-zero from graceful kill so stop logic immediately enters the pre-force-kill check.
            return [pscustomobject]@{ ExitCode = 1; Output = 'graceful ignored' }
        }
        SleepMs = { param($ms) }
    }
    $res = Invoke-WeComAgentDockStopCore -RepoRoot $rootA -ConfigPath '.\config.yaml' -TimeoutSeconds 1 -Hooks $hooks
    Assert-Eq $res.ExitCode $tc.WantExit "$($tc.Id)-exit"
    Assert-Eq $c.kill $tc.WantKill "$($tc.Id)-kill"
    Assert-Eq $c.forceCalled $false "$($tc.Id)-no-force-kill"
    $outStr = ($res.Stdout -join ' ')
    $errStr = ($res.Stderr -join ' ')
    if ($tc.ContainsKey('OutMatch') -and ($outStr -notmatch $tc.OutMatch)) {
        throw "ASSERT FAILED [$($tc.Id)-stdout]: '$outStr' did not match '$($tc.OutMatch)'"
    }
    if ($tc.ContainsKey('ErrMatch') -and ($errStr -notmatch $tc.ErrMatch)) {
        throw "ASSERT FAILED [$($tc.Id)-stderr]: '$errStr' did not match '$($tc.ErrMatch)'"
    }
}

Write-Output 'R7_STOP_OK'
`
		out, rc := runPowerShellScript(t, ps)
		if rc != 0 || !strings.Contains(out, "R7_STOP_OK") {
			t.Fatalf("Round 7 stop verification test failed (rc=%d):\n%s", rc, out)
		}
	})

	t.Run("isolated_script_copies_and_stop_cmd_exit_code_passthrough", func(t *testing.T) {
		tmp := t.TempDir()
		instDir := filepath.Join(tmp, "Synthetic A")
		scriptsDir := filepath.Join(instDir, "scripts")
		if err := os.MkdirAll(scriptsDir, 0700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"instance-lib.ps1", "stop.ps1", "install-autostart.ps1", "stop.cmd"} {
			raw, err := os.ReadFile(filepath.Join(repoRoot, "scripts", name))
			if err != nil {
				t.Fatal(err)
			}
			// Inject mock shadow functions into the temp copy of instance-lib.ps1 so
			// stop.ps1, install-autostart.ps1, and stop.cmd execute end-to-end with
			// ZERO real ScheduledTask, CIM, or taskkill invocations.
			if name == "instance-lib.ps1" {
				mockPrefix := psBacktick("\r\n" +
					"$script:MockReads = 0\r\n" +
					"function Get-ScheduledTask { param($TaskName,$TaskPath,$ErrorAction)\r\n" +
					"  if ($TaskPath -ne '\\') { throw \"unexpected TaskPath: $TaskPath\" }\r\n" +
					"  $script:MockReads++\r\n" +
					"  $c = $env:QBOT_TEST_CASE\r\n" +
					"  if ($c -eq 'none') { throw 'No MSFT_ScheduledTask objects found' }\r\n" +
					"  if ($c -eq 'denied-first' -or ($c -eq 'denied-recheck' -and $script:MockReads -gt 1)) { throw 'Access is denied' }\r\n" +
					"  $w = $env:QBOT_TEST_ROOT\r\n" +
					"  if ($c -eq 'foreign') { $w = 'D:\\Fake B' }\r\n" +
					"  $cfg = '.\\config.yaml'\r\n" +
					"  if ($c -eq 'othercfg') { $cfg = 'other.yaml' }\r\n" +
					"  $act = [pscustomobject]@{ Execute='conhost.exe'; Arguments=\"--headless powershell.exe -File «\"$w\\scripts\\run.ps1«\" -ConfigPath «\"$cfg«\"\"; WorkingDirectory=$w }\r\n" +
					"  if ($c -eq 'unknown') { $act = [pscustomobject]@{ Execute='conhost.exe'; Arguments=''; WorkingDirectory=$w } }\r\n" +
					"  if ($c -eq 'check') { $act = [pscustomobject]@{ Execute=\"$w\\wecom-agent-dock.exe\"; Arguments='check'; WorkingDirectory=$w } }\r\n" +
					"  $st = if ($script:MockReads -eq 1) { 'Running' } else { 'Ready' }\r\n" +
					"  [pscustomobject]@{ Actions=@($act); State=$st }\r\n" +
					"}\r\n" +
					"function Stop-ScheduledTask { param($TaskName,$TaskPath,$ErrorAction) if ($TaskPath -ne '\\') { throw \"unexpected TaskPath: $TaskPath\" }; Write-Host 'MOCK_STOP_CALLED' }\r\n" +
					"function Unregister-ScheduledTask { param($TaskName,$TaskPath,$Confirm,$ErrorAction) if ($TaskPath -ne '\\') { throw \"unexpected TaskPath: $TaskPath\" }; Write-Host 'MOCK_UNREG_CALLED' }\r\n" +
					"function Register-ScheduledTask { param($TaskName,$TaskPath,$Action,$Trigger,$Settings,$Principal,$Description,$Force,$ErrorAction) if ($TaskPath -ne '\\') { throw \"unexpected TaskPath: $TaskPath\" }; Write-Host 'MOCK_REG_CALLED' }\r\n" +
					"function Start-ScheduledTask { param($TaskName,$TaskPath,$ErrorAction) if ($TaskPath -ne '\\') { throw \"unexpected TaskPath: $TaskPath\" }; Write-Host 'MOCK_START_CALLED' }\r\n" +
					"function Get-CimInstance { param($ClassName,$Filter,$ErrorAction) return @() }\r\n" +
					"function Start-Sleep { param($Milliseconds) }\r\n")
				body := strings.TrimPrefix(string(raw), "\xef\xbb\xbf")
				raw = append([]byte{0xEF, 0xBB, 0xBF}, []byte(mockPrefix+body)...)
			}
			if err := os.WriteFile(filepath.Join(scriptsDir, name), raw, 0600); err != nil {
				t.Fatal(err)
			}
		}

		// Verify stop.ps1 across all 7 scenarios from Section 6 table.
		stopCases := []struct {
			scenario   string
			wantExit   int
			wantAction bool
		}{
			{"normal", 0, true},
			{"foreign", 0, false},
			{"othercfg", 0, false},
			{"check", 0, false},
			{"unknown", 2, false},
			{"denied-first", 5, false},
			{"denied-recheck", 5, true},
		}
		for _, tc := range stopCases {
			cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", filepath.Join(scriptsDir, "stop.ps1"), "-NoPause")
			cmd.Env = append(os.Environ(), "QBOT_TEST_CASE="+tc.scenario, "QBOT_TEST_ROOT="+instDir)
			out, err := cmd.CombinedOutput()
			rc := 0
			if err != nil {
				if ee, ok := err.(*exec.ExitError); ok {
					rc = ee.ExitCode()
				} else {
					t.Fatal(err)
				}
			}
			acted := strings.Contains(string(out), "MOCK_STOP_CALLED")
			if rc != tc.wantExit || acted != tc.wantAction {
				t.Fatalf("stop.ps1 [%s]: got exit=%d action=%v, want exit=%d action=%v\noutput:\n%s", tc.scenario, rc, acted, tc.wantExit, tc.wantAction, string(out))
			}
		}

		// Verify install-autostart.ps1 -Uninstall across all 5 ownership scenarios.
		uninstCases := []struct {
			scenario   string
			wantExit   int
			wantAction bool
		}{
			{"normal", 0, true},
			{"foreign", 1, false},
			{"othercfg", 1, false},
			{"check", 1, false},
			{"unknown", 1, false},
		}
		for _, tc := range uninstCases {
			cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", filepath.Join(scriptsDir, "install-autostart.ps1"), "-Uninstall")
			cmd.Env = append(os.Environ(), "QBOT_TEST_CASE="+tc.scenario, "QBOT_TEST_ROOT="+instDir)
			out, err := cmd.CombinedOutput()
			rc := 0
			if err != nil {
				if ee, ok := err.(*exec.ExitError); ok {
					rc = ee.ExitCode()
				} else {
					t.Fatal(err)
				}
			}
			acted := strings.Contains(string(out), "MOCK_UNREG_CALLED")
			if rc != tc.wantExit || acted != tc.wantAction {
				t.Fatalf("install-autostart.ps1 -Uninstall [%s]: got exit=%d action=%v, want exit=%d action=%v\noutput:\n%s", tc.scenario, rc, acted, tc.wantExit, tc.wantAction, string(out))
			}
		}

		// Verify stop.cmd --no-pause preserves exact non-zero exit codes (0, 2, 5).
		for _, tc := range []struct {
			scenario string
			wantExit int
		}{
			{"none", 0},
			{"unknown", 2},
			{"denied-recheck", 5},
		} {
			cmd := exec.Command("cmd.exe", "/c", filepath.Join(scriptsDir, "stop.cmd"), "--no-pause")
			cmd.Env = append(os.Environ(), "QBOT_TEST_CASE="+tc.scenario, "QBOT_TEST_ROOT="+instDir)
			out, err := cmd.CombinedOutput()
			rc := 0
			if err != nil {
				if ee, ok := err.(*exec.ExitError); ok {
					rc = ee.ExitCode()
				} else {
					t.Fatal(err)
				}
			}
			if rc != tc.wantExit {
				t.Fatalf("stop.cmd [%s]: got exit=%d want=%d\noutput:\n%s", tc.scenario, rc, tc.wantExit, string(out))
			}
		}
	})
}
