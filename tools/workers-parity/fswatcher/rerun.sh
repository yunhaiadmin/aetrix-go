#!/bin/sh
# fswatcher 对拍一键复跑（在测试机 muse 上）。
# 前置：pg-repro 容器在跑（0.0.0.0:54399），cedar-stack 克隆在
# /data/home/gate-shell-repo，smoke-venv 有 cedar 依赖。
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=$(cd "$HERE/../../.." && pwd)
WORK=/tmp/fw-parity
PY=/data/home/smoke-venv/bin/python
PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^POSTGRES_PASSWORD=//p')
PY_DB="postgresql://repro:${PW}@localhost:54399/workers_fswatcher_py"
GO_DB="postgresql://repro:${PW}@localhost:54399/workers_fswatcher_go"
for db in workers_fswatcher_py workers_fswatcher_go; do
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db" >/dev/null
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
done
rm -rf "$WORK"
mkdir -p "$WORK/media/libA/sub1" "$WORK/media/libB" "$WORK/media/libD"
i=1
while [ $i -le 150 ]; do
  mkdir -p "$WORK/media/libD/sub$i"
  i=$((i + 1))
done
export CEDAR_REF="${CEDAR_REF:-/data/home/gate-shell-repo}"
export MEDIA_DIR="$WORK/media"
export REDIS_ADDR="127.0.0.1:18764"
export FS_WATCH_MAX_SUBDIRS=100

echo "== seed both sides =="
DATABASE_URL="${PY_DB}" "$PY" "$HERE/seed.py"
DATABASE_URL="${GO_DB}" "$PY" "$HERE/seed.py"

echo "== start fake redis (18764) =="
"$PY" "$HERE/fake_redis.py" 18764 &
FR=$!
trap 'kill $FR 2>/dev/null || true' EXIT
sleep 1

echo "== run python (real inotify) =="
DATABASE_URL="${PY_DB}" "$PY" "$HERE/run_python.py" > "$WORK/py_out.json" 2>"$WORK/py_stderr.txt"
cat "$WORK/py_out.json"

echo "== build + run go (real inotify) =="
(cd "$ROOT" && /usr/local/bin/go build -o "$WORK/godriver" ./tools/workers-parity/fswatcher/godriver)
DATABASE_URL="${GO_DB}" REDIS_ADDR="${REDIS_ADDR}" \
  FS_EVENT_DEBOUNCE_SEC=0.2 FS_EVENT_MIN_INTERVAL_SEC=0.3 \
  "$WORK/godriver" > "$WORK/go_out.json" 2>"$WORK/go_stderr.txt"
cat "$WORK/go_out.json"

echo "== compare =="
"$PY" "$HERE/compare.py" "$WORK/py_out.json" "$WORK/go_out.json"
