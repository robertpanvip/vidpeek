# ============================================================
#  VidPeek 滚动验证 - 第2步：自动发真实滚轮事件 + 逐帧截图
#  零依赖：只用 Windows 自带的 .NET (System.Drawing / user32.dll)
#  用法：先运行【1_启动验证窗口.bat】，等窗口出现后，
#        在本文件上右键 -> 使用 PowerShell 运行
#  结果：在 verify\滚动截图\ 下生成逐帧 PNG，自己看图判断。
# ============================================================
Add-Type -AssemblyName System.Drawing
Add-Type @"
using System;
using System.Runtime.InteropServices;
public class VPWin32 {
  [DllImport("user32.dll", CharSet=CharSet.Unicode)]
  public static extern IntPtr FindWindow(string cls, string name);
  [DllImport("user32.dll")] public static extern bool SetForegroundWindow(IntPtr h);
  [DllImport("user32.dll")] public static extern bool SetCursorPos(int x, int y);
  [DllImport("user32.dll")] public static extern void mouse_event(uint flags, uint dx, uint dy, int data, UIntPtr extra);
  [DllImport("user32.dll")] public static extern bool GetWindowRect(IntPtr h, out RECT r);
  [StructLayout(LayoutKind.Sequential)] public struct RECT { public int Left, Top, Right, Bottom; }
}
"@

$title = "VidPeek · 网页视频本地影院"
$hwnd = [VPWin32]::FindWindow($null, $title)
if ($hwnd -eq [IntPtr]::Zero) {
  Write-Host "[错误] 没找到 VidPeek 窗口，请先运行 1_启动验证窗口.bat" -ForegroundColor Red
  exit 1
}
[VPWin32]::SetForegroundWindow($hwnd) | Out-Null
Start-Sleep -Milliseconds 500

$r = New-Object VPWin32+RECT
[VPWin32]::GetWindowRect($hwnd, [ref]$r) | Out-Null
# 鼠标移到右侧剧集区中央（窗口左上角 + 相对坐标）
$cx = $r.Left + 1000
$cy = $r.Top + 600
[VPWin32]::SetCursorPos($cx, $cy) | Out-Null

$out = Join-Path $PSScriptRoot "滚动截图"
New-Item -ItemType Directory -Force -Path $out | Out-Null
Get-ChildItem $out -Filter *.png | Remove-Item -Force

function Shot([string]$name) {
  $bmp = New-Object System.Drawing.Bitmap 1280, 800
  $g = [System.Drawing.Graphics]::FromImage($bmp)
  $g.CopyFromScreen(0, 0, 0, 0, $bmp.Size)
  $bmp.Save((Join-Path $out "$name.png"), [System.Drawing.Imaging.ImageFormat]::Png)
  $g.Dispose(); $bmp.Dispose()
}

Write-Host "=== 先滚到顶部 ===" -ForegroundColor Cyan
1..40 | ForEach-Object { [VPWin32]::mouse_event(0x0800,0,0,120,[UIntPtr]::Zero); Start-Sleep -Milliseconds 10 }
Start-Sleep -Milliseconds 800
Shot "00_顶部"

Write-Host "=== 小步向下滚 5 次（每次间隔 600ms，模拟你说的'滚一下'）===" -ForegroundColor Cyan
for ($i=1; $i -le 5; $i++) {
  [VPWin32]::mouse_event(0x0800,0,0,-120,[UIntPtr]::Zero)  # 滚轮下
  Start-Sleep -Milliseconds 600
  Shot ("{0:D2}_下滚{1}" -f $i, $i)
  Write-Host ("  下滚 #{0} 已截图" -f $i)
}

Write-Host "=== 反向向上滚 3 次 ===" -ForegroundColor Cyan
for ($i=1; $i -le 3; $i++) {
  [VPWin32]::mouse_event(0x0800,0,0,120,[UIntPtr]::Zero)   # 滚轮上
  Start-Sleep -Milliseconds 600
  Shot ("{0:D2}_上滚{1}" -f (5+$i), $i)
  Write-Host ("  上滚 #{0} 已截图" -f $i)
}

Write-Host "=== 连续快速下滚 10 次（测惯性/不卡死）===" -ForegroundColor Cyan
for ($i=1; $i -le 10; $i++) {
  [VPWin32]::mouse_event(0x0800,0,0,-120,[UIntPtr]::Zero)
  Start-Sleep -Milliseconds 80
}
Start-Sleep -Milliseconds 1200
Shot "09_连续滚后"

Write-Host "完成。截图在：$out" -ForegroundColor Green
Write-Host "请按【验证清单.md】逐项对照，或把截图发给我。"
