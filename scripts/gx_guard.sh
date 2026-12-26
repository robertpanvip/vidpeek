#!/usr/bin/env bash
# GX 真源纪律守卫（评审建议的 CI 检查项）。
#
# 1. 源码纯净：cmd/vidpeek 与 sniffer 只允许 .gx 真源 + *_test.go 测试，
#    禁止手写业务 .go 溜回来（gox dist 的产物只存在于 gxdist/）。
# 2. 真源覆盖：这两个目录必须存在 .gx 文件（防止目录被整体误删/改名后守卫空转）。
# 3. 转译一致性：gox dist 重新生成并与本次 dist 输出对比（由 CI 在 test.sh 之前
#    调用本脚本 --mirror 实现；本地默认只跑 1、2，不要求安装 gox）。
set -euo pipefail
cd "$(dirname "$0")/.."

fail=0

echo "[guard 1] 源码纯净：cmd/vidpeek 与 sniffer 禁止非测试 .go"
violators=$(find cmd/vidpeek sniffer -name '*.go' ! -name '*_test.go' 2>/dev/null || true)
if [ -n "$violators" ]; then
  echo "  违规文件（业务逻辑必须写在 .gx 真源，.go 由 gox dist 生成）："
  echo "$violators" | sed 's/^/    /'
  fail=1
else
  echo "  OK：无手写业务 .go"
fi

echo "[guard 2] .gx 真源存在性"
if ! ls cmd/vidpeek/*.gx >/dev/null 2>&1; then
  echo "  违规：cmd/vidpeek 下没有任何 .gx 真源"
  fail=1
fi
if ! ls sniffer/*.gx >/dev/null 2>&1; then
  echo "  违规：sniffer 下没有任何 .gx 真源"
  fail=1
fi
[ "$fail" -eq 0 ] && echo "  OK：.gx 真源齐备"

# 3) 转译一致性（--mirror 时执行）：把 cmd/ 与 sniffer/ 的生成 .go 与当前 .gx
#    重新转译的产物对比，防止「改了 .gx 忘了重新 dist」导致的过期镜像。
#    只比这两个生成目录（根目录 go.mod / 嵌套 gxdist 自身不参与）。
if [ "${1:-}" = "--mirror" ]; then
  GOX="${GOX_BIN:-/tmp/gox}"
  echo "[guard 3] 转译一致性：gox dist 重生成 → 与 gxdist 对比"
  tmp=$(mktemp -d)
  "$GOX" dist . -out "$tmp" >/dev/null
  diff_opts=(-r -q --exclude='*_test.go' --exclude='*.gx' --exclude='*.py' --exclude='*.syso')
  if diff "${diff_opts[@]}" "$tmp/cmd" gxdist/cmd >/dev/null 2>&1 \
     && diff "${diff_opts[@]}" "$tmp/sniffer" gxdist/sniffer >/dev/null 2>&1 \
     && diff "${diff_opts[@]}" "$tmp/cmd/parseprobe" gxdist/cmd/parseprobe >/dev/null 2>&1; then
    echo "  OK：gxdist 与真源转译一致"
  else
    echo "  违规：gxdist 含过期产物（.gx 已改但未重新 gox dist）——执行 ./test.sh 或 build.sh 后提交"
    diff "${diff_opts[@]}" "$tmp/cmd" gxdist/cmd 2>&1 | head -10 || true
    diff "${diff_opts[@]}" "$tmp/sniffer" gxdist/sniffer 2>&1 | head -10 || true
    fail=1
  fi
  rm -rf "$tmp"
fi

exit $fail
