#!/usr/bin/env bash
# VidPeek 测试脚本。源码树保持纯净（只有 .gx 真源 + 手写 .go），转译产物由
# gox dist 镜像到 gxdist/。测试需要在镜像里跑——那里才有转译出的符号
# （cookieMsg / parsing / state 等），源码树直接 go test 会因缺符号失败。
#
# 流程：gox dist 生成镜像 → 把测试专属资源补进镜像 → 在镜像里 go test ./...。
set -euo pipefail
cd "$(dirname "$0")"

export GOTOOLCHAIN=auto
export GOSUMDB=sum.golang.org
export GOWORK=off
export CGO_ENABLED=1
export GOFLAGS="${GOFLAGS:--mod=mod}"
# 测试进程无 UI runtime：禁用 widgets 光标闪烁 ticker（GX_TEST_NO_BLINK，
# gox-core widgets.init 读取）。否则 ticker 每 530ms 在自己的 goroutine 内联写
# blinkOn 并驱动 effect 图，与测试主 goroutine 的信号操作并发——-race 报数据
# 竞争、非 race 下偶发 fatal error: concurrent map writes。
export GX_TEST_NO_BLINK=1

SRC=cmd/vidpeek
GXDIST=gxdist

# 1) gox 编译器（与 build.sh 一致：可外部注入，否则从相邻仓重建）。
if [ -n "${GOX_BIN:-}" ]; then
  GOX="$GOX_BIN"
else
  (cd ../gox-core && go build -o /tmp/gox ./cmd/gox)
  GOX=/tmp/gox
fi

# 2) 生成镜像（dist 会先清空 out，保证测试的是最新转译产物）。
"$GOX" dist . -out "$GXDIST"

# 3) 补测试专属资源。gox dist 只镜像 .go（非 _test.go），这些文件测试要用：
#    - *_test.go      测试本体（源码树维护，不进 dist 镜像）
#    - *.gx           源码级断言测试 gxSources() 读真源
#    - ai_upscale.py  TestFindPythonAndScript 断言同目录存在
#    - app.syso       图标资源（测试不涉及，但保持镜像与 build.sh 一致）
cp "$SRC"/{*_test.go,*.gx,ai_upscale.py,app.syso} "$GXDIST/cmd/vidpeek/"
# sniffer 里也可能有 .gx 真源（如 title.gx），其 _test.go 同样要补进镜像，
# 否则镜像里 pub 导出的转译符号（FetchTitle 等）对测试不可见。
cp sniffer/*_test.go "$GXDIST/sniffer/"

# 4) 在镜像里跑全量测试。
cd "$GXDIST"
go test ./...
