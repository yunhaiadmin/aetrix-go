#!/usr/bin/env bash
# S4 基准跑法：与 run-proto-parity-s4.sh 同夹具同 env，起两边
# 服务后跑 harness/bench_s4.py（顺序中位/P90＋并发 10/50/200
# 吞吐＋非 200 计数＋200 并发写次数 burst）并采集两边进程
# RSS（VmHWM）。跑完把夹具复位（s4_seed.py）以免基准写操作
# 污染后续对拍。
set -u
unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY all_proxy

REPO=$(cd "$(dirname "$0")/../.." && pwd)
FIX=/data/home/proto-fixture
PY=/data/home/smoke-venv/bin/python
export CEDAR_REF=${CEDAR_REF:-/data/home/gate-shell-repo}
export REPO
mkdir -p "$FIX"

source /data/home/parity-fixture/env.sh
export SECRET_KEY=proto-parity-secret
export EMBY_PUBLIC_URL=http://parity.local:8080
export REDIS_URL=redis://127.0.0.1:16399/0
export REDIS_ENABLED=true
export AETRIX_ROLE=api

export PATH=/usr/local/bin:$PATH
(cd "$REPO" && go build -o "$FIX/proto-bin" ./cmd/proto) || exit 1

export S2_FACETS=ready
export S4_GUARD_CONCURRENT=off S4_GUARD_LIMIT=2
export S4_GUARD_TRAVEL=off S4_GUARD_WINDOW=30
export S4_ENTITLEMENT=0
(cd "$CEDAR_REF" && $PY "$REPO/tools/proto-parity/harness/s4_preclean.py" && \
 S2_CLEAN_ONLY=1 $PY "$REPO/tools/proto-parity/harness/s2_seed.py" && \
 $PY "$REPO/tools/proto-parity/harness/proto_seed.py" && \
 $PY "$REPO/tools/proto-parity/harness/s2_seed.py" && \
 $PY "$REPO/tools/proto-parity/harness/s3_seed.py" && \
 $PY "$REPO/tools/proto-parity/harness/s4_seed.py") || exit 1

free_port() {
  local port=$1 pid
  pid=$(ss -ltnp "sport = :$port" 2>/dev/null | grep -oP 'pid=\K[0-9]+' | head -1)
  if [ -n "$pid" ]; then
    echo "killing stale listener on :$port (pid $pid)"
    kill "$pid" 2>/dev/null
    for _ in $(seq 1 10); do
      ss -ltn "sport = :$port" 2>/dev/null | grep -q LISTEN || return 0
      sleep 0.5
    done
    echo "port :$port still busy" >&2; exit 1
  fi
}
free_port 18091
free_port 18083

(cd "$CEDAR_REF" && exec $PY -m uvicorn --app-dir "$REPO/tools/proto-parity/harness" \
   py_proto_harness:app --host 127.0.0.1 --port 18091 > "$FIX/py-bench.log" 2>&1) &
PY_PID=$!
(cd "$REPO" && exec "$FIX/proto-bin" > "$FIX/go-bench.log" 2>&1) &
GO_PID=$!
trap 'kill $PY_PID $GO_PID 2>/dev/null; (cd "$CEDAR_REF" && $PY "$REPO/tools/proto-parity/harness/s4_seed.py" >/dev/null 2>&1); wait 2>/dev/null' EXIT

for i in $(seq 1 30); do
  if curl -s -o /dev/null http://127.0.0.1:18091/Users/Public && \
     curl -s -o /dev/null http://127.0.0.1:18083/api/health; then break; fi
  sleep 1
done

echo "load: $(cat /proc/loadavg)"
echo "cpus: $(nproc) mem: $(free -m | awk '/^Mem:/{print $2}') MB"
$PY "$REPO/tools/proto-parity/harness/bench_s4.py" http://127.0.0.1:18091 http://127.0.0.1:18083
echo "RSS (VmHWM): python=$(grep VmHWM /proc/$PY_PID/status | awk '{print $2}') kB, go=$(grep VmHWM /proc/$GO_PID/status | awk '{print $2}') kB"
echo "load after: $(cat /proc/loadavg)"
