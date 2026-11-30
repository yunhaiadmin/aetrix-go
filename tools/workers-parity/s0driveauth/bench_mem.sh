#!/usr/bin/env bash
# premint 内存量测：30 SA、并发 2，/usr/bin/time -v 取峰值 RSS。
set -uo pipefail
cd "$(dirname "$0")"
ROOT=$(cd ../../.. && pwd)
WORK=$(mktemp -d)
trap 'kill ${EP_PID:-} 2>/dev/null || true; rm -rf "$WORK"' EXIT
PY=/data/home/smoke-venv/bin/python
$PY gen_sa.py "$WORK/sa" 30 >/dev/null
export SA_DIR="$WORK/sa"
export MINT_LOG="$WORK/mints.log"
: > "$MINT_LOG"
PORT=18744
$PY fake_token_endpoint.py $PORT "$MINT_LOG" &
EP_PID=$!
export TOKEN_URL="http://127.0.0.1:$PORT/token"
sleep 0.5
(cd "$ROOT" && go build -o "$WORK/godriver" ./tools/workers-parity/s0driveauth/godriver)
/usr/bin/time -v $PY bench_python.py 2>&1 | grep -E 'python premint|Maximum resident'
/usr/bin/time -v "$WORK/godriver" bench 2>&1 | grep -E 'go premint|Maximum resident'
