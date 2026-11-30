#!/usr/bin/env bash
# S1 基准跑法：与 run-proto-parity.sh 同夹具同 env（P1 形态），
# 起两边服务后跑 harness/bench.py 并采集两边进程 RSS（VmHWM）。
set -u
unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY all_proxy

REPO=$(cd "$(dirname "$0")/../.." && pwd)
FIX=/data/home/proto-fixture
PY=/data/home/smoke-venv/bin/python
export CEDAR_REF=${CEDAR_REF:-/data/home/gate-shell-repo}
mkdir -p "$FIX"

source /data/home/parity-fixture/env.sh
export DATABASE_URL=${DATABASE_URL/\/readapi_parity/\/proto_parity}
export SECRET_KEY=proto-parity-secret
export EMBY_IMAGE_DIR=/data/home/parity-fixture/images
export EMBY_PUBLIC_URL=http://parity.local:8080
export EMBY_SERVER_NAME=FixtureEnvName

(cd "$CEDAR_REF" && $PY "$REPO/tools/proto-parity/harness/proto_seed.py") || exit 1

export PATH=/usr/local/bin:$PATH
(cd "$REPO" && go build -o "$FIX/proto-bin" ./cmd/proto) || exit 1

(cd "$CEDAR_REF" && exec $PY -m uvicorn --app-dir "$REPO/tools/proto-parity/harness" \
   py_proto_harness:app --host 127.0.0.1 --port 18091 > "$FIX/py-bench.log" 2>&1) &
PY_PID=$!
DATABASE_URL="$DATABASE_URL" PROTO_GO_ADDR=:18083 \
BRANDING_LOGO_FILE="$CEDAR_REF/user_frontend/public/favicon.ico" \
EMBY_PUBLIC_URL="$EMBY_PUBLIC_URL" EMBY_SERVER_NAME="$EMBY_SERVER_NAME" \
  "$FIX/proto-bin" > "$FIX/go-bench.log" 2>&1 &
GO_PID=$!
trap 'kill $PY_PID $GO_PID 2>/dev/null' EXIT

for i in $(seq 1 30); do
  if curl -s -o /dev/null http://127.0.0.1:18091/Users/Public && \
     curl -s -o /dev/null http://127.0.0.1:18083/api/health; then break; fi
  sleep 1
done

echo "load: $(cat /proc/loadavg)"
$PY "$REPO/tools/proto-parity/harness/bench.py" http://127.0.0.1:18091 http://127.0.0.1:18083
echo "RSS (VmHWM): python=$(grep VmHWM /proc/$PY_PID/status | awk '{print $2}') kB, go=$(grep VmHWM /proc/$GO_PID/status | awk '{print $2}') kB"
