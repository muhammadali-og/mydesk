# Builds everything into .\dist
#   mydesk.exe         - the desktop app (Wails window + tray; also -headless/-service/... from a console)
#   mydesk-console.exe - same code, console subsystem (classic console host: shows ID, QR code, control URL)
#   installer\Output\MyDesk-Setup-3.0.0.exe - installer (if Inno Setup 6 is found)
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

# Windows resources (icon, manifest, version info) -> host/rsrc_windows_amd64.syso
Push-Location $hostDir
try {
    & go run ../scripts/mkicon.go ../clientweb/icon-512.png winres/icon.ico
    if ($LASTEXITCODE -ne 0) { throw 'mkicon failed' }
    & go run github.com/tc-hib/go-winres@latest make --arch amd64
    if ($LASTEXITCODE -ne 0) { throw 'go-winres failed' }
} finally { Pop-Location }

# one version source: AppVersion in the installer script (host/update.go has a default for plain `go build`)
$ver = [regex]::Match((Get-Content (Join-Path $root 'installer\mydesk.iss') -Raw), '#define AppVersion "([^"]+)"').Groups[1].Value
if (-not $ver) { throw 'AppVersion not found in installer\mydesk.iss' }
$desktop = @('build', '-tags', 'desktop,production', '-trimpath')
Invoke-Go $hostDir ($desktop + @('-ldflags', "-s -w -H=windowsgui -X main.version=$ver", '-o', (Join-Path $dist 'mydesk.exe'), '.'))
Invoke-Go $hostDir ($desktop + @('-ldflags', "-s -w -X main.version=$ver", '-o', (Join-Path $dist 'mydesk-console.exe'), '.'))
Invoke-Go $serverDir @('build', '-trimpath', '-ldflags', '-s -w', '-o', (Join-Path $dist 'mydesk-server.exe'), '.')
foreach ($arch in 'amd64', 'arm64') {
    $env:GOOS = 'linux'; $env:GOARCH = $arch; $env:CGO_ENABLED = '0'
    try {
        Invoke-Go $serverDir @('build', '-trimpath', '-ldflags', '-s -w', '-o', (Join-Path $dist "mydesk-server-linux-$arch"), '.')
    } finally { Remove-Item Env:GOOS, Env:GOARCH, Env:CGO_ENABLED }
}

# installer (Inno Setup 6)
$iscc = @(
    (Join-Path $env:LOCALAPPDATA 'Programs\Inno Setup 6\ISCC.exe'),
    (Join-Path ${env:ProgramFiles(x86)} 'Inno Setup 6\ISCC.exe'),
    (Join-Path $env:ProgramFiles 'Inno Setup 6\ISCC.exe')
) | Where-Object { Test-Path $_ } | Select-Object -First 1
if ($iscc) {
    & $iscc (Join-Path $root 'installer\mydesk.iss')
    if ($LASTEXITCODE -ne 0) { throw 'Inno Setup failed' }
} else {
    Write-Host 'Inno Setup 6 not found: skipping the installer.' -ForegroundColor Yellow
}

Write-Host "Built:" -ForegroundColor Green
Get-ChildItem $dist -Filter 'mydesk*' | ForEach-Object { "  {0}  ({1:N1} MB)" -f $_.Name, ($_.Length / 1MB) }
Get-ChildItem (Join-Path $root 'installer\Output') -Filter '*.exe' -ErrorAction SilentlyContinue |
    ForEach-Object { "  installer\Output\{0}  ({1:N1} MB)" -f $_.Name, ($_.Length / 1MB) }
