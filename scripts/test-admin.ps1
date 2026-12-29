# Real test of administrator access (host/admin_pc_test.go): installs the MyDesk service, adds an
# administrator and turns Windows' prompts on. Only for the GitHub runner (.github/workflows/service.yml).
$ErrorActionPreference = 'Stop'
if ($env:GITHUB_ACTIONS -ne 'true') { throw 'This changes the machine: only for the GitHub runner.' }
$pw = [guid]::NewGuid().ToString() + 'aA1!'
New-LocalUser -Name mdadm -Password (ConvertTo-SecureString $pw -AsPlainText -Force) | Out-Null
Add-LocalGroupMember -Group Administrators -Member mdadm
$pol = 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Policies\System'
Set-ItemProperty $pol ConsentPromptBehaviorAdmin 2          # ask, with Yes and No
Set-ItemProperty 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion\Winlogon' AutoRestartShell 0
Get-Process explorer -ErrorAction SilentlyContinue | Stop-Process -Force   # here it runs as administrator, on a normal PC it doesn't

New-Item -ItemType Directory C:\mdt -Force | Out-Null
icacls C:\mdt /grant 'Everyone:(OI)(CI)F' | Out-Null
@'
param([string]$name,[int]$x)
Add-Type -AssemblyName System.Windows.Forms
$f = New-Object Windows.Forms.Form; $f.Text = $name; $f.StartPosition = 'Manual'; $f.Left = $x; $f.Top = 60; $f.Width = 460; $f.Height = 320
$t = New-Object Windows.Forms.TextBox; $t.Multiline = $true; $t.Dock = 'Fill'; $f.Controls.Add($t)
$t.add_TextChanged({ [IO.File]::WriteAllText("C:\mdt\$name.txt", $t.Text) })
$c = New-Object Windows.Forms.Timer; $c.Interval = 200
$c.add_Tick({ if (Test-Path "C:\mdt\$name.front") { Remove-Item "C:\mdt\$name.front"; $f.WindowState = 'Minimized'; $f.WindowState = 'Normal'; $f.Activate() }; if (Test-Path "C:\mdt\$name.quit") { $f.Close() } })
$f.add_Shown({ $f.Activate(); $c.Start(); (whoami /groups | Select-String 'S-1-16-\d+').Matches[0].Value | Set-Content -NoNewline "C:\mdt\$name.up" })
[Windows.Forms.Application]::Run($f)
'@ | Set-Content C:\mdt\box.ps1 -Encoding utf8
"Start-Process cmd -Verb RunAs -WindowStyle Hidden -ArgumentList '/c echo yes> C:\mdt\elevated.txt'" | Set-Content C:\mdt\ask.ps1

Push-Location host
go test -tags adminpc -c -o "$env:RUNNER_TEMP\adminpc.exe" .
& "$env:RUNNER_TEMP\adminpc.exe" '-test.run' '^TestMousePC$' '-test.v' '-test.timeout' '2m' *> "$env:RUNNER_TEMP\mouse.txt"   # first: the other test ends at the lock screen
$mouse = $LASTEXITCODE; Get-Content "$env:RUNNER_TEMP\mouse.txt" -TotalCount 60
Pop-Location

& dist\mydesk.exe -service install | Out-Host
$env:MDT_EXE = "$env:ProgramFiles\MyDesk\mydesk.exe"
$env:MDT_CONFIG = "$env:ProgramData\MyDesk"
$env:MDT_USERPW = $pw
$env:MDT_PASSWORD = [guid]::NewGuid().ToString()
$env:MDT_SESSION = [Diagnostics.Process]::GetCurrentProcess().SessionId
& $env:MDT_EXE -machine -password $env:MDT_PASSWORD | Out-Host
Start-Sleep 8
Push-Location host
& "$env:RUNNER_TEMP\adminpc.exe" '-test.run' '^TestAdminPC$' '-test.v' '-test.timeout' '6m' *> "$env:RUNNER_TEMP\admin.txt"
$code = $LASTEXITCODE; Get-Content "$env:RUNNER_TEMP\admin.txt" -TotalCount 200
Pop-Location
if ($code -eq 0) { $code = $mouse }
if ($code) { Get-Content "$env:ProgramData\MyDesk\service.log" -Tail 60 }
& $env:MDT_EXE -service uninstall | Out-Host
exit $code
