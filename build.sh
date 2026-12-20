#!/usr/bin/env bash
# VidPeek 构建脚本。依赖相邻仓 ../gox-core 与 ../gox-backend。
# 标准布局：主程序源码在 cmd/vidpeek/，go.mod 在仓库根；所有可分发产物统一输出到 dist/。
set -euo pipefail
cd "$(dirname "$0")"

export GOTOOLCHAIN=auto
export GOSUMDB=sum.golang.org
export GOWORK=off
# cgo 必须开启：Rust 后端（libgxbackend_rust.a）与 winmm/waveOut 音频经 cgo 链接。
# 默认 shell 里 CGO_ENABLED 可能为 0（会导致 "C source files not allowed: bridge.c"）。
export CGO_ENABLED=1
# go.mod 只列直接依赖，间接依赖由 -mod=mod 在构建时自动补齐（不改写仓库 go.mod 的
# 语义：CI/用户环境里缺 indirect require 时 go build 默认 readonly 会报 "updates needed"）。
export GOFLAGS="${GOFLAGS:--mod=mod}"

SRC=cmd/vidpeek
DIST=dist
mkdir -p "$DIST"

# 1) 构建 gox 编译器（GX → Go）。每次重建，确保用上 gox-core 的最新跨文件修复。
#    可用 GOX_BIN 外部注入已编好的编译器（CI 里可复用缓存）。
if [ -n "${GOX_BIN:-}" ]; then
  GOX="$GOX_BIN"
else
  (cd ../gox-core && go build -o /tmp/gox ./cmd/gox)
  GOX=/tmp/gox
fi

# 2) 转译 GX 源码：多个同包 .gx（-root 项目模式，产物按项目结构写到各 .gx 旁）。
#    sig 跨文件共享 / const 改名由 gox-core 的契约快照支持（crossfile_sig_test.go）。
#    app.gx 是入口；proj.Build 会按依赖顺序编译全部 .gx（state/actions/widgets/stage/app）。
"$GOX" build "$SRC/app.gx" -root "$SRC"

# 3) 编译桌面可执行文件。
#    -s -w 去掉 DWARF 调试段与符号表：Rust 静态库（LTO fat）会把 .debug_* 带进
#    最终 ELF，导致二进制 35MB→26MB；冷启动首次从磁盘加载代码页的开销随之下降。
#    注意：不用 UPX 压缩——实测虽能把 26MB→9.5MB、冷启动再降约 10%，但运行时
#    解压让热启动从 ~290ms 恶化到 ~880ms（3×），日常重复打开更吃亏，故舍弃。
# exe 图标资源：rsrc 生成 COFF 对象（.syso），go build 自动链接【包目录】下的 .syso
# （任务栏/资源管理器/Alt-Tab 显示）。windres 在本机预处理器失效，用 rsrc。
# .syso 必须与 main 包同目录（cmd/vidpeek/），否则图标不会被链接进去。
if [ ! -f "$SRC/app.syso" ]; then
  go run github.com/akavel/rsrc@v0.10.2 -ico "$SRC/vidpeek.ico" -o "$SRC/app.syso"
fi

# 目标平台统一判断（Windows 产物名固定 vidpeek.exe，PE 补丁与打包依赖此名）
GOOS_T="${GOOS:-$(go env GOOS 2>/dev/null || echo windows)}"
if [ "$GOOS_T" = "windows" ]; then
  OUT=vidpeek.exe
  LDFLAGS="-s -w -H=windowsgui"
else
  OUT=vidpeek
  LDFLAGS="-s -w"
fi
# -a 强制重新编译所有依赖包：cgo 链接的 Rust 静态库（libgxbackend_rust.a）内容
# 变化时，Go 构建缓存只按 #cgo LDFLAGS 字符串判断依赖，不感知 .a 文件内容变化，
# 会继续复用旧链接产物——表现为"后端明明修了、exe 却还是老行为"。实测踩坑：滚动
# 修复重编静态库后 build.sh 未加 -a，用户下载的 release 仍是旧逻辑。故此处强制全量。
go build -a -ldflags="$LDFLAGS" -o "$DIST/$OUT" "./$SRC"

# Windows GUI 子系统：cgo 走外部链接，Go 链接器对 PE 只在内链时设置 Subsystem
# （pe.go），hostlink 不给 gcc 传 --subsystem，-extldflags=-mwindows 也会被忽略
# ——双击仍会带出 cmd 黑框。这里后处理把 PE Optional Header 的 Subsystem
# 字段 2(CONSOLE)→3(WINDOWS_GUI)，offset = pe(0x3c) + 4 + 20(COFF) + 68。
if [ "$GOOS_T" = "windows" ]; then
python - "$DIST/$OUT" <<'PY'
import struct, sys
p = sys.argv[1]
d = bytearray(open(p, 'rb').read())
pe = struct.unpack_from('<I', d, 0x3c)[0]
sub = pe + 0x5c
if struct.unpack_from('<H', d, sub)[0] == 2:
    struct.pack_into('<H', d, sub, 3)
    open(p, 'wb').write(d)
    print('PE subsystem -> WINDOWS_GUI')
PY
fi

# 4) 随包携带裁剪版 ffmpeg（可选）到 dist/。
#    Rust 后端按「FFMPEG_PATH → 应用同目录 → PATH」定位 ffmpeg（见 gox-backend
#    util.rs::resolve_ffmpeg_bin）。若 bundled/ffmpeg/<平台>/ 下有裁剪版，复制到 exe
#    同目录（dist/），用户即零配置；没有也不阻塞构建，运行时回退到系统 PATH。
#    注意目录不能叫 vendor/——那会触发 Go 的 vendor 模式导致依赖解析失败。
#    裁剪版用 scripts/build_ffmpeg.sh 生成（约 3.8MB，对比完整版 80MB+）。
if [ "$GOOS_T" = "windows" ]; then
  FFMPEG_BUNDLED="bundled/ffmpeg/windows/ffmpeg.exe"
else
  FFMPEG_BUNDLED="bundled/ffmpeg/linux/ffmpeg"
fi
if [ -f "$FFMPEG_BUNDLED" ]; then
  cp -f "$FFMPEG_BUNDLED" "$DIST/$(basename "$FFMPEG_BUNDLED")"
  echo "已随包携带 ffmpeg：$(basename "$FFMPEG_BUNDLED") ($(du -h "$FFMPEG_BUNDLED" | cut -f1))"
  # ffprobe：Rust probe() 读取时长，进度条/时间显示依赖它。
  FFPROBE_BUNDLED="${FFMPEG_BUNDLED/ffmpeg/ffprobe}"
  if [ -f "$FFPROBE_BUNDLED" ]; then
    cp -f "$FFPROBE_BUNDLED" "$DIST/$(basename "$FFPROBE_BUNDLED")"
    echo "已随包携带 ffprobe：$(basename "$FFPROBE_BUNDLED") ($(du -h "$FFPROBE_BUNDLED" | cut -f1))"
  fi
else
  echo "提示：未找到 $FFMPEG_BUNDLED，运行时将依赖系统 ffmpeg/PATH。"
  echo "      用 bash scripts/build_ffmpeg.sh linux|windows 生成裁剪版后可随包携带。"
fi

echo "构建完成：$DIST/$OUT ($(du -h "$DIST/$OUT" | cut -f1))"
echo "运行：$DIST/$OUT  |  离屏截图：$DIST/$OUT -offscreen -out ."
