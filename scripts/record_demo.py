# -*- coding: utf-8 -*-
"""录屏演示：裁剪版 VidPeek 的播放进度/seek/暂停/剧集滚动全流程。"""
import subprocess, time, os, ctypes
import pyautogui

VIDPEEK = r'E:\AI-workspace\2026-12-15-20-29-37\vidpeek\vidpeek.exe'
BASE = r'E:\AI-workspace\2026-12-15-20-29-37\vidpeek'
OUT = os.path.join(BASE, 'VidPeek-裁剪版演示录屏.mp4')
FF = r'C:\Users\Administrator\AppData\Local\Temp\ffmpeg-dl\bin\ffmpeg-9.1-essentials_build\bin\ffmpeg.exe'
DEMO30 = BASE + r'\.ffmpeg-build\demo30.mp4'
WIN_TITLE = 'VidPeek · 网页视频本地影院'

SEEK_Y = 762          # 进度条轨道 y
SEEK_X0, SEEK_X1 = 104, 830   # 进度条轨道 x 范围
PAUSE_BTN = (112, 793)        # 播放/暂停按钮
EP_PANEL = (1050, 430)        # 剧集面板中心

u = ctypes.windll.user32

def bring_front():
    hwnd = u.FindWindowW(None, WIN_TITLE)
    if not hwnd:
        return False
    u.ShowWindowAsync(hwnd, 9)
    u.SetWindowPos(hwnd, ctypes.c_void_p(-1), 60, 60, 1196, 819, 0x0040)
    time.sleep(0.6)
    u.keybd_event(0x12, 0, 0, 0)          # 按住 Alt 绕过前台锁
    u.SetForegroundWindow(hwnd)
    u.keybd_event(0x12, 0, 2, 0)
    time.sleep(0.8)
    return True

def launch(env_extra):
    env = os.environ.copy()
    env.update(env_extra)
    return subprocess.Popen([VIDPEEK], env=env,
                            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

def kill():
    os.system('taskkill /F /IM vidpeek.exe >nul 2>&1')

def log(msg, t0):
    print('[%5.1fs] %s' % (time.time() - t0, msg), flush=True)

# ---------- 开始录屏 ----------
t0 = time.time()
os.system('taskkill /F /IM vidpeek.exe >nul 2>&1')
time.sleep(1)
rec = subprocess.Popen(
    [FF, '-y', '-f', 'gdigrab', '-framerate', '20', '-i', 'desktop',
     '-c:v', 'libx264', '-preset', 'ultrafast', '-crf', '28',
     '-pix_fmt', 'yuv420p', OUT],
    stdin=subprocess.PIPE, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
log('录屏开始', t0)
time.sleep(2)

# ---------- 场景1：本地样片播放 ----------
launch({'GX_DEMO_VIDEO': DEMO30})
time.sleep(5)
bring_front()
log('场景1：播放中（进度条推进）', t0)
time.sleep(9)                       # 0:06 -> 播放到 ~0:10

# 点击进度条中部 → seek 到 ~50%
pyautogui.click((SEEK_X0 + SEEK_X1) // 2, SEEK_Y)
log('点击进度条中部 seek', t0)
time.sleep(4)                       # seek 后继续播

# 暂停
pyautogui.click(*PAUSE_BTN)
log('暂停', t0)
time.sleep(3.5)                     # 暂停期间画面/时间冻结

# 恢复播放
pyautogui.click(*PAUSE_BTN)
log('恢复播放', t0)
time.sleep(8)

# ---------- 场景2：131集剧集列表 ----------
kill()
time.sleep(1.5)
launch({'GX_RECORD_DEMO': '1',
        'GX_RECORD_EP1': DEMO30,
        'GX_RECORD_EP50': DEMO30})
time.sleep(5)
bring_front()
log('场景2：131集列表（EP1 自动起播）', t0)
time.sleep(6)

# 滚动剧集列表
pyautogui.moveTo(*EP_PANEL)
for i in range(4):
    pyautogui.scroll(-4)
    time.sleep(0.8)
log('向下滚动剧集列表', t0)
time.sleep(2)
for i in range(3):
    pyautogui.scroll(4)
    time.sleep(0.8)
log('向上滚回', t0)
time.sleep(2)

# 点击某集起播
pyautogui.click(*EP_PANEL)
log('点击集数切换播放', t0)
time.sleep(12)                      # 新集起播、进度推进

# ---------- 结束 ----------
kill()
time.sleep(1)
try:
    rec.stdin.write(b'q')
    rec.stdin.flush()
    rec.wait(timeout=20)
except Exception:
    rec.kill()
    rec.wait(timeout=10)
log('录屏结束', t0)
print('FILE:', OUT)
print('SIZE_MB:', round(os.path.getsize(OUT) / 1048576, 1), flush=True)
