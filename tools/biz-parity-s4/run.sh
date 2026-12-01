#!/usr/bin/env bash
# S4 通知 + TG 本体对拍（第 6 步 E 簇）：同构种子双库 + Python
# 基准 harness（内挂假 TG / 假 seek.li / 假 webhook，httpx 改道）
# 与 Go cmd/biz 双跑同一用例序列（driver.py），比对端点返回 +
# 假服务捕获 + SMTP 报文 + 终态 DB 快照。
#
# 环境：便携 PG 127.0.0.1:54399（与 S1/S2/S3 同一夹具集群）；
# venv ~/workspace/.s7venv；夹具目录 ~/workspace/.parity-s4。
# 假 SMTP：本地 CA 现签证书（SAN=IP:127.0.0.1），两侧进程以
# SSL_CERT_FILE 信任（Python OpenSSL 与 Go x509 均 honoring）。
set -u
unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY all_proxy no_proxy NO_PROXY

REPO=$(cd "$(dirname "$0")/../.." && pwd)
FIX=$HOME/workspace/.parity-s4
PY=$HOME/workspace/.s7venv/bin/python
GO=$HOME/workspace/tools/go1.27.1/bin/go
export CEDAR_REF=$HOME/workspace/tmp/cedar-ref
export TMPDIR=$HOME/workspace/.gotmp GOTMPDIR=$HOME/workspace/.gotmp
export GOCACHE=$HOME/workspace/.gocache
export GOPATH=$HOME/workspace/.gopath
export SECRET_KEY=biz-parity-secret
export TZ=Asia/Shanghai
export REDIS_URL=redis://127.0.0.1:6399/0
mkdir -p "$FIX"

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
      $PGBIN/initdb -D "$PGDATA" --auth=trust -U postgres --locale=C.UTF-8 > /tmp/pgs4-initdb.log 2>&1 || { tail -5 /tmp/pgs4-initdb.log; exit 1; }
  fi
  setpriv --reuid=65534 --regid=65534 --clear-groups \
    $PGBIN/pg_ctl -D "$PGDATA" -l /tmp/pgs4-pg.log \
    -o "-p 54399 -h 127.0.0.1 -k $PGRUN" start || { tail -5 /tmp/pgs4-pg.log; exit 1; }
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
for name in ("biz_parity4_py", "biz_parity4_go"):
    cur.execute("SELECT 1 FROM pg_database WHERE datname = %s", (name,))
    if not cur.fetchone():
        cur.execute(f'CREATE DATABASE "{name}"')
conn.close()
for name in ("biz_parity4_py", "biz_parity4_go"):
    c2 = psycopg2.connect(os.environ["PLAIN"] + "/" + name)
    c2.autocommit = True
    c2.cursor().execute("CREATE EXTENSION IF NOT EXISTS pg_trgm")
    c2.close()
print("parity4 dbs ready")
EOF

# ---- 本地 CA + SMTP 证书 ----
if [ ! -f "$FIX/ca.pem" ]; then
  openssl req -x509 -newkey rsa:2048 -keyout "$FIX/ca-key.pem" \
    -out "$FIX/ca.pem" -days 3650 -nodes -subj "/CN=aetrix-parity-ca" 2>/dev/null
  openssl req -newkey rsa:2048 -keyout "$FIX/smtp-key.pem" \
    -out "$FIX/smtp.csr" -nodes -subj "/CN=localhost" 2>/dev/null
  printf 'subjectAltName=IP:127.0.0.1,DNS:localhost\n' > "$FIX/smtp-ext.cnf"
  openssl x509 -req -in "$FIX/smtp.csr" -CA "$FIX/ca.pem" \
    -CAkey "$FIX/ca-key.pem" -CAcreateserial -out "$FIX/smtp-cert.pem" \
    -days 3650 -extfile "$FIX/smtp-ext.cnf" 2>/dev/null
fi
export SSL_CERT_FILE=$FIX/ca.pem

DATABASE_URL=$BASE/biz_parity4_py $PY "$REPO/tools/biz-parity-s4/s4_seed.py" || exit 1
DATABASE_URL=$BASE/biz_parity4_go $PY "$REPO/tools/biz-parity-s4/s4_seed.py" || exit 1

(cd "$REPO" && $GO build -o "$FIX/biz-bin" ./cmd/biz) || exit 1

PIDS=""
cleanup() { for p in $PIDS; do kill $p 2>/dev/null; done; }
trap cleanup EXIT

rm -f "$FIX/smtp.jsonl"
SMTP_LOG=$FIX/smtp.jsonl SMTP_PORT=465 \
  SMTP_CERT=$FIX/smtp-cert.pem SMTP_KEY=$FIX/smtp-key.pem \
  $PY "$REPO/tools/biz-parity-s4/fake_smtp.py" > "$FIX/smtp.log" 2>&1 &
PIDS="$PIDS $!"

DATABASE_URL=$BASE/biz_parity4_py \
  PORT=18111 $PY "$REPO/tools/biz-parity-s4/py_s4_harness.py" \
  > "$FIX/py.log" 2>&1 &
PIDS="$PIDS $!"
DATABASE_URL=$PLAIN/biz_parity4_go \
  BIZ_PARITY=1 BIZ_GO_ADDR=:18112 \
  TZ=Asia/Shanghai TG_API_BASE=http://127.0.0.1:18111/fake-tg \
  SEEKLI_API_BASE=http://127.0.0.1:18111/fake-seekli \
  AETRIX_TG_FONT_DIR=$CEDAR_REF/backend/assets/fonts \
  AETRIX_TG_ASSETS_DIR=$CEDAR_REF/backend/tg_bot/assets \
  "$FIX/biz-bin" > "$FIX/go.log" 2>&1 &
PIDS="$PIDS $!"

wait_up() {
  for _ in $(seq 1 80); do
    if curl -s -o /dev/null "$1"; then return 0; fi
    sleep 0.5
  done
  echo "TIMEOUT waiting $1"; return 1
}
wait_up http://127.0.0.1:18111/__parity/state || { tail -30 "$FIX/py.log"; exit 1; }
wait_up http://127.0.0.1:18112/__parity/state || { tail -30 "$FIX/go.log"; exit 1; }
sleep 1

$PY "$REPO/tools/biz-parity-s4/driver.py" --base http://127.0.0.1:18111 \
  --db "$PLAIN/biz_parity4_py" --fakedb "$PLAIN/biz_parity4_py" \
  --smtplog "$FIX/smtp.jsonl" \
  --out "$FIX/result-py.json" || { echo "py driver failed"; tail -20 "$FIX/py.log"; exit 1; }
DATABASE_URL=$BASE/biz_parity4_py $PY "$REPO/tools/biz-parity-s4/s4_seed.py"
DATABASE_URL=$BASE/biz_parity4_go $PY "$REPO/tools/biz-parity-s4/s4_seed.py"
rm -f "$FIX/smtp.jsonl"
$PY "$REPO/tools/biz-parity-s4/driver.py" --base http://127.0.0.1:18112 \
  --db "$PLAIN/biz_parity4_go" --fakedb "$PLAIN/biz_parity4_py" \
  --smtplog "$FIX/smtp.jsonl" \
  --out "$FIX/result-go.json" || { echo "go driver failed"; tail -20 "$FIX/go.log"; exit 1; }

$PY "$REPO/tools/biz-parity-s4/compare.py" \
  "$FIX/result-py.json" "$FIX/result-go.json"
