param(
    [string]$ConfigPath = '.\config.yaml',
    [switch]$SetupOnly,
    [switch]$InteractiveStart,
    [switch]$NoPause
)
$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'instance-lib.ps1')

$root = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '..')).Path
$resolvedConfig = ConvertTo-NormalizedWindowsPath -Path $ConfigPath -BaseDir $root
if ([string]::IsNullOrWhiteSpace($resolvedConfig)) {
    throw "配置路径无效：$ConfigPath"
}

# Only the double-click entry points opt into console prompts. Scheduled
# launches use run.ps1 with neither switch, even when a console is attached.
$canPrompt = ($SetupOnly -or $InteractiveStart) -and [Environment]::UserInteractive -and
    -not [Console]::IsInputRedirected -and -not [Console]::IsOutputRedirected -and
    -not ([Environment]::GetCommandLineArgs() -match '^[-/]noni')
$pauseOnExit = $canPrompt -and (-not $NoPause)
Push-Location -LiteralPath $root
try {
    $hasConfig = Test-Path -LiteralPath $resolvedConfig -PathType Leaf
    if ($SetupOnly -and $hasConfig) {
        Write-Host "已有配置 $resolvedConfig，未覆盖。"
        $file = '.\config.yaml'
        if ($resolvedConfig -ne (Join-Path $root 'config.yaml')) {
            $file = "'" + $resolvedConfig.Replace("'", "''") + "'"
        }
        Write-Host '日常查看状态与修改设置可双击 manage.cmd / manage.command。'
        Write-Host '在程序目录打开 PowerShell，选择要执行的命令。'
        Write-Host "查看设置  .\wecom-agent-dock.exe config show -config $file"
        Write-Host "重新设置  .\wecom-agent-dock.exe configure -config $file"
        Write-Host '双击程序目录的 start.cmd 检查配置并启动。'
        exit 0
    }
    if (-not $hasConfig -and -not $canPrompt) {
        [Console]::Error.WriteLine("未找到配置文件 $resolvedConfig。请在程序目录运行 .\wecom-agent-dock.exe setup -config `"$resolvedConfig`"。")
        exit 1
    }

    # Refresh User-scope environment variables
    # so newly configured tokens are picked up without requiring a system reboot.
    foreach ($entry in [Environment]::GetEnvironmentVariables('User').GetEnumerator()) {
        if ($entry.Key -ne 'Path' -and $entry.Value) {
            [Environment]::SetEnvironmentVariable($entry.Key, $entry.Value, 'Process')
        }
    }

    $exe = Join-Path $root 'wecom-agent-dock.exe'
    if (-not (Test-Path -LiteralPath $exe -PathType Leaf)) {
        if (-not (Test-Path -LiteralPath (Join-Path $PSScriptRoot 'build.ps1') -PathType Leaf)) {
            [Console]::Error.WriteLine('未找到 wecom-agent-dock.exe。请完整解压 Windows 发行包。')
            exit 1
        }
        Write-Host '未找到 wecom-agent-dock.exe，正在自动编译...'
        & (Join-Path $PSScriptRoot 'build.ps1') -Action build
    }
    if (-not $hasConfig) {
        if ($InteractiveStart) {
            Write-Host '首次启动。向导保存后将自动检查配置并启动，请保持窗口打开。'
        }
        & $exe setup -config $resolvedConfig
        if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
        if (-not (Test-Path -LiteralPath $resolvedConfig -PathType Leaf)) {
            [Console]::Error.WriteLine('未生成配置，已停止。')
            exit 1
        }
        if ($SetupOnly) {
            Write-Host '双击程序目录的 start.cmd 检查配置并启动。日常查看状态与修改设置可双击 manage.cmd / manage.command。'
            exit 0
        }
    }
    if ($InteractiveStart) {
        & $exe check -config $resolvedConfig
        if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
        Write-Host '正在启动 wecom-agent-dock，请保持窗口打开，按 Ctrl+C 停止。'
    }
    & $exe run -config $resolvedConfig
    if ($LASTEXITCODE -eq 0) { $pauseOnExit = $false }
    exit $LASTEXITCODE
} finally {
    Pop-Location
    if ($pauseOnExit -and (-not $NoPause)) { $null = Read-Host '按回车键退出' }
}
