#!/usr/bin/env bash
# S1 静态兼容面对拍（第 5 步）：同一夹具 PG、同一请求集，Python
# 现行 emby_router（最小 harness）与 Go cmd/proto 逐项比对
# （状态码 + 头外全量体；JSON 深比、非 JSON 字节比，parity 工具
# 既有口径）。
#
# 三个阶段覆盖 server_display_name 的回落链与 base 归一化：
#   P1 EMBY_PUBLIC_URL 已设 + env 服务器名（无配置行）
#   P2 配置行 emby_server_name 已设（应压过 env）
#   P3 EMBY_PUBLIC_URL 未设 + 无 env 名（默认名；System/Info 的
#      LocalAddress 只差监听端口，走 proto_deep_compare.py 归一化）
#
# 前置：muse 上的 cedar-stack 克隆（gate-shell-repo）、smoke-venv、
# 第 2 步夹具 PG（127.0.0.1:54399，凭据从其 env.sh 派生不落盘）。
set -u
unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY all_proxy

REPO=$(cd "$(dirname "$0")/../.." && pwd)
FIX=/data/home/proto-fixture
PY=/data/home/smoke-venv/bin/python
export CEDAR_REF=${CEDAR_REF:-/data/home/gate-shell-repo}
mkdir -p "$FIX"

# ---- 夹具库连接（从第 2 步夹具 env 派生，只换库名） ----
source /data/home/parity-fixture/env.sh
export DATABASE_URL=${DATABASE_URL/\/readapi_parity/\/proto_parity}
export SECRET_KEY=proto-parity-secret
export EMBY_IMAGE_DIR=/data/home/parity-fixture/images

$PY - <<'EOF'
import os
import psycopg2

url = os.environ["DATABASE_URL"].replace("postgresql+psycopg2://", "postgresql://")
base = url.rsplit("/", 1)[0] + "/postgres"
conn = psycopg2.connect(base)
conn.autocommit = True
cur = conn.cursor()
cur.execute("SELECT 1 FROM pg_database WHERE datname = 'proto_parity'")
if not cur.fetchone():
    cur.execute("CREATE DATABASE proto_parity")
conn.close()
conn = psycopg2.connect(url)
conn.autocommit = True
conn.cursor().execute("CREATE EXTENSION IF NOT EXISTS pg_trgm")
conn.close()
print("proto_parity db ready")
EOF

# ---- 构建 Go 侧 ----
export PATH=/usr/local/bin:$PATH
(cd "$REPO" && go build -o "$FIX/proto-bin" ./cmd/proto && go build -o "$FIX/parity-bin" ./cmd/parity) || exit 1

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
  DATABASE_URL="$DATABASE_URL" PROTO_GO_ADDR=:18083 \
  BRANDING_LOGO_FILE="$CEDAR_REF/user_frontend/public/favicon.ico" \
  EMBY_PUBLIC_URL="${EMBY_PUBLIC_URL:-}" EMBY_SERVER_NAME="${EMBY_SERVER_NAME:-}" \
    "$FIX/proto-bin" > "$FIX/go.log" 2>&1 &
  GO_PID=$!
  for i in $(seq 1 30); do
    if curl -s -o /dev/null http://127.0.0.1:18091/Users/Public && \
       curl -s -o /dev/null http://127.0.0.1:18083/api/health; then
      return 0
    fi
    sleep 1
  done
  echo "servers failed to start"; tail -5 "$FIX/py.log" "$FIX/go.log"; exit 1
}

run_parity() {
  "$FIX/parity-bin" -old http://127.0.0.1:18091 -new http://127.0.0.1:18083 \
    -file "$REPO/tools/proto-parity/s1-cases.json"
}

echo "===== P1: EMBY_PUBLIC_URL + env 服务器名 ====="
(cd "$CEDAR_REF" && $PY "$REPO/tools/proto-parity/harness/proto_seed.py") || exit 1
export EMBY_PUBLIC_URL=http://parity.local:8080
export EMBY_SERVER_NAME=FixtureEnvName
start_servers
run_parity || exit 1
stop_servers

echo "===== P2: 配置行服务器名压过 env ====="
(cd "$CEDAR_REF" && PROTO_SEED_SERVER_NAME=夹具服务器名 $PY "$REPO/tools/proto-parity/harness/proto_seed.py") || exit 1
start_servers
run_parity || exit 1
stop_servers

echo "===== P3: 无 EMBY_PUBLIC_URL（深比对归一化 host） ====="
(cd "$CEDAR_REF" && $PY "$REPO/tools/proto-parity/harness/proto_seed.py") || exit 1
unset EMBY_PUBLIC_URL EMBY_SERVER_NAME
start_servers
$PY "$REPO/tools/proto-parity/harness/proto_deep_compare.py" \
  http://127.0.0.1:18091 http://127.0.0.1:18083 || exit 1
stop_servers

echo "ALL PHASES DONE"
