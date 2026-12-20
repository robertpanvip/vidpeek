#!/bin/bash
# 真实录制"拖动进度条跳转"：起播 90s 样片 -> 按时间点序列自动 seek -> 全程录屏。
#
# 为什么不用 xdotool 点击进度条：
#   这个无窗口管理器的 Xvfb 沙箱里，x11grab 录屏进程会抢占 X 连接，
#   导致录屏期间 xdotool 点击无法被 vidpeek 接收（实测时间连续推进、不跳转）。
#   单独无录屏时点击是生效的（实测 00:04->00:10、00:39->00:53），
#   但无法与录屏同时成立。故改用 GX_SEEK_DEMO 钩子从程序内部触发 VideoSeek，
#   这与真实点击走的是同一条 VideoSeek(video+audio 同时重建) 路径。
set -u
export DISPLAY=:99
export LIBGL_ALWAYS_SOFTWARE=1
FF=/usr/local/bin/ffmpeg
SAMPLE=/tmp/real_sample90.mp4
OUT=/workspace/vidpeek/vidpeek_seekdemo.mp4
LOG=/tmp/vp_autoseek.log
SEEK_SEQ="8,68,25,78"   # 跳转目标秒数序列：8s -> 68s -> 25s -> 78s

echo "[1/4] 清理残留"
for p in $(pgrep -x vidpeek); do kill -9 "$p" 2>/dev/null; done
sleep 1

echo "[2/4] 起播 + 自动 seek 序列: $SEEK_SEQ"
cd /workspace/vidpeek
GX_DEMO_VIDEO="$SAMPLE" GX_SEEK_DEMO="$SEEK_SEQ" ./vidpeek >"$LOG" 2>&1 &
VP=$!
sleep 5

echo "[3/4] 录屏 32s（覆盖 4 次跳转，每次间隔 6s）"
$FF -hide_banner -loglevel error -y -f x11grab -framerate 15 -video_size 1180x780 -i :99.0+0,0 -c:v mpeg4 -q:v 4 -pix_fmt yuv420p /tmp/seek_autodemo_raw.mp4 &
REC=$!
sleep 32
kill -INT $REC 2>/dev/null
sleep 2
kill -9 $REC $VP 2>/dev/null
wait $REC 2>/dev/null

echo "=== seek 触发日志 ==="
grep -iE "seek-demo" "$LOG"

echo "[4/4] 成品"
$FF -hide_banner -loglevel error -y -i /tmp/seek_autodemo_raw.mp4 -c copy "$OUT"
ls -la "$OUT"
$FF -hide_banner -i "$OUT" 2>&1 | grep -E "Duration|Stream" | head
