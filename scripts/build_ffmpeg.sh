#!/usr/bin/env bash
# 构建「裁剪版 ffmpeg」——只保留 vidpeek 播放所需能力，产物约 5-8MB（完整版 80-103MB）。
#
# 为什么需要：vidpeek 的 Rust 解码后端把音频/视频交给外部 ffmpeg 进程解码成 RGBA。
# 与其让用户自己装 ffmpeg（Windows 上经常找不到），不如随包带一个裁剪版，
# 程序优先在可执行文件同目录找到它（见 gox-backend util.rs::resolve_ffmpeg_bin）。
#
# 用法：
#   ./scripts/build_ffmpeg.sh linux          # 本机编译 Linux x86_64 版
#   ./scripts/build_ffmpeg.sh windows        # 需 x86_64-w64-mingw32-gcc（mingw-w64）
#   FFMPEG_SRC=/path/to/ffmpeg ./scripts/build_ffmpeg.sh linux   # 用已有源码树
#
# 产物：bundled/ffmpeg/<target>/ffmpeg[.exe]
set -euo pipefail
cd "$(dirname "$0")/.."
ROOT="$PWD"

TARGET="${1:-linux}"
case "$TARGET" in
  linux|windows) ;;
  *) echo "用法: $0 {linux|windows}"; exit 1 ;;
esac

FFMPEG_VERSION="${FFMPEG_VERSION:-n7.1}"
SRC_DIR="${FFMPEG_SRC:-$ROOT/.ffmpeg-build/src-$FFMPEG_VERSION}"
OUT_DIR="$ROOT/bundled/ffmpeg/$TARGET"
BUILD_DIR="$ROOT/.ffmpeg-build/build-$TARGET"
mkdir -p "$OUT_DIR" "$BUILD_DIR"

echo "== 目标: $TARGET | FFmpeg: $FFMPEG_VERSION =="

# 1) 获取源码（可复用已有树，避免重复下载）
if [ ! -f "$SRC_DIR/configure" ]; then
  echo "== 下载 FFmpeg $FFMPEG_VERSION 源码 =="
  mkdir -p "$(dirname "$SRC_DIR")"
  if command -v git >/dev/null 2>&1; then
    git clone --depth 1 --branch "$FFMPEG_VERSION" \
      https://git.ffmpeg.org/ffmpeg.git "$SRC_DIR"
  else
    TAR="$SRC_DIR.tar.xz"
    curl -fL "https://ffmpeg.org/releases/ffmpeg-$FFMPEG_VERSION.tar.xz" -o "$TAR"
    mkdir -p "$SRC_DIR"
    tar -xJf "$TAR" --strip-components=1 -C "$SRC_DIR"
  fi
fi

# 2) 平台相关的编译器 / 标志
EXTRA_CFG=()
if [ "$TARGET" = "windows" ]; then
  CC="${CC:-x86_64-w64-mingw32-gcc}"
  if ! command -v "$CC" >/dev/null 2>&1; then
    echo "缺少 mingw-w64 交叉编译器：$CC" >&2
    echo "Ubuntu 安装: sudo apt-get install mingw-w64" >&2
    exit 1
  fi
  EXTRA_CFG+=(--target-os=mingw32 --arch=x86_64 --cross-prefix=x86_64-w64-mingw32-)
  # mingw 默认无 openssl，但 Windows 自带 SChannel——用它支持 https/tls，零额外库。
  # （本地代理回退到 https 直链时 ffmpeg 需要直连 https，不能没有 tls。）
  EXTRA_CFG+=(--enable-schannel)
  # 完全静态链接：必须显式 -static，否则 MinGW 的 libwinpthread-1.dll 走动态
  # 依赖——用户机器（及 Wine 实测）没有该 DLL 时 ffmpeg.exe 直接起不来，
  # 表现为播放黑屏 + 看门狗「播放失败」（v0.3.1 打包缺陷，Wine 实测抓到）。
  EXTRA_CFG+=(--extra-ldflags="-static")
  PROTOCOLS="file,pipe,data,http,https,tcp,tls,crypto,concat"
  BIN="ffmpeg.exe"
else
  CC="${CC:-gcc}"
  # Linux 主机有 openssl dev，保留 https/tls/crypto（HLS AES-128 需 crypto）。
  EXTRA_CFG+=(--enable-openssl)
  PROTOCOLS="file,pipe,data,http,https,tcp,tls,crypto,concat"
  BIN="ffmpeg"
fi

# 汇编器缺失时禁用 x86asm（性能略降、体积略增，但能编过）。
# 有 nasm 就启用，解码性能更好。
if command -v nasm >/dev/null 2>&1; then
  echo "检测到 nasm：启用汇编优化"
else
  echo "未检测到 nasm：--disable-x86asm（功能不受影响）"
  EXTRA_CFG+=(--disable-x86asm)
fi

# 3) 裁剪配置：--disable-everything + 精确白名单。
#    只保留 vidpeek 播放链路真正用到的：
#      - 解码器: H.264 / HEVC / AAC / MP3 / VP9（覆盖常见片源与 audio）
#      - 解封装: mp4/mov、mpeg-ts、flv、matroska(webm)、hls(m3u8)
#      - parser : h264/hevc/aac
#      - 协议  : file / http / https / tcp / tls / crypto / data / pipe / concat
#                （Linux 用 openssl，Windows 用系统 SChannel，都不增大体积）
#      - bitstream filter: h264_mp4toannexb / hevc_mp4toannexb / aac_adtstoasc
#      - 输出  : rawvideo(rgba) + s16le(PCM 音频) + null muxer；scale / format / aresample 滤镜
#      - pcm_s16le muxer 是 Windows 声音链路的硬依赖：audio.rs 走 `-f s16le pipe:1`
#        把解码出的 PCM 交给 waveOut；缺了它 ffmpeg 直接报 "Unknown format"，
#        画面/进度条正常但彻底无声。务必与 encoder=pcm_s16le 同时启用。
#    不做视频转码编码（仅启用 rawvideo/pcm 用于输出管道），不生成 ffplay/ffprobe。
CFG=(
  --prefix="$BUILD_DIR/install"
  --cc="$CC"
  --enable-static
  --disable-shared
  --disable-programs
  --enable-ffmpeg
  --disable-ffplay
  --disable-ffprobe
  --disable-doc
  --disable-debug
  --disable-autodetect
  --disable-everything
  --enable-small
  --extra-cflags="-Os"
  --enable-network
  --enable-avfilter
  --enable-swscale
  --enable-swresample
  --enable-decoder=h264,hevc,aac,mp3,flac,vp9,vorbis,opus,ac3,eac3
  --enable-parser=h264,hevc,aac,mpegaudio,vp9
  --enable-demuxer=mov,mp4,m4a,mpegts,flv,matroska,webm,hls,concat,image2,mp3,aac,flac,ogg,wav
  --enable-protocol="$PROTOCOLS"
  --enable-bsf=h264_mp4toannexb,hevc_mp4toannexb,aac_adtstoasc,extract_extradata
  # volume/atempo 供音量与倍速播放（audio.rs 走 -af volume=X / -af atempo=X）；
  # 缺它们时设音量/倍速会让 ffmpeg 报 "No such filter" 导致音频链路中断。
  --enable-filter=scale,format,aresample,anull,null,volume,atempo
  # mp4/mov muxer 供 HLS/DASH 边下边合并(-c copy ...dest.mp4)用；
  # rawvideo/null 供播放解码(输出 RGBA 管道)用；
  # pcm_s16le 供 Windows waveOut 声音链路(-f s16le pipe:1)用，缺它则无声。
  # 注意：configure 认组件名 pcm_s16le（不是运行时格式名 s16le），写 s16le 会被忽略。
  --enable-muxer=null,rawvideo,mp4,mov,pcm_s16le
  --enable-encoder=rawvideo,pcm_s16le
  "${EXTRA_CFG[@]}"
)

echo "== configure =="
cd "$BUILD_DIR"
# 若同目录曾以其它目标/配置编过，先清掉旧产物，避免 config 残留导致串味。
if [ -f config.h ] || [ -f ffbuild/config.mak ]; then
  make distclean >/dev/null 2>&1 || true
fi
"$SRC_DIR/configure" "${CFG[@]}"

echo "== make =="
make -j"${JOBS:-$(nproc)}"

echo "== 安装与裁剪产物 =="
make install
# 安装目录里 Windows 产物带 .exe、Unix 不带，用 $BIN 统一。
# 若 install/bin 没生成（个别 configure 组合），回退到 build 目录根的产物。
if [ -f "$BUILD_DIR/install/bin/$BIN" ]; then
  cp -f "$BUILD_DIR/install/bin/$BIN" "$OUT_DIR/$BIN"
elif [ -f "$BUILD_DIR/$BIN" ]; then
  cp -f "$BUILD_DIR/$BIN" "$OUT_DIR/$BIN"
else
  echo "找不到 ffmpeg 产物（install/bin/$BIN 与 build/$BIN 均不存在）" >&2
  exit 1
fi

# 4) strip 进一步瘦身（静态 musl/mingw 产物尤其有效）
STRIP="${STRIP:-}"
if [ -z "$STRIP" ]; then
  if [ "$TARGET" = "windows" ]; then STRIP=x86_64-w64-mingw32-strip; else STRIP=strip; fi
fi
if command -v "$STRIP" >/dev/null 2>&1; then
  "$STRIP" --strip-unneeded "$OUT_DIR/$BIN" 2>/dev/null || true
fi

echo "== 完成 =="
ls -lh "$OUT_DIR/$BIN"
echo "产物: $OUT_DIR/$BIN"
echo "体积: $(du -h "$OUT_DIR/$BIN" | cut -f1)（完整版通常 80MB+，裁剪目标 <10MB）"
