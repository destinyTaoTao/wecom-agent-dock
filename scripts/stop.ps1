[CmdletBinding(PositionalBinding = $false)]
param(
    [string]$ConfigPath = '.\config.yaml',
    [string]$TaskName = 'WeComAgentDockAutoStart',
    [int]$TimeoutSeconds = 8,
    [switch]$NoPause
)

$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'instance-lib.ps1')

$root = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '..')).Path
$result = Invoke-WeComAgentDockStopCore -RepoRoot $root -ConfigPath $ConfigPath -TaskName $TaskName -TimeoutSeconds $TimeoutSeconds

foreach ($line in $result.Stdout) {
    Write-Host $line
}
foreach ($line in $result.Stderr) {
    [Console]::Error.WriteLine($line)
}
exit $result.ExitCode
