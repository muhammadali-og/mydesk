# Real test of the installer: a new install without an administrator, and an update of the older kind in Program Files.
# It installs programs and a service, so only for the throwaway GitHub runner (.github/workflows/service.yml).
$ErrorActionPreference = 'Stop'
if ($env:GITHUB_ACTIONS -ne 'true') { throw 'This installs MyDesk and a service: only for the GitHub runner.' }
$setup = (Get-ChildItem dist, installer\Output -Filter 'MyDesk-Setup-*.exe' -ErrorAction SilentlyContinue | Select-Object -First 1).FullName
if (-not $setup) { throw 'no installer was built' }
$user = "$env:LOCALAPPDATA\Programs\MyDesk"; $all = "$env:ProgramFiles\MyDesk"
$run = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Run'
function Check([bool]$ok, [string]$what) { if (-not $ok) { throw "FAILED: $what" }; Write-Host "ok: $what" }
function Setup([string]$file, [int]$ends = 0) {
  $p = Start-Process $file '/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', "/LOG=$env:RUNNER_TEMP\setup.log" -PassThru -Wait
  if ($p.ExitCode -ne $ends) { Get-Content "$env:RUNNER_TEMP\setup.log" -Tail 60; throw "$file ended with $($p.ExitCode)" }
}
function Remove([string]$dir) {
  Start-Process "$dir\unins000.exe" '/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART' -Wait
  for ($i = 0; $i -lt 40 -and (Test-Path "$dir\mydesk.exe"); $i++) { Start-Sleep -Milliseconds 500 }
}
function Service { Get-CimInstance Win32_Service -Filter "Name='MyDesk'" }
function Rule { (netsh advfirewall firewall show rule name=MyDesk) -match 'MyDesk' }

# Windows shows its question for this level only
$x = [Text.Encoding]::ASCII.GetString([IO.File]::ReadAllBytes($setup))
Check ($x -match 'level="asInvoker"') 'the installer starts without asking for an administrator'

Setup $setup
Check (Test-Path "$user\mydesk.exe") 'a new install is for this user'
Check (-not (Test-Path $all)) 'nothing in Program Files'
Check ((Get-ItemProperty $run).MyDesk -like "*$user\mydesk.exe*") 'it starts with Windows'
Check (Test-Path "$([Environment]::GetFolderPath('Desktop'))\MyDesk.lnk") 'a desktop shortcut'
Check (-not (Service)) 'no service'

# Administrator, chosen in Settings
$p = Start-Process "$user\mydesk.exe" '-service', 'install' -PassThru -Wait
Check ($p.ExitCode -eq 0 -and (Service).State -eq 'Running') 'the service runs'
Check ([bool](Rule)) 'it may be reached through the firewall'
Set-ItemProperty $run MyDesk '"C:\x.exe"'
Remove-Item "$([Environment]::GetFolderPath('Desktop'))\MyDesk.lnk"
Setup $setup
Check ((Service).State -eq 'Running' -and (Service).StartMode -eq 'Auto') 'an update keeps it running'
Check (-not (Test-Path "$([Environment]::GetFolderPath('Desktop'))\MyDesk.lnk")) 'an update brings no shortcut back'
Remove $user
Check (-not (Test-Path "$user\mydesk.exe") -and -not (Service)) 'uninstalling removes the service too'
Check (-not (Rule)) 'and the firewall rule'
Check (-not (Test-Path "$all\mydesk.exe")) 'and its program'
Check (-not (Get-ItemProperty $run).MyDesk) 'and Start with Windows'

# the version before, installed by an administrator with its service
$old = "$env:RUNNER_TEMP\MyDesk-Setup-4.0.0.exe"
Invoke-WebRequest https://github.com/muhammadali-og/mydesk/releases/download/v4.0.0/MyDesk-Setup-4.0.0.exe -OutFile $old
$p = Start-Process $old '/VERYSILENT', '/SUPPRESSMSGBOXES', '/NORESTART', '/TASKS=autostart,firewall,service' -PassThru -Wait
Check ($p.ExitCode -eq 0 -and (Service).State -eq 'Running' -and (Test-Path "$all\unins000.exe")) '4.0.0 is installed'
Setup $setup 1                                   # it hands over to an installer for all users and ends
Select-String 'for all users ended' "$env:RUNNER_TEMP\setup.log" | Out-Host
Get-ChildItem "$env:TEMP\Setup Log*.txt" | Sort-Object LastWriteTime | Select-Object -Last 1 | Get-Content -Tail 40 | Out-Host
$new = (Get-Item $setup).VersionInfo.ProductVersion.Trim()
Check (-not (Test-Path "$user\mydesk.exe")) 'the update does not install a second MyDesk'
Check ((Get-Item "$all\mydesk.exe").VersionInfo.ProductVersion -like "$($new.Split('.')[0..2] -join '.')*") "Program Files has $new"
Check ((Service).State -eq 'Running' -and (Service).StartMode -eq 'Auto') 'its service runs'
Remove $all
Check (-not (Service)) 'and goes with it'
Write-Host 'installer: all passed'
exit 0                                           # netsh leaves 1 when there is no rule, as there should be
