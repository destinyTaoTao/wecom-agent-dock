[CmdletBinding(PositionalBinding = $false)]
param(
    [Parameter(Mandatory)]
    [ValidateSet('Stop', 'Autostart')]
    [string]$Action
)

$ErrorActionPreference = 'Stop'
$interactive = [Environment]::UserInteractive -and -not [Console]::IsInputRedirected -and
    -not [Console]::IsOutputRedirected -and -not ([Environment]::GetCommandLineArgs() -match '^[-/]noni')
if (-not $interactive) {
    [Console]::Error.WriteLine('请双击入口，或在终端使用 scripts 目录中的管理脚本。')
    exit 1
}

$root = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '..')).Path
$config = Join-Path $root 'config.yaml'
$task = 'WeComAgentDockAutoStart'
Write-Host "目标配置 $config"
Write-Host "登录任务 $task"
if ($Action -eq 'Stop') {
    Write-Host '停止会中断正在执行和排队的任务，登录自启设置保留。'
    if ((Read-Host '确认停止请输入 Y，直接回车取消') -ne 'Y') { exit 0 }
} else {
    Write-Host '1  安装登录自启并立即启动。请先在前台完成管理员配对或配置，再按 Ctrl+C 停止前台程序。'
    Write-Host '2  移除登录自启。可能中断正在执行的任务。'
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
        } else {
            & $script -ConfigPath $config -TaskName $task -Uninstall
        }
    }
    exit $LASTEXITCODE
} finally {
    $null = Read-Host '按回车键退出'
}
