#!/usr/bin/env bash
# S6 管理端非经济面对拍（第 6 步 S6）：同构种子双库 + Python
# 基准 harness（挂现行路由 + 假 TMDB）与 Go cmd/biz 双跑同一
# 用例序列（driver.py），比对端点返回 + 终态 DB 快照。
# Redis 走自写 fake_redis.py（两侧同连，阶段间重启清空）。
#
# 环境：便携 PG 127.0.0.1:54399（与 S1–S4 同一夹具集群）；
# venv ~/workspace/.s7venv；夹具目录 ~/workspace/.parity-s6。
# 阶段间重启两侧服务 + 假 Redis：清 Python store 60s TTL 缓存与
# 进程内状态，保证每阶段冷读。
set -u
unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY all_proxy no_proxy NO_PROXY

REPO=$(cd "$(dirname "$0")/../.." && pwd)
FIX=$HOME/workspace/.parity-s6
PY=$HOME/workspace/.s7venv/bin/python
GO=$HOME/workspace/tools/go1.27.1/bin/go
export CEDAR_REF=$HOME/workspace/tmp/cedar-ref
export TMPDIR=$HOME/workspace/.gotmp GOTMPDIR=$HOME/workspace/.gotmp
export GOCACHE=$HOME/workspace/.gocache
export GOPATH=$HOME/workspace/.gopath
export SECRET_KEY=biz-parity-secret
export TZ=Asia/Shanghai
export REDIS_URL=redis://127.0.0.1:6399/0
export AETRIX_ROLE=api
export NODE_KEY=node-a
export AETRIX_APP_VERSION=2.54.0
export REDIS_ENABLED=true
mkdir -p "$FIX"
# S6 追加：SA 夹具目录（sa-status 与 quota-dashboard 两侧同指）＋
# 额度驾驶舱开关开启。
export RCLONE_SA_DIR="$FIX/sa"
export QUOTA_DASHBOARD_ENABLED=1
mkdir -p "$RCLONE_SA_DIR"
printf '{}' > "$RCLONE_SA_DIR/sa-001.json"
printf '{}' > "$RCLONE_SA_DIR/sa-002.json"
printf '{}' > "$RCLONE_SA_DIR/sa-003.json"
printf '{"index": 1}' > "$RCLONE_SA_DIR/.sa_rotation.json"

source $HOME/workspace/.parity-s7/env.sh
# env.sh 是 S7 对拍的环境（REDIS_URL/SECRET_KEY 指向它自己的
# 夹具），S6 必须在 source 之后重新钉回自己的值。
export REDIS_URL=redis://127.0.0.1:6399/0
export SECRET_KEY=biz-parity-secret
export AETRIX_APP_VERSION=2.54.0
export REDIS_ENABLED=true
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
      $PGBIN/initdb -D "$PGDATA" --auth=trust -U postgres --locale=C.UTF-8 > /tmp/pgs5-initdb.log 2>&1 || { tail -5 /tmp/pgs5-initdb.log; exit 1; }
  fi
  setpriv --reuid=65534 --regid=65534 --clear-groups \
    $PGBIN/pg_ctl -D "$PGDATA" -l /tmp/pgs5-pg.log \
    -o "-p 54399 -h 127.0.0.1 -k $PGRUN" start || { tail -5 /tmp/pgs5-pg.log; exit 1; }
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
for name in ("biz_parity6_py", "biz_parity6_go"):
    cur.execute("SELECT 1 FROM pg_database WHERE datname = %s", (name,))
    if not cur.fetchone():
        cur.execute(f'CREATE DATABASE "{name}"')
conn.close()
for name in ("biz_parity6_py", "biz_parity6_go"):
    c2 = psycopg2.connect(os.environ["PLAIN"] + "/" + name)
    c2.autocommit = True
    c2.cursor().execute("CREATE EXTENSION IF NOT EXISTS pg_trgm")
    c2.close()
print("parity6 dbs ready")
EOF

DATABASE_URL="$BASE/biz_parity6_py" $PY "$REPO/tools/biz-parity-s6/s6_seed.py" || exit 1
DATABASE_URL="$BASE/biz_parity6_go" $PY "$REPO/tools/biz-parity-s6/s6_seed.py" || exit 1

(cd "$REPO" && $GO build -o "$FIX/biz-bin" ./cmd/biz) || exit 1

PIDS=""
cleanup() { for p in $PIDS; do kill $p 2>/dev/null; done; }
trap cleanup EXIT

PHASE=${PHASE:-1}
start_stack() {
  PORT=6399 $PY "$REPO/tools/biz-parity-s6/fake_redis.py" > "$FIX/redis$PHASE.log" 2>&1 &
  PIDS="$PIDS $!"
  # 先等假 Redis 真正监听再起服务：否则 py 进程启动期的首个
  # redis_call 会撞连接拒绝、把 database 的 Redis 熔断器张开，
  # 罩住随后一分钟内的 cache 读（dashboard probe 曾中招）
  for _ in $(seq 1 40); do
    if $PY -c "import socket; socket.create_connection(('127.0.0.1', 6399), 0.25).close()" 2>/dev/null; then break; fi
    sleep 0.25
  done
  DATABASE_URL="$BASE/biz_parity6_py" \
    PORT=18121 EMBY_IMAGE_DIR="$FIX/images-py" \
    $PY "$REPO/tools/biz-parity-s6/py_s6_harness.py" \
    > "$FIX/py$PHASE.log" 2>&1 &
  PIDS="$PIDS $!"
  DATABASE_URL="$PLAIN/biz_parity6_go" \
    BIZ_PARITY=1 BIZ_GO_ADDR=:18122 \
    EMBY_IMAGE_DIR="$FIX/images-go" \
    "$FIX/biz-bin" > "$FIX/go$PHASE.log" 2>&1 &
  PIDS="$PIDS $!"
}
stop_stack() {
  for p in $PIDS; do kill $p 2>/dev/null; done
  PIDS=""
  sleep 1
}
wait_up() {
  for _ in $(seq 1 80); do
    if curl -s -o /dev/null "$1"; then return 0; fi
    sleep 0.5
  done
  echo "TIMEOUT waiting $1"; return 1
}

PHASE=1 start_stack
wait_up http://127.0.0.1:18121/__parity/state || { tail -30 "$FIX/py1.log"; exit 1; }
wait_up http://127.0.0.1:18122/__parity/state || { tail -30 "$FIX/go1.log"; exit 1; }
sleep 1

$PY "$REPO/tools/biz-parity-s6/driver.py" --base http://127.0.0.1:18121 \
  --db "$PLAIN/biz_parity6_py" \
  --out "$FIX/result-py.json" || { echo "py driver failed"; tail -20 "$FIX/py1.log"; exit 1; }

stop_stack
PHASE=2 start_stack
wait_up http://127.0.0.1:18121/__parity/state || { tail -30 "$FIX/py2.log"; exit 1; }
wait_up http://127.0.0.1:18122/__parity/state || { tail -30 "$FIX/go2.log"; exit 1; }
sleep 1

$PY "$REPO/tools/biz-parity-s6/driver.py" --base http://127.0.0.1:18122 \
  --db "$PLAIN/biz_parity6_go" \
  --out "$FIX/result-go.json" || { echo "go driver failed"; tail -20 "$FIX/go2.log"; exit 1; }

$PY "$REPO/tools/biz-parity-s6/compare.py" \
  "$FIX/result-py.json" "$FIX/result-go.json"
