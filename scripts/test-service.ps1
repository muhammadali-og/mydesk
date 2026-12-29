# Real test of service mode's Exit: installs the MyDesk service, so run it only on a
# throwaway machine (.github/workflows/service.yml does). Needs an elevated prompt and dist\mydesk.exe.
$ErrorActionPreference = 'Stop'
if ($env:GITHUB_ACTIONS -ne 'true') { throw 'This installs a service and adds a user: only for the GitHub runner.' }
$exe = "$env:ProgramFiles\MyDesk\mydesk.exe"

function Service { Get-CimInstance Win32_Service -Filter "Name='MyDesk'" }
function Expect([string]$what, [string]$state, [string]$mode, [int]$seconds = 20) {
  for ($i = 0; $i -lt $seconds * 2; $i++) {
    $s = Service
    if ($s.State -eq $state -and $s.StartMode -eq $mode) { Write-Host "ok: $what ($state, $mode)"; return }
    Start-Sleep -Milliseconds 500
  }
  throw "${what}: $($s.State), $($s.StartMode); expected $state, $mode"
}

# a signed-in person without administrator rights
$pw = [guid]::NewGuid().ToString() + 'aA1!'
$sec = ConvertTo-SecureString $pw -AsPlainText -Force
New-LocalUser -Name mdtest -Password $sec | Out-Null
$cred = [pscredential]::new("$env:COMPUTERNAME\mdtest", $sec)
function AsUser([string]$file, [string[]]$arguments) {
  $p = Start-Process $file $arguments -Credential $cred -WorkingDirectory C:\Windows -PassThru -Wait
  Write-Host "  as user: $file $arguments -> $($p.ExitCode)"
  $p.ExitCode
}

& dist\mydesk.exe -service install | Out-Host
Expect 'installed' Running Auto

if ((AsUser "$env:WINDIR\System32\sc.exe" @('stop', 'MyDesk')) -eq 0) { throw 'a user may stop the service itself' }
if ((AsUser "$env:WINDIR\System32\sc.exe" @('config', 'MyDesk', 'start=', 'disabled')) -eq 0) { throw 'a user may change the service' }
Expect 'a user has no other rights' Running Auto

if ((AsUser "$env:WINDIR\System32\sc.exe" @('control', 'MyDesk', '200')) -ne 0) { throw 'exit control refused' }
Expect 'exit' Stopped Manual
Start-Sleep 25                                   # the recovery actions would have restarted it after 5 s
Expect 'it stays off' Stopped Manual 1
# the next sign-in: Start with Windows decides
$run = 'HKCU:\Software\Microsoft\Windows\CurrentVersion'
$approved = "$run\Explorer\StartupApproved\Run"
if (-not (Test-Path $approved)) { New-Item $approved -Force | Out-Null }
New-ItemProperty "$run\Run" MyDesk -Value "`"$exe`" --minimized" -Force | Out-Null
New-ItemProperty $approved MyDesk -PropertyType Binary -Value ([byte[]](3,0,0,0,0,0,0,0,0,0,0,0)) -Force | Out-Null
$p = Start-Process $exe '--minimized' -PassThru
if (-not $p.WaitForExit(30000)) { throw 'the autostart goes on although it is switched off' }
Expect 'the autostart leaves it off when it is switched off' Stopped Manual 1
New-ItemProperty $approved MyDesk -PropertyType Binary -Value ([byte[]](2,0,0,0,0,0,0,0,0,0,0,0)) -Force | Out-Null
$p = Start-Process $exe '--minimized' -PassThru
Expect 'the autostart brings it back when it is switched on' Running Auto
if ((AsUser "$env:WINDIR\System32\sc.exe" @('control', 'MyDesk', '200')) -ne 0) { throw 'exit control refused' }
Expect 'exit' Stopped Manual
if (-not $p.HasExited) { Stop-Process -Id $p.Id -Force -ErrorAction SilentlyContinue }

if ((AsUser $exe @('-service', 'start')) -ne 0) { throw 'a user cannot start it again' }
Expect 'opened again' Running Auto

Stop-Process -Id (Service).ProcessId -Force      # a crash is not an exit
Start-Sleep 1
Expect 'back after a crash' Running Auto 40

if ((AsUser "$env:WINDIR\System32\sc.exe" @('control', 'MyDesk', '200')) -ne 0) { throw 'exit control refused' }
Expect 'exited again' Stopped Manual
& dist\mydesk.exe -service install | Out-Host    # an update
Expect 'installed again' Running Auto
if ((AsUser "$env:WINDIR\System32\sc.exe" @('control', 'MyDesk', '201')) -ne 0) { throw 'startup control refused' }
Expect 'Start with Windows switched off: goes on, but not at the next boot' Running Manual
if ((AsUser "$env:WINDIR\System32\sc.exe" @('control', 'MyDesk', '202')) -ne 0) { throw 'startup control refused' }
Expect 'switched on again' Running Auto
& dist\mydesk.exe -service install | Out-Host
Expect 'installing turns it on' Running Auto
& $exe -service uninstall | Out-Host
