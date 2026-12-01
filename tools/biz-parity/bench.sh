#!/usr/bin/env bash
# S1 基准跑：起双侧服务（同 run.sh 的夹具 PG/种子），只跑 bench.py。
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

# 复用 run.sh 的自举段：直接 source 不便，改为要求 PG 已在跑
# （run.sh 跑过一次即已自举）；没在跑先提示。
PGBIN=$HOME/workspace/.pgsys/root/usr/lib/postgresql/16/bin
export LD_LIBRARY_PATH=$HOME/workspace/.pgsys/root/usr/lib/x86_64-linux-gnu
$PGBIN/pg_isready -h 127.0.0.1 -p 54399 > /dev/null 2>&1 || {
  echo "fixture PG not running; run run.sh once first"; exit 1; }

source $HOME/workspace/.parity-s7/env.sh
PGUSER=$(printf '%s' "$DATABASE_URL" | sed -E 's|^[^/]*//||; s|[:@].*$||')
BASE="postgresql+psycopg2://$PGUSER:x@127.0.0.1:54399"
PLAIN="postgresql://$PGUSER:x@127.0.0.1:54399"
PUB=$(cat "$FIX/pkg_pub.txt")
export AETRIX_PLUGIN_OFFICIAL_PUBKEY=$PUB

DATABASE_URL="$BASE/biz_parity_py" $PY "$REPO/tools/biz-parity/biz_seed.py" || exit 1
DATABASE_URL="$BASE/biz_parity_go" $PY "$REPO/tools/biz-parity/biz_seed.py" || exit 1
(cd "$REPO" && $GO build -o "$FIX/biz-bin" ./cmd/biz) || exit 1

PIDS=""
cleanup() { for p in $PIDS; do kill $p 2>/dev/null; done; }
trap cleanup EXIT

PORT=18093 $PY "$REPO/tools/biz-parity/tg_stub.py" > "$FIX/stub.log" 2>&1 &
PIDS="$PIDS $!"
DATABASE_URL="$BASE/biz_parity_py" SECRET_KEY=$SECRET_KEY \
AETRIX_PLUGIN_OFFICIAL_PUBKEY=$PUB AETRIX_PLUGIN_DIR="$FIX/plugins_py" \
TG_STUB_BASE=http://127.0.0.1:18093 PORT=18091 \
$PY "$REPO/tools/biz-parity/py_biz_harness.py" > "$FIX/py.log" 2>&1 &
PIDS="$PIDS $!"
DATABASE_URL="$PLAIN/biz_parity_go" SECRET_KEY=$SECRET_KEY \
AETRIX_PLUGIN_OFFICIAL_PUBKEY=$PUB AETRIX_PLUGIN_DIR="$FIX/plugins_go" \
TG_API_BASE=http://127.0.0.1:18093 BIZ_PARITY=1 BIZ_GO_ADDR=:18092 \
"$FIX/biz-bin" > "$FIX/go.log" 2>&1 &
PIDS="$PIDS $!"

for url in http://127.0.0.1:18091/__parity/state http://127.0.0.1:18092/__parity/state; do
  for _ in $(seq 1 60); do
    curl -s -o /dev/null "$url" && break
    sleep 0.5
  done
done

cd "$REPO/tools/biz-parity" && $PY bench.py http://127.0.0.1:18091 http://127.0.0.1:18092
