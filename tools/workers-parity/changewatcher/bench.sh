#!/bin/sh
# changewatcher 基准：放量树（远程 1500 文件 + 本地 200 新文件）
# 单轮基线列举+快照落库耗时。前置同 rerun.sh。
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=$(cd "$HERE/../../.." && pwd)
WORK=/tmp/cw-bench
PY=/data/home/smoke-venv/bin/python
PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^POSTGRES_PASSWORD=//p')
PY_DB="postgresql://repro:${PW}@localhost:54399/workers_changewatcher_py"
GO_DB="postgresql://repro:${PW}@localhost:54399/workers_changewatcher_go"
for db in workers_changewatcher_py workers_changewatcher_go; do
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db" >/dev/null
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
done
rm -rf "$WORK"
mkdir -p "$WORK/fixture" "$WORK/sa" "$WORK/media/libA"
i=1
while [ $i -le 200 ]; do
  printf 'x' > "$WORK/media/libA/f$i.mkv"
  i=$((i + 1))
done
export CEDAR_REF="${CEDAR_REF:-/data/home/gate-shell-repo}"
export FIXTURE_DIR="$WORK/fixture"
export MEDIA_DIR="$WORK/media"
export SA_DIR="$WORK/sa"
export FAKE_BASE="http://127.0.0.1:18765"
export RC_URL="http://127.0.0.1:18766"
export REDIS_ADDR="127.0.0.1:18767"

"$PY" "$HERE/gen_sa.py" "$WORK/sa" >/dev/null
DATABASE_URL="${PY_DB}" "$PY" "$HERE/bench_seed.py"
DATABASE_URL="${GO_DB}" "$PY" "$HERE/bench_seed.py"
cp "$WORK/fixture/rc_tree.json" "$WORK/rc_tree.bak.json"
cp "$WORK/fixture/drive_tree.json" "$WORK/drive_tree.bak.json"

"$PY" "$HERE/fake_drive.py" 18765 "$WORK/fixture/drive_tree.json" &
FD=$!
"$PY" "$HERE/fake_rc.py" 18766 "$WORK/fixture/rc_tree.json" &
FC=$!
"$PY" "$HERE/fake_redis.py" 18767 &
FR=$!
trap 'kill $FD $FC $FR 2>/dev/null || true' EXIT
sleep 1

echo "== bench python =="
MOUNT_LIST_CACHE_SECONDS=0 DATABASE_URL="${PY_DB}" "$PY" "$HERE/bench.py"

echo "== bench go =="
cp "$WORK/rc_tree.bak.json" "$WORK/fixture/rc_tree.json"
cp "$WORK/drive_tree.bak.json" "$WORK/fixture/drive_tree.json"
(cd "$ROOT" && /usr/local/bin/go build -o "$WORK/godriver" ./tools/workers-parity/changewatcher/godriver)
DATABASE_URL="${GO_DB}" BENCH=1 "$WORK/godriver"
