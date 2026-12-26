param(
    [ValidateSet('check', 'test', 'build', 'all')]
    [string]$Action = 'all'
)
$ErrorActionPreference = 'Stop'
Push-Location -LiteralPath (Resolve-Path (Join-Path $PSScriptRoot '..'))
try {
    [Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)
    $env:CGO_ENABLED = '0'

    if ($Action -in @('check', 'all')) {
        Write-Host '==> go vet ./...'
        go vet ./...
        if ($LASTEXITCODE -ne 0) { throw 'go vet failed' }
    }
    if ($Action -in @('test', 'check', 'all')) {
        Write-Host '==> go test -count=1 ./...'
        go test -count=1 ./...
        if ($LASTEXITCODE -ne 0) { throw 'go test failed' }
    }
    if ($Action -in @('build', 'all')) {
        Write-Host '==> go build -trimpath -buildvcs=false -o wecom-agent-dock.exe ./cmd/wecom-agent-dock'
        go build -trimpath -buildvcs=false -o wecom-agent-dock.exe ./cmd/wecom-agent-dock
        if ($LASTEXITCODE -ne 0) { throw 'go build failed' }
        Write-Host 'Build OK: wecom-agent-dock.exe'
    }
} finally {
    Pop-Location
}
