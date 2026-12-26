param(
    [string]$ConfigPath = '.\config.yaml'
)
$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'instance-lib.ps1')

$root = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
$resolvedConfig = ConvertTo-NormalizedWindowsPath -Path $ConfigPath -BaseDir $root
if ([string]::IsNullOrWhiteSpace($resolvedConfig)) {
    throw "配置路径无效：$ConfigPath"
}

Push-Location -LiteralPath $root
try {
    # Refresh User-scope environment variables
    # so newly configured tokens are picked up without requiring a system reboot.
    foreach ($entry in [Environment]::GetEnvironmentVariables('User').GetEnumerator()) {
        if ($entry.Key -ne 'Path' -and $entry.Value) {
            [Environment]::SetEnvironmentVariable($entry.Key, $entry.Value, 'Process')
        }
    }

    $exe = Join-Path $root 'wecom-agent-dock.exe'
    if (-not (Test-Path -LiteralPath $exe)) {
        Write-Host '未找到 wecom-agent-dock.exe，正在自动编译...'
        & (Join-Path $PSScriptRoot 'build.ps1') -Action build
    }
    if (-not (Test-Path -LiteralPath $resolvedConfig)) {
        Write-Host "未找到配置文件 $resolvedConfig，正在从模板生成..."
        & $exe init-config -out $resolvedConfig
        $initExit = $LASTEXITCODE
        if ($initExit -ne 0) { exit $initExit }
        Write-Host "请先编辑 $resolvedConfig 填入企业微信机器人的 bot_id 和 bot_secret 后重新启动。"
        exit 0
    }
    & $exe run -config $resolvedConfig
    exit $LASTEXITCODE
} finally {
    Pop-Location
}
