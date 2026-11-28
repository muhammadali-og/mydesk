# Removes the MyDesk autostart task and stops the running background host.
$ErrorActionPreference = 'SilentlyContinue'
Stop-ScheduledTask -TaskName 'MyDesk'
Unregister-ScheduledTask -TaskName 'MyDesk' -Confirm:$false
Get-Process mydesk-bg | Stop-Process -Force
Write-Host 'MyDesk autostart removed.'
