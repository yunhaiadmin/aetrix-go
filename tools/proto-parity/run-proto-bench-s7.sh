#!/usr/bin/env bash
# S7 基准：与 run-proto-parity-s7.sh 同夹具同 env，起假上游 +
# 两边服务后跑 harness/bench_s7.py（TTFB 对比，规格 §7/§8）。
set -u
unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY all_proxy
export no_proxy=127.0.0.1,localhost NO_PROXY=127.0.0.1,localhost

REPO=$(cd "$(dirname "$0")/../.." && pwd)
FIX=${PARITY_FIX:-$HOME/workspace/.parity-s7}
PY=${PARITY_PY:-$HOME/workspace/.s7venv/bin/python}
GO=${GO:-go}
export CEDAR_REF=${CEDAR_REF:-$HOME/workspace/tmp/cedar-ref}
PGU=parity; PGH=127.0.0.1:54399; PGD=proto_parity
export DATABASE_URL="postgresql+psycopg2://${PGU}@${PGH}/${PGD}"
export DATABASE_URL_GO="postgres://${PGU}@${PGH}/${PGD}?sslmode=disable"
export SECRET_KEY=proto-parity-secret
export EMBY_PUBLIC_URL=http://parity.local:8080
export AETRIX_ROLE=api
export REDIS_URL=redis://127.0.0.1:16399/0
export S7_MEDIA_DIR=$FIX/media
mkdir -p "$FIX"

($GO build -o "$FIX/proto-bin" ./cmd/proto) || exit 1

PY_PID=""; GO_PID=""; UP_PID=""
stop_servers() {
  [ -n "$PY_PID" ] && kill "$PY_PID" 2>/dev/null
  [ -n "$GO_PID" ] && kill "$GO_PID" 2>/dev/null
  [ -n "$UP_PID" ] && kill "$UP_PID" 2>/dev/null
  wait 2>/dev/null
}
trap stop_servers EXIT

(cd "$REPO/tools/proto-parity/harness" && exec $PY fake_upstream.py 18099 \
   > "$FIX/upstream.log" 2>&1) &
UP_PID=$!
(cd "$CEDAR_REF" && exec env REDIS_ENABLED=true $PY -m uvicorn \
   --app-dir "$REPO/tools/proto-parity/harness" \
   py_proto_harness:app --host 127.0.0.1 --port 18091 \
   > "$FIX/py.log" 2>&1) &
PY_PID=$!
(exec env DATABASE_URL="$DATABASE_URL_GO" REDIS_URL="$REDIS_URL" RELAY_HOT_CACHE_STARTUP_WAIT_MS=${RELAY_HOT_CACHE_STARTUP_WAIT_MS:-} \
   SECRET_KEY="$SECRET_KEY" EMBY_PUBLIC_URL="$EMBY_PUBLIC_URL" \
   "$FIX/proto-bin" > "$FIX/go.log" 2>&1) &
GO_PID=$!
for i in $(seq 1 90); do
  if curl -s -o /dev/null http://127.0.0.1:18091/Users/Public && \
     curl -s -o /dev/null http://127.0.0.1:18083/api/health && \
     curl -s -o /dev/null http://127.0.0.1:18099/media/m1.mkv; then
    break
  fi
  sleep 1
done

$PY "$REPO/tools/proto-parity/harness/bench_s7.py" \
  http://127.0.0.1:18091 http://127.0.0.1:18083
