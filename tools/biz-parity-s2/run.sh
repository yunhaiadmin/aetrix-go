#!/usr/bin/env bash
# S2 账号与门户会话对拍（第 6 步）：同构种子双库 + Python 基准
# harness 与 Go cmd/biz 双跑同一用例序列（driver.py），比对
# 状态码 + 响应体 + 派生事实 + 终态 DB 快照。
#
# 环境：便携 PG 127.0.0.1:54399（与 S1 同一夹具集群，凭据从
# .parity-s7/env.sh 派生）；venv ~/workspace/.s7venv；夹具目录
# ~/workspace/.parity-s2。
set -u
unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY all_proxy no_proxy NO_PROXY

REPO=$(cd "$(dirname "$0")/../.." && pwd)
FIX=$HOME/workspace/.parity-s2
PY=$HOME/workspace/.s7venv/bin/python
GO=$HOME/workspace/tools/go1.27.1/bin/go
export CEDAR_REF=$HOME/workspace/tmp/cedar-ref
export TMPDIR=$HOME/workspace/.gotmp GOTMPDIR=$HOME/workspace/.gotmp
export GOCACHE=$HOME/workspace/.gocache
export GOPATH=$HOME/workspace/.gopath
export SECRET_KEY=biz-parity-secret
export TRUSTED_PROXIES=127.0.0.1
mkdir -p "$FIX"

# ---- 夹具 PG：54399 无响应时自举（与 S1 run.sh 同法：便携 PG
# 拷到 /tmp 后以 nobody 身份跑，trust 认证） ----
source $HOME/workspace/.parity-s7/env.sh
PGUSER=$(printf '%s' "$DATABASE_URL" | cut -d/ -f3 | cut -d: -f1)
PGBIN=$HOME/workspace/.pgsys/root/usr/lib/postgresql/16/bin
export LD_LIBRARY_PATH=$HOME/workspace/.pgsys/root/usr/lib/x86_64-linux-gnu
if ! $PGBIN/pg_isready -h 127.0.0.1 -p 54399 > /dev/null 2>&1; then
  PGSYS=/tmp/pgsys-s1
  if [ ! -x "$PGSYS/usr/lib/postgresql/16/bin/initdb" ]; then
    rm -rf "$PGSYS"
    cp -r $HOME/workspace/.pgsys/root "$PGSYS"
    chmod -R a+rX "$PGSYS"
  fi
  PGBIN=$PGSYS/usr/lib/postgresql/16/bin
  export LD_LIBRARY_PATH=$PGSYS/usr/lib/x86_64-linux-gnu
  PGDATA=/tmp/pgdata-s1
  PGRUN=/tmp/pgrun-s1
  mkdir -p "$PGRUN"
  chmod 777 "$PGRUN"
  if [ ! -f "$PGDATA/PG_VERSION" ]; then
    rm -rf "$PGDATA"
    setpriv --reuid=65534 --regid=65534 --clear-groups \
      $PGBIN/initdb -D "$PGDATA" --auth=trust -U postgres --locale=C.UTF-8 > /tmp/pgs2-initdb.log 2>&1 || { tail -5 /tmp/pgs2-initdb.log; exit 1; }
  fi
  setpriv --reuid=65534 --regid=65534 --clear-groups \
    $PGBIN/pg_ctl -D "$PGDATA" -l /tmp/pgs2-pg.log \
    -o "-p 54399 -h 127.0.0.1 -k $PGRUN" start || { tail -5 /tmp/pgs2-pg.log; exit 1; }
  for _ in $(seq 1 20); do
    $PGBIN/pg_isready -h 127.0.0.1 -p 54399 > /dev/null 2>&1 && break
    sleep 0.5
  done
fi
$PGBIN/psql -h 127.0.0.1 -p 54399 -U postgres -d postgres -tAc \
  "SELECT 1 FROM pg_roles WHERE rolname = '$PGUSER'" 2>/dev/null | grep -q 1 || \
  $PGBIN/psql -h 127.0.0.1 -p 54399 -U postgres -d postgres -c \
  "CREATE ROLE \"$PGUSER\" LOGIN SUPERUSER" > /dev/null 2>&1 || true
PLAIN="postgresql://$PGUSER:x@127.0.0.1:54399"
BASE="postgresql+psycopg2://$PGUSER:x@127.0.0.1:54399"
export PLAIN BASE

$PY - <<'EOF'
import os
import psycopg2
base = os.environ["PLAIN"] + "/postgres"
conn = psycopg2.connect(base)
conn.autocommit = True
cur = conn.cursor()
for name in ("biz_parity2_py", "biz_parity2_go"):
    cur.execute("SELECT 1 FROM pg_database WHERE datname = %s", (name,))
    if not cur.fetchone():
        cur.execute(f'CREATE DATABASE "{name}"')
conn.close()
# cedar ORM 含 gin_trgm_ops 索引，create_all 前须先装 pg_trgm
# （生产由 backend.database 自举装，种子走裸 create_all 须自备）。
for name in ("biz_parity2_py", "biz_parity2_go"):
    c2 = psycopg2.connect(os.environ["PLAIN"] + "/" + name)
    c2.autocommit = True
    c2.cursor().execute("CREATE EXTENSION IF NOT EXISTS pg_trgm")
    c2.close()
print("parity2 dbs ready")
EOF

# ---- 种子（双库同构） ----
DATABASE_URL="$BASE/biz_parity2_py" $PY "$REPO/tools/biz-parity-s2/s2_seed.py" || exit 1
DATABASE_URL="$BASE/biz_parity2_go" $PY "$REPO/tools/biz-parity-s2/s2_seed.py" || exit 1

# ---- 构建 Go 侧 ----
(cd "$REPO" && $GO build -o "$FIX/biz-bin" ./cmd/biz) || exit 1

PIDS=""
cleanup() { for p in $PIDS; do kill $p 2>/dev/null; done; }
trap cleanup EXIT

DATABASE_URL="$BASE/biz_parity2_py"
  PORT=18101 $PY "$REPO/tools/biz-parity-s2/py_s2_harness.py" \
  > "$FIX/py.log" 2>&1 &
PIDS="$PIDS $!"
DATABASE_URL="$PLAIN/biz_parity2_go"
  BIZ_PARITY=1 BIZ_GO_ADDR=:18102 \
  "$FIX/biz-bin" > "$FIX/go.log" 2>&1 &
PIDS="$PIDS $!"

wait_up() {
  for _ in $(seq 1 60); do
    if curl -s -o /dev/null "$1"; then return 0; fi
    sleep 0.5
  done
  echo "TIMEOUT waiting $1"; return 1
}
wait_up http://127.0.0.1:18101/__parity/state || { tail -30 "$FIX/py.log"; exit 1; }
wait_up http://127.0.0.1:18102/__parity/state || { tail -30 "$FIX/go.log"; exit 1; }

DRIVER_DEBUG_OUT="$FIX/debug-py.json" \
$PY "$REPO/tools/biz-parity-s2/driver.py" --base http://127.0.0.1:18101 \
  --peer http://127.0.0.1:18102 --db "$PLAIN/biz_parity2_py" \
  --out "$FIX/result-py.json" || { echo "py driver failed"; tail -20 "$FIX/py.log"; exit 1; }
# 跨侧互认用例拿本侧 token 去 peer 验，peer 读的是 peer 库：
# py 轮跑完后 py 库已被推进（token_version 等），go 轮的跨侧
# 校验会撞版本不一致假阳性。故 go 轮前把 py 库重种子回初态，
# 与 py 轮时 go 库的初态对称。
DATABASE_URL="$BASE/biz_parity2_py" $PY "$REPO/tools/biz-parity-s2/s2_seed.py" || exit 1
DRIVER_DEBUG_OUT="$FIX/debug-go.json" \
$PY "$REPO/tools/biz-parity-s2/driver.py" --base http://127.0.0.1:18102 \
  --peer http://127.0.0.1:18101 --db "$PLAIN/biz_parity2_go" \
  --out "$FIX/result-go.json" || { echo "go driver failed"; tail -20 "$FIX/go.log"; exit 1; }

$PY "$REPO/tools/biz-parity-s2/compare.py" \
  "$FIX/result-py.json" "$FIX/result-go.json"
