[CmdletBinding(PositionalBinding = $false)]
param(
    [Parameter(Mandatory)]
    [ValidateSet('Stop', 'Autostart', 'Inspect', 'Resume', 'Menu')]
    [string]$Action,
    [switch]$NoPause
)

$ErrorActionPreference = 'Stop'
$root = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '..')).Path
$config = Join-Path $root 'config.yaml'
$task = 'WeComAgentDockAutoStart'
if ($Action -eq 'Inspect' -or $Action -eq 'Resume') {
    . (Join-Path $PSScriptRoot 'instance-lib.ps1')
    $current = Get-ScheduledTask -TaskPath '\' -TaskName $task -ErrorAction SilentlyContinue
    if (!$current -or !$current.Settings.Enabled) {
        if ($Action -eq 'Resume') { throw '登录任务不存在或已禁用。' }
        Write-Output 'off'
        exit 0
    }
    $owner = Test-WeComAgentDockTaskOwnership -Task $current -RepoRoot $root -ConfigPath $config
    if ($owner.Ownership -ne 'Owned' -or $current.Actions.WorkingDirectory -ne $root) {
        if ($Action -eq 'Resume') { throw '登录任务归属不明，已取消启动。' }
        Write-Output 'foreign'
        exit 0
    }
    if ($Action -eq 'Inspect') { Write-Output 'owned'; exit 0 }
    if ($current.State -ne 'Ready') { throw '登录任务已运行或尚未就绪。' }
    Start-ScheduledTask -InputObject $current
    Write-Host '已请求后台启动，正在等待本机服务。'
    exit 0
}
$interactive = [Environment]::UserInteractive -and -not [Console]::IsInputRedirected -and
    -not [Console]::IsOutputRedirected -and -not ([Environment]::GetCommandLineArgs() -match '^[-/]noni')
if (-not $interactive) {
    [Console]::Error.WriteLine('请双击入口，或在终端使用 scripts 目录中的管理脚本。')
    exit 1
}

if ($Action -eq 'Menu') {
    # Give the interactive menu its own console. Otherwise cmd.exe also
    # receives Ctrl+C and asks to terminate the batch file on menu exit.
    $exe = Join-Path $root 'wecom-agent-dock.exe'
    if (!(Test-Path -LiteralPath $exe -PathType Leaf)) { throw '请完整解压 Windows 发行包。' }
    Start-Process -FilePath $exe -ArgumentList 'manage' -WorkingDirectory $root -WindowStyle Normal
    exit 0
}

Write-Host "目标配置 $config"
Write-Host "登录任务 $task"
if ($Action -eq 'Stop') {
    Write-Host '停止会中断正在执行和排队的任务，登录自启设置保留。'
    if ((Read-Host '确认停止请输入 Y，直接回车取消') -ne 'Y') { exit 0 }
} else {
    Write-Host '1  安装登录自启并立即启动。请先在前台完成管理员配对或配置，再按 Ctrl+C 停止前台程序。'
    Write-Host '2  移除登录自启并停止对应的后台实例。可能中断正在执行的任务。'
    $choice = Read-Host '输入 1 或 2，直接回车取消'
    if ($choice -notin @('1', '2')) { exit 0 }
}
try {
    if ($Action -eq 'Stop') {
        & (Join-Path $PSScriptRoot 'stop.ps1') -ConfigPath $config -TaskName $task -NoPause
    } else {
        $script = Join-Path $PSScriptRoot 'install-autostart.ps1'
        if ($choice -eq '1') {
            foreach ($file in @($config, (Join-Path $root 'wecom-agent-dock.exe'), (Join-Path $PSScriptRoot 'run.ps1'))) {
                if (-not (Test-Path -LiteralPath $file -PathType Leaf)) {
                    [Console]::Error.WriteLine("找不到 $file，请完整解压发行包并双击 start.cmd 完成首次设置。")
                    exit 1
                }
            }
            & $script -ConfigPath $config -TaskName $task -StartNow
            if ($LASTEXITCODE -eq 0) { & (Join-Path $root 'wecom-agent-dock.exe') manage -wait-ready }
        } else {
            & (Join-Path $PSScriptRoot 'stop.ps1') -ConfigPath $config -TaskName $task -NoPause
            if ($LASTEXITCODE -eq 0) {
                & $script -ConfigPath $config -TaskName $task -Uninstall
            }
        }
    }
    exit $LASTEXITCODE
} finally {
    if (-not $NoPause) { $null = Read-Host '按回车键退出' }
}
