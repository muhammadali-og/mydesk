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

# End task: MyDesk is gone completely, whichever way Windows ends it
Add-Type 'using System; using System.Runtime.InteropServices; public class U {
  [DllImport("user32.dll")] public static extern bool EndTask(IntPtr h, bool shutdown, bool force);
  [DllImport("user32.dll", CharSet = CharSet.Unicode)] public static extern IntPtr FindWindowEx(IntPtr p, IntPtr a, string c, string t);
  [DllImport("user32.dll")] public static extern uint GetWindowThreadProcessId(IntPtr h, out uint pid); }'
function Front {                                 # the window's process, linked to the service
  for ($i = 0; $i -lt 60; $i++) {
    $f = Get-CimInstance Win32_Process -Filter "Name='mydesk.exe'" | Where-Object CommandLine -Like '*--minimized*' | Select-Object -First 1
    if ($f) { Start-Sleep 10; if (Get-Process -Id $f.ProcessId -ErrorAction SilentlyContinue) { return $f.ProcessId } }
    Start-Sleep -Milliseconds 500
  }
  Get-Content C:\ProgramData\MyDesk\helper.log -Tail 30 -ErrorAction SilentlyContinue | Out-Host
  throw 'no window of the service'
}
foreach ($how in 'the Task Manager', 'the taskbar', 'a crash') {
  Start-Process $exe '--minimized' | Out-Null
  $id = Front
  if ($how -eq 'the taskbar') {
    Start-Process $exe | Out-Null                # opened by a person: started hidden it has no window yet
    $h = [IntPtr]::Zero; [uint32]$owner = 0
    $seen = @()
    for ($i = 0; $i -lt 60 -and $h -eq [IntPtr]::Zero; $i++) {
      Start-Sleep -Milliseconds 500
      do {
        $h = [U]::FindWindowEx([IntPtr]::Zero, $h, 'wailsWindow', [NullString]::Value); [void][U]::GetWindowThreadProcessId($h, [ref]$owner); $seen += "$h of $owner"
      } while ($h -ne [IntPtr]::Zero -and $owner -ne $id)
    }
    if ($h -eq [IntPtr]::Zero) {
      Get-CimInstance Win32_Process -Filter "Name='mydesk.exe'" | Format-Table ProcessId, ParentProcessId, SessionId, CommandLine -AutoSize | Out-String -Width 200 | Out-Host
      Get-Content "$env:APPDATA\MyDesk\mydesk.log" -Tail 25 -ErrorAction SilentlyContinue | Out-Host
      throw "the window of $id was not found from session $((Get-Process -Id $PID).SessionId): $seen"
    }
    Start-Sleep 5                                # its page is loaded
    [void][U]::EndTask($h, $false, $true)
  } elseif ($how -eq 'the Task Manager') { taskkill /F /PID $id | Out-Host }
  else { Stop-Process -Id $id -Force; Start-Sleep 8; Expect 'a window that failed does not stop it' Running Auto; continue }     # exit code -1, as when WebView2 fails
  Expect "ended from $how" Stopped Manual
  if ((AsUser $exe @('-service', 'start')) -ne 0) { throw 'a user cannot start it again' }
  Expect 'opened again' Running Auto
}
& $exe -service uninstall | Out-Host
