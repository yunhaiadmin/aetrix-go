#!/bin/sh
# List projection bench: 50 libs x 200 items (10000 items), same data both sides.
# Prints /usr/bin/time -v wall + max RSS for Python and Go, then verifies
# the bench final states still match (dump + compare).
# 前置同 rerun.sh。
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=/tmp/listproj-parity
mkdir -p "$ROOT"
PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^POSTGRES_PASSWORD=//p')
PY_DB="postgresql://repro:${PW}@localhost:54399/workers_listprojection_bench_py"
GO_DB="postgresql://repro:${PW}@localhost:54399/workers_listprojection_bench_go"
for db in workers_listprojection_bench_py workers_listprojection_bench_go; do
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db" >/dev/null
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
done
rm -rf "$ROOT/bench-images" "$ROOT/bench-outside"
mkdir -p "$ROOT/bench-images" "$ROOT/bench-outside"

export CEDAR_REF=/data/home/gate-shell-repo
export SMOKE_VENV=/data/home/smoke-venv
export EMBY_IMAGE_DIR="$ROOT/bench-images"
export LIST_PROJECTION_ENABLED=1
echo "== seed bench (50 libs x 200 items each) =="
DATABASE_URL="$PY_DB" "$SMOKE_VENV/bin/python" "$HERE/seed.py" bench "$ROOT/bench-images"
DATABASE_URL="$GO_DB" "$SMOKE_VENV/bin/python" "$HERE/seed.py" bench "$ROOT/bench-images"

echo "== bench python =="
DATABASE_URL="$PY_DB" EMBY_IMAGE_DIR="$ROOT/bench-images" OUT="$ROOT/bench-py-rounds.json" \
  /usr/bin/time -v "$SMOKE_VENV/bin/python" "$HERE/run_python.py" 2>&1 | grep -E '^\{|Elapsed|Maximum resident'

echo "== build go =="
cd /data/home/worktrees/step3-light-workers
go build -o "$ROOT/worker-listproj" ./cmd/worker

echo "== bench go =="
DATABASE_URL="$GO_DB" EMBY_IMAGE_DIR="$ROOT/bench-images" OUT="$ROOT/bench-go-rounds.json" \
  WORKER_BIN="$ROOT/worker-listproj" /usr/bin/time -v sh "$HERE/run_go.sh" 2>&1 | grep -E '^\[|Elapsed|Maximum resident'

echo "== dump + compare bench final state =="
"$SMOKE_VENV/bin/python" "$HERE/dump.py" "$PY_DB" "$ROOT/bench-py-dump.json"
"$SMOKE_VENV/bin/python" "$HERE/dump.py" "$GO_DB" "$ROOT/bench-go-dump.json"
"$SMOKE_VENV/bin/python" "$HERE/compare.py" "$ROOT/bench-py-dump.json" "$ROOT/bench-go-dump.json" "$ROOT/bench-py-rounds.json" "$ROOT/bench-go-rounds.json"
