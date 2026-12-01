#!/usr/bin/env bash
# S3 求片与外部服务对拍（第 6 步）：同构种子双库 + Python 基准
# harness（内挂假 MP/qB/EA/Emby/TMDB）与 Go cmd/biz 双跑同一
# 用例序列（driver.py），比对状态码 + 响应体 + 派生事实 +
# 终态 DB 快照 + 假服务请求日志。
#
# 环境：便携 PG 127.0.0.1:54399（与 S1/S2 同一夹具集群）；
# venv ~/workspace/.s7venv；夹具目录 ~/workspace/.parity-s3。
set -u
unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY all_proxy no_proxy NO_PROXY

REPO=$(cd "$(dirname "$0")/../.." && pwd)
FIX=$HOME/workspace/.parity-s3
PY=$HOME/workspace/.s7venv/bin/python
GO=$HOME/workspace/tools/go1.27.1/bin/go
export CEDAR_REF=$HOME/workspace/tmp/cedar-ref
export TMPDIR=$HOME/workspace/.gotmp GOTMPDIR=$HOME/workspace/.gotmp
export GOCACHE=$HOME/workspace/.gocache
export GOPATH=$HOME/workspace/.gopath
export SECRET_KEY=biz-parity-secret
export TRUSTED_PROXIES=127.0.0.1
# 对拍口径钉死在单体模式（无 Redis 桥）：env.sh 的 REDIS_URL 指向
# 16399，若本机恰有 Redis 在跑，Go 侧会走桥接 view=db、Python
# harness（未初始化 database.redis_client）仍回 panel，产生假分歧。
# 钉到死端口，两边都走进程内队列口径；桥接模式的同键同载荷已由
# 代码同构保证（DV-56），不在本 harness 覆盖内。
export REDIS_URL=redis://127.0.0.1:6399/0
export STORE_ENABLED=1
export NODE_SHARED_SECRET=parity-node-secret
export TMDB_API_BASE=http://127.0.0.1:18111/fake-tmdb
export MOUNT_RCLONE_CONF=$FIX/rclone.conf
mkdir -p "$FIX"
rm -f "$FIX/rclone.conf" "$FIX"/rclone-*.conf

source $HOME/workspace/.parity-s7/env.sh
PGUSER=$(printf '%s' "$DATABASE_URL" | cut -d/ -f3 | cut -d: -f2 | cut -d@ -f1)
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
      $PGBIN/initdb -D "$PGDATA" --auth=trust -U postgres --locale=C.UTF-8 > /tmp/pgs3-initdb.log 2>&1 || { tail -5 /tmp/pgs3-initdb.log; exit 1; }
  fi
  setpriv --reuid=65534 --regid=65534 --clear-groups \
    $PGBIN/pg_ctl -D "$PGDATA" -l /tmp/pgs3-pg.log \
    -o "-p 54399 -h 127.0.0.1 -k $PGRUN" start || { tail -5 /tmp/pgs3-pg.log; exit 1; }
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
for name in ("biz_parity3_py", "biz_parity3_go"):
    cur.execute("SELECT 1 FROM pg_database WHERE datname = %s", (name,))
    if not cur.fetchone():
        cur.execute(f'CREATE DATABASE "{name}"')
conn.close()
for name in ("biz_parity3_py", "biz_parity3_go"):
    c2 = psycopg2.connect(os.environ["PLAIN"] + "/" + name)
    c2.autocommit = True
    c2.cursor().execute("CREATE EXTENSION IF NOT EXISTS pg_trgm")
    c2.close()
print("parity3 dbs ready")
EOF

DATABASE_URL=$BASE/biz_parity3_py $PY "$REPO/tools/biz-parity-s3/s3_seed.py" || exit 1
DATABASE_URL=$BASE/biz_parity3_go $PY "$REPO/tools/biz-parity-s3/s3_seed.py" || exit 1

(cd "$REPO" && $GO build -o "$FIX/biz-bin" ./cmd/biz) || exit 1

PIDS=""
cleanup() { for p in $PIDS; do kill $p 2>/dev/null; done; }
trap cleanup EXIT

DATABASE_URL=$BASE/biz_parity3_py \
  PORT=18111 $PY "$REPO/tools/biz-parity-s3/py_s3_harness.py" \
  > "$FIX/py.log" 2>&1 &
PIDS="$PIDS $!"
DATABASE_URL=$PLAIN/biz_parity3_go \
  BIZ_PARITY=1 BIZ_GO_ADDR=:18112 \
  "$FIX/biz-bin" > "$FIX/go.log" 2>&1 &
PIDS="$PIDS $!"

wait_up() {
  for _ in $(seq 1 60); do
    if curl -s -o /dev/null "$1"; then return 0; fi
    sleep 0.5
  done
  echo "TIMEOUT waiting $1"; return 1
}
wait_up http://127.0.0.1:18111/__parity/state || { tail -30 "$FIX/py.log"; exit 1; }
wait_up http://127.0.0.1:18112/__parity/state || { tail -30 "$FIX/go.log"; exit 1; }

DRIVER_DEBUG_OUT="$FIX/debug-py.json" \
$PY "$REPO/tools/biz-parity-s3/driver.py" --base http://127.0.0.1:18111 \
  --db "$PLAIN/biz_parity3_py" --fakedb "$PLAIN/biz_parity3_py" \
  --out "$FIX/result-py.json" || { echo "py driver failed"; tail -20 "$FIX/py.log"; exit 1; }
DATABASE_URL=$BASE/biz_parity3_py $PY "$REPO/tools/biz-parity-s3/s3_seed.py"
rm -f "$FIX/rclone.conf" "$FIX"/rclone-*.conf
DRIVER_DEBUG_OUT="$FIX/debug-go.json" \
$PY "$REPO/tools/biz-parity-s3/driver.py" --base http://127.0.0.1:18112 \
  --db "$PLAIN/biz_parity3_go" --fakedb "$PLAIN/biz_parity3_py" \
  --out "$FIX/result-go.json" || { echo "go driver failed"; tail -20 "$FIX/go.log"; exit 1; }

$PY "$REPO/tools/biz-parity-s3/compare.py" \
  "$FIX/result-py.json" "$FIX/result-go.json"
