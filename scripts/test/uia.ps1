param([int]$ProcessId, [string]$Action, [string]$Name, [string]$Value = '')
# UI Automation on the MyDesk window (no focus or keystrokes needed).
#   -Action list                         list named elements
#   -Action set   -Name <name> -Value v  set an Edit's value
#   -Action click -Name <name>           invoke a button/link
Add-Type -AssemblyName UIAutomationClient, UIAutomationTypes
$root = [System.Windows.Automation.AutomationElement]::RootElement
$cond = New-Object System.Windows.Automation.PropertyCondition([System.Windows.Automation.AutomationElement]::ProcessIdProperty, $ProcessId)
$win = $root.FindFirst([System.Windows.Automation.TreeScope]::Children, $cond)
if (-not $win) { "window not found"; exit 1 }
$all = $win.FindAll([System.Windows.Automation.TreeScope]::Descendants, [System.Windows.Automation.Condition]::TrueCondition)
switch ($Action) {
  'list' { foreach ($e in $all) { $n = $e.Current.Name; if ($n) { "{0} | {1}" -f $e.Current.ControlType.ProgrammaticName, $n } } }
  'set' {
    $e = $all | Where-Object { $_.Current.Name -eq $Name -and $_.Current.ControlType -eq [System.Windows.Automation.ControlType]::Edit } | Select-Object -First 1
    if (-not $e) { "edit '$Name' not found"; exit 1 }
    $e.GetCurrentPattern([System.Windows.Automation.ValuePattern]::Pattern).SetValue($Value); "set"
  }
  'click' {
    $e = $all | Where-Object { $_.Current.Name -eq $Name -and ($_.Current.ControlType -eq [System.Windows.Automation.ControlType]::Button) } | Select-Object -First 1
    if (-not $e) { "button '$Name' not found"; exit 1 }
    $p = $null
    if ($e.TryGetCurrentPattern([System.Windows.Automation.InvokePattern]::Pattern, [ref]$p)) { $p.Invoke(); "clicked" }
    elseif ($e.TryGetCurrentPattern([System.Windows.Automation.TogglePattern]::Pattern, [ref]$p)) { $p.Toggle(); "toggled" }   # role=switch checkboxes
    else { "no invoke/toggle pattern on '$Name'"; exit 1 }
  }
}
