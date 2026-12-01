#!/usr/bin/env bash
# S6 登录面对拍（第 5 步）：同一夹具 PG、同一请求集，Python 现行
# emby_router（最小 harness）与 Go cmd/proto 逐项比对（响应深比 +
# 签发断言 + 五面终态快照，驱动 harness/s6_parity.py）。
#
# 轮次（每轮重启两边服务——限流/锁定是进程内状态，轮间必须隔离）：
#   A 默认（无配置行，黑名单走代码默认 2 条）→ s6-cases.json（52）
#   B 生产 4 条规则 → s6-cases-prod.json（6）
#   C 空名单 [] → s6-cases-empty.json（2）
#   D 坏 JSON fail-open → s6-cases-badjson.json（1）
#   W 坏条目混合 coerce → s6-cases-mixed.json（3）
#   E 设备上限 → s6-cases-devices.json（5）
#   F 失败锁定 → s6-cases-lockout.json（5）
#   G 滑动窗口限流 → s6-cases-ratelimit.json（3）
#
# 用法：run-proto-parity-s6.sh [轮次字母...]（缺省全跑）
# 环境（均有本机默认值，换机改这三个即可）：
#   CEDAR_REF  cedar-stack 检出（默认 ~/workspace/tmp/cedar-ref）
#   PARITY_PY  带 cedar 依赖的 Python（默认 /tmp/s6venv/bin/python）
#   PARITY_PG  夹具 PG 基址（默认 parity@127.0.0.1:54399，库 proto_parity）
#   GO         go 工具链（默认 PATH 中的 go）
set -u
unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY all_proxy

REPO=$(cd "$(dirname "$0")/../.." && pwd)
FIX=${PARITY_FIX:-$HOME/workspace/.parity-s6}
PY=${PARITY_PY:-/tmp/s6venv/bin/python}
GO=${GO:-go}
export CEDAR_REF=${CEDAR_REF:-$HOME/workspace/tmp/cedar-ref}
PG=${PARITY_PG:-parity@127.0.0.1:54399}
export DATABASE_URL=postgresql+psycopg2://$PG/proto_parity
DATABASE_URL_GO=postgresql://$PG/proto_parity
export SECRET_KEY=proto-parity-secret
export EMBY_PUBLIC_URL=http://parity.local:8080
export AETRIX_ROLE=api
export OLD=http://127.0.0.1:18091 NEW=http://127.0.0.1:18083
mkdir -p "$FIX"

($GO build -o "$FIX/proto-bin" ./cmd/proto) || exit 1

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
  (cd "$CEDAR_REF" && exec $PY -m uvicorn --app-dir "$REPO/tools/proto-parity/harness" \
     py_proto_harness:app --host 127.0.0.1 --port 18091 > "$FIX/py.log" 2>&1) &
  PY_PID=$!
  (exec env DATABASE_URL="$DATABASE_URL_GO" \
    "$FIX/proto-bin" > "$FIX/go.log" 2>&1) &
  GO_PID=$!
  for i in $(seq 1 60); do
    if curl -s -o /dev/null http://127.0.0.1:18091/Users/Public && \
       curl -s -o /dev/null http://127.0.0.1:18083/api/health; then
      return 0
    fi
    sleep 1
  done
  echo "servers failed to start"; tail -5 "$FIX/py.log" "$FIX/go.log"; exit 1
}

(cd "$CEDAR_REF" && $PY "$REPO/tools/proto-parity/harness/s6_seed.py") || exit 1

ROUNDS=("$@")
if [ ${#ROUNDS[@]} -eq 0 ]; then
  ROUNDS=(A B C D W E F G)
fi
declare -A FILES=(
  [A]=s6-cases.json [B]=s6-cases-prod.json [C]=s6-cases-empty.json
  [D]=s6-cases-badjson.json [W]=s6-cases-mixed.json [E]=s6-cases-devices.json
  [F]=s6-cases-lockout.json [G]=s6-cases-ratelimit.json
)
FAIL=0
for round in "${ROUNDS[@]}"; do
  echo "===== round $round: ${FILES[$round]} ====="
  start_servers
  $PY "$REPO/tools/proto-parity/harness/s6_parity.py" "$REPO/tools/proto-parity/${FILES[$round]}" || FAIL=1
  stop_servers
done
[ $FAIL -eq 0 ] && echo "ALL ROUNDS DONE" || echo "SOME ROUNDS FAILED"
exit $FAIL
