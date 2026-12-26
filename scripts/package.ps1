# Build all downloadable artifacts from the public source set only.
param([string]$OutputDir = '')
$ErrorActionPreference = 'Stop'
$root = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '..')).Path
if (!$OutputDir) { $OutputDir = Join-Path $root 'dist' }
Push-Location -LiteralPath $root
try {
    $env:CGO_ENABLED = '0'
    go run ./scripts -out $OutputDir
    if ($LASTEXITCODE) {throw 'Packaging failed'}
} finally { Pop-Location }
