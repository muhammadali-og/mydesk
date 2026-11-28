# Starts MyDesk automatically (hidden) every time you log in to Windows.
#
#   .\install-autostart.ps1                 # LAN / Tailscale access
#   .\install-autostart.ps1 -Tunnel         # also open a Cloudflare tunnel
#   .\install-autostart.ps1 -Elevated       # run as admin (needed to control
#                                           # admin windows; run this script
#                                           # from an elevated PowerShell)
param(
    [switch]$Tunnel,
    [switch]$Elevated,
    [int]$Port = 7777
)
$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$exe = Join-Path $root 'dist\mydesk-bg.exe'
if (-not (Test-Path $exe)) { throw "Build first: .\scripts\build.ps1  ($exe not found)" }

$cfg = Join-Path $env:APPDATA 'MyDesk\config.json'
if (-not (Test-Path $cfg)) {
    throw "Set a password first:  .\dist\mydesk.exe -set-password"
}

$args = "-background -port $Port"
if ($Tunnel) { $args += ' -tunnel' }

$action   = New-ScheduledTaskAction -Execute $exe -Argument $args -WorkingDirectory (Split-Path $exe)
$trigger  = New-ScheduledTaskTrigger -AtLogOn -User "$env:USERDOMAIN\$env:USERNAME"
$settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries `
    -ExecutionTimeLimit ([TimeSpan]::Zero) -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1)
$level = if ($Elevated) { 'Highest' } else { 'Limited' }
$principal = New-ScheduledTaskPrincipal -UserId "$env:USERDOMAIN\$env:USERNAME" -LogonType Interactive -RunLevel $level

Register-ScheduledTask -TaskName 'MyDesk' -Action $action -Trigger $trigger -Settings $settings `
    -Principal $principal -Description 'MyDesk remote access host' -Force | Out-Null
Start-ScheduledTask -TaskName 'MyDesk'
Write-Host "MyDesk will now start at every login (task 'MyDesk', run level $level)." -ForegroundColor Green
Write-Host "Log file: $env:APPDATA\MyDesk\mydesk.log"
if ($Tunnel) { Write-Host "The tunnel URL changes on each start - find the current one in the log file." }
