#!/bin/bash
# 真实地址播放录制：vidpeek 真实画面 + 同源声音，合成一个音画对齐的 mp4。
#
# 重要经验（音画对齐）：
#  1. 沙箱裁剪版 ffmpeg 无 pulse muxer，播放器自身的音频进不了录制；
#     声音用系统 ffmpeg 从同一路样片音轨取，保证同源。
#  2. 不要用 pulse monitor (auto_null.monitor) 单独录声音 —— 它会把开头静音吞掉，
#     导致声音比画面超前约 vidpeek 起播延迟（~1.25s）。这就是"声音比画面快"的来源。
#  3. 正确做法：只录画面，再用样片原音轨 + adelay 按画面时间轴对齐合成。
#     vidpeek 内部 sleep 1200ms 起播，实测画面里样片第0秒出现在成片 t=1.25s，
#     故音轨延迟 1250ms。对齐后实测音画偏移 0.00s。
set -u
export DISPLAY=:99
FF=/usr/local/bin/ffmpeg
SAMPLE=/tmp/real_sample.mp4
OUT=/workspace/vidpeek/vidpeek_realdemo.mp4
AUDIO_DELAY_MS=1250   # 画面中样片第0秒的出现时刻（由模板匹配实测）

echo "[1/4] 清理残留"
for p in $(pgrep -x vidpeek); do kill -9 "$p" 2>/dev/null; done
sleep 1

echo "[2/4] 启动 vidpeek 播放样片 + 单进程录画面"
cd /workspace/vidpeek
export LIBGL_ALWAYS_SOFTWARE=1
GX_DEMO_VIDEO="$SAMPLE" ./vidpeek >/tmp/vp_record.log 2>&1 &
VP=$!
sleep 2
# 只用 x11grab 录画面（15fps 减轻 llvmpipe 压力），不录声音
$FF -hide_banner -loglevel error -y -f x11grab -framerate 15 -video_size 1180x780 -i :99.0+0,0 -c:v mpeg4 -q:v 4 -pix_fmt yuv420p /tmp/vp_v.mp4 &
VR=$!
echo "vidpeek=$VP videoRec=$VR"

echo "[3/4] 30 秒后收尾"
sleep 30
kill -INT $VR 2>/dev/null
sleep 2
kill -9 $VR $VP 2>/dev/null
wait $VR 2>/dev/null

echo "[4/4] 用样片原音轨按画面时间轴对齐合成"
# 音轨延迟到画面中样片第0秒出现的时刻，apad 补尾，-shortest 对齐时长
$FF -hide_banner -loglevel error -y -i /tmp/vp_v.mp4 -i "$SAMPLE" \
  -filter_complex "[1:a]adelay=${AUDIO_DELAY_MS}|${AUDIO_DELAY_MS},apad[a]" \
  -map 0:v -map "[a]" -c:v copy -c:a aac -b:a 128k -shortest "$OUT"
ls -la "$OUT"
$FF -hide_banner -i "$OUT" 2>&1 | grep -E "Duration|Stream" | head
