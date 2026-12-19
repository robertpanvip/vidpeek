# -*- coding: utf-8 -*-
"""补录：播放按钮正圆 + 全屏往返演示（约 40 秒）。"""
import subprocess, time, os, ctypes
import pyautogui

BASE = r'E:\AI-workspace\2026-12-15-20-29-37\vidpeek'
OUT = os.path.join(BASE, 'VidPeek-按钮与全屏修复演示.mp4')
FF = r'C:\Users\Administrator\AppData\Local\Temp\ffmpeg-dl\bin\ffmpeg-9.1-essentials_build\bin\ffmpeg.exe'
WIN = 'VidPeek · 网页视频本地影院'
u = ctypes.windll.user32

t0 = time.time()
def log(m):
    print('[%5.1fs] %s' % (time.time() - t0, m), flush=True)

def front():
    hwnd = u.FindWindowW(None, WIN)
    u.ShowWindowAsync(hwnd, 9)
    u.SetWindowPos(hwnd, ctypes.c_void_p(-1), 60, 60, 1196, 819, 0x0040)
    time.sleep(0.5)
    u.keybd_event(0x12, 0, 0, 0); u.SetForegroundWindow(hwnd); u.keybd_event(0x12, 0, 2, 0)
    time.sleep(0.8)

rec = subprocess.Popen(
    [FF, '-y', '-f', 'gdigrab', '-framerate', '20', '-i', 'desktop',
     '-c:v', 'libx264', '-preset', 'ultrafast', '-crf', '28',
     '-pix_fmt', 'yuv420p', OUT],
    stdin=subprocess.PIPE, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
log('录屏开始')
time.sleep(2)
front()
time.sleep(9)                       # 窗口态播放：进度推进 + 正圆按钮
pyautogui.click(112, 795)           # 暂停一下让按钮特写明显
log('暂停（按钮特写）')
time.sleep(3)
pyautogui.click(112, 795)           # 恢复
log('恢复播放')
time.sleep(2)
pyautogui.press('f11')
log('进入全屏')
time.sleep(10)                      # 全屏播放：画面铺满
pyautogui.press('f11')
log('退出全屏')
time.sleep(5)
try:
    rec.stdin.write(b'q'); rec.stdin.flush(); rec.wait(timeout=20)
except Exception:
    rec.kill()
log('录屏结束')
os.system('taskkill /F /IM vidpeek.exe >nul 2>&1')
print('SIZE_MB:', round(os.path.getsize(OUT) / 1048576, 1), flush=True)
