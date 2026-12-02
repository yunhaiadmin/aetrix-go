#!/usr/bin/env bash
# G9c 自动续费影子验证（灰度设计稿 §4.6）：同构种子双库 +
# Go biz 引擎一轮（env 门控夹具测试驱动 processAutoRenewals）+
# Python auto_renew 引擎一轮（固定 now），compare.py 逐格比对
# 终态：扣款额、订单号形态、幂等键、失败通知文案、订阅推进、
# 未触发格零变化、全表快照全等。
#
# 环境：便携 PG 127.0.0.1:54399（未起则按 S7 口径拉起）；
# venv ~/workspace/.s7venv；cedar 参照 $CEDAR_REF。
# 只连本地隔离库，绝不碰生产库/生产影子库。
set -u
unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY all_proxy

REPO=$(cd "$(dirname "$0")/../.." && pwd)
FIX=$HOME/workspace/.parity-g9c
PY=$HOME/workspace/.s7venv/bin/python
GO=$HOME/workspace/tools/go1.27.1/bin/go
export CEDAR_REF=${CEDAR_REF:-$HOME/workspace/tmp/cedar-ref}
export TMPDIR=$HOME/workspace/.gotmp GOTMPDIR=$HOME/workspace/.gotmp
export GOCACHE=$HOME/workspace/.gocache
export GOPATH=$HOME/workspace/.gopath
export SECRET_KEY=autorenew-parity-secret
export TZ=Asia/Shanghai
mkdir -p "$FIX"

# 固定锚点：上海当前时刻截断到分钟（订单号 AR{ id }-{ 到期分钟 }
# 与窗口判定都以它为准；两边履约内部的墙钟只差数秒，比对容差内）。
FIXTURE_NOW=$(TZ=Asia/Shanghai date +%Y-%m-%dT%H:%M:00)
export FIXTURE_NOW
echo "fixture now = $FIXTURE_NOW"

# ---- 便携 PG（与 biz-parity-s7/run.sh 同口径）----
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
      $PGBIN/initdb -D "$PGDATA" --auth=trust -U postgres \
      --locale=C.UTF-8 > /tmp/g9c-initdb.log 2>&1 || { tail -5 /tmp/g9c-initdb.log; exit 1; }
  fi
  setpriv --reuid=65534 --regid=65534 --clear-groups \
    $PGBIN/pg_ctl -D "$PGDATA" -l /tmp/g9c-pg.log \
    -o "-p 54399 -h 127.0.0.1 -k $PGRUN" start || { tail -5 /tmp/g9c-pg.log; exit 1; }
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
conn = psycopg2.connect(os.environ["PLAIN"] + "/postgres")
conn.autocommit = True
cur = conn.cursor()
for name in ("autorenew_parity_go", "autorenew_parity_py"):
    cur.execute("SELECT 1 FROM pg_database WHERE datname = %s", (name,))
    if not cur.fetchone():
        cur.execute(f'CREATE DATABASE "{name}"')
conn.close()
for name in ("autorenew_parity_go", "autorenew_parity_py"):
    c2 = psycopg2.connect(os.environ["PLAIN"] + "/" + name)
    c2.autocommit = True
    c2.cursor().execute("CREATE EXTENSION IF NOT EXISTS pg_trgm")
    c2.close()
print("autorenew parity dbs ready")
EOF

# ---- 同构种子双库 ----
DATABASE_URL="$BASE/autorenew_parity_go" $PY "$REPO/tools/autorenew-parity/seed.py" || exit 1
DATABASE_URL="$BASE/autorenew_parity_py" $PY "$REPO/tools/autorenew-parity/seed.py" || exit 1

# ---- Go 侧一轮（夹具测试驱动引擎本体）----
(cd "$REPO" && AUTORENEW_PARITY_DSN="$PLAIN/autorenew_parity_go" \
  AUTORENEW_PARITY_NOW="$FIXTURE_NOW" \
  AUTORENEW_PARITY_OUT="$FIX/go-out.json" \
  $GO test ./internal/biz/ -run TestAutoRenewParityFixture -count=1 -v \
  > "$FIX/go-run.log" 2>&1) || { echo "go fixture failed"; tail -30 "$FIX/go-run.log"; exit 1; }
grep -E "go fixture|PASS|FAIL" "$FIX/go-run.log" | head -5

# ---- Python 侧一轮 ----
DATABASE_URL="$BASE/autorenew_parity_py" FIXTURE_OUT="$FIX/py-out.json" \
  $PY "$REPO/tools/autorenew-parity/py_runner.py" \
  > "$FIX/py-run.log" 2>&1 || { echo "py runner failed"; tail -30 "$FIX/py-run.log"; exit 1; }
cat "$FIX/py-run.log"

# ---- 比对 ----
$PY "$REPO/tools/autorenew-parity/compare.py" \
  --go-db "$PLAIN/autorenew_parity_go" \
  --py-db "$PLAIN/autorenew_parity_py" \
  --go-out "$FIX/go-out.json" --py-out "$FIX/py-out.json" \
  --now "$FIXTURE_NOW"
