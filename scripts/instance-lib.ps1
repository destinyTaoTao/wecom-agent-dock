# Shared instance ownership, command-line inspection & lifecycle helpers for wecom-agent-dock Windows scripts.
# Safe to dot-source with zero side effects (also used by isolated script tests).

function ConvertTo-NormalizedWindowsPath {
    param(
        [string]$Path,
        [string]$BaseDir = ''
    )
    if ([string]::IsNullOrWhiteSpace($Path)) {
        return ''
    }
    $clean = $Path.Trim().Trim('"').Trim("'")
    if ([string]::IsNullOrWhiteSpace($clean)) {
        return ''
    }
    # PowerShell 5.1 lacks Path.IsPathFullyQualified. Drive-relative and
    # root-relative arguments depend on the OTHER process's working directory.
    if ([System.IO.Path]::IsPathRooted($clean) -and
        $clean -notmatch '^(?:[A-Za-z]:[\\/]|[\\/]{2}[^\\/?\.][^\\/]*[\\/][^\\/]+(?:[\\/]|$))') {
        return ''
    }
    try {
        if (-not [System.IO.Path]::IsPathRooted($clean) -and -not [string]::IsNullOrWhiteSpace($BaseDir)) {
            $clean = Join-Path $BaseDir $clean
        }
        $full = [System.IO.Path]::GetFullPath($clean)
        $root = [System.IO.Path]::GetPathRoot($full)
        if ($full.Length -gt $root.Length) {
            $full = $full.TrimEnd('\', '/')
        }
        return $full
    } catch {
        return ''
    }
}

function Split-WindowsCommandLine {
    param([string]$CommandLine)
    $tokens = [System.Collections.Generic.List[string]]::new()
    if ([string]::IsNullOrWhiteSpace($CommandLine)) {
        return ,$tokens.ToArray()
    }
    $cur = [System.Text.StringBuilder]::new()
    $inQuotes = $false
    $hasToken = $false
    $len = $CommandLine.Length
    for ($i = 0; $i -lt $len; $i++) {
        $ch = $CommandLine[$i]
        if ($ch -eq '"') {
            # Handle doubled quotes inside quoted strings.
            if ($inQuotes -and ($i + 1) -lt $len -and $CommandLine[$i + 1] -eq '"') {
                $null = $cur.Append('"')
                $i++
            } else {
                $inQuotes = -not $inQuotes
                $hasToken = $true
            }
            continue
        }
        if (-not $inQuotes -and [char]::IsWhiteSpace($ch)) {
            if ($hasToken -or $cur.Length -gt 0) {
                $tokens.Add($cur.ToString())
                $null = $cur.Clear()
                $hasToken = $false
            }
            continue
        }
        $null = $cur.Append($ch)
        $hasToken = $true
    }
    if ($hasToken -or $cur.Length -gt 0) {
        $tokens.Add($cur.ToString())
    }
    return ,$tokens.ToArray()
}

function Get-ExecutableLeafName {
    param([string]$Executable)
    if ([string]::IsNullOrWhiteSpace($Executable)) {
        return ''
    }
    $clean = $Executable.Trim().Trim('"').Trim("'")
    if ([string]::IsNullOrWhiteSpace($clean)) {
        return ''
    }
    try {
        return [System.IO.Path]::GetFileName($clean)
    } catch {
        return ''
    }
}

function Test-IsPowerShellHostName {
    param([string]$Executable)
    $leaf = Get-ExecutableLeafName -Executable $Executable
    return ($leaf -imatch '^(powershell|pwsh)(\.exe)?$')
}

function Test-IsConhostName {
    param([string]$Executable)
    $leaf = Get-ExecutableLeafName -Executable $Executable
    return ($leaf -imatch '^conhost(\.exe)?$')
}

function Test-IsWeComAgentDockExeName {
    param([string]$Executable)
    $leaf = Get-ExecutableLeafName -Executable $Executable
    return ($leaf -imatch '^wecom-agent-dock(\.exe)?$')
}

function Parse-WeComAgentDockExeArguments {
    param([string[]]$Tokens)
    $tokList = @($Tokens)
    if ($tokList.Count -eq 0) {
        return [pscustomobject]@{
            Kind       = 'Run'
            Subcommand = 'run'
            HasConfig  = $false
            ConfigArg  = ''
            Reason     = ''
        }
    }

    $idx = 0
    $subcmd = ''
    $first = [string]$tokList[0]
    switch -Regex ($first.ToLowerInvariant()) {
        '^(check|stats|skills|init-config|setup|configure|bots|manage|projects|config|version|help|-v|--version|-h|-help|--help)$' {
            return [pscustomobject]@{
                Kind       = 'NonRun'
                Subcommand = $first
                HasConfig  = $false
                ConfigArg  = ''
                Reason     = "非运行子命令: $first"
            }
        }
        '^run$' {
            $subcmd = 'run'
            $idx = 1
        }
        '^-' {
            # cmd/wecom-agent-dock/main.go defaults to cmdRun when flags are passed directly.
            $subcmd = 'run'
            $idx = 0
        }
        default {
            return [pscustomobject]@{
                Kind       = 'Ambiguous'
                Subcommand = ''
                HasConfig  = $false
                ConfigArg  = ''
                Reason     = "未知子命令: $first"
            }
        }
    }

    $cfgArgs = [System.Collections.Generic.List[string]]::new()
    for ($i = $idx; $i -lt $tokList.Count; $i++) {
        $tok = [string]$tokList[$i]
        if ($tok -ieq '-h' -or $tok -ieq '-help' -or $tok -ieq '--help') {
            return [pscustomobject]@{
                Kind       = 'NonRun'
                Subcommand = 'help'
                HasConfig  = $false
                ConfigArg  = ''
                Reason     = '非运行帮助参数'
            }
        }
        if ($tok -ieq '-config' -or $tok -ieq '--config') {
            if (($i + 1) -ge $tokList.Count) {
                return [pscustomobject]@{
                    Kind       = 'Ambiguous'
                    Subcommand = $subcmd
                    HasConfig  = $false
                    ConfigArg  = ''
                    Reason     = '-config 缺少参数值'
                }
            }
            $val = [string]$tokList[$i + 1]
            if ([string]::IsNullOrWhiteSpace($val)) {
                return [pscustomobject]@{
                    Kind       = 'Ambiguous'
                    Subcommand = $subcmd
                    HasConfig  = $false
                    ConfigArg  = ''
                    Reason     = '-config 参数值为空'
                }
            }
            $cfgArgs.Add($val)
            $i++
        } elseif ($tok -match '(?i)^--?config=(.*)$') {
            $val = [string]$Matches[1]
            if ([string]::IsNullOrWhiteSpace($val)) {
                return [pscustomobject]@{
                    Kind       = 'Ambiguous'
                    Subcommand = $subcmd
                    HasConfig  = $false
                    ConfigArg  = ''
                    Reason     = '-config 参数值为空'
                }
            }
            $cfgArgs.Add($val)
        } else {
            return [pscustomobject]@{
                Kind       = 'Ambiguous'
                Subcommand = $subcmd
                HasConfig  = $false
                ConfigArg  = ''
                Reason     = "存在无法识别的运行参数: $tok"
            }
        }
    }

    if ($cfgArgs.Count -gt 1) {
        return [pscustomobject]@{
            Kind       = 'Ambiguous'
            Subcommand = $subcmd
            HasConfig  = $true
            ConfigArg  = ''
            Reason     = '存在重复的 -config 参数，无法确认实际生效配置'
        }
    }
    if ($cfgArgs.Count -eq 1) {
        return [pscustomobject]@{
            Kind       = 'Run'
            Subcommand = $subcmd
            HasConfig  = $true
            ConfigArg  = $cfgArgs[0]
            Reason     = ''
        }
    }
    return [pscustomobject]@{
        Kind       = 'Run'
        Subcommand = $subcmd
        HasConfig  = $false
        ConfigArg  = ''
        Reason     = ''
    }
}

function Test-WeComAgentDockPowerShellAction {
    param(
        [string[]]$PsTokens,
        [string]$NormWorkDir,
        [string]$NormRoot,
        [string]$ExpectedScript,
        [string]$ExpectedConfig
    )
    $toks = @($PsTokens)
    $scriptTok = ''
    $restStart = -1
    $psWorkDir = ''

    $i = 0
    while ($i -lt $toks.Count) {
        $tok = [string]$toks[$i]
        switch -Regex ($tok.ToLowerInvariant()) {
            '^(-noprofile|-nop|-noninteractive|-noni|-nologo|-nol|-sta|-mta|-noexit)$' {
                $i++
                continue
            }
            '^(-executionpolicy|-ep|-windowstyle|-w|-inputformat|-outputformat|-version)$' {
                if (($i + 1) -ge $toks.Count) {
                    return [pscustomobject]@{ Ownership = 'Unknown'; Reason = "PowerShell 参数缺少值: $tok"; ScriptPath = ''; ExecutablePath = ''; ConfigPath = ''; Subcommand = '' }
                }
                $i += 2
                continue
            }
            '^(-workingdirectory|-wd)$' {
                if (($i + 1) -ge $toks.Count) {
                    return [pscustomobject]@{ Ownership = 'Unknown'; Reason = "PowerShell 参数缺少值: $tok"; ScriptPath = ''; ExecutablePath = ''; ConfigPath = ''; Subcommand = '' }
                }
                $psWorkDir = ConvertTo-NormalizedWindowsPath -Path $toks[$i + 1]
                if ([string]::IsNullOrWhiteSpace($psWorkDir)) {
                    return [pscustomobject]@{ Ownership = 'Unknown'; Reason = 'PowerShell 工作目录参数无效'; ScriptPath = ''; ExecutablePath = ''; ConfigPath = ''; Subcommand = '' }
                }
                $i += 2
                continue
            }
            '^(-file|-f)$' {
                if (($i + 1) -ge $toks.Count) {
                    return [pscustomobject]@{ Ownership = 'Unknown'; Reason = 'PowerShell -File 缺少脚本路径'; ScriptPath = ''; ExecutablePath = ''; ConfigPath = ''; Subcommand = '' }
                }
                $scriptTok = [string]$toks[$i + 1]
                $restStart = $i + 2
                break
            }
            '^-(?:file|f)[:=](.+)$' {
                $scriptTok = [string]$Matches[1]
                $restStart = $i + 1
                break
            }
            default {
                $own = if (-not [string]::IsNullOrWhiteSpace($NormWorkDir) -and ($NormWorkDir -ine $NormRoot)) { 'Foreign' } else { 'Unknown' }
                return [pscustomobject]@{ Ownership = $own; Reason = "无法确认 PowerShell 动作参数: $tok"; ScriptPath = ''; ExecutablePath = ''; ConfigPath = ''; Subcommand = '' }
            }
        }
        if ($restStart -ge 0) {
            break
        }
    }

    if ([string]::IsNullOrWhiteSpace($scriptTok)) {
        $own = if (-not [string]::IsNullOrWhiteSpace($NormWorkDir) -and ($NormWorkDir -ine $NormRoot)) { 'Foreign' } else { 'Unknown' }
        return [pscustomobject]@{ Ownership = $own; Reason = 'PowerShell 动作未指定 -File 脚本'; ScriptPath = ''; ExecutablePath = ''; ConfigPath = ''; Subcommand = '' }
    }

    $effectiveWD = if (-not [string]::IsNullOrWhiteSpace($psWorkDir)) { $psWorkDir } else { $NormWorkDir }
    $scriptClean = $scriptTok.Trim().Trim('"').Trim("'")
    if (-not [System.IO.Path]::IsPathRooted($scriptClean) -and [string]::IsNullOrWhiteSpace($effectiveWD)) {
        return [pscustomobject]@{ Ownership = 'Unknown'; Reason = '相对脚本路径缺少工作目录'; ScriptPath = ''; ExecutablePath = ''; ConfigPath = ''; Subcommand = '' }
    }
    $scriptPath = ConvertTo-NormalizedWindowsPath -Path $scriptClean -BaseDir $effectiveWD
    if ([string]::IsNullOrWhiteSpace($scriptPath)) {
        return [pscustomobject]@{ Ownership = 'Unknown'; Reason = '脚本路径无法规范化'; ScriptPath = ''; ExecutablePath = ''; ConfigPath = ''; Subcommand = '' }
    }
    if ($scriptPath -ine $ExpectedScript) {
        return [pscustomobject]@{ Ownership = 'Foreign'; Reason = "非目标启动脚本: $scriptPath"; ScriptPath = $scriptPath; ExecutablePath = ''; ConfigPath = ''; Subcommand = '' }
    }

    if (-not [string]::IsNullOrWhiteSpace($NormWorkDir) -and ($NormWorkDir -ine $NormRoot)) {
        return [pscustomobject]@{ Ownership = 'Unknown'; Reason = "工作目录($NormWorkDir)与脚本目录($NormRoot)冲突"; ScriptPath = $scriptPath; ExecutablePath = ''; ConfigPath = ''; Subcommand = 'run' }
    }
    if (-not [string]::IsNullOrWhiteSpace($psWorkDir) -and ($psWorkDir -ine $NormRoot)) {
        return [pscustomobject]@{ Ownership = 'Unknown'; Reason = "PowerShell 工作目录($psWorkDir)与脚本目录($NormRoot)冲突"; ScriptPath = $scriptPath; ExecutablePath = ''; ConfigPath = ''; Subcommand = 'run' }
    }

    $cfgArgs = [System.Collections.Generic.List[string]]::new()
    for ($j = $restStart; $j -lt $toks.Count; $j++) {
        $tok = [string]$toks[$j]
        if ($tok -ieq '-ConfigPath' -or $tok -ieq '-c') {
            if (($j + 1) -ge $toks.Count) {
                return [pscustomobject]@{ Ownership = 'Unknown'; Reason = 'run.ps1 -ConfigPath 缺少参数值'; ScriptPath = $scriptPath; ExecutablePath = ''; ConfigPath = ''; Subcommand = 'run' }
            }
            $val = [string]$toks[$j + 1]
            if ([string]::IsNullOrWhiteSpace($val)) {
                return [pscustomobject]@{ Ownership = 'Unknown'; Reason = 'run.ps1 -ConfigPath 参数值为空'; ScriptPath = $scriptPath; ExecutablePath = ''; ConfigPath = ''; Subcommand = 'run' }
            }
            $cfgArgs.Add($val)
            $j++
        } elseif ($tok -match '(?i)^-ConfigPath[:=](.*)$') {
            $val = [string]$Matches[1]
            if ([string]::IsNullOrWhiteSpace($val)) {
                return [pscustomobject]@{ Ownership = 'Unknown'; Reason = 'run.ps1 -ConfigPath 参数值为空'; ScriptPath = $scriptPath; ExecutablePath = ''; ConfigPath = ''; Subcommand = 'run' }
            }
            $cfgArgs.Add($val)
        } elseif ($tok.StartsWith('-')) {
            return [pscustomobject]@{ Ownership = 'Unknown'; Reason = "run.ps1 包含未识别参数: $tok"; ScriptPath = $scriptPath; ExecutablePath = ''; ConfigPath = ''; Subcommand = 'run' }
        } else {
            $cfgArgs.Add($tok)
        }
    }

    if ($cfgArgs.Count -gt 1) {
        return [pscustomobject]@{ Ownership = 'Unknown'; Reason = 'run.ps1 存在重复的 -ConfigPath 参数'; ScriptPath = $scriptPath; ExecutablePath = ''; ConfigPath = ''; Subcommand = 'run' }
    }

    # run.ps1 unconditionally Push-Locations to its repo root and defaults ConfigPath to .\config.yaml.
    $cfgTok = if ($cfgArgs.Count -eq 1) { $cfgArgs[0] } else { '.\config.yaml' }
    $actualConfig = ConvertTo-NormalizedWindowsPath -Path $cfgTok -BaseDir $NormRoot
    if ([string]::IsNullOrWhiteSpace($actualConfig)) {
        return [pscustomobject]@{ Ownership = 'Unknown'; Reason = 'run.ps1 配置路径无法规范化'; ScriptPath = $scriptPath; ExecutablePath = ''; ConfigPath = ''; Subcommand = 'run' }
    }
    if ($actualConfig -ine $ExpectedConfig) {
        return [pscustomobject]@{ Ownership = 'Foreign'; Reason = "其他配置: $actualConfig"; ScriptPath = $scriptPath; ExecutablePath = ''; ConfigPath = $actualConfig; Subcommand = 'run' }
    }
    return [pscustomobject]@{ Ownership = 'Owned'; Reason = ''; ScriptPath = $scriptPath; ExecutablePath = ''; ConfigPath = $actualConfig; Subcommand = 'run' }
}

function Test-WeComAgentDockDirectExeAction {
    param(
        [string]$Executable,
        [string[]]$ExeTokens,
        [string]$NormWorkDir,
        [string]$NormRoot,
        [string]$ExpectedExe,
        [string]$ExpectedConfig
    )
    $execClean = $Executable.Trim().Trim('"').Trim("'")
    if ([System.IO.Path]::IsPathRooted($execClean)) {
        $exePath = ConvertTo-NormalizedWindowsPath -Path $execClean
    } elseif (-not [string]::IsNullOrWhiteSpace($NormWorkDir)) {
        $exePath = ConvertTo-NormalizedWindowsPath -Path $execClean -BaseDir $NormWorkDir
    } else {
        return [pscustomobject]@{ Ownership = 'Unknown'; Reason = '直接 EXE 动作缺少绝对路径与工作目录'; ScriptPath = ''; ExecutablePath = ''; ConfigPath = ''; Subcommand = '' }
    }
    if ([string]::IsNullOrWhiteSpace($exePath)) {
        return [pscustomobject]@{ Ownership = 'Unknown'; Reason = '直接 EXE 路径无法规范化'; ScriptPath = ''; ExecutablePath = ''; ConfigPath = ''; Subcommand = '' }
    }
    if ($exePath -ine $ExpectedExe) {
        return [pscustomobject]@{ Ownership = 'Foreign'; Reason = "其他目录实例: $exePath"; ScriptPath = ''; ExecutablePath = $exePath; ConfigPath = ''; Subcommand = '' }
    }

    $parsed = Parse-WeComAgentDockExeArguments -Tokens $ExeTokens
    if ($parsed.Kind -eq 'NonRun') {
        return [pscustomobject]@{ Ownership = 'Foreign'; Reason = $parsed.Reason; ScriptPath = ''; ExecutablePath = $exePath; ConfigPath = ''; Subcommand = $parsed.Subcommand }
    }
    if ($parsed.Kind -ne 'Run') {
        return [pscustomobject]@{ Ownership = 'Unknown'; Reason = $parsed.Reason; ScriptPath = ''; ExecutablePath = $exePath; ConfigPath = ''; Subcommand = $parsed.Subcommand }
    }
    if (-not $parsed.HasConfig) {
        return [pscustomobject]@{ Ownership = 'Unknown'; Reason = '直接启动 wecom-agent-dock.exe 未显式指定 -config，无法排除 WECOM_AGENT_DOCK_CONFIG 或工作目录差异'; ScriptPath = ''; ExecutablePath = $exePath; ConfigPath = ''; Subcommand = $parsed.Subcommand }
    }

    $cfgClean = $parsed.ConfigArg.Trim().Trim('"').Trim("'")
    if ([System.IO.Path]::IsPathRooted($cfgClean)) {
        $actualConfig = ConvertTo-NormalizedWindowsPath -Path $cfgClean
        if ([string]::IsNullOrWhiteSpace($actualConfig)) {
            return [pscustomobject]@{ Ownership = 'Unknown'; Reason = '直接 EXE 配置路径无法规范化'; ScriptPath = ''; ExecutablePath = $exePath; ConfigPath = ''; Subcommand = $parsed.Subcommand }
        }
        if ($actualConfig -ine $ExpectedConfig) {
            return [pscustomobject]@{ Ownership = 'Foreign'; Reason = "其他配置: $actualConfig"; ScriptPath = ''; ExecutablePath = $exePath; ConfigPath = $actualConfig; Subcommand = $parsed.Subcommand }
        }
        if (-not [string]::IsNullOrWhiteSpace($NormWorkDir) -and ($NormWorkDir -ine $NormRoot)) {
            return [pscustomobject]@{ Ownership = 'Unknown'; Reason = "工作目录($NormWorkDir)与安装目录($NormRoot)冲突"; ScriptPath = ''; ExecutablePath = $exePath; ConfigPath = $actualConfig; Subcommand = $parsed.Subcommand }
        }
        return [pscustomobject]@{ Ownership = 'Owned'; Reason = ''; ScriptPath = ''; ExecutablePath = $exePath; ConfigPath = $actualConfig; Subcommand = $parsed.Subcommand }
    }

    if ([string]::IsNullOrWhiteSpace($NormWorkDir)) {
        return [pscustomobject]@{ Ownership = 'Unknown'; Reason = '相对 -config 路径缺少工作目录，无法确认实际配置'; ScriptPath = ''; ExecutablePath = $exePath; ConfigPath = ''; Subcommand = $parsed.Subcommand }
    }
    $actualConfig = ConvertTo-NormalizedWindowsPath -Path $cfgClean -BaseDir $NormWorkDir
    if ([string]::IsNullOrWhiteSpace($actualConfig)) {
        return [pscustomobject]@{ Ownership = 'Unknown'; Reason = '直接 EXE 相对配置路径无法规范化'; ScriptPath = ''; ExecutablePath = $exePath; ConfigPath = ''; Subcommand = $parsed.Subcommand }
    }
    if ($actualConfig -ine $ExpectedConfig) {
        return [pscustomobject]@{ Ownership = 'Foreign'; Reason = "其他配置: $actualConfig"; ScriptPath = ''; ExecutablePath = $exePath; ConfigPath = $actualConfig; Subcommand = $parsed.Subcommand }
    }
    if ($NormWorkDir -ine $NormRoot) {
        return [pscustomobject]@{ Ownership = 'Unknown'; Reason = "工作目录($NormWorkDir)与安装目录($NormRoot)冲突"; ScriptPath = ''; ExecutablePath = $exePath; ConfigPath = $actualConfig; Subcommand = $parsed.Subcommand }
    }
    return [pscustomobject]@{ Ownership = 'Owned'; Reason = ''; ScriptPath = ''; ExecutablePath = $exePath; ConfigPath = $actualConfig; Subcommand = $parsed.Subcommand }
}

function Test-WeComAgentDockSingleTaskAction {
    param(
        $Action,
        [string]$NormRoot,
        [string]$ExpectedScript,
        [string]$ExpectedExe,
        [string]$ExpectedConfig
    )
    $execRaw = [string]$Action.Execute
    $argRaw = [string]$Action.Arguments
    $workDirRaw = [string]$Action.WorkingDirectory
    $normWorkDir = ''
    if (-not [string]::IsNullOrWhiteSpace($workDirRaw)) {
        $normWorkDir = ConvertTo-NormalizedWindowsPath -Path $workDirRaw
        if ([string]::IsNullOrWhiteSpace($normWorkDir)) {
            return [pscustomobject]@{
                Ownership = 'Unknown'
                Reason    = '计划任务工作目录无效'
                Info      = [pscustomobject]@{ Execute = $execRaw; Arguments = $argRaw; WorkingDirectory = ''; ScriptPath = ''; ExecutablePath = ''; ConfigPath = ''; Subcommand = ''; Summary = "Execute=$execRaw" }
            }
        }
    }

    $tokens = Split-WindowsCommandLine -CommandLine $argRaw
    $eval = $null

    if (Test-IsConhostName -Executable $execRaw) {
        $startIdx = 0
        if ($tokens.Count -gt 0 -and ($tokens[0] -ieq '--headless')) {
            $startIdx = 1
        }
        if ($startIdx -ge $tokens.Count) {
            $own = if (-not [string]::IsNullOrWhiteSpace($normWorkDir) -and ($normWorkDir -ine $NormRoot)) { 'Foreign' } else { 'Unknown' }
            $eval = [pscustomobject]@{ Ownership = $own; Reason = 'conhost.exe 缺少内部启动命令'; ScriptPath = ''; ExecutablePath = ''; ConfigPath = ''; Subcommand = '' }
        } else {
            $innerExe = [string]$tokens[$startIdx]
            $innerArgs = @()
            if (($startIdx + 1) -lt $tokens.Count) {
                $innerArgs = @($tokens[($startIdx + 1)..($tokens.Count - 1)])
            }
            if (Test-IsPowerShellHostName -Executable $innerExe) {
                $eval = Test-WeComAgentDockPowerShellAction -PsTokens $innerArgs -NormWorkDir $normWorkDir -NormRoot $NormRoot -ExpectedScript $ExpectedScript -ExpectedConfig $ExpectedConfig
            } elseif (Test-IsWeComAgentDockExeName -Executable $innerExe) {
                $eval = Test-WeComAgentDockDirectExeAction -Executable $innerExe -ExeTokens $innerArgs -NormWorkDir $normWorkDir -NormRoot $NormRoot -ExpectedExe $ExpectedExe -ExpectedConfig $ExpectedConfig
            } else {
                $own = if (-not [string]::IsNullOrWhiteSpace($normWorkDir) -and ($normWorkDir -ine $NormRoot)) { 'Foreign' } else { 'Unknown' }
                $eval = [pscustomobject]@{ Ownership = $own; Reason = "conhost.exe 包装了未知宿主: $innerExe"; ScriptPath = ''; ExecutablePath = ''; ConfigPath = ''; Subcommand = '' }
            }
        }
    } elseif (Test-IsPowerShellHostName -Executable $execRaw) {
        $eval = Test-WeComAgentDockPowerShellAction -PsTokens $tokens -NormWorkDir $normWorkDir -NormRoot $NormRoot -ExpectedScript $ExpectedScript -ExpectedConfig $ExpectedConfig
    } elseif (Test-IsWeComAgentDockExeName -Executable $execRaw) {
        $eval = Test-WeComAgentDockDirectExeAction -Executable $execRaw -ExeTokens $tokens -NormWorkDir $normWorkDir -NormRoot $NormRoot -ExpectedExe $ExpectedExe -ExpectedConfig $ExpectedConfig
    } else {
        $own = if (-not [string]::IsNullOrWhiteSpace($normWorkDir) -and ($normWorkDir -ine $NormRoot)) { 'Foreign' } else { 'Unknown' }
        $eval = [pscustomobject]@{ Ownership = $own; Reason = "未知宿主程序: $execRaw"; ScriptPath = ''; ExecutablePath = ''; ConfigPath = ''; Subcommand = '' }
    }

    $summaryParts = @()
    if ($eval.ScriptPath) { $summaryParts += "Script=$($eval.ScriptPath)" }
    if ($eval.ExecutablePath) { $summaryParts += "Exe=$($eval.ExecutablePath)" }
    if ($eval.Subcommand) { $summaryParts += "Subcmd=$($eval.Subcommand)" }
    if ($eval.ConfigPath) { $summaryParts += "Config=$($eval.ConfigPath)" }
    if ($normWorkDir) { $summaryParts += "WorkDir=$normWorkDir" }
    if ($summaryParts.Count -eq 0 -and $execRaw) { $summaryParts += "Execute=$execRaw" }

    return [pscustomobject]@{
        Ownership = $eval.Ownership
        Reason    = $eval.Reason
        Info      = [pscustomobject]@{
            Execute          = $execRaw
            Arguments        = $argRaw
            WorkingDirectory = $normWorkDir
            ScriptPath       = $eval.ScriptPath
            ExecutablePath   = $eval.ExecutablePath
            ConfigPath       = $eval.ConfigPath
            Subcommand       = $eval.Subcommand
            Summary          = ($summaryParts -join ', ')
        }
    }
}

function Test-WeComAgentDockTaskOwnership {
    param(
        $Task,
        [string]$RepoRoot,
        [string]$ConfigPath = '.\config.yaml'
    )
    $normRoot = ConvertTo-NormalizedWindowsPath -Path $RepoRoot
    $expectedScript = ConvertTo-NormalizedWindowsPath -Path (Join-Path $normRoot 'scripts\run.ps1')
    $expectedExe = ConvertTo-NormalizedWindowsPath -Path (Join-Path $normRoot 'wecom-agent-dock.exe')
    $expectedConfig = ConvertTo-NormalizedWindowsPath -Path $ConfigPath -BaseDir $normRoot

    $emptyInfo = [pscustomobject]@{
        Execute          = ''
        Arguments        = ''
        WorkingDirectory = ''
        ScriptPath       = ''
        ExecutablePath   = ''
        ConfigPath       = ''
        Subcommand       = ''
        ActionCount      = 0
        Summary          = ''
    }

    if ($null -eq $Task -or $null -eq $Task.Actions) {
        return [pscustomobject]@{
            Ownership = 'Unknown'
            Reason    = '计划任务缺少执行动作'
            Info      = $emptyInfo
        }
    }

    $actions = @($Task.Actions | Where-Object { $null -ne $_ })
    if ($actions.Count -eq 0) {
        return [pscustomobject]@{
            Ownership = 'Unknown'
            Reason    = '计划任务执行动作为空'
            Info      = $emptyInfo
        }
    }

    if ($actions.Count -eq 1) {
        $single = Test-WeComAgentDockSingleTaskAction -Action $actions[0] -NormRoot $normRoot -ExpectedScript $expectedScript -ExpectedExe $expectedExe -ExpectedConfig $expectedConfig
        $single.Info | Add-Member -NotePropertyName ActionCount -NotePropertyValue 1 -Force
        return $single
    }

    # Multi-action tasks are never accepted as Owned. Only if every single action
    # is unambiguously Foreign can the task be treated as Foreign; any mix or
    # unknown action is Unknown so neither stop nor install/uninstall guesses.
    $allForeign = $true
    $summaries = [System.Collections.Generic.List[string]]::new()
    foreach ($act in $actions) {
        $res = Test-WeComAgentDockSingleTaskAction -Action $act -NormRoot $normRoot -ExpectedScript $expectedScript -ExpectedExe $expectedExe -ExpectedConfig $expectedConfig
        if ($res.Ownership -ne 'Foreign') {
            $allForeign = $false
        }
        $summaries.Add("[$($res.Ownership): $($res.Info.Summary)]")
    }
    $multiInfo = [pscustomobject]@{
        Execute          = ''
        Arguments        = ''
        WorkingDirectory = ''
        ScriptPath       = ''
        ExecutablePath   = ''
        ConfigPath       = ''
        Subcommand       = ''
        ActionCount      = $actions.Count
        Summary          = "Actions=$($actions.Count): $($summaries -join '; ')"
    }
    if ($allForeign) {
        return [pscustomobject]@{
            Ownership = 'Foreign'
            Reason    = "多动作任务全部指向其他目标（共 $($actions.Count) 个动作）"
            Info      = $multiInfo
        }
    }
    return [pscustomobject]@{
        Ownership = 'Unknown'
        Reason    = "计划任务包含 $($actions.Count) 个动作，无法确认单一归属，拒绝自动处理"
        Info      = $multiInfo
    }
}

function Get-RunScriptWorkDirFromCommandLine {
    param([string]$CommandLine)
    $tokens = Split-WindowsCommandLine -CommandLine $CommandLine
    if ($tokens.Count -lt 2) {
        return ''
    }
    # Verify executable token is PowerShell/pwsh, then scan strictly up to -File.
    if (-not (Test-IsPowerShellHostName -Executable $tokens[0])) {
        return ''
    }
    $i = 1
    while ($i -lt $tokens.Count) {
        $tok = [string]$tokens[$i]
        switch -Regex ($tok.ToLowerInvariant()) {
            '^(-noprofile|-nop|-noninteractive|-noni|-nologo|-nol|-sta|-mta|-noexit)$' {
                $i++
                continue
            }
            '^(-executionpolicy|-ep|-windowstyle|-w|-inputformat|-outputformat|-version|-workingdirectory|-wd)$' {
                if (($i + 1) -ge $tokens.Count) { return '' }
                $i += 2
                continue
            }
            '^(-file|-f)$' {
                if (($i + 1) -ge $tokens.Count) { return '' }
                $cand = [string]$tokens[$i + 1]
                $clean = $cand.Trim().Trim('"').Trim("'")
                if (-not [System.IO.Path]::IsPathRooted($clean)) { return '' }
                if ($clean -notmatch '(?i)(?:^|[\\/])scripts[\\/]run\.ps1$') { return '' }
                $norm = ConvertTo-NormalizedWindowsPath -Path $clean
                if ($norm) {
                    $scriptsDir = Split-Path -Parent $norm
                    if ($scriptsDir) { return (Split-Path -Parent $scriptsDir) }
                }
                return ''
            }
            '^-(?:file|f)[:=](.+)$' {
                $clean = ([string]$Matches[1]).Trim().Trim('"').Trim("'")
                if (-not [System.IO.Path]::IsPathRooted($clean)) { return '' }
                if ($clean -notmatch '(?i)(?:^|[\\/])scripts[\\/]run\.ps1$') { return '' }
                $norm = ConvertTo-NormalizedWindowsPath -Path $clean
                if ($norm) {
                    $scriptsDir = Split-Path -Parent $norm
                    if ($scriptsDir) { return (Split-Path -Parent $scriptsDir) }
                }
                return ''
            }
            default {
                return ''
            }
        }
    }
    return ''
}

function Test-ParentCreatedBeforeOrWithChild {
    param(
        $ParentCreation,
        $ChildCreation
    )
    if ($null -eq $ParentCreation -or $null -eq $ChildCreation) {
        return $true
    }
    if (($ParentCreation -is [datetime]) -and ($ChildCreation -is [datetime])) {
        return ($ParentCreation -le $ChildCreation)
    }
    $pStr = ([string]$ParentCreation).Trim()
    $cStr = ([string]$ChildCreation).Trim()
    if ([string]::IsNullOrWhiteSpace($pStr) -or [string]::IsNullOrWhiteSpace($cStr)) {
        return $true
    }
    return ([string]::CompareOrdinal($pStr, $cStr) -le 0)
}

function Test-WeComAgentDockProcessTarget {
    param(
        $ProcessInfo,
        [string]$RepoRoot,
        [string]$ConfigPath = '.\config.yaml',
        [hashtable]$ParentMap = @{}
    )
    $normRoot = ConvertTo-NormalizedWindowsPath -Path $RepoRoot
    $expectedExe = ConvertTo-NormalizedWindowsPath -Path (Join-Path $normRoot 'wecom-agent-dock.exe')
    $expectedConfig = ConvertTo-NormalizedWindowsPath -Path $ConfigPath -BaseDir $normRoot

    if ($null -eq $ProcessInfo) {
        return [pscustomobject]@{ Status = 'Other'; Reason = 'empty process'; Process = $null }
    }
    if ([string]$ProcessInfo.Name -ine 'wecom-agent-dock.exe') {
        return [pscustomobject]@{ Status = 'Other'; Reason = 'different process name'; Process = $ProcessInfo }
    }

    $exeRaw = [string]$ProcessInfo.ExecutablePath
    $cmdRaw = [string]$ProcessInfo.CommandLine
    if ([string]::IsNullOrWhiteSpace($exeRaw)) {
        return [pscustomobject]@{
            Status  = 'AccessDeniedOrUnknown'
            Reason  = "PID $($ProcessInfo.ProcessId) 无法读取可执行路径（可能权限不足或进程正在退出）"
            Process = $ProcessInfo
        }
    }
    $normExe = ConvertTo-NormalizedWindowsPath -Path $exeRaw
    if ($normExe -ine $expectedExe) {
        return [pscustomobject]@{
            Status  = 'OtherInstance'
            Reason  = "其他目录实例: $normExe"
            Process = $ProcessInfo
        }
    }
    if ([string]::IsNullOrWhiteSpace($cmdRaw)) {
        return [pscustomobject]@{
            Status  = 'Ambiguous'
            Reason  = "PID $($ProcessInfo.ProcessId) 无法读取命令行参数，无法区分 run 与 check/stats 或确认配置"
            Process = $ProcessInfo
        }
    }

    $tokens = Split-WindowsCommandLine -CommandLine $cmdRaw
    if ($tokens.Count -eq 0) {
        return [pscustomobject]@{
            Status  = 'Ambiguous'
            Reason  = "PID $($ProcessInfo.ProcessId) 命令行解析为空"
            Process = $ProcessInfo
        }
    }

    $argTokens = @()
    if ($tokens.Count -gt 1) {
        $argTokens = @($tokens[1..($tokens.Count - 1)])
    }
    $parsed = Parse-WeComAgentDockExeArguments -Tokens $argTokens
    if ($parsed.Kind -eq 'NonRun') {
        return [pscustomobject]@{
            Status  = 'NonRunSubcommand'
            Reason  = $parsed.Reason
            Process = $ProcessInfo
        }
    }
    if ($parsed.Kind -ne 'Run') {
        return [pscustomobject]@{
            Status  = 'Ambiguous'
            Reason  = "PID $($ProcessInfo.ProcessId) $($parsed.Reason)"
            Process = $ProcessInfo
        }
    }
    if (-not $parsed.HasConfig) {
        return [pscustomobject]@{
            Status  = 'Ambiguous'
            Reason  = "PID $($ProcessInfo.ProcessId) 未显式传入 -config，无法排除 WECOM_AGENT_DOCK_CONFIG 环境变量或工作目录差异"
            Process = $ProcessInfo
        }
    }

    $cfgClean = $parsed.ConfigArg.Trim().Trim('"').Trim("'")
    $actualConfig = ''
    if ([System.IO.Path]::IsPathRooted($cfgClean)) {
        $actualConfig = ConvertTo-NormalizedWindowsPath -Path $cfgClean
    } else {
        $trustedWorkDir = ''
        $parentId = $ProcessInfo.ParentProcessId
        if ($null -ne $parentId -and $ParentMap.ContainsKey([int]$parentId)) {
            $parentProc = $ParentMap[[int]$parentId]
            if ((Test-IsPowerShellHostName -Executable ([string]$parentProc.Name)) -and
                (Test-ParentCreatedBeforeOrWithChild -ParentCreation $parentProc.CreationDate -ChildCreation $ProcessInfo.CreationDate)) {
                $parentCmd = [string]$parentProc.CommandLine
                $trustedWorkDir = Get-RunScriptWorkDirFromCommandLine -CommandLine $parentCmd
            }
        }
        if ([string]::IsNullOrWhiteSpace($trustedWorkDir)) {
            return [pscustomobject]@{
                Status  = 'Ambiguous'
                Reason  = "PID $($ProcessInfo.ProcessId) 使用相对配置路径且缺少可信 run.ps1 父进程工作目录，无法确认实际配置文件"
                Process = $ProcessInfo
            }
        }
        $actualConfig = ConvertTo-NormalizedWindowsPath -Path $cfgClean -BaseDir $trustedWorkDir
    }

    if ([string]::IsNullOrWhiteSpace($actualConfig)) {
        return [pscustomobject]@{
            Status  = 'Ambiguous'
            Reason  = "PID $($ProcessInfo.ProcessId) 配置路径无法规范化"
            Process = $ProcessInfo
        }
    }
    if ($actualConfig -ine $expectedConfig) {
        return [pscustomobject]@{
            Status  = 'OtherConfig'
            Reason  = "配置路径不匹配: $actualConfig (目标: $expectedConfig)"
            Process = $ProcessInfo
        }
    }

    return [pscustomobject]@{
        Status     = 'Match'
        Subcommand = $parsed.Subcommand
        ConfigPath = $actualConfig
        ExePath    = $normExe
        Process    = $ProcessInfo
    }
}

function Get-WeComAgentDockTaskProbe {
    param(
        [string]$TaskName,
        [scriptblock]$GetTask = { param($Name) Get-ScheduledTask -TaskName $Name -TaskPath '\' -ErrorAction Stop }
    )
    try {
        $t = & $GetTask $TaskName
        if ($null -eq $t) {
            return [pscustomobject]@{ Found = $false; Task = $null; AccessDenied = $false; Error = '' }
        }
        return [pscustomobject]@{ Found = $true; Task = $t; AccessDenied = $false; Error = '' }
    } catch {
        $msg = $_.Exception.Message
        if ($msg -match '(?i)No MSFT_ScheduledTask objects found|cannot find|找不到|不存在|0x80070002') {
            return [pscustomobject]@{ Found = $false; Task = $null; AccessDenied = $false; Error = '' }
        }
        return [pscustomobject]@{ Found = $false; Task = $null; AccessDenied = $true; Error = $msg }
    }
}

function Get-WeComAgentDockProcessSnapshotCore {
    param(
        [scriptblock]$GetProcesses = { Get-CimInstance Win32_Process -Filter "Name='wecom-agent-dock.exe' OR Name='powershell.exe' OR Name='pwsh.exe' OR Name='conhost.exe'" -ErrorAction Stop }
    )
    $all = @(& $GetProcesses)
    $parentMap = @{}
    $bots = @()
    foreach ($p in $all) {
        if ($null -eq $p) { continue }
        $parentMap[[int]$p.ProcessId] = $p
        if ([string]$p.Name -ieq 'wecom-agent-dock.exe') {
            $bots += $p
        }
    }
    return [pscustomobject]@{ Bots = $bots; ParentMap = $parentMap }
}

function Test-WeComAgentDockSameCreationDate {
    param(
        $Expected,
        $Actual
    )
    if ($null -eq $Expected -or $null -eq $Actual) {
        return $false
    }
    if (($Expected -is [datetime]) -and ($Actual -is [datetime])) {
        if ($Expected.Kind -eq $Actual.Kind) {
            return ($Expected.Ticks -eq $Actual.Ticks)
        }
        return ($Expected.ToUniversalTime().Ticks -eq $Actual.ToUniversalTime().Ticks)
    }
    if (($Expected -is [datetime]) -or ($Actual -is [datetime])) {
        return $false
    }
    $expStr = ([string]$Expected).Trim()
    $actStr = ([string]$Actual).Trim()
    if ([string]::IsNullOrWhiteSpace($expStr) -or [string]::IsNullOrWhiteSpace($actStr)) {
        return $false
    }
    return [string]::Equals($expStr, $actStr, [System.StringComparison]::Ordinal)
}

function Invoke-WeComAgentDockGetProcessById {
    param(
        [int]$PidNum,
        [scriptblock]$GetProcessById
    )
    try {
        $raw = & $GetProcessById $PidNum
        $items = @($raw | Where-Object { $null -ne $_ })
        $single = if ($items.Count -gt 0) { $items[0] } else { $null }
        return [pscustomobject]@{ Ok = $true; Process = $single; Error = '' }
    } catch {
        return [pscustomobject]@{ Ok = $false; Process = $null; Error = $_.Exception.Message }
    }
}

function Test-WeComAgentDockLiveProcessMatchesTarget {
    param(
        $LiveProcess,
        $Target,
        [string]$RepoRoot,
        [string]$ConfigPath = '.\config.yaml',
        [hashtable]$ParentMap = @{}
    )
    if ($null -eq $LiveProcess) {
        return [pscustomobject]@{ Status = 'Gone'; Reason = '进程不存在或按 PID 查询返回空' }
    }
    $targetPid = [int]$Target.Process.ProcessId
    if (-not (Test-WeComAgentDockSameCreationDate -Expected $Target.Process.CreationDate -Actual $LiveProcess.CreationDate)) {
        return [pscustomobject]@{ Status = 'Changed'; Reason = "进程创建时间已变化（PID $targetPid 已被复用）" }
    }
    $liveName = [string]$LiveProcess.Name
    if (-not [string]::IsNullOrWhiteSpace($liveName) -and ($liveName -ine 'wecom-agent-dock.exe')) {
        return [pscustomobject]@{ Status = 'Changed'; Reason = "进程名已变化（$liveName）" }
    }
    $liveExeRaw = [string]$LiveProcess.ExecutablePath
    if ([string]::IsNullOrWhiteSpace($liveExeRaw)) {
        return [pscustomobject]@{ Status = 'AccessDenied'; Reason = "无法再次核验 PID $targetPid 的可执行路径（可能权限不足或进程正在退出）" }
    }
    $liveExe = ConvertTo-NormalizedWindowsPath -Path $liveExeRaw
    if ($liveExe -ine [string]$Target.ExePath) {
        return [pscustomobject]@{ Status = 'Changed'; Reason = "进程可执行路径已变化（$liveExe）" }
    }

    $check = Test-WeComAgentDockProcessTarget -ProcessInfo $LiveProcess -RepoRoot $RepoRoot -ConfigPath $ConfigPath -ParentMap $ParentMap
    switch ($check.Status) {
        'Match' {
            return [pscustomobject]@{ Status = 'Match'; Reason = '' }
        }
        'Other' {
            return [pscustomobject]@{ Status = 'Changed'; Reason = "进程身份已变化（$($check.Reason)）" }
        }
        'OtherInstance' {
            return [pscustomobject]@{ Status = 'Changed'; Reason = "已变为其他目录实例（$($check.Reason)）" }
        }
        'NonRunSubcommand' {
            return [pscustomobject]@{ Status = 'Changed'; Reason = "命令行已变为非运行子命令（$($check.Reason)）" }
        }
        'OtherConfig' {
            return [pscustomobject]@{ Status = 'Changed'; Reason = "已改用其他配置（$($check.Reason)）" }
        }
        'AccessDeniedOrUnknown' {
            return [pscustomobject]@{ Status = 'AccessDenied'; Reason = "无法再次核验 PID $targetPid：$($check.Reason)" }
        }
        default {
            return [pscustomobject]@{ Status = 'Ambiguous'; Reason = "无法确认 PID $targetPid 的子命令或配置归属（$($check.Reason)）" }
        }
    }
}

function Invoke-WeComAgentDockStopCore {
    param(
        [string]$RepoRoot,
        [string]$ConfigPath = '.\config.yaml',
        [string]$TaskName = 'WeComAgentDockAutoStart',
        [int]$TimeoutSeconds = 8,
        [hashtable]$Hooks = @{}
    )
    $getTask = if ($Hooks.ContainsKey('GetTask')) { $Hooks.GetTask } else { { param($Name) Get-ScheduledTask -TaskName $Name -TaskPath '\' -ErrorAction Stop } }
    $stopTask = if ($Hooks.ContainsKey('StopTask')) { $Hooks.StopTask } else { { param($Name) Stop-ScheduledTask -TaskName $Name -TaskPath '\' -ErrorAction Stop } }
    $getProcs = if ($Hooks.ContainsKey('GetProcesses')) { $Hooks.GetProcesses } else { { Get-CimInstance Win32_Process -Filter "Name='wecom-agent-dock.exe' OR Name='powershell.exe' OR Name='pwsh.exe' OR Name='conhost.exe'" -ErrorAction Stop } }
    $getProcById = if ($Hooks.ContainsKey('GetProcessById')) { $Hooks.GetProcessById } else { { param($PidNum) Get-CimInstance Win32_Process -Filter "ProcessId=$PidNum" -ErrorAction Stop } }
    $killProc = if ($Hooks.ContainsKey('KillProcess')) { $Hooks.KillProcess } else {
        {
            param([string[]]$KillArgs)
            $prev = $ErrorActionPreference
            $ErrorActionPreference = 'Continue'
            try {
                $out = (& taskkill.exe @KillArgs 2>&1 | ForEach-Object { $_.ToString() }) -join "`n"
                return [pscustomobject]@{ ExitCode = $LASTEXITCODE; Output = $out.Trim() }
            } finally {
                $ErrorActionPreference = $prev
            }
        }
    }
    $sleepMs = if ($Hooks.ContainsKey('SleepMs')) { $Hooks.SleepMs } else { { param($Ms) Start-Sleep -Milliseconds $Ms } }

    $stdout = [System.Collections.Generic.List[string]]::new()
    $stderr = [System.Collections.Generic.List[string]]::new()
    $accessErrors = [System.Collections.Generic.List[string]]::new()
    $ambiguousErrors = [System.Collections.Generic.List[string]]::new()
    $ownedTaskStopped = $false
    $ownedTaskPresent = $false

    # 1. Inspect ScheduledTask ownership & config match before touching it.
    $taskProbe = Get-WeComAgentDockTaskProbe -TaskName $TaskName -GetTask $getTask
    if ($taskProbe.AccessDenied) {
        $accessErrors.Add("无法查询计划任务 $TaskName：$($taskProbe.Error)")
    } elseif ($taskProbe.Found) {
        $own = Test-WeComAgentDockTaskOwnership -Task $taskProbe.Task -RepoRoot $RepoRoot -ConfigPath $ConfigPath
        switch ($own.Ownership) {
            'Owned' {
                $ownedTaskPresent = $true
                if ([string]$taskProbe.Task.State -eq 'Running') {
                    $stdout.Add("正在停止当前目录归属的计划任务：$TaskName...")
                    try {
                        & $stopTask $TaskName
                        $ownedTaskStopped = $true
                    } catch {
                        $accessErrors.Add("停止计划任务 $TaskName 失败：$($_.Exception.Message)")
                    }
                }
            }
            'Foreign' {
                $stdout.Add("提示：计划任务 $TaskName 不属于当前目录及目标配置（$($own.Reason)；$($own.Info.Summary)），已跳过。")
            }
            default {
                $ambiguousErrors.Add("计划任务 $TaskName 无法确认归属或目标配置（$($own.Reason)；$($own.Info.Summary)），拒绝自动停止。")
            }
        }
    }

    # 2. Identify only verified run processes belonging to this directory & config.
    try {
        $snap = Get-WeComAgentDockProcessSnapshotCore -GetProcesses $getProcs
    } catch {
        $stderr.Add("错误：查询本地进程失败：$($_.Exception.Message)")
        return [pscustomobject]@{ ExitCode = 5; Stdout = $stdout.ToArray(); Stderr = $stderr.ToArray() }
    }

    $targets = [System.Collections.Generic.List[object]]::new()
    foreach ($proc in $snap.Bots) {
        $check = Test-WeComAgentDockProcessTarget -ProcessInfo $proc -RepoRoot $RepoRoot -ConfigPath $ConfigPath -ParentMap $snap.ParentMap
        switch ($check.Status) {
            'Match' { $targets.Add($check) }
            'AccessDeniedOrUnknown' { $accessErrors.Add($check.Reason) }
            'Ambiguous' { $ambiguousErrors.Add($check.Reason) }
            default { }
        }
    }

    # 3. Stop verified target PIDs only (re-verifying exact CreationDate, EXE, subcommand and config before both graceful and force stop).
    $stoppedPids = [System.Collections.Generic.List[int]]::new()
    $lookupMissedPids = [System.Collections.Generic.List[int]]::new()
    $skippedChangedPids = [System.Collections.Generic.List[int]]::new()
    foreach ($t in $targets) {
        $targetPid = [int]$t.Process.ProcessId
        $origExe = [string]$t.ExePath

        $preLookup = Invoke-WeComAgentDockGetProcessById -PidNum $targetPid -GetProcessById $getProcById
        if (-not $preLookup.Ok) {
            $accessErrors.Add("停止前按 PID $targetPid 复核进程失败（可能权限不足）：$($preLookup.Error)")
            continue
        }
        if ($null -eq $preLookup.Process) {
            $lookupMissedPids.Add($targetPid)
            continue
        }
        $preCheck = Test-WeComAgentDockLiveProcessMatchesTarget -LiveProcess $preLookup.Process -Target $t -RepoRoot $RepoRoot -ConfigPath $ConfigPath -ParentMap $snap.ParentMap
        if ($preCheck.Status -eq 'Changed') {
            $stdout.Add("跳过 PID $targetPid：$($preCheck.Reason)。")
            $skippedChangedPids.Add($targetPid)
            continue
        }
        if ($preCheck.Status -eq 'AccessDenied') {
            $accessErrors.Add("停止前拒绝终止 PID $targetPid：$($preCheck.Reason)。")
            continue
        }
        if ($preCheck.Status -ne 'Match') {
            $ambiguousErrors.Add("停止前拒绝终止 PID $targetPid：$($preCheck.Reason)。")
            continue
        }

        $stdout.Add("正在停止实例 PID $targetPid（$origExe）...")
        $graceRes = & $killProc @('/PID', "$targetPid", '/T')
        if ($null -ne $graceRes -and $graceRes.ExitCode -eq 0) {
            $graceDeadline = (Get-Date).AddSeconds(2)
            while ((Get-Date) -lt $graceDeadline) {
                $waitLookup = Invoke-WeComAgentDockGetProcessById -PidNum $targetPid -GetProcessById $getProcById
                if (-not $waitLookup.Ok -or $null -eq $waitLookup.Process) {
                    break
                }
                $waitCheck = Test-WeComAgentDockLiveProcessMatchesTarget -LiveProcess $waitLookup.Process -Target $t -RepoRoot $RepoRoot -ConfigPath $ConfigPath -ParentMap $snap.ParentMap
                if ($waitCheck.Status -ne 'Match') {
                    break
                }
                & $sleepMs 200
            }
        }

        $forceLookup = Invoke-WeComAgentDockGetProcessById -PidNum $targetPid -GetProcessById $getProcById
        if (-not $forceLookup.Ok) {
            $accessErrors.Add("强制终止前按 PID $targetPid 复核进程失败（可能权限不足）：$($forceLookup.Error)")
            continue
        }
        if ($null -ne $forceLookup.Process) {
            $forceCheck = Test-WeComAgentDockLiveProcessMatchesTarget -LiveProcess $forceLookup.Process -Target $t -RepoRoot $RepoRoot -ConfigPath $ConfigPath -ParentMap $snap.ParentMap
            if ($forceCheck.Status -eq 'Changed') {
                $stdout.Add("跳过强制终止 PID $targetPid：$($forceCheck.Reason)。")
            } elseif ($forceCheck.Status -eq 'AccessDenied') {
                $accessErrors.Add("强制终止前拒绝终止 PID $targetPid：$($forceCheck.Reason)。")
                continue
            } elseif ($forceCheck.Status -ne 'Match') {
                $ambiguousErrors.Add("强制终止前拒绝终止 PID $targetPid：$($forceCheck.Reason)。")
                continue
            } else {
                $forceRes = & $killProc @('/PID', "$targetPid", '/T', '/F')
                if ($null -ne $forceRes -and $forceRes.ExitCode -ne 0) {
                    $afterLookup = Invoke-WeComAgentDockGetProcessById -PidNum $targetPid -GetProcessById $getProcById
                    if (-not $afterLookup.Ok) {
                        $accessErrors.Add("强制终止后按 PID $targetPid 复核进程失败：$($afterLookup.Error)")
                        continue
                    }
                    if ($null -ne $afterLookup.Process) {
                        $afterCheck = Test-WeComAgentDockLiveProcessMatchesTarget -LiveProcess $afterLookup.Process -Target $t -RepoRoot $RepoRoot -ConfigPath $ConfigPath -ParentMap $snap.ParentMap
                        if ($afterCheck.Status -eq 'Match') {
                            if ($forceRes.Output -match '(?i)Access is denied|拒绝访问') {
                                $accessErrors.Add("拒绝访问：无法结束 PID $targetPid（$($forceRes.Output)）")
                            } else {
                                $accessErrors.Add("结束 PID $targetPid 失败（退出码 $($forceRes.ExitCode)）：$($forceRes.Output)")
                            }
                            continue
                        } elseif ($afterCheck.Status -eq 'AccessDenied') {
                            $accessErrors.Add("强制终止后无法核验 PID $targetPid：$($afterCheck.Reason)")
                            continue
                        } elseif ($afterCheck.Status -ne 'Changed') {
                            $ambiguousErrors.Add("强制终止后无法确认 PID $targetPid：$($afterCheck.Reason)")
                            continue
                        }
                    }
                }
            }
        }
        $stoppedPids.Add($targetPid)
    }

    # 4. Re-query after stop (or whenever initial snapshot matched targets whose single-PID check returned empty or changed) to confirm actual state.
    $remainingPids = @()
    $taskStillRunning = $false
    $recheckTaskAccessError = ''
    $recheckProcAccessErrors = @()
    $recheckProcAmbiguousErrors = @()

    $initiatedStop = $ownedTaskStopped -or ($stoppedPids.Count -gt 0)
    $needsRecheck = $initiatedStop -or ($lookupMissedPids.Count -gt 0) -or ($skippedChangedPids.Count -gt 0)

    if ($needsRecheck) {
        $deadline = (Get-Date).AddSeconds([Math]::Max(1, $TimeoutSeconds))
        $consecutiveTaskAccessFailures = 0

        do {
            $remainingPids = @()
            $recheckProcAccessErrors = @()
            $recheckProcAmbiguousErrors = @()
            try {
                $snapAfter = Get-WeComAgentDockProcessSnapshotCore -GetProcesses $getProcs
                foreach ($proc in $snapAfter.Bots) {
                    $check = Test-WeComAgentDockProcessTarget -ProcessInfo $proc -RepoRoot $RepoRoot -ConfigPath $ConfigPath -ParentMap $snapAfter.ParentMap
                    switch ($check.Status) {
                        'Match' { $remainingPids += [int]$proc.ProcessId }
                        'AccessDeniedOrUnknown' { $recheckProcAccessErrors += "停止后复查进程失败：$($check.Reason)" }
                        'Ambiguous' { $recheckProcAmbiguousErrors += "停止后复查存在无法确认归属的进程：$($check.Reason)" }
                        default { }
                    }
                }
            } catch {
                $recheckProcAccessErrors += "停止后复查本地进程快照失败：$($_.Exception.Message)"
            }

            $taskStillRunning = $false
            $recheckTaskAccessError = ''
            if ($ownedTaskPresent) {
                $recheckTask = Get-WeComAgentDockTaskProbe -TaskName $TaskName -GetTask $getTask
                if ($recheckTask.AccessDenied) {
                    $recheckTaskAccessError = "停止后复查计划任务 $TaskName 失败（无法确认是否已停止）：$($recheckTask.Error)"
                    $consecutiveTaskAccessFailures++
                } else {
                    $consecutiveTaskAccessFailures = 0
                    if ($recheckTask.Found -and [string]$recheckTask.Task.State -eq 'Running') {
                        $taskStillRunning = $true
                    }
                }
            }

            $allClear = ($remainingPids.Count -eq 0) -and (-not $taskStillRunning) -and
                ([string]::IsNullOrWhiteSpace($recheckTaskAccessError)) -and
                ($recheckProcAccessErrors.Count -eq 0) -and
                ($recheckProcAmbiguousErrors.Count -eq 0)
            if ($allClear) {
                break
            }
            # When no stop was initiated (e.g. single-PID check returned empty or skipped reused PID),
            # a single full snapshot recheck suffices to distinguish already-exited vs still-running.
            if (-not $initiatedStop) {
                break
            }
            # Avoid stalling the full timeout when task recheck repeatedly fails with access denied
            # and no verified process is still shutting down.
            if ($consecutiveTaskAccessFailures -ge 2 -and $remainingPids.Count -eq 0 -and -not $taskStillRunning) {
                break
            }
            & $sleepMs 300
        } while ((Get-Date) -lt $deadline)
    }

    if (-not [string]::IsNullOrWhiteSpace($recheckTaskAccessError)) {
        $accessErrors.Add($recheckTaskAccessError)
    }
    foreach ($pe in $recheckProcAccessErrors) {
        if (-not $accessErrors.Contains($pe)) { $accessErrors.Add($pe) }
    }
    foreach ($ae in $recheckProcAmbiguousErrors) {
        if (-not $ambiguousErrors.Contains($ae)) { $ambiguousErrors.Add($ae) }
    }

    # 5. Report truthful outcome and preserve non-zero exit codes on any failure.
    if ($accessErrors.Count -gt 0) {
        foreach ($e in $accessErrors) { $stderr.Add("错误：$e") }
        return [pscustomobject]@{ ExitCode = 5; Stdout = $stdout.ToArray(); Stderr = $stderr.ToArray() }
    }
    if ($ambiguousErrors.Count -gt 0) {
        foreach ($e in $ambiguousErrors) { $stderr.Add("错误：$e") }
        return [pscustomobject]@{ ExitCode = 2; Stdout = $stdout.ToArray(); Stderr = $stderr.ToArray() }
    }
    if ($remainingPids.Count -gt 0 -or $taskStillRunning) {
        if (-not $initiatedStop -and $lookupMissedPids.Count -gt 0 -and $remainingPids.Count -gt 0) {
            $stderr.Add("错误：停止失败：按 PID 复核返回空，但完整进程快照复查仍存在目标进程（PID: $($remainingPids -join ', ')），无法安全确认并停止。")
            return [pscustomobject]@{ ExitCode = 5; Stdout = $stdout.ToArray(); Stderr = $stderr.ToArray() }
        }
        $parts = @()
        if ($remainingPids.Count -gt 0) { $parts += "仍有目标进程运行（PID: $($remainingPids -join ', ')）" }
        if ($taskStillRunning) { $parts += "计划任务 $TaskName 仍处于 Running 状态" }
        $stderr.Add("错误：停止超时：" + ($parts -join '；'))
        return [pscustomobject]@{ ExitCode = 3; Stdout = $stdout.ToArray(); Stderr = $stderr.ToArray() }
    }

    if ($stoppedPids.Count -gt 0 -or $ownedTaskStopped) {
        $summary = @()
        if ($ownedTaskStopped) { $summary += "计划任务 $TaskName" }
        if ($stoppedPids.Count -gt 0) { $summary += "进程 PID $($stoppedPids -join ', ')" }
        $stdout.Add("已停止当前目录的 wecom-agent-dock 实例（" + ($summary -join '，') + "）。")
        return [pscustomobject]@{ ExitCode = 0; Stdout = $stdout.ToArray(); Stderr = $stderr.ToArray() }
    }

    if ($lookupMissedPids.Count -gt 0) {
        $stdout.Add('目标进程在停止前已退出，完整复查确认当前已无运行中 wecom-agent-dock 实例。')
        return [pscustomobject]@{ ExitCode = 0; Stdout = $stdout.ToArray(); Stderr = $stderr.ToArray() }
    }

    $stdout.Add('未发现当前目录对应的运行中 wecom-agent-dock 实例（无需停止）。')
    return [pscustomobject]@{ ExitCode = 0; Stdout = $stdout.ToArray(); Stderr = $stderr.ToArray() }
}

function Test-WeComAgentDockScheduledBackgroundProcess {
    param(
        $Target,
        $Task,
        [hashtable]$ParentMap = @{}
    )
    $taskRunning = ($null -ne $Task) -and ([string]$Task.State -eq 'Running')
    $visited = @{}
    $cur = $Target.Process
    $hasHeadlessConhost = $false
    $hasNonInteractiveRunPs = $false

    while ($null -ne $cur -and $null -ne $cur.ParentProcessId) {
        $pidCur = [int]$cur.ProcessId
        if ($visited.ContainsKey($pidCur)) { break }
        $visited[$pidCur] = $true
        $ppid = [int]$cur.ParentProcessId
        if (-not $ParentMap.ContainsKey($ppid)) { break }
        $parent = $ParentMap[$ppid]
        if (-not (Test-ParentCreatedBeforeOrWithChild -ParentCreation $parent.CreationDate -ChildCreation $cur.CreationDate)) {
            break
        }
        $pName = [string]$parent.Name
        $pTokens = Split-WindowsCommandLine -CommandLine ([string]$parent.CommandLine)
        if (Test-IsPowerShellHostName -Executable $pName) {
            foreach ($tok in $pTokens) {
                if ($tok -imatch '^-InteractiveStart(?::\$?true)?$' -or $tok -imatch '^-SetupOnly(?::\$?true)?$') {
                    return [pscustomobject]@{ IsScheduledBackground = $false; Kind = 'Foreground'; Reason = '由前台交互脚本（-InteractiveStart）启动' }
                }
            }
            $workDir = Get-RunScriptWorkDirFromCommandLine -CommandLine ([string]$parent.CommandLine)
            if (-not [string]::IsNullOrWhiteSpace($workDir)) {
                foreach ($tok in $pTokens) {
                    if ($tok -imatch '^-(?:NonInteractive|noni)$') {
                        $hasNonInteractiveRunPs = $true
                    }
                }
            }
        } elseif (Test-IsConhostName -Executable $pName) {
            foreach ($tok in $pTokens) {
                if ($tok -ieq '--headless') {
                    $hasHeadlessConhost = $true
                }
            }
        }
        $cur = $parent
    }

    if (-not $taskRunning) {
        return [pscustomobject]@{ IsScheduledBackground = $false; Kind = 'Foreground'; Reason = '登录计划任务当前未在后台运行' }
    }
    if ($hasHeadlessConhost -or $hasNonInteractiveRunPs) {
        return [pscustomobject]@{ IsScheduledBackground = $true; Kind = 'ScheduledBackground'; Reason = '' }
    }
    $directParentId = $Target.Process.ParentProcessId
    if ($null -eq $directParentId -or -not $ParentMap.ContainsKey([int]$directParentId)) {
        return [pscustomobject]@{ IsScheduledBackground = $true; Kind = 'ScheduledBackground'; Reason = '' }
    }
    $directParent = $ParentMap[[int]$directParentId]
    if ((Test-IsPowerShellHostName -Executable ([string]$directParent.Name)) -and
        (-not [string]::IsNullOrWhiteSpace((Get-RunScriptWorkDirFromCommandLine -CommandLine ([string]$directParent.CommandLine))))) {
        return [pscustomobject]@{ IsScheduledBackground = $true; Kind = 'ScheduledBackground'; Reason = '' }
    }
    return [pscustomobject]@{ IsScheduledBackground = $false; Kind = 'Foreground'; Reason = '无法确认进程由后台登录计划任务启动' }
}

function Invoke-WeComAgentDockAutostartCore {
    param(
        [string]$RepoRoot,
        [string]$TaskName = 'WeComAgentDockAutoStart',
        [string]$ConfigPath = '.\config.yaml',
        [switch]$Uninstall,
        [switch]$StopOwnedBackground,
        [switch]$StartNow,
        [int]$TimeoutSeconds = 8,
        [string]$ScriptPathForHint = '',
        [hashtable]$Hooks = @{}
    )
    $getTask = if ($Hooks.ContainsKey('GetTask')) { $Hooks.GetTask } else { { param($Name) Get-ScheduledTask -TaskName $Name -TaskPath '\' -ErrorAction Stop } }
    $stopTask = if ($Hooks.ContainsKey('StopTask')) { $Hooks.StopTask } else { { param($Name) Stop-ScheduledTask -TaskName $Name -TaskPath '\' -ErrorAction Stop } }
    $getProcs = if ($Hooks.ContainsKey('GetProcesses')) { $Hooks.GetProcesses } else { { Get-CimInstance Win32_Process -Filter "Name='wecom-agent-dock.exe' OR Name='powershell.exe' OR Name='pwsh.exe' OR Name='conhost.exe'" -ErrorAction Stop } }
    $getProcById = if ($Hooks.ContainsKey('GetProcessById')) { $Hooks.GetProcessById } else { { param($PidNum) Get-CimInstance Win32_Process -Filter "ProcessId=$PidNum" -ErrorAction Stop } }
    $killProc = if ($Hooks.ContainsKey('KillProcess')) { $Hooks.KillProcess } else {
        {
            param([string[]]$KillArgs)
            $prev = $ErrorActionPreference
            $ErrorActionPreference = 'Continue'
            try {
                $out = (& taskkill.exe @KillArgs 2>&1 | ForEach-Object { $_.ToString() }) -join "`n"
                return [pscustomobject]@{ ExitCode = $LASTEXITCODE; Output = $out.Trim() }
            } finally {
                $ErrorActionPreference = $prev
            }
        }
    }
    $sleepMs = if ($Hooks.ContainsKey('SleepMs')) { $Hooks.SleepMs } else { { param($Ms) Start-Sleep -Milliseconds $Ms } }
    $unregisterTask = if ($Hooks.ContainsKey('UnregisterTask')) { $Hooks.UnregisterTask } else { { param($Name) Unregister-ScheduledTask -TaskName $Name -TaskPath '\' -Confirm:$false -ErrorAction Stop } }
    $testConfigExists = if ($Hooks.ContainsKey('TestConfigExists')) { $Hooks.TestConfigExists } else { { param($Path) Test-Path -LiteralPath $Path } }
    $registerTask = if ($Hooks.ContainsKey('RegisterTask')) { $Hooks.RegisterTask } else {
        {
            param($Spec)
            $action = New-ScheduledTaskAction -Execute $Spec.Execute -Argument $Spec.Argument -WorkingDirectory $Spec.WorkingDirectory
            $trigger = New-ScheduledTaskTrigger -AtLogOn -User $env:USERNAME
            $settings = New-ScheduledTaskSettingsSet `
                -AllowStartIfOnBatteries `
                -DontStopIfGoingOnBatteries `
                -StartWhenAvailable `
                -RestartCount 3 `
                -RestartInterval (New-TimeSpan -Minutes 1) `
                -ExecutionTimeLimit (New-TimeSpan -Days 3650)
            $principal = New-ScheduledTaskPrincipal -UserId "$env:USERDOMAIN\$env:USERNAME" -LogonType Interactive -RunLevel Limited
            Register-ScheduledTask `
                -TaskName $Spec.TaskName `
                -TaskPath '\' `
                -Action $action `
                -Trigger $trigger `
                -Settings $settings `
                -Principal $principal `
                -Description $Spec.Description `
                -Force -ErrorAction Stop | Out-Null
        }
    }
    $startTask = if ($Hooks.ContainsKey('StartTask')) { $Hooks.StartTask } else { { param($Name) Start-ScheduledTask -TaskName $Name -TaskPath '\' -ErrorAction Stop } }

    $stdout = [System.Collections.Generic.List[string]]::new()
    $stderr = [System.Collections.Generic.List[string]]::new()
    $normRoot = ConvertTo-NormalizedWindowsPath -Path $RepoRoot
    $runScript = Join-Path $normRoot 'scripts\run.ps1'
    $resolvedConfig = ConvertTo-NormalizedWindowsPath -Path $ConfigPath -BaseDir $normRoot

    $probe = Get-WeComAgentDockTaskProbe -TaskName $TaskName -GetTask $getTask
    if ($probe.AccessDenied) {
        $stderr.Add("错误：无法查询登录自启任务 ${TaskName}：$($probe.Error)")
        return [pscustomobject]@{ ExitCode = 5; Stdout = $stdout.ToArray(); Stderr = $stderr.ToArray() }
    }

    if ($Uninstall) {
        if (-not $probe.Found) {
            $stdout.Add("未找到登录自启任务：$TaskName")
            return [pscustomobject]@{ ExitCode = 0; Stdout = $stdout.ToArray(); Stderr = $stderr.ToArray() }
        }
        $own = Test-WeComAgentDockTaskOwnership -Task $probe.Task -RepoRoot $normRoot -ConfigPath $ConfigPath
        if ($own.Ownership -ne 'Owned') {
            $stderr.Add("错误：拒绝卸载登录自启任务 ${TaskName}：该任务不属于当前目录及目标配置或无法确认归属（原因：$($own.Reason)；当前目录：$normRoot；目标配置：$resolvedConfig；已有任务：$($own.Info.Summary)）。请在原目录并使用对应配置执行卸载。")
            return [pscustomobject]@{ ExitCode = 1; Stdout = $stdout.ToArray(); Stderr = $stderr.ToArray() }
        }

        if ($StopOwnedBackground) {
            $taskRunning = ([string]$probe.Task.State -eq 'Running')
            try {
                $snap = Get-WeComAgentDockProcessSnapshotCore -GetProcesses $getProcs
            } catch {
                $stderr.Add("错误：查询本地进程失败：$($_.Exception.Message)")
                return [pscustomobject]@{ ExitCode = 5; Stdout = $stdout.ToArray(); Stderr = $stderr.ToArray() }
            }

            $accessErrors = [System.Collections.Generic.List[string]]::new()
            $ambiguousErrors = [System.Collections.Generic.List[string]]::new()
            $bgTargets = [System.Collections.Generic.List[object]]::new()
            $preservedForegroundPids = [System.Collections.Generic.List[int]]::new()

            foreach ($proc in $snap.Bots) {
                $check = Test-WeComAgentDockProcessTarget -ProcessInfo $proc -RepoRoot $normRoot -ConfigPath $ConfigPath -ParentMap $snap.ParentMap
                switch ($check.Status) {
                    'Match' {
                        $rel = Test-WeComAgentDockScheduledBackgroundProcess -Target $check -Task $probe.Task -ParentMap $snap.ParentMap
                        if ($rel.IsScheduledBackground) {
                            $bgTargets.Add($check)
                        } else {
                            $preservedForegroundPids.Add([int]$proc.ProcessId)
                        }
                    }
                    'AccessDeniedOrUnknown' {
                        if ($taskRunning) { $accessErrors.Add($check.Reason) }
                    }
                    'Ambiguous' {
                        if ($taskRunning) {
                            $ambiguousErrors.Add($check.Reason)
                        } else {
                            $preservedForegroundPids.Add([int]$proc.ProcessId)
                        }
                    }
                    default { }
                }
            }

            if ($accessErrors.Count -gt 0) {
                foreach ($e in $accessErrors) { $stderr.Add("错误：$e") }
                return [pscustomobject]@{ ExitCode = 5; Stdout = $stdout.ToArray(); Stderr = $stderr.ToArray() }
            }
            if ($ambiguousErrors.Count -gt 0) {
                foreach ($e in $ambiguousErrors) { $stderr.Add("错误：$e") }
                return [pscustomobject]@{ ExitCode = 2; Stdout = $stdout.ToArray(); Stderr = $stderr.ToArray() }
            }

            $taskStopCalled = $false
            if ($taskRunning) {
                $stdout.Add("正在停止当前目录归属的登录计划任务：$TaskName...")
                try {
                    & $stopTask $TaskName
                    $taskStopCalled = $true
                } catch {
                    $stderr.Add("错误：停止计划任务 $TaskName 失败：$($_.Exception.Message)")
                    return [pscustomobject]@{ ExitCode = 5; Stdout = $stdout.ToArray(); Stderr = $stderr.ToArray() }
                }
            }

            $stoppedBgPids = [System.Collections.Generic.List[int]]::new()
            $targetedBgPidSet = @{}
            foreach ($t in $bgTargets) {
                $targetPid = [int]$t.Process.ProcessId
                $targetedBgPidSet[$targetPid] = $true
                $origExe = [string]$t.ExePath

                $preLookup = Invoke-WeComAgentDockGetProcessById -PidNum $targetPid -GetProcessById $getProcById
                if (-not $preLookup.Ok) {
                    $accessErrors.Add("停止前按 PID $targetPid 复核进程失败：$($preLookup.Error)")
                    continue
                }
                if ($null -eq $preLookup.Process) { continue }
                $preCheck = Test-WeComAgentDockLiveProcessMatchesTarget -LiveProcess $preLookup.Process -Target $t -RepoRoot $normRoot -ConfigPath $ConfigPath -ParentMap $snap.ParentMap
                if ($preCheck.Status -eq 'Changed') { continue }
                if ($preCheck.Status -eq 'AccessDenied') {
                    $accessErrors.Add("停止前拒绝终止 PID $targetPid：$($preCheck.Reason)。")
                    continue
                }
                if ($preCheck.Status -ne 'Match') {
                    $ambiguousErrors.Add("停止前拒绝终止 PID $targetPid：$($preCheck.Reason)。")
                    continue
                }

                $stdout.Add("正在停止后台实例 PID $targetPid（$origExe）...")
                $graceRes = & $killProc @('/PID', "$targetPid", '/T')
                if ($null -ne $graceRes -and $graceRes.ExitCode -eq 0) {
                    $graceDeadline = (Get-Date).AddSeconds(2)
                    while ((Get-Date) -lt $graceDeadline) {
                        $waitLookup = Invoke-WeComAgentDockGetProcessById -PidNum $targetPid -GetProcessById $getProcById
                        if (-not $waitLookup.Ok -or $null -eq $waitLookup.Process) { break }
                        $waitCheck = Test-WeComAgentDockLiveProcessMatchesTarget -LiveProcess $waitLookup.Process -Target $t -RepoRoot $normRoot -ConfigPath $ConfigPath -ParentMap $snap.ParentMap
                        if ($waitCheck.Status -ne 'Match') { break }
                        & $sleepMs 200
                    }
                }

                $forceLookup = Invoke-WeComAgentDockGetProcessById -PidNum $targetPid -GetProcessById $getProcById
                if (-not $forceLookup.Ok) {
                    $accessErrors.Add("强制终止前按 PID $targetPid 复核进程失败：$($forceLookup.Error)")
                    continue
                }
                if ($null -ne $forceLookup.Process) {
                    $forceCheck = Test-WeComAgentDockLiveProcessMatchesTarget -LiveProcess $forceLookup.Process -Target $t -RepoRoot $normRoot -ConfigPath $ConfigPath -ParentMap $snap.ParentMap
                    if ($forceCheck.Status -eq 'AccessDenied') {
                        $accessErrors.Add("强制终止前拒绝终止 PID $targetPid：$($forceCheck.Reason)。")
                        continue
                    } elseif ($forceCheck.Status -ne 'Changed' -and $forceCheck.Status -ne 'Match') {
                        $ambiguousErrors.Add("强制终止前拒绝终止 PID $targetPid：$($forceCheck.Reason)。")
                        continue
                    } elseif ($forceCheck.Status -eq 'Match') {
                        $forceRes = & $killProc @('/PID', "$targetPid", '/T', '/F')
                        if ($null -ne $forceRes -and $forceRes.ExitCode -ne 0) {
                            $afterLookup = Invoke-WeComAgentDockGetProcessById -PidNum $targetPid -GetProcessById $getProcById
                            if (-not $afterLookup.Ok) {
                                $accessErrors.Add("强制终止后按 PID $targetPid 复核进程失败：$($afterLookup.Error)")
                                continue
                            }
                            if ($null -ne $afterLookup.Process) {
                                $afterCheck = Test-WeComAgentDockLiveProcessMatchesTarget -LiveProcess $afterLookup.Process -Target $t -RepoRoot $normRoot -ConfigPath $ConfigPath -ParentMap $snap.ParentMap
                                if ($afterCheck.Status -eq 'Match') {
                                    $accessErrors.Add("结束后台实例 PID $targetPid 失败（退出码 $($forceRes.ExitCode)）：$($forceRes.Output)")
                                    continue
                                }
                            }
                        }
                    }
                }
                $stoppedBgPids.Add($targetPid)
            }

            if ($accessErrors.Count -gt 0) {
                foreach ($e in $accessErrors) { $stderr.Add("错误：$e") }
                return [pscustomobject]@{ ExitCode = 5; Stdout = $stdout.ToArray(); Stderr = $stderr.ToArray() }
            }
            if ($ambiguousErrors.Count -gt 0) {
                foreach ($e in $ambiguousErrors) { $stderr.Add("错误：$e") }
                return [pscustomobject]@{ ExitCode = 2; Stdout = $stdout.ToArray(); Stderr = $stderr.ToArray() }
            }

            if ($taskStopCalled -or $bgTargets.Count -gt 0) {
                $deadline = (Get-Date).AddSeconds([Math]::Max(1, $TimeoutSeconds))
                $remainingBg = @()
                $taskStillRunning = $false
                do {
                    $remainingBg = @()
                    try {
                        $snapAfter = Get-WeComAgentDockProcessSnapshotCore -GetProcesses $getProcs
                        foreach ($proc in $snapAfter.Bots) {
                            $pidNum = [int]$proc.ProcessId
                            if ($preservedForegroundPids.Contains($pidNum)) { continue }
                            $check = Test-WeComAgentDockProcessTarget -ProcessInfo $proc -RepoRoot $normRoot -ConfigPath $ConfigPath -ParentMap $snapAfter.ParentMap
                            if ($check.Status -eq 'Match') {
                                $rel = Test-WeComAgentDockScheduledBackgroundProcess -Target $check -Task $probe.Task -ParentMap $snapAfter.ParentMap
                                if ($targetedBgPidSet.ContainsKey($pidNum) -or $rel.IsScheduledBackground) {
                                    $remainingBg += $pidNum
                                }
                            }
                        }
                    } catch {
                        $stderr.Add("错误：停止后复查本地进程快照失败：$($_.Exception.Message)")
                        return [pscustomobject]@{ ExitCode = 5; Stdout = $stdout.ToArray(); Stderr = $stderr.ToArray() }
                    }

                    $recheckTask = Get-WeComAgentDockTaskProbe -TaskName $TaskName -GetTask $getTask
                    if ($recheckTask.AccessDenied) {
                        $stderr.Add("错误：停止后复查计划任务 $TaskName 失败：$($recheckTask.Error)")
                        return [pscustomobject]@{ ExitCode = 5; Stdout = $stdout.ToArray(); Stderr = $stderr.ToArray() }
                    }
                    $taskStillRunning = ($recheckTask.Found -and [string]$recheckTask.Task.State -eq 'Running')
                    if ($remainingBg.Count -eq 0 -and -not $taskStillRunning) { break }
                    & $sleepMs 300
                } while ((Get-Date) -lt $deadline)

                if ($remainingBg.Count -gt 0 -or $taskStillRunning) {
                    $parts = @()
                    if ($remainingBg.Count -gt 0) { $parts += "后台进程仍未退出（PID: $($remainingBg -join ', ')）" }
                    if ($taskStillRunning) { $parts += "计划任务 $TaskName 仍处于 Running 状态" }
                    $stderr.Add("错误：停止后台实例超时，已中止卸载登录自启：" + ($parts -join '；'))
                    return [pscustomobject]@{ ExitCode = 3; Stdout = $stdout.ToArray(); Stderr = $stderr.ToArray() }
                }
            }

            if ($stoppedBgPids.Count -gt 0 -or $taskStopCalled) {
                $stdout.Add("已停止后台登录自启实例（任务 $TaskName" + ($(if ($stoppedBgPids.Count -gt 0) { "，PID $($stoppedBgPids -join ', ')" } else { '' })) + "）。")
            }
            if ($preservedForegroundPids.Count -gt 0) {
                $stdout.Add("提示：检测到手动前台运行的实例（PID $($preservedForegroundPids -join ', ')）并非由登录任务在后台拉起，已保留该前台进程不予停止。")
            }
        }

        try {
            & $unregisterTask $TaskName
        } catch {
            $stderr.Add("错误：卸载登录自启任务 ${TaskName} 失败：$($_.Exception.Message)")
            return [pscustomobject]@{ ExitCode = 5; Stdout = $stdout.ToArray(); Stderr = $stderr.ToArray() }
        }
        $stdout.Add("已卸载登录自启任务：$TaskName（归属目录：$normRoot，配置：$resolvedConfig）")
        return [pscustomobject]@{ ExitCode = 0; Stdout = $stdout.ToArray(); Stderr = $stderr.ToArray() }
    }

    if ([string]::IsNullOrWhiteSpace($resolvedConfig) -or -not (& $testConfigExists $resolvedConfig)) {
        $stderr.Add("错误：未找到配置文件 $resolvedConfig，请先完成配置。")
        return [pscustomobject]@{ ExitCode = 1; Stdout = $stdout.ToArray(); Stderr = $stderr.ToArray() }
    }

    if ($probe.Found) {
        $own = Test-WeComAgentDockTaskOwnership -Task $probe.Task -RepoRoot $normRoot -ConfigPath $ConfigPath
        if ($own.Ownership -ne 'Owned') {
            $stderr.Add("错误：拒绝覆盖登录自启任务 ${TaskName}：已存在不属于当前目录及目标配置或无法确认归属的同名任务（原因：$($own.Reason)；当前目录：$normRoot；目标配置：$resolvedConfig；已有任务：$($own.Info.Summary)）。如需多实例请通过 -TaskName 指定独立任务名，或先在原目录执行卸载。")
            return [pscustomobject]@{ ExitCode = 1; Stdout = $stdout.ToArray(); Stderr = $stderr.ToArray() }
        }
    }

    # Use conhost.exe --headless so Windows 11's default Windows Terminal does not
    # intercept powershell.exe and pop up a visible terminal window. Always pass
    # the normalized absolute config path so task & process identity stay unambiguous.
    $spec = [pscustomobject]@{
        TaskName         = $TaskName
        Execute          = (Join-Path $env:SystemRoot 'System32\conhost.exe')
        Argument         = "--headless powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File `"$runScript`" -ConfigPath `"$resolvedConfig`""
        WorkingDirectory = $normRoot
        Description      = "wecom-agent-dock 原生 Go 企微研发排障机器人（登录后无黑框后台常驻，目录：$normRoot）"
    }
    & $registerTask $spec

    $stdout.Add("已注册登录自启任务：$TaskName（用户：$env:USERDOMAIN\$env:USERNAME，工作目录：$normRoot，配置：$resolvedConfig）")
    $stdout.Add("查看状态：Get-ScheduledTask -TaskName $TaskName")
    if (-not [string]::IsNullOrWhiteSpace($ScriptPathForHint)) {
        $stdout.Add("卸载命令：powershell.exe -NoProfile -ExecutionPolicy Bypass -File `"$ScriptPathForHint`" -TaskName `"$TaskName`" -ConfigPath `"$resolvedConfig`" -Uninstall")
    }

    if ($StartNow) {
        & $startTask $TaskName
        $stdout.Add("已触发任务启动：$TaskName")
    }

    return [pscustomobject]@{ ExitCode = 0; Stdout = $stdout.ToArray(); Stderr = $stderr.ToArray() }
}
