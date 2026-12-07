#!/usr/bin/env bash
# VidPeek 构建脚本。依赖相邻仓 ../../gox-core 与 ../../gox-backend。
set -euo pipefail
cd "$(dirname "$0")"

export GOTOOLCHAIN=auto
export GOSUMDB=sum.golang.org
export GOWORK=off

# 1) 构建 gox 编译器（GX → Go）
if [ ! -x "${GOX_BIN:-/tmp/gox}" ]; then
  (cd ../gox-core && go build -o /tmp/gox ./cmd/gox)
fi
GOX="${GOX_BIN:-/tmp/gox}"

# 2) 转译 GX 源码（main.gx → main.go）
"$GOX" build main.gx -o main.go

# 3) 编译桌面可执行文件。
#    -s -w 去掉 DWARF 调试段与符号表：Rust 静态库（LTO fat）会把 .debug_* 带进
#    最终 ELF，导致二进制 35MB→26MB；冷启动首次从磁盘加载代码页的开销随之下降。
#    注意：不用 UPX 压缩——实测虽能把 26MB→9.5MB、冷启动再降约 10%，但运行时
#    解压让热启动从 ~290ms 恶化到 ~880ms（3×），日常重复打开更吃亏，故舍弃。
# exe 图标资源：rsrc 生成 COFF 对象（.syso），go build 自动链接进 exe
# （任务栏/资源管理器/Alt-Tab 显示）。windres 在本机预处理器失效，用 rsrc。
if [ ! -f app.syso ]; then
  go run github.com/akavel/rsrc@v0.10.2 -ico vidpeek.ico -o app.syso
fi

# 输出名按目标平台带 .exe（Windows 产物名固定 vidpeek.exe，PE 补丁与打包依赖此名）
if [ "$(go env GOOS 2>/dev/null || echo windows)" = "windows" ]; then
  OUT=vidpeek.exe
else
  OUT=vidpeek
fi
go build -ldflags="-s -w -H=windowsgui" -o "$OUT" .

# Windows GUI 子系统：cgo 走外部链接，Go 链接器对 PE 只在内链时设置 Subsystem
# （pe.go），hostlink 不给 gcc 传 --subsystem，-extldflags=-mwindows 也会被忽略
# ——双击仍会带出 cmd 黑框。这里后处理把 PE Optional Header 的 Subsystem
# 字段 2(CONSOLE)→3(WINDOWS_GUI)，offset = pe(0x3c) + 4 + 20(COFF) + 68。
python - "$OUT" <<'PY'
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

echo "构建完成：./vidpeek ($(du -h vidpeek | cut -f1))"
echo "运行：./vidpeek  |  离屏截图：./vidpeek -offscreen -out ."
