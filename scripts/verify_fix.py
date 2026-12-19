# -*- coding: utf-8 -*-
"""修复验证：粘贴 omofuna 列表页 → 解析 → 点剧集 1（此前黑屏路径）→ 截帧验证画面。"""
import ctypes, time, subprocess, hashlib
import pyautogui

WIN = 'VidPeek · 网页视频本地影院'
URL = 'https://www.omofuna.com/anime/4d99d345ec44951e827d6ea1.html'
FF = r'C:\Users\Administrator\AppData\Local\Temp\ffmpeg-dl\bin\ffmpeg-9.1-essentials_build\bin\ffmpeg.exe'
EXE = r'E:\AI-workspace\2026-12-15-20-29-37\vidpeek\vidpeek.exe'
SHOTS = r'C:\Users\ADMINI~1\AppData\Local\Temp\vp_fix'
u = ctypes.windll.user32
t0 = time.time()

def log(m): print('[%5.1fs] %s' % (time.time() - t0, m), flush=True)
def shot(name):
    subprocess.run([FF,'-y','-f','gdigrab','-i','desktop','-frames:v','1',
                    SHOTS + '\\' + name], capture_output=True)

import os
os.makedirs(SHOTS, exist_ok=True)
os.system('taskkill /F /IM vidpeek.exe >nul 2>&1')
time.sleep(1)
subprocess.Popen([EXE], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
hwnd = 0
for _ in range(30):
    time.sleep(1); hwnd = u.FindWindowW(None, WIN)
    if hwnd: break
u.ShowWindowAsync(hwnd, 9)
u.SetWindowPos(hwnd, ctypes.c_void_p(-1), 60, 60, 1196, 819, 0x0040)
time.sleep(0.8)
u.keybd_event(0x12, 0, 0, 0); u.SetForegroundWindow(hwnd); u.keybd_event(0x12, 0, 2, 0)
time.sleep(1.2)
pt = ctypes.wintypes.POINT(0,0); u.ClientToScreen(hwnd, ctypes.byref(pt))
ox, oy = pt.x, pt.y

def click(cx, cy):
    pyautogui.moveTo(ox + cx, oy + cy)
    time.sleep(0.3)
    pyautogui.mouseDown(); time.sleep(0.08); pyautogui.mouseUp()

# 1) 输入 URL
click(984, 148)
pyautogui.hotkey('ctrl', 'a'); pyautogui.press('backspace')
pyautogui.write(URL, interval=0.02)
log('URL 已键入')
# 2) 解析
click(866, 196)
log('点击解析')
# 等解析完成：截屏观察候选行出现（轮询 60s）
found = False
for i in range(20):
    time.sleep(3)
    shot('parse_%d.png' % i)
    # 简化判断：解析完成右栏会出现 m3u8 徽章文本，用屏幕变化判断太粗；直接等 12s 后盲点
    if i >= 3:
        found = True
        break
log('等待解析完成，点击片源行（client 984,340）')
click(984, 340)
time.sleep(3)
# 3) 点剧集 1（此前黑屏的路径）
log('点击剧集 1（client 848,407）')
click(848, 407)
hs = []
for i in range(8):
    time.sleep(5)
    shot('play_%d.png' % i)
    h = hashlib.md5(open(SHOTS + '\\play_%d.png' % i, 'rb').read()).hexdigest()[:8]
    hs.append(h); log('截帧 %d md5=%s' % (i, h))
uniq = len(set(hs))
log('截帧唯一 hash 数: %d / %d' % (uniq, len(hs)))
log('画面在动' if uniq > 2 else '画面疑似静止')
