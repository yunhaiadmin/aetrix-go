#!/usr/bin/env bash
# S2 未迁只读面对拍（第 5 步）：同一夹具 PG、同一请求集，Python
# 现行 emby_router（最小 harness，含 media_routes）与 Go
# cmd/proto 逐项比对（状态码 + 全量体；JSON 深比、非 JSON 字节
# 比，parity 工具既有口径）。
#
# 三个阶段：
#   A facets 就绪（水位 = MAX(id)）：主用例集 s2-cases.json
#   B facets 未就绪（水位 0 + 夹具触发器钉死回填）：文本列回退
#     用例集 s2-cases-fallback.json
#   C 片段总开关关（media_segments_enabled=false）：s2-cases-segoff.json
#
# 前置同 S1：muse 上的 cedar-stack 克隆、smoke-venv、第 2 步夹具
# PG（127.0.0.1:54399，凭据从其 env.sh 派生不落盘）。夹具全程不
# 配 TMDB 钥匙（env 与 SystemConfig 均无），EpisodeGroups 未缓存
# 路径走 _get 无钥匙回 None 的确定性分支。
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
export EMBY_TMDB_CACHE_DIR="$FIX/tmdb-cache"
mkdir -p "$EMBY_TMDB_CACHE_DIR"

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
  DATABASE_URL="$DATABASE_URL" PROTO_GO_ADDR=:18083 "$FIX/proto-bin" > "$FIX/go.log" 2>&1 &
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

seed() {
  (cd "$CEDAR_REF" && S2_CLEAN_ONLY=1 $PY "$REPO/tools/proto-parity/harness/s2_seed.py" && \
   $PY "$REPO/tools/proto-parity/harness/proto_seed.py" && \
   $PY "$REPO/tools/proto-parity/harness/s2_seed.py") || exit 1
}

run_parity() {
  "$FIX/parity-bin" -old http://127.0.0.1:18091 -new http://127.0.0.1:18083 -file "$1"
}

unblock_facets() {
  $PY - <<'EOF'
import os
import psycopg2

conn = psycopg2.connect(os.environ["DATABASE_URL"])
conn.autocommit = True
cur = conn.cursor()
cur.execute("DROP TRIGGER IF EXISTS s2_block_facet ON emby_item_facets")
cur.execute("DROP FUNCTION IF EXISTS s2_block_facet_insert()")
conn.close()
print("facet backfill unblocked")
EOF
}

echo "===== A: facets 就绪 ====="
export S2_FACETS=ready
unset S2_SEGMENTS_OFF ITEM_FACETS_FILTER_BUDGET
unblock_facets
seed
start_servers
run_parity "$REPO/tools/proto-parity/s2-cases.json" || exit 1
stop_servers

echo "===== B: facets 未就绪（文本列回退） ====="
export S2_FACETS=off
unset ITEM_FACETS_FILTER_BUDGET
seed
# 钉死未就绪：ensure_ready 的回填是整表排干式（预算只控批大小），
# 靠行数/预算钉不住。夹具库里给 emby_item_facets 挂一个 INSERT
# 触发器让回填恒失败 → ensure_ready 恒回 False → 全程文本列回退
# （生产口径里回填失败也是回退，两边语义一致）。阶段 C 种子前拆。
$PY - <<'EOF'
import os
import psycopg2

conn = psycopg2.connect(os.environ["DATABASE_URL"])
conn.autocommit = True
cur = conn.cursor()
cur.execute("CREATE OR REPLACE FUNCTION s2_block_facet_insert() RETURNS trigger "
            "AS $$ BEGIN RAISE EXCEPTION 's2 fixture: facet backfill blocked'; "
            "END; $$ LANGUAGE plpgsql")
cur.execute("DROP TRIGGER IF EXISTS s2_block_facet ON emby_item_facets")
cur.execute("CREATE TRIGGER s2_block_facet BEFORE INSERT ON emby_item_facets "
            "FOR EACH ROW EXECUTE FUNCTION s2_block_facet_insert()")
conn.close()
print("facet backfill blocked")
EOF
start_servers
run_parity "$REPO/tools/proto-parity/s2-cases-fallback.json" || exit 1
stop_servers

echo "===== C: 片段总开关关 ====="
export S2_FACETS=ready S2_SEGMENTS_OFF=1
unset ITEM_FACETS_FILTER_BUDGET
unblock_facets
seed
start_servers
run_parity "$REPO/tools/proto-parity/s2-cases-segoff.json" || exit 1
stop_servers

echo "ALL PHASES DONE"
