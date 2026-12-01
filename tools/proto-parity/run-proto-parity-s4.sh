#!/usr/bin/env bash
# S4 会话写面对拍（第 5 步）：同一夹具 PG、同一请求集，
# Python 现行 emby_router（installer 包装后）与 Go cmd/proto 逐项比对。
#
# 驱动 tools/proto-parity/harness/s4_parity.py 在每条用例前都把 S4
# 可变态重置（s4_seed.py：会话/守卫事件/站内信/feed/转存变体全清、
# 六枚常用令牌复位、守卫五键按 env 写回、S3 的 UMD/片段/配置态恢复），
# 再先后打旧/新两边，比较多步骤响应（状态码 + 体，JSON 深比）与
# 写后 DB 终态（行逐字段比，时间戳字段按"新鲜度桶"比）。
#
# 五轮（守卫配置是运行级，轮间必须重启服务——Python store 与 Go
# ConfigString 均 60 秒 TTL 缓存配置，运行中改配置不可见）：
#   1. 守卫全关、权益关 → s4-cases.json
#   2. 同播 enforce（上限 2）+ 权益开（用户 3 limit=1）→ s4-cases-guard.json
#   3. 同播 record → s4-cases-guard-record.json
#   4. 同播 alert → s4-cases-guard-alert.json
#   5. 跨城市 record、同播关（geoip 未配，travel 恒 no-op）→ s4-cases-guard-travel.json
#
# 前置同 S3：muse 上的 cedar-stack 克隆、smoke-venv、夹具 PG
# （127.0.0.1:54399，凭据从 parity-fixture/env.sh 派生不落盘）、
# 夹具 Redis（127.0.0.1:16399）。Python harness 与 Go proto 由
# 本脚本统一拉起（先清掉占着 18091/18083 的旧进程），跑完即停。
#
# 用法：run-proto-parity-s4.sh [用例名子串过滤]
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
  # 先清 S4 行：上一轮残留的会话行引用 emby_items，会挡住
  # s2_seed 的清理（外键 emby_playback_sessions_item_id_fkey）。
  (cd "$CEDAR_REF" && S5_PRECLEAN=1 $PY "$REPO/tools/proto-parity/harness/s5_seed.py") || exit 1
  $PY "$REPO/tools/proto-parity/harness/s4_preclean.py" || exit 1
  (cd "$CEDAR_REF" && S2_CLEAN_ONLY=1 $PY "$REPO/tools/proto-parity/harness/s2_seed.py" && \
   $PY "$REPO/tools/proto-parity/harness/proto_seed.py" && \
   $PY "$REPO/tools/proto-parity/harness/s2_seed.py" && \
   $PY "$REPO/tools/proto-parity/harness/s3_seed.py") || exit 1
}

run_round() {
  local label="$1" cases="$2"
  echo "=== S4 round: $label ($cases) ==="
  start_servers
  $PY "$REPO/tools/proto-parity/harness/s4_parity.py" \
    "$REPO/tools/proto-parity/$cases" ${3:-}
  local rc=$?
  stop_servers
  if [ $rc -ne 0 ]; then
    echo "S4 round FAILED: $label" >&2
    exit 1
  fi
}

seed

# 第 1 轮：守卫全关、权益关。
export S4_GUARD_CONCURRENT=off S4_GUARD_LIMIT=2
export S4_GUARD_TRAVEL=off S4_GUARD_WINDOW=30
export S4_ENTITLEMENT=0
run_round "guard-off" "s4-cases.json" "${1:-}"

# 第 2 轮：同播 enforce（上限 2）+ 权益开。
export S4_GUARD_CONCURRENT=enforce S4_GUARD_LIMIT=2
export S4_GUARD_TRAVEL=off S4_GUARD_WINDOW=30
export S4_ENTITLEMENT=1
run_round "guard-enforce" "s4-cases-guard.json" "${1:-}"

# 第 3 轮：同播 record。
export S4_GUARD_CONCURRENT=record S4_GUARD_LIMIT=2
export S4_GUARD_TRAVEL=off S4_GUARD_WINDOW=30
export S4_ENTITLEMENT=0
run_round "guard-record" "s4-cases-guard-record.json" "${1:-}"

# 第 4 轮：同播 alert。
export S4_GUARD_CONCURRENT=alert S4_GUARD_LIMIT=2
export S4_GUARD_TRAVEL=off S4_GUARD_WINDOW=30
export S4_ENTITLEMENT=0
run_round "guard-alert" "s4-cases-guard-alert.json" "${1:-}"

# 第 5 轮：跨城市 record、同播关（geoip 未配，travel 恒 no-op）。
export S4_GUARD_CONCURRENT=off S4_GUARD_LIMIT=2
export S4_GUARD_TRAVEL=record S4_GUARD_WINDOW=30
export S4_ENTITLEMENT=0
run_round "guard-travel" "s4-cases-guard-travel.json" "${1:-}"

echo "S4 parity: all 5 rounds passed"
