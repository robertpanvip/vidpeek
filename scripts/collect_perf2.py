# -*- coding: utf-8 -*-
"""带泵频诊断的采集：GX_INSPECT + GX_PERF_DUMP + GX_POLL_DEBUG。"""
import ctypes, time, subprocess, os
import pyautogui

WIN = 'VidPeek · 网页视频本地影院'
URL = 'https://www.omofuna.com/anime/4d99d345ec44951e827d6ea1.html'
EXE = r'E:\AI-workspace\2026-12-15-20-29-37\vidpeek\vidpeek.exe'
LOG = r'C:\Users\ADMINI~1\AppData\Local\Temp\vp_perf\app2.log'
u = ctypes.windll.user32
t0 = time.time()
def log(m): print('[%5.1fs] %s' % (time.time()-t0, m), flush=True)

os.makedirs(os.path.dirname(LOG), exist_ok=True)
os.system('taskkill /F /IM vidpeek.exe >nul 2>&1'); time.sleep(1)
env = dict(os.environ, GX_INSPECT='1', GX_PERF_DUMP='1', GX_POLL_DEBUG='1')
f = open(LOG, 'w', encoding='utf-8')
subprocess.Popen([EXE], stdout=f, stderr=subprocess.STDOUT, env=env)
hwnd = 0
for _ in range(30):
    time.sleep(1); hwnd = u.FindWindowW(None, WIN)
    if hwnd: break
u.ShowWindowAsync(hwnd, 9)
u.SetWindowPos(hwnd, ctypes.c_void_p(-1), 60, 60, 1196, 819, 0x0040)
time.sleep(0.8)
u.keybd_event(0x12,0,0,0); u.SetForegroundWindow(hwnd); u.keybd_event(0x12,0,2,0)
time.sleep(1.2)
pt = ctypes.wintypes.POINT(0,0); u.ClientToScreen(hwnd, ctypes.byref(pt))
ox, oy = pt.x, pt.y
def click(cx, cy):
    pyautogui.moveTo(ox+cx, oy+cy); time.sleep(0.3)
    pyautogui.mouseDown(); time.sleep(0.08); pyautogui.mouseUp()

click(984, 148)
pyautogui.hotkey('ctrl','a'); pyautogui.press('backspace')
pyautogui.write(URL, interval=0.02)
log('URL 键入')
click(866, 196); log('解析'); time.sleep(12)
click(984, 340); log('片源行'); time.sleep(10)
click(848, 407); log('剧集1'); time.sleep(30)
log('采集结束'); f.close()
