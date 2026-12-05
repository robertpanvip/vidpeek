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

# 3) 编译桌面可执行文件
go build -o vidpeek .

echo "构建完成：./vidpeek"
echo "运行：./vidpeek  |  离屏截图：./vidpeek -offscreen -out ."
