#!/usr/bin/env bash
# S5 播放面对拍（第 5 步）：同一夹具 PG/Redis、同一请求集，Python
# 现行 emby_router 与 Go cmd/proto 逐项比对（响应深比 + 验签归一 +
# DB/Redis 终态快照），另含签发/消费跨实现互验（xverify）。
#
# 轮次（运行级开关/配置轮间必须重启服务）：
#   A 默认（变体关/一等关/授权关/转存总开关关）→ s5-cases.json
#   B PLAY_VARIANTS_ENABLED=1 + drive_relay 开 → s5-cases-variants.json
#   C PLAY_SESSION_FIRST_CLASS_ENABLED=1 → s5-cases-session.json
#   D 授权闸 AETRIX_LICENSE_ENFORCE=1 四个子轮（无码/有码无令牌/
#     合法令牌/过期令牌）→ s5-cases-license-*.json
#   E subscription_required=false → s5-cases-suboff.json（含互验）
#   F TRANSFER_VARIANT_ENABLED=1 → s5-cases-transfer.json
#
# 用法：run-proto-parity-s5.sh [轮次字母...] [用例名子串过滤]
#   例：run-proto-parity-s5.sh A ok-102（只跑 A 轮含 ok-102 的用例）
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
export OLD=http://127.0.0.1:18091 NEW=http://127.0.0.1:18083
# 夹具对齐：当场转存关（两边同口径，见规格 S5 偏差登记）。
export S5_INLINE_OFF=1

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
  (cd "$CEDAR_REF" && S5_PRECLEAN=1 $PY "$REPO/tools/proto-parity/harness/s5_seed.py" && \
   S2_CLEAN_ONLY=1 $PY "$REPO/tools/proto-parity/harness/s2_seed.py" && \
   $PY "$REPO/tools/proto-parity/harness/proto_seed.py" && \
   $PY "$REPO/tools/proto-parity/harness/s2_seed.py" && \
   $PY "$REPO/tools/proto-parity/harness/s5_seed.py") || exit 1
}

FILTER=""
ROUNDS="A B C D E F"
if [ $# -ge 1 ]; then ROUNDS="$1"; fi
if [ $# -ge 2 ]; then FILTER="$2"; fi

run_round() {
  local label="$1" cases="$2"
  echo "=== S5 round: $label ($cases) ==="
  start_servers
  $PY "$REPO/tools/proto-parity/harness/s5_parity.py" \
    "$REPO/tools/proto-parity/$cases" $FILTER
  local rc=$?
  stop_servers
  if [ $rc -ne 0 ]; then
    echo "S5 round FAILED: $label" >&2
    exit 1
  fi
}

seed
# 先以 token 模式跑一次种子生成授权测试公钥文件，再导出给 D 轮两边。
(cd "$CEDAR_REF" && S5_LICENSE_MODE=token $PY "$REPO/tools/proto-parity/harness/s5_seed.py" >/dev/null) || exit 1
export AETRIX_LICENSE_PUBKEY=$(cat "$FIX/license_pub.txt")

for round in $ROUNDS; do
  # 轮间清运行级 env。
  unset PLAY_VARIANTS_ENABLED PLAY_SESSION_FIRST_CLASS_ENABLED \
        AETRIX_LICENSE_ENFORCE TRANSFER_VARIANT_ENABLED \
        S5_SUB_REQUIRED S5_RELAY_ENABLED S5_LICENSE_MODE
  case "$round" in
    A) run_round "default" "s5-cases.json" ;;
    B) export PLAY_VARIANTS_ENABLED=1 S5_RELAY_ENABLED=true
       run_round "variants" "s5-cases-variants.json" ;;
    C) export PLAY_SESSION_FIRST_CLASS_ENABLED=1
       run_round "first-class" "s5-cases-session.json" ;;
    D) export AETRIX_LICENSE_ENFORCE=1 S5_LICENSE_MODE=none
       run_round "license-none" "s5-cases-license-none.json"
       export AETRIX_LICENSE_ENFORCE=1 S5_LICENSE_MODE=code
       run_round "license-code" "s5-cases-license-code.json"
       export AETRIX_LICENSE_ENFORCE=1 S5_LICENSE_MODE=token
       run_round "license-token" "s5-cases-license-token.json"
       export AETRIX_LICENSE_ENFORCE=1 S5_LICENSE_MODE=expired
       run_round "license-expired" "s5-cases-license-expired.json" ;;
    E) export S5_SUB_REQUIRED=false
       run_round "suboff" "s5-cases-suboff.json" ;;
    F) export TRANSFER_VARIANT_ENABLED=1
       run_round "transfer" "s5-cases-transfer.json" ;;
    *) echo "unknown round: $round" >&2; exit 1 ;;
  esac
done

echo "S5 parity: all requested rounds passed"
