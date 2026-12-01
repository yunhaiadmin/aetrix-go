#!/usr/bin/env bash
# S3 用户数据小写面对拍（第 5 步）：同一夹具 PG、同一请求集，
# Python 现行 emby_router（最小 harness）与 Go cmd/proto 逐项比对。
#
# 与 S1/S2 的只读对拍不同：S3 是写面。驱动
# tools/proto-parity/harness/s3_parity.py 在每条用例前都把 S3
# 可变态重置（s3_seed.py：UMD 全清重插、片段全清重插、剧集组
# 配置复位、Redis 扫描桥三键清掉），再先后打旧/新两边，比较
# 响应（状态码 + 体，JSON 深比）与写后 DB 终态（行逐字段比，
# 时间戳字段按"新鲜度桶"比：双方都在距现在 600 秒内即等）。
#
# 前置同 S2：muse 上的 cedar-stack 克隆、smoke-venv、夹具 PG
# （127.0.0.1:54399，凭据从 parity-fixture/env.sh 派生不落盘）、
# 夹具 Redis（127.0.0.1:16399）。Python harness 与 Go proto 由
# 本脚本统一拉起（先清掉占着 18091/18083 的旧进程），跑完即停。
#
# 用法：run-proto-parity-s3.sh [用例名子串过滤]
set -u
unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY all_proxy

REPO=$(cd "$(dirname "$0")/../.." && pwd)
FIX=/data/home/proto-fixture
PY=/data/home/smoke-venv/bin/python
export CEDAR_REF=${CEDAR_REF:-/data/home/gate-shell-repo}
mkdir -p "$FIX"

source /data/home/parity-fixture/env.sh
# DATABASE_URL 由 env.sh 导出；以下与 Python harness 同口径。
export SECRET_KEY=proto-parity-secret
export EMBY_PUBLIC_URL=http://parity.local:8080
export REDIS_URL=redis://127.0.0.1:16399/0
export REDIS_ENABLED=true
export AETRIX_ROLE=api
export OLD=http://127.0.0.1:18091 NEW=http://127.0.0.1:18083

(cd "$REPO" && go build -o "$FIX/proto-bin" ./cmd/proto) || exit 1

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

PY_PID=""
GO_PID=""
stop_servers() {
  [ -n "$PY_PID" ] && kill "$PY_PID" 2>/dev/null
  [ -n "$GO_PID" ] && kill "$GO_PID" 2>/dev/null
  wait 2>/dev/null
  PY_PID=""; GO_PID=""
}
trap stop_servers EXIT

start_servers() {
  free_port 18091
  free_port 18083
  (cd "$CEDAR_REF" && exec $PY -m uvicorn --app-dir "$REPO/tools/proto-parity/harness" \
     py_proto_harness:app --host 127.0.0.1 --port 18091 > "$FIX/py.log" 2>&1) &
  PY_PID=$!
  (cd "$REPO" && exec "$FIX/proto-bin" > "$FIX/go.log" 2>&1) &
  GO_PID=$!
  for i in $(seq 1 30); do
    if curl -s -o /dev/null http://127.0.0.1:18091/Users/Public && \
       curl -s -o /dev/null http://127.0.0.1:18083/api/health; then
      return 0
    fi
    sleep 1
  done
  echo "servers failed to start"; tail -20 "$FIX/py.log" "$FIX/go.log"; exit 1
}

seed() {
  export S2_FACETS=ready
  unset S2_SEGMENTS_OFF
  # S4 行先清：S4 对拍会在夹具里留会话行（引用 emby_items），
  # 不清则 s2_seed 的 DELETE FROM emby_items 撞
  # emby_playback_sessions_item_id_fkey（2026-12-01 实测）。
  # 只清夹具态，不动 S3 端点行为。
  (cd "$CEDAR_REF" && S5_PRECLEAN=1 $PY "$REPO/tools/proto-parity/harness/s5_seed.py") || exit 1
  $PY "$REPO/tools/proto-parity/harness/s4_preclean.py" || exit 1
  (cd "$CEDAR_REF" && S2_CLEAN_ONLY=1 $PY "$REPO/tools/proto-parity/harness/s2_seed.py" && \
   $PY "$REPO/tools/proto-parity/harness/proto_seed.py" && \
   $PY "$REPO/tools/proto-parity/harness/s2_seed.py" && \
   $PY "$REPO/tools/proto-parity/harness/s3_seed.py") || exit 1
}

seed
start_servers
$PY "$REPO/tools/proto-parity/harness/s3_parity.py" \
  "$REPO/tools/proto-parity/s3-cases.json" ${1:-}
