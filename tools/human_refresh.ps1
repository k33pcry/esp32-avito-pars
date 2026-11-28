<#
.SYNOPSIS
Moves the real Windows cursor to Chrome's toolbar Refresh button and clicks it.
Used when Avito shows an IP block / captcha, so the reload looks human.
#>
param()

$ErrorActionPreference = "Stop"

Add-Type -AssemblyName UIAutomationClient
Add-Type -AssemblyName UIAutomationTypes
Add-Type @"
using System;
using System.Runtime.InteropServices;
public static class HumanMouse {
    [StructLayout(LayoutKind.Sequential)] public struct POINT { public int X; public int Y; }
    [DllImport("user32.dll")] public static extern bool GetCursorPos(out POINT p);
    [DllImport("user32.dll")] public static extern bool SetCursorPos(int x, int y);
    [DllImport("user32.dll")] public static extern void mouse_event(uint flags, uint dx, uint dy, uint data, UIntPtr extra);
    [DllImport("user32.dll")] public static extern bool SetForegroundWindow(IntPtr hWnd);
}
"@

# Only the browser process that owns our parser profile.
$procIds = @(Get-CimInstance Win32_Process -Filter "Name = 'chrome.exe'" |
    Where-Object { $_.CommandLine -match 'avito-profile' -and $_.CommandLine -notmatch '--type=' } |
    Select-Object -ExpandProperty ProcessId)
if ($procIds.Count -eq 0) {
    throw "No parser Chrome browser process found"
}

$root = [System.Windows.Automation.AutomationElement]::RootElement
$classCond = New-Object System.Windows.Automation.PropertyCondition(
    [System.Windows.Automation.AutomationElement]::ClassNameProperty, "Chrome_WidgetWin_1")
$windows = $root.FindAll([System.Windows.Automation.TreeScope]::Children, $classCond)

$target = $null
foreach ($w in $windows) {
    if ($procIds -contains $w.Current.ProcessId -and $w.Current.NativeWindowHandle -ne 0) {
        $target = $w
        break
    }
}
if ($null -eq $target) {
    throw "Parser Chrome window not found via UI Automation"
}

$buttonCond = New-Object System.Windows.Automation.PropertyCondition(
    [System.Windows.Automation.AutomationElement]::ControlTypeProperty,
    [System.Windows.Automation.ControlType]::Button)
$buttons = $target.FindAll([System.Windows.Automation.TreeScope]::Descendants, $buttonCond)

$refresh = $null
foreach ($b in $buttons) {
    if ($b.Current.Name -match 'reload|refresh|\u043e\u0431\u043d\u043e\u0432\u0438\u0442\u044c|\u043f\u0435\u0440\u0435\u0437\u0430\u0433\u0440\u0443\u0437\u0438\u0442\u044c') {
        $refresh = $b
        break
    }
}

if ($null -ne $refresh) {
    $rect = $refresh.Current.BoundingRectangle
    $tx = [int]($rect.X + $rect.Width / 2)
    $ty = [int]($rect.Y + $rect.Height / 2)
    $source = "uia:$($refresh.Current.Name)"
} else {
    # Fallback for Chrome without accessible toolbar buttons: toolbar reload
    # is roughly 95px right and 60px down from the top-left of the window.
    $rect = $target.Current.BoundingRectangle
    $tx = [int]($rect.X + 95)
    $ty = [int]($rect.Y + 60)
    $source = "offset"
}

[void][HumanMouse]::SetForegroundWindow([IntPtr]$target.Current.NativeWindowHandle)
Start-Sleep -Milliseconds 150

$cur = New-Object HumanMouse+POINT
[void][HumanMouse]::GetCursorPos([ref]$cur)

$steps = 12 + (Get-Random -Minimum 0 -Maximum 9)
for ($i = 1; $i -le $steps; $i++) {
    $t = $i / [double]$steps
    # Slow down slightly at the end, with small human jitter.
    $ease = $t * $t * (3 - 2 * $t)
    $x = [int]($cur.X + ($tx - $cur.X) * $ease + (Get-Random -Minimum -4 -Maximum 5))
    $y = [int]($cur.Y + ($ty - $cur.Y) * $ease + (Get-Random -Minimum -3 -Maximum 4))
    [void][HumanMouse]::SetCursorPos($x, $y)
    Start-Sleep -Milliseconds (Get-Random -Minimum 25 -Maximum 80)
}

[void][HumanMouse]::SetCursorPos($tx, $ty)
Start-Sleep -Milliseconds (Get-Random -Minimum 120 -Maximum 350)
[HumanMouse]::mouse_event(0x0002, 0, 0, 0, [UIntPtr]::Zero)
Start-Sleep -Milliseconds (Get-Random -Minimum 60 -Maximum 140)
[HumanMouse]::mouse_event(0x0004, 0, 0, 0, [UIntPtr]::Zero)

Write-Output "clicked refresh at $tx,$ty ($source)"
