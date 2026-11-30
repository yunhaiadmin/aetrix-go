#!/usr/bin/env bash
# S4 并发写对照：10 并发同键 Playing（撞键合并）与 10 并发同体
# Progress（同位置/同暂停），先后打 Python harness 与 Go proto，
# 各侧跑前都重置夹具，记状态码分布与终态。跑完复位夹具、停服务。
set -u
unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY all_proxy

REPO=$(cd "$(dirname "$0")/../.." && pwd)
FIX=/data/home/proto-fixture
PY=/data/home/smoke-venv/bin/python
export CEDAR_REF=${CEDAR_REF:-/data/home/gate-shell-repo}
export REPO

source /data/home/parity-fixture/env.sh
export SECRET_KEY=proto-parity-secret
export EMBY_PUBLIC_URL=http://parity.local:8080
export REDIS_URL=redis://127.0.0.1:16399/0
export REDIS_ENABLED=true
export AETRIX_ROLE=api
export S4_GUARD_CONCURRENT=off S4_GUARD_LIMIT=2
export S4_GUARD_TRAVEL=off S4_GUARD_WINDOW=30
export S4_ENTITLEMENT=0

(cd "$REPO" && go build -o "$FIX/proto-bin" ./cmd/proto) || exit 1

free_port() {
  local port=$1 pid
  pid=$(ss -ltnp "sport = :$port" 2>/dev/null | grep -oP 'pid=\K[0-9]+' | head -1)
  [ -n "$pid" ] && kill "$pid" 2>/dev/null
  for _ in $(seq 1 10); do
    ss -ltn "sport = :$port" 2>/dev/null | grep -q LISTEN || return 0
    sleep 0.5
  done
}
free_port 18091
free_port 18083

(cd "$CEDAR_REF" && exec $PY -m uvicorn --app-dir "$REPO/tools/proto-parity/harness" \
   py_proto_harness:app --host 127.0.0.1 --port 18091 > "$FIX/py-conc.log" 2>&1) &
PY_PID=$!
(cd "$REPO" && exec "$FIX/proto-bin" > "$FIX/go-conc.log" 2>&1) &
GO_PID=$!
trap 'kill $PY_PID $GO_PID 2>/dev/null; (cd "$CEDAR_REF" && $PY "$REPO/tools/proto-parity/harness/s4_seed.py" >/dev/null 2>&1); wait 2>/dev/null' EXIT

for i in $(seq 1 30); do
  if curl -s -o /dev/null http://127.0.0.1:18091/Users/Public && \
     curl -s -o /dev/null http://127.0.0.1:18083/api/health; then break; fi
  sleep 1
done

echo "load: $(cat /proc/loadavg)"
$PY "$REPO/tools/proto-parity/harness/concurrency_s4.py" http://127.0.0.1:18091 10
$PY "$REPO/tools/proto-parity/harness/concurrency_s4.py" http://127.0.0.1:18083 10
