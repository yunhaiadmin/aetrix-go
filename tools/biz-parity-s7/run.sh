#!/usr/bin/env bash
# S7 账本核心写面对拍（第 6 步 S7）：同构种子双库 + Python
# 基准 harness 与 Go cmd/biz 双跑同一用例序列（driver.py），
# 比对端点返回 + 终态 DB 快照（wallet_ledger 哈希链逐行）。
# 阶段三：影子模式证明——精选确定性操作流先在 Python 侧执行，
# 再由 cmd/ledger-shadow 重放到影子库（Go），逐行 diff 须为 0。
#
# 环境：便携 PG 127.0.0.1:54399；venv ~/workspace/.s7venv；
# 夹具目录 ~/workspace/.parity-s7（与 .parity-s7/env.sh 共存）。
# 阶段间重启两侧服务 + 假 Redis 清进程内状态。
set -u
unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY all_proxy no_proxy NO_PROXY

REPO=$(cd "$(dirname "$0")/../.." && pwd)
FIX=$HOME/workspace/.parity-s7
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
export SERIES_FOLLOW_ENABLED=1
mkdir -p "$FIX"
# SA 轮换夹具：单 SA 文件（步长恒 1、选中恒定）+ 两侧各自的
# rclone.conf 副本（状态文件落在 conf 同目录，互不干扰）。
export RCLONE_SA_DIR="$FIX/sa-files"
mkdir -p "$RCLONE_SA_DIR" "$FIX/sa-py" "$FIX/sa-go"
printf '{}' > "$RCLONE_SA_DIR/sa-001.json"
for side in py go; do
  printf '[drive]\ntype = drive\nservice_account_file_path = /old/sa-dir\n\n[oauth]\ntype = drive\ntoken = {"access_token": "x"}\n' \
    > "$FIX/sa-$side/rclone.conf"
  printf '{"index": 0}' > "$FIX/sa-$side/.sa_rotation.json"
done

source $HOME/workspace/.parity-s7/env.sh
export REDIS_URL=redis://127.0.0.1:6399/0
export SECRET_KEY=biz-parity-secret
export AETRIX_APP_VERSION=2.54.0
export REDIS_ENABLED=true
export SERIES_FOLLOW_ENABLED=1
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
for name in ("biz_parity7_py", "biz_parity7_go", "biz_parity7_py2",
             "biz_parity7_shadow"):
    cur.execute("SELECT 1 FROM pg_database WHERE datname = %s", (name,))
    if not cur.fetchone():
        cur.execute(f'CREATE DATABASE "{name}"')
conn.close()
for name in ("biz_parity7_py", "biz_parity7_go", "biz_parity7_py2",
             "biz_parity7_shadow"):
    c2 = psycopg2.connect(os.environ["PLAIN"] + "/" + name)
    c2.autocommit = True
    c2.cursor().execute("CREATE EXTENSION IF NOT EXISTS pg_trgm")
    c2.close()
print("parity7 dbs ready")
EOF

for db in biz_parity7_py biz_parity7_go biz_parity7_py2 biz_parity7_shadow; do
  DATABASE_URL="$BASE/$db" $PY "$REPO/tools/biz-parity-s7/s7_seed.py" || exit 1
done

(cd "$REPO" && $GO build -o "$FIX/biz-bin" ./cmd/biz) || exit 1
(cd "$REPO" && $GO build -o "$FIX/ledger-shadow-bin" ./cmd/ledger-shadow) || exit 1

PIDS=""
cleanup() { for p in $PIDS; do kill $p 2>/dev/null; done; }
trap cleanup EXIT

PHASE=${PHASE:-1}
start_stack() {
  PORT=6399 $PY "$REPO/tools/biz-parity-s7/fake_redis.py" > "$FIX/redis$PHASE.log" 2>&1 &
  PIDS="$PIDS $!"
  for _ in $(seq 1 40); do
    if $PY -c "import socket; socket.create_connection(('127.0.0.1', 6399), 0.25).close()" 2>/dev/null; then break; fi
    sleep 0.25
  done
  DATABASE_URL="$BASE/biz_parity7_py" \
    PORT=18121 EMBY_IMAGE_DIR="$FIX/images-py" \
    MOUNT_RCLONE_CONF="$FIX/sa-py/rclone.conf" \
    $PY "$REPO/tools/biz-parity-s7/py_s7_harness.py" \
    > "$FIX/py$PHASE.log" 2>&1 &
  PIDS="$PIDS $!"
  DATABASE_URL="$PLAIN/biz_parity7_go" \
    BIZ_PARITY=1 BIZ_GO_ADDR=:18122 \
    EMBY_IMAGE_DIR="$FIX/images-go" \
    MOUNT_RCLONE_CONF="$FIX/sa-go/rclone.conf" \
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

SA_FIX_DIR="$FIX/sa-py" $PY "$REPO/tools/biz-parity-s7/driver.py" \
  --base http://127.0.0.1:18121 \
  --db "$PLAIN/biz_parity7_py" \
  --out "$FIX/result-py.json" || { echo "py driver failed"; tail -20 "$FIX/py1.log"; exit 1; }

stop_stack
PHASE=2 start_stack
wait_up http://127.0.0.1:18121/__parity/state || { tail -30 "$FIX/py2.log"; exit 1; }
wait_up http://127.0.0.1:18122/__parity/state || { tail -30 "$FIX/go2.log"; exit 1; }
sleep 1

SA_FIX_DIR="$FIX/sa-go" $PY "$REPO/tools/biz-parity-s7/driver.py" \
  --base http://127.0.0.1:18122 \
  --db "$PLAIN/biz_parity7_go" \
  --out "$FIX/result-go.json" || { echo "go driver failed"; tail -20 "$FIX/go2.log"; exit 1; }

$PY "$REPO/tools/biz-parity-s7/compare.py" \
  "$FIX/result-py.json" "$FIX/result-go.json" || exit 1

# ---------- 阶段三：影子模式零差异证明 ----------
stop_stack
PHASE=3
PORT=6399 $PY "$REPO/tools/biz-parity-s7/fake_redis.py" > "$FIX/redis3.log" 2>&1 &
PIDS="$PIDS $!"
for _ in $(seq 1 40); do
  if $PY -c "import socket; socket.create_connection(('127.0.0.1', 6399), 0.25).close()" 2>/dev/null; then break; fi
  sleep 0.25
done
DATABASE_URL="$BASE/biz_parity7_py2" \
  PORT=18121 EMBY_IMAGE_DIR="$FIX/images-py2" \
  MOUNT_RCLONE_CONF="$FIX/sa-py/rclone.conf" \
  $PY "$REPO/tools/biz-parity-s7/py_s7_harness.py" \
  > "$FIX/py3.log" 2>&1 &
PIDS="$PIDS $!"
wait_up http://127.0.0.1:18121/__parity/state || { tail -30 "$FIX/py3.log"; exit 1; }
sleep 1

$PY "$REPO/tools/biz-parity-s7/shadow_driver.py" \
  --base http://127.0.0.1:18121 \
  --ops "$FIX/ops.jsonl" || { echo "shadow driver failed"; tail -20 "$FIX/py3.log"; exit 1; }

DATABASE_URL="$PLAIN/biz_parity7_py2" \
  LEDGER_SHADOW_DATABASE_URL="$PLAIN/biz_parity7_shadow" \
  SECRET_KEY=biz-parity-secret LEDGER_SHADOW_FORCE=1 \
  SERIES_FOLLOW_ENABLED=1 \
  "$FIX/ledger-shadow-bin" -ts date "$FIX/ops.jsonl" || {
    echo "SHADOW DIFF FAILED"; exit 1; }
echo "SHADOW OK: zero diff"
