# Builds everything into .\dist
#   mydesk.exe         - host, console version (shows ID, QR code, control window URL)
#   mydesk-bg.exe      - host, no console window (autostart / background)
#   mydesk-server.exe  - ID + relay server for Windows (with the web client embedded)
#   mydesk-server-linux-amd64 / -arm64 - the same server for a Linux VPS / Raspberry Pi
param([switch]$SkipTests)
$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$dist = Join-Path $root 'dist'
New-Item -ItemType Directory -Force $dist | Out-Null

function Invoke-Go([string]$dir, [string[]]$goArgs) {
    Push-Location $dir
    try {
        & go @goArgs
        if ($LASTEXITCODE -ne 0) { throw "go $($goArgs -join ' ') failed in $dir" }
    } finally { Pop-Location }
}

$hostDir = Join-Path $root 'host'
$serverDir = Join-Path $root 'server'

# embed the web client into the server
$webOut = Join-Path $serverDir 'web'
Get-ChildItem $webOut -Exclude 'README.txt' -ErrorAction SilentlyContinue | Remove-Item -Recurse -Force
Get-ChildItem (Join-Path $root 'clientweb') -File | Where-Object { $_.Name -notlike '*.test.mjs' } |
    Copy-Item -Destination $webOut

# embed the web client into the host too (served at /app/ for PC-to-PC connections)
$hostWeb = Join-Path $hostDir 'webapp'
Get-ChildItem $hostWeb -Exclude 'README.txt' -ErrorAction SilentlyContinue | Remove-Item -Recurse -Force
Get-ChildItem (Join-Path $root 'clientweb') -File | Where-Object { $_.Name -notlike '*.test.mjs' } |
    Copy-Item -Destination $hostWeb

if (-not $SkipTests) {
    Invoke-Go $hostDir @('test', './...')
    Invoke-Go $serverDir @('test', './...')
}

Invoke-Go $hostDir @('build', '-trimpath', '-ldflags', '-s -w', '-o', (Join-Path $dist 'mydesk.exe'), '.')
Invoke-Go $hostDir @('build', '-trimpath', '-ldflags', '-s -w -H=windowsgui', '-o', (Join-Path $dist 'mydesk-bg.exe'), '.')
Invoke-Go $serverDir @('build', '-trimpath', '-ldflags', '-s -w', '-o', (Join-Path $dist 'mydesk-server.exe'), '.')
foreach ($arch in 'amd64', 'arm64') {
    $env:GOOS = 'linux'; $env:GOARCH = $arch; $env:CGO_ENABLED = '0'
    try {
        Invoke-Go $serverDir @('build', '-trimpath', '-ldflags', '-s -w', '-o', (Join-Path $dist "mydesk-server-linux-$arch"), '.')
    } finally { Remove-Item Env:GOOS, Env:GOARCH, Env:CGO_ENABLED }
}

Write-Host "Built:" -ForegroundColor Green
Get-ChildItem $dist -Filter 'mydesk*' | ForEach-Object { "  {0}  ({1:N1} MB)" -f $_.Name, ($_.Length / 1MB) }
