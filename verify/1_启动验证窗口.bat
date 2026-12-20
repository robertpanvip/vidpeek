@echo off
chcp 65001 >nul
REM ============================================================
REM  VidPeek 滚动验证 - 第1步：启动带 131 集 demo 的真实窗口
REM  不需要解析真实网址、不需要网络。双击本文件即可。
REM  GX_OFFSCREEN=1 只注入 demo 数据，不加 -offscreen 参数，
REM  所以打开的是正常 GUI 窗口（不是离屏渲染）。
REM ============================================================
cd /d "%~dp0.."
set GX_OFFSCREEN=1
set GX_DEMO_EPISODES=131
set GX_INPUT_DEBUG=1
echo 正在启动 VidPeek（131 集 demo，输入诊断已开启）...
start "VidPeek验证" "%~dp0..\vidpeek.exe"
echo.
echo 窗口出来后，运行【2_滚动验证.ps1】自动发滚轮并截图。
echo 或手动用鼠标在右侧剧集区滚动测试。
pause
