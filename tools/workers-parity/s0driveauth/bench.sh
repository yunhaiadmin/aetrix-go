#!/usr/bin/env bash
# premint 100 SA 基准（测试机 muse）：两侧同 SA 集合同假端点，
# max_workers=2、错峰 0。端点无人工延迟（纯本机回环），量的是
# 铸币管线本身的开销差。
set -euo pipefail
cd "$(dirname "$0")"
ROOT=$(cd ../../.. && pwd)
WORK=$(mktemp -d)
trap 'kill ${EP_PID:-} 2>/dev/null || true; rm -rf "$WORK"' EXIT
PY=/data/home/smoke-venv/bin/python
$PY gen_sa.py "$WORK/sa100" 100
export SA_DIR="$WORK/sa100"
export MINT_LOG="$WORK/mints.log"
: > "$MINT_LOG"
PORT=18742
$PY fake_token_endpoint.py $PORT "$MINT_LOG" &
EP_PID=$!
export TOKEN_URL="http://127.0.0.1:$PORT/token"
sleep 0.5
$PY bench_python.py
(cd "$ROOT" && go run ./tools/workers-parity/s0driveauth/godriver bench)
