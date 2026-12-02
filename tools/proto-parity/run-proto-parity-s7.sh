#!/usr/bin/env bash
# S7 流面对拍（第 5 步收口片）：同一夹具 PG/Redis、同一请求集，
# Python 现行 harness（stream/mount 路由全装）与 Go cmd/proto 逐项
# 比对（响应头/体 + 六面终态快照，驱动 harness/s7_parity.py）。
#
# 轮次（每轮重启两边服务——进程内缓存/租约状态轮间隔离）：
#   A 本地出流 + File/Download + 基础门禁 → s7-cases.json（33）
#   B referer / path_auth 三层           → s7-cases-gates.json（7）
#   C stream_limits 目录并发租约          → s7-cases-limits.json（2）
#   D 挂载中继 / 直读 / strm              → s7-cases-relay.json（10）
#   E Drive 确定性子集（direct 关）       → s7-cases-drive.json（9）
#   F Drive（direct 开：fast302/换线）    → s7-cases-direct.json（3）
#   G 字幕                                → s7-cases-subs.json（16）
#   H 源健康隐藏（env 开关轮）            → s7-cases-health.json（2）
#   I fastpath 描述符续段                 → s7-cases-fastpath.json（3）
#   T 流量计量面（自成一轮防跨例串扰）    → s7-cases-traffic.json（1）
#   X HEAD 口径（DV-37：GET 路由 HEAD 全 405）→ s7-cases-head.json（18）
#
# 用法：run-proto-parity-s7.sh [轮次字母...]（缺省全跑）
# 环境（均有本机默认值）：
#   CEDAR_REF  cedar-stack 检出（默认 ~/workspace/tmp/cedar-ref）
#   PARITY_PY  带 cedar 依赖的 Python（默认 ~/workspace/.s7venv/bin/python）
#   PARITY_FIX 夹具目录（默认 ~/workspace/.parity-s7）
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
export OLD=http://127.0.0.1:18091 NEW=http://127.0.0.1:18083
export REDIS_URL=redis://127.0.0.1:16399/0
export S7_MEDIA_DIR=$FIX/media
mkdir -p "$FIX"

($GO build -o "$FIX/proto-bin" ./cmd/proto) || exit 1

PY_PID=""
GO_PID=""
UP_PID=""
stop_servers() {
  [ -n "$PY_PID" ] && kill "$PY_PID" 2>/dev/null
  [ -n "$GO_PID" ] && kill "$GO_PID" 2>/dev/null
  [ -n "$UP_PID" ] && kill "$UP_PID" 2>/dev/null
  wait 2>/dev/null
  PY_PID=""; GO_PID=""; UP_PID=""
}
trap stop_servers EXIT

start_servers() {
  local extra_env=("$@")
  (cd "$REPO/tools/proto-parity/harness" && exec $PY fake_upstream.py 18099 \
     > "$FIX/upstream.log" 2>&1) &
  UP_PID=$!
  # REDIS_ENABLED=true 是 cedar 的 Redis 总闸（缺省关）：不开则
  # Python 侧 stream_limits/pace/解析缓存全走降级，与生产口径不符。
  (cd "$CEDAR_REF" && exec env REDIS_ENABLED=true "${extra_env[@]}" \
     $PY -m uvicorn \
     --app-dir "$REPO/tools/proto-parity/harness" \
     py_proto_harness:app --host 127.0.0.1 --port 18091 \
     > "$FIX/py.log" 2>&1) &
  PY_PID=$!
  (exec env DATABASE_URL="$DATABASE_URL_GO" \
     REDIS_URL="$REDIS_URL" SECRET_KEY="$SECRET_KEY" \
     EMBY_PUBLIC_URL="$EMBY_PUBLIC_URL" "${extra_env[@]}" \
     "$FIX/proto-bin" > "$FIX/go.log" 2>&1) &
  GO_PID=$!
  for i in $(seq 1 90); do
    if curl -s -o /dev/null http://127.0.0.1:18091/Users/Public && \
       curl -s -o /dev/null http://127.0.0.1:18083/api/health && \
       curl -s -o /dev/null http://127.0.0.1:18099/media/m1.mkv; then
      return 0
    fi
    sleep 1
  done
  echo "servers failed to start"; tail -5 "$FIX/py.log" "$FIX/go.log"; exit 1
}

ROUNDS=("$@")
if [ ${#ROUNDS[@]} -eq 0 ]; then
  ROUNDS=(A B C D E F G H I T X)
fi
declare -A FILES=(
  [A]=s7-cases.json [B]=s7-cases-gates.json [C]=s7-cases-limits.json
  [D]=s7-cases-relay.json [E]=s7-cases-drive.json [F]=s7-cases-direct.json
  [G]=s7-cases-subs.json [H]=s7-cases-health.json [I]=s7-cases-fastpath.json
  [T]=s7-cases-traffic.json
  [X]=s7-cases-head.json
)
FAIL=0
for round in "${ROUNDS[@]}"; do
  echo "===== round $round: ${FILES[$round]} ====="
  if [ "$round" = "H" ]; then
    start_servers LIBRARY_SOURCE_HEALTH_ENABLED=1
  else
    start_servers
  fi
  $PY "$REPO/tools/proto-parity/harness/s7_parity.py" \
    "$REPO/tools/proto-parity/${FILES[$round]}" || FAIL=1
  stop_servers
done
[ $FAIL -eq 0 ] && echo "ALL ROUNDS DONE" || echo "SOME ROUNDS FAILED"
exit $FAIL
