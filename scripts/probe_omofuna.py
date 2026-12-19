# -*- coding: utf-8 -*-
"""复现用户报告：omofuna 列表页地址播放没画面。
流程：键入 URL → 解析 → 点击片源行 → 盒模型 dump 观察 video state + gdigrab 截帧。"""
import subprocess, time, os, ctypes, sys
import pyautogui

BASE = r'E:\AI-workspace\2026-12-15-20-29-37\vidpeek'
EXE = os.path.join(BASE, 'vidpeek.exe')
WIN = 'VidPeek · 网页视频本地影院'
URL = 'https://www.omofuna.com/anime/4d99d345ec44951e827d6ea1.html'
FF = r'C:\Users\Administrator\AppData\Local\Temp\ffmpeg-dl\bin\ffmpeg-9.1-essentials_build\bin\ffmpeg.exe'
LOG = r'C:\Users\ADMINI~1\AppData\Local\Temp\vp_probe.log'
SHOTS = r'C:\Users\ADMINI~1\AppData\Local\Temp\vp_shots'

u = ctypes.windll.user32
t0 = time.time()

def log(m):
    print('[%5.1fs] %s' % (time.time() - t0, m), flush=True)

def client_origin(hwnd):
    rect = ctypes.wintypes.RECT()
    u.GetClientRect(hwnd, ctypes.byref(rect))
    pt = ctypes.wintypes.POINT(0, 0)
    u.ClientToScreen(hwnd, ctypes.byref(pt))
    return pt.x, pt.y, rect.right, rect.bottom

os.makedirs(SHOTS, exist_ok=True)
os.system('taskkill /F /IM vidpeek.exe >nul 2>&1')
time.sleep(1)

env = os.environ.copy()
env['GX_DUMP_BOXES'] = '1'
logfile = open(LOG, 'w', encoding='utf-8', errors='replace')
proc = subprocess.Popen([EXE], env=env, stdout=logfile, stderr=subprocess.STDOUT)
log('应用已启动')

hwnd = 0
for _ in range(30):
    time.sleep(1)
    hwnd = u.FindWindowW(None, WIN)
    if hwnd:
        break
if not hwnd:
    log('ERROR: 未找到窗口'); sys.exit(1)
u.ShowWindowAsync(hwnd, 9)
u.SetWindowPos(hwnd, ctypes.c_void_p(-1), 60, 60, 1196, 819, 0x0040)
time.sleep(0.8)
u.keybd_event(0x12, 0, 0, 0); u.SetForegroundWindow(hwnd); u.keybd_event(0x12, 0, 2, 0)
time.sleep(1.2)

ox, oy, cw, ch = client_origin(hwnd)
log('客户区原点 screen=(%d,%d) size=%dx%d' % (ox, oy, cw, ch))

# dump: parsebtn client=(820,178.6)；输入框中心 client y≈148
input_x, input_y = ox + 984, oy + 148
parse_x, parse_y = ox + 866, oy + 179
pyautogui.click(input_x, input_y)
time.sleep(0.6)
pyautogui.hotkey('ctrl', 'a')
pyautogui.press('backspace')
pyautogui.write(URL, interval=0.02)
log('已键入 URL')
time.sleep(0.8)
pyautogui.click(parse_x, parse_y)
log('点击解析')

# 轮询 dump 日志等 sourcerow 出现（dump 仅前 ~24s 有输出，之后靠截帧+再次点击判断）
src_row_y = None
deadline = time.time() + 75
while time.time() < deadline:
    time.sleep(3)
    try:
        txt = open(LOG, encoding='utf-8', errors='replace').read()
    except Exception:
        continue
    for line in txt.splitlines():
        if 'testid=sourcerow' in line and src_row_y is None:
            for p in line.split():
                if p.startswith('y='):
                    src_row_y = float(p[2:])
                    break
            break
    if src_row_y is not None:
        break
log('sourcerow y=%s' % src_row_y)

if src_row_y is None:
    # dump 已停：截屏看状态，再盲点片源行首行（解析面板第三块区域 y≈300）
    log('dump 未捕获 sourcerow，截屏确认')
    subprocess.run([FF, '-y', '-f', 'gdigrab', '-i', 'desktop', '-frames:v', '1',
                    os.path.join(SHOTS, 'after_parse.png')], capture_output=True)
    src_row_y = 300  # 盲选：可用视频卡片下方首行

# 点击片源行中心起播
pyautogui.click(ox + 984, oy + int(src_row_y + 20))
log('点击片源行起播 (client y=%d)' % int(src_row_y + 20))

# 截帧观察：每 4 秒一张，共 6 张，比较内容变化
import hashlib
hashes = []
for i in range(6):
    time.sleep(4)
    png = os.path.join(SHOTS, 'shot_%d.png' % i)
    subprocess.run([FF, '-y', '-f', 'gdigrab', '-i', 'desktop', '-frames:v', '1', png],
                   capture_output=True)
    h = hashlib.md5(open(png, 'rb').read()).hexdigest()[:10]
    hashes.append(h)
    log('截帧 %d md5=%s' % (i, h))

# 读 dump 的 video node 状态
txt = open(LOG, encoding='utf-8', errors='replace').read()
lines = [l for l in txt.splitlines() if 'video node' in l]
log('--- video node 状态（最后 5 条）---')
for l in lines[-5:]:
    log('  ' + l.strip())
rows = [l.strip() for l in txt.splitlines() if 'sourcerow' in l]
log('--- sourcerow 盒（前 3 条）---')
for l in rows[:3]:
    log('  ' + l)
log('截图目录: %s' % SHOTS)
log('截帧 hash: %s' % hashes)
