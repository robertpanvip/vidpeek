# -*- coding: utf-8 -*-
"""无录屏负载的卡顿复现+归因：
1) 自动播放到剧集 1（此前黑屏路径）
2) 采样 15s：vidpeek/ffmpeg/python 进程 CPU
3) 8fps 截取舞台区域小窗（负载极小），逐秒判画面是否冻结
"""
import ctypes, time, subprocess, os, hashlib
import pyautogui

WIN = 'VidPeek · 网页视频本地影院'
URL = 'https://www.omofuna.com/anime/4d99d345ec44951e827d6ea1.html'
FF = r'C:\Users\Administrator\AppData\Local\Temp\ffmpeg-dl\bin\ffmpeg-9.1-essentials_build\bin\ffmpeg.exe'
EXE = r'E:\AI-workspace\2026-12-15-20-29-37\vidpeek\vidpeek.exe'
OUT = r'C:\Users\ADMINI~1\AppData\Local\Temp\vp_stutter'
u = ctypes.windll.user32
t0 = time.time()
def log(m): print('[%5.1fs] %s' % (time.time()-t0, m), flush=True)

os.makedirs(OUT, exist_ok=True)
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
log('URL 键入完成')
click(866, 196); log('点击解析'); time.sleep(12)
click(984, 340); log('点片源行'); time.sleep(10)
click(848, 407); log('点剧集1'); time.sleep(12)  # 等起播+暖缓冲

# ---- 阶段A：进程 CPU 采样 15s（不截屏，零额外负载） ----
ps = ("Get-Counter '\\Process(*)\\% Processor Time' -SampleInterval 1 -MaxSamples 15 | "
      "ForEach-Object { $_.CounterSamples | Where-Object {$_.InstanceName -match 'vidpeek|ffmpeg|python'} | "
      "ForEach-Object { '{0} {1:N0}' -f $_.InstanceName, $_.CookedValue } }")
log('开始 CPU 采样 15s')
r = subprocess.run(['powershell','-NoProfile','-Command',ps], capture_output=True, text=True, timeout=60)
log('CPU 采样结果（行=进程 每秒%单核）：')
for line in r.stdout.strip().splitlines():
    print('   ', line)

# ---- 阶段B：8fps 截取舞台小区域 12s，逐秒判冻结 ----
# 舞台视频区（client 中心偏左）：取 (150,300) 起 500x160 的画面内容区
cap = subprocess.Popen(
    [FF,'-y','-f','gdigrab','-framerate','8',
     '-offset_x',str(ox+150),'-offset_y',str(oy+300),'-video_size','500x160',
     '-i','desktop','-c:v','libx264','-preset','ultrafast','-crf','28','-pix_fmt','yuv420p',
     OUT+'\\stage.mp4'],
    stdin=subprocess.PIPE, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
time.sleep(12)
cap.stdin.write(b'q'); cap.stdin.flush(); cap.wait(timeout=30)
log('舞台区截取完成，分析冻结比')
r2 = subprocess.run([FF,'-i',OUT+'\\stage.mp4','-vf','freezedetect=n=0.003:d=0.7','-an','-f','null','-'],
                    capture_output=True, text=True, timeout=120)
fr = [l for l in r2.stderr.splitlines() if 'freeze_' in l]
if fr:
    for l in fr: print('   ', l.split('lavfi.')[-1])
else:
    log('12s 内无 >=0.7s 冻结段')
