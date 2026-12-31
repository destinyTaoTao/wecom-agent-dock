[CmdletBinding(PositionalBinding = $false)]
param(
    [switch]$Uninstall,
    [switch]$StopOwnedBackground,
    [switch]$StartNow,
    [string]$TaskName = 'WeComAgentDockAutoStart',
    [string]$ConfigPath = '.\config.yaml'
)

$ErrorActionPreference = 'Stop'
. (Join-Path $PSScriptRoot 'instance-lib.ps1')

$root = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '..')).Path
$result = Invoke-WeComAgentDockAutostartCore `
    -RepoRoot $root `
    -TaskName $TaskName `
    -ConfigPath $ConfigPath `
    -Uninstall:$Uninstall `
    -StopOwnedBackground:$StopOwnedBackground `
    -StartNow:$StartNow `
    -ScriptPathForHint $PSCommandPath

foreach ($line in $result.Stdout) {
    Write-Host $line
}
foreach ($line in $result.Stderr) {
    [Console]::Error.WriteLine($line)
}
exit $result.ExitCode
