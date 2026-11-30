#!/usr/bin/env bash
# s0driveauth 对拍一键复跑（在测试机 muse 上）。
set -euo pipefail
cd "$(dirname "$0")"
ROOT=$(cd ../../.. && pwd)
WORK=$(mktemp -d)
trap 'kill ${EP_PID:-} 2>/dev/null || true; rm -rf "$WORK"' EXIT
PY=/data/home/smoke-venv/bin/python
$PY gen_sa.py "$WORK/sa"
export SA_DIR="$WORK/sa"
export MINT_LOG="$WORK/mints.log"
: > "$MINT_LOG"
PORT=18741
$PY fake_token_endpoint.py $PORT "$MINT_LOG" &
EP_PID=$!
export TOKEN_URL="http://127.0.0.1:$PORT/token"
sleep 0.5
OUT="$WORK/py.jsonl" $PY run_python.py
: > "$MINT_LOG"
OUT="$WORK/go.jsonl" sh -c "cd '$ROOT' && go run ./tools/workers-parity/s0driveauth/godriver"
$PY compare.py "$WORK/py.jsonl" "$WORK/go.jsonl"
