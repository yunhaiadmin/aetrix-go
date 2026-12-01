#!/usr/bin/env bash
# S1 插件体系对拍（第 6 步）：同构种子双库 + Python 基准 harness
# 与 Go cmd/biz 双跑同一用例序列，比对状态码 + 响应体 + 终态 DB
# 快照 + TG 桩请求日志；含墓碑跨重启段（phase F）。
#
# 环境：便携 PG 127.0.0.1:54399（凭据从 .parity-s7/env.sh 派生、
# 不落盘不打印）；venv ~/workspace/.s7venv；夹具目录
# ~/workspace/.parity-s1（密钥/插件落盘/结果都在里面）。
set -u
unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY all_proxy no_proxy NO_PROXY

REPO=$(cd "$(dirname "$0")/../.." && pwd)
FIX=$HOME/workspace/.parity-s1
PY=$HOME/workspace/.s7venv/bin/python
GO=$HOME/workspace/tools/go1.27.1/bin/go
export CEDAR_REF=$HOME/workspace/tmp/cedar-ref
export TMPDIR=$HOME/workspace/.gotmp GOTMPDIR=$HOME/workspace/.gotmp
export GOCACHE=$HOME/workspace/.gocache
export SECRET_KEY=biz-parity-secret
mkdir -p "$FIX/plugins_py" "$FIX/plugins_go"

# ---- 夹具 PG：54399 无响应时在夹具目录内自举（nobody 身份，
# trust 认证；root 不能直接跑 postgres）。角色名沿用第 5 步夹具
# env 的用户名，密码在 trust 下不校验。
source $HOME/workspace/.parity-s7/env.sh
PGUSER=$(printf '%s' "$DATABASE_URL" | sed -E 's|^[^/]*//||; s|[:@].*$||')
PGBIN=$HOME/workspace/.pgsys/root/usr/lib/postgresql/16/bin
export LD_LIBRARY_PATH=$HOME/workspace/.pgsys/root/usr/lib/x86_64-linux-gnu
BOOTSTRAPPED=0
if ! $HOME/workspace/.pgsys/root/usr/lib/postgresql/16/bin/pg_isready -h 127.0.0.1 -p 54399 > /dev/null 2>&1; then
  BOOTSTRAPPED=1
  # root 不能跑 postgres、本沙箱里 nobody 又执行不了 workspace 下的
  # 二进制：把便携 PG 整树拷到 /tmp 后以 nobody 身份自举（trust）。
  PGSYS=/tmp/pgsys-s1
  if [ ! -x "$PGSYS/usr/lib/postgresql/16/bin/initdb" ]; then
    rm -rf "$PGSYS"
    cp -r $HOME/workspace/.pgsys/root "$PGSYS"
    chmod -R a+rX "$PGSYS"
  fi
  PGBIN=$PGSYS/usr/lib/postgresql/16/bin
  export LD_LIBRARY_PATH=$PGSYS/usr/lib/x86_64-linux-gnu
  # 数据目录不预建：initdb 要 chmod 自己建的目录（父级 /tmp 可写即可）。
  PGDATA=/tmp/pgdata-s1
  PGRUN=/tmp/pgrun-s1
  mkdir -p "$PGRUN"
  chmod 777 "$PGRUN"
  if [ ! -f "$PGDATA/PG_VERSION" ]; then
    rm -rf "$PGDATA"  # 清掉旧的 root 预建空目录，initdb 须自建
    setpriv --reuid=65534 --regid=65534 --clear-groups \
      $PGBIN/initdb -D "$PGDATA" --auth=trust -U postgres --locale=C.UTF-8 > /tmp/pgs1-initdb.log 2>&1 || { tail -5 /tmp/pgs1-initdb.log; exit 1; }
  fi
  setpriv --reuid=65534 --regid=65534 --clear-groups \
    $PGBIN/pg_ctl -D "$PGDATA" -l /tmp/pgs1-pg.log \
    -o "-p 54399 -h 127.0.0.1 -k $PGRUN" start || { tail -5 /tmp/pgs1-pg.log; exit 1; }
  for _ in $(seq 1 20); do
    $PGBIN/pg_isready -h 127.0.0.1 -p 54399 > /dev/null 2>&1 && break
    sleep 0.5
  done
fi
PGBIN=${PGBIN:-$HOME/workspace/.pgsys/root/usr/lib/postgresql/16/bin}
export LD_LIBRARY_PATH=${LD_LIBRARY_PATH:-$HOME/workspace/.pgsys/root/usr/lib/x86_64-linux-gnu}
# trust 集群下以 postgres 身份补建角色（老集群密码认证时静默跳过，
# 其凭据本来就通）。
$PGBIN/psql -h 127.0.0.1 -p 54399 -U postgres -d postgres -tAc \
  "SELECT 1 FROM pg_roles WHERE rolname = '$PGUSER'" 2>/dev/null | grep -q 1 || \
  $PGBIN/psql -h 127.0.0.1 -p 54399 -U postgres -d postgres -c \
  "CREATE ROLE \"$PGUSER\" LOGIN SUPERUSER" > /dev/null 2>&1 || true
BASE="postgresql+psycopg2://$PGUSER:x@127.0.0.1:54399"
export PLAIN="postgresql://$PGUSER:x@127.0.0.1:54399"
PY_DB_PY="$BASE/biz_parity_py"
PY_DB_GO="$BASE/biz_parity_go"
GO_DB_GO="$PLAIN/biz_parity_go"
DRV_DB_PY="$PLAIN/biz_parity_py"
DRV_DB_GO="$PLAIN/biz_parity_go"

$PY - <<'EOF'
import os
import psycopg2
base = os.environ["PLAIN"] + "/postgres"
conn = psycopg2.connect(base)
conn.autocommit = True
cur = conn.cursor()
for name in ("biz_parity_py", "biz_parity_go"):
    cur.execute("SELECT 1 FROM pg_database WHERE datname = %s", (name,))
    if not cur.fetchone():
        cur.execute(f'CREATE DATABASE "{name}"')
conn.close()
for name in ("biz_parity_py", "biz_parity_go"):
    c2 = psycopg2.connect(os.environ["PLAIN"] + "/" + name)
    c2.autocommit = True
    c2.cursor().execute("CREATE EXTENSION IF NOT EXISTS pg_trgm")
    c2.close()
print("parity dbs ready")
EOF

# ---- 官方签名密钥夹具（自生成，只存夹具目录） ----
if [ ! -f "$FIX/pkg_pub.txt" ]; then
  CEDAR_REF=$CEDAR_REF $PY - <<'EOF'
import os, sys
sys.path.insert(0, os.environ["CEDAR_REF"])
from backend.signing_util import generate_keypair
priv, pub = generate_keypair()
fix = os.path.expanduser("~/workspace/.parity-s1")
open(os.path.join(fix, "pkg_priv.txt"), "w").write(priv)
open(os.path.join(fix, "pkg_pub.txt"), "w").write(pub)
print("keypair generated")
EOF
fi
PUB=$(cat "$FIX/pkg_pub.txt")
PRIV=$(cat "$FIX/pkg_priv.txt")
export AETRIX_PLUGIN_OFFICIAL_PUBKEY=$PUB

# ---- 种子（双库同构） ----
DATABASE_URL=$PY_DB_PY $PY "$REPO/tools/biz-parity/biz_seed.py" || exit 1
DATABASE_URL=$PY_DB_GO $PY "$REPO/tools/biz-parity/biz_seed.py" || exit 1

# ---- 构建 Go 侧 ----
(cd "$REPO" && $GO build -o "$FIX/biz-bin" ./cmd/biz) || exit 1

# ---- 进程管理 ----
PIDS=""
cleanup() { for p in $PIDS; do kill $p 2>/dev/null; done; }
trap cleanup EXIT

start_stub() {
  PORT=18093 $PY "$REPO/tools/biz-parity/tg_stub.py" > "$FIX/stub.log" 2>&1 &
  PIDS="$PIDS $!"
}
start_py() {
  DATABASE_URL=$PY_DB_PY SECRET_KEY=$SECRET_KEY \
  AETRIX_PLUGIN_OFFICIAL_PUBKEY=$PUB AETRIX_PLUGIN_DIR="$FIX/plugins_py" \
  TG_STUB_BASE=http://127.0.0.1:18093 PORT=18091 \
  $PY "$REPO/tools/biz-parity/py_biz_harness.py" > "$FIX/py.log" 2>&1 &
  PY_PID=$!
  PIDS="$PIDS $PY_PID"
}
start_go() {
  DATABASE_URL=$GO_DB_GO SECRET_KEY=$SECRET_KEY \
  AETRIX_PLUGIN_OFFICIAL_PUBKEY=$PUB AETRIX_PLUGIN_DIR="$FIX/plugins_go" \
  TG_API_BASE=http://127.0.0.1:18093 BIZ_PARITY=1 BIZ_GO_ADDR=:18092 \
  "$FIX/biz-bin" > "$FIX/go.log" 2>&1 &
  GO_PID=$!
  PIDS="$PIDS $GO_PID"
}
wait_up() { # url
  for _ in $(seq 1 60); do
    if curl -s -o /dev/null "$1"; then return 0; fi
    sleep 0.5
  done
  echo "TIMEOUT waiting $1"; return 1
}

start_stub
start_py
start_go
wait_up http://127.0.0.1:18093/__log || exit 1
wait_up http://127.0.0.1:18091/__parity/state || { tail -30 "$FIX/py.log"; exit 1; }
wait_up http://127.0.0.1:18092/__parity/state || { tail -30 "$FIX/go.log"; exit 1; }

# ---- 主用例序列双跑 ----
$PY "$REPO/tools/biz-parity/driver.py" --base http://127.0.0.1:18091 \
  --db "$DRV_DB_PY" --stub http://127.0.0.1:18093 \
  --plugin-dir "$FIX/plugins_py" --pkg-priv "$PRIV" --pkg-pub "$PUB" \
  --out "$FIX/result-py.json" || exit 1
$PY "$REPO/tools/biz-parity/driver.py" --base http://127.0.0.1:18092 \
  --db "$DRV_DB_GO" --stub http://127.0.0.1:18093 \
  --plugin-dir "$FIX/plugins_go" --pkg-priv "$PRIV" --pkg-pub "$PUB" \
  --out "$FIX/result-go.json" || exit 1

# ---- Phase F：墓碑后双侧重启、验不复活 ----
$PY "$REPO/tools/biz-parity/driver.py" --base http://127.0.0.1:18091 \
  --db "$DRV_DB_PY" --stub http://127.0.0.1:18093 \
  --plugin-dir "$FIX/plugins_py" --pkg-priv "$PRIV" --pkg-pub "$PUB" \
  --out "$FIX/result-py-fpre.json" --phase-f-pre || exit 1
$PY "$REPO/tools/biz-parity/driver.py" --base http://127.0.0.1:18092 \
  --db "$DRV_DB_GO" --stub http://127.0.0.1:18093 \
  --plugin-dir "$FIX/plugins_go" --pkg-priv "$PRIV" --pkg-pub "$PUB" \
  --out "$FIX/result-go-fpre.json" --phase-f-pre || exit 1

kill $PY_PID $GO_PID 2>/dev/null
sleep 1
start_py
start_go
wait_up http://127.0.0.1:18091/__parity/state || exit 1
wait_up http://127.0.0.1:18092/__parity/state || exit 1

$PY "$REPO/tools/biz-parity/driver.py" --base http://127.0.0.1:18091 \
  --db "$DRV_DB_PY" --stub http://127.0.0.1:18093 \
  --plugin-dir "$FIX/plugins_py" --pkg-priv "$PRIV" --pkg-pub "$PUB" \
  --out "$FIX/result-py-f.json" --phase-f || exit 1
$PY "$REPO/tools/biz-parity/driver.py" --base http://127.0.0.1:18092 \
  --db "$DRV_DB_GO" --stub http://127.0.0.1:18093 \
  --plugin-dir "$FIX/plugins_go" --pkg-priv "$PRIV" --pkg-pub "$PUB" \
  --out "$FIX/result-go-f.json" --phase-f || exit 1

# ---- 比对 ----
$PY "$REPO/tools/biz-parity/compare.py" \
  "$FIX/result-py-fpre.json" "$FIX/result-go-fpre.json" || exit 1
$PY "$REPO/tools/biz-parity/compare.py" \
  "$FIX/result-py.json" "$FIX/result-go.json" \
  "$FIX/result-py-f.json" "$FIX/result-go-f.json"
