#!/bin/sh
# dynamiclibrary 基准：同种子单库刷新耗时（Python refresh_library
# vs Go Tick），各 5 轮取均值。前置同 rerun.sh。
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=$(cd "$HERE/../../.." && pwd)
WORK=/tmp/dl-bench
PY=/data/home/smoke-venv/bin/python
PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^POSTGRES_PASSWORD=//p')
PY_DB="postgresql://repro:${PW}@localhost:54399/workers_dynamiclibrary_py"
GO_DB="postgresql://repro:${PW}@localhost:54399/workers_dynamiclibrary_go"
for db in workers_dynamiclibrary_py workers_dynamiclibrary_go; do
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db" >/dev/null
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
done
rm -rf "$WORK"
mkdir -p "$WORK"
export CEDAR_REF="${CEDAR_REF:-/data/home/gate-shell-repo}"
DATABASE_URL="${PY_DB}" "$PY" "$HERE/seed.py" >/dev/null
DATABASE_URL="${GO_DB}" "$PY" "$HERE/seed.py" >/dev/null
echo "== bench python =="
DATABASE_URL="${PY_DB}" "$PY" "$HERE/bench.py"
echo "== bench go =="
(cd "$ROOT" && /usr/local/bin/go build -o "$WORK/godriver" ./tools/workers-parity/dynamiclibrary/godriver)
DATABASE_URL="${GO_DB}" BENCH=1 "$WORK/godriver"
