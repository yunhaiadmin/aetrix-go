#!/bin/sh
# Item sort projection bench: 2 libs x 5000 items (10000 items, mixed
# Chinese/English names), same data both sides.
# Prints /usr/bin/time -v wall + max RSS for Python and Go, then verifies
# the bench final states still match (dump + compare).
# 前置同 rerun.sh。
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=/tmp/itemproj-parity
mkdir -p "$ROOT"
PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^POSTGRES_PASSWORD=//p')
PY_DB="postgresql://repro:${PW}@localhost:54399/workers_itemproj_bench_py"
GO_DB="postgresql://repro:${PW}@localhost:54399/workers_itemproj_bench_go"
for db in workers_itemproj_bench_py workers_itemproj_bench_go; do
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db" >/dev/null
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
done

export CEDAR_REF=/data/home/gate-shell-repo
export SMOKE_VENV=/data/home/smoke-venv
export ITEM_CURSOR_PAGINATION_ENABLED=1
echo "== seed bench (2 libs x 5000 items each) =="
DATABASE_URL="$PY_DB" "$SMOKE_VENV/bin/python" "$HERE/seed.py" bench
DATABASE_URL="$GO_DB" "$SMOKE_VENV/bin/python" "$HERE/seed.py" bench

echo "== bench python =="
DATABASE_URL="$PY_DB" OUT="$ROOT/bench-py-rounds.json" \
  /usr/bin/time -v "$SMOKE_VENV/bin/python" "$HERE/run_python.py" 2>&1 | grep -E '^\{|Elapsed|Maximum resident'

echo "== build go =="
cd /data/home/worktrees/step3-light-workers
go build -o "$ROOT/worker-itemproj" ./cmd/worker

echo "== bench go =="
DATABASE_URL="$GO_DB" OUT="$ROOT/bench-go-rounds.json" \
  WORKER_BIN="$ROOT/worker-itemproj" /usr/bin/time -v sh "$HERE/run_go.sh" 2>&1 | grep -E '^\[|Elapsed|Maximum resident'

echo "== dump + compare bench final state =="
"$SMOKE_VENV/bin/python" "$HERE/dump.py" "$PY_DB" "$ROOT/bench-py-dump.json"
"$SMOKE_VENV/bin/python" "$HERE/dump.py" "$GO_DB" "$ROOT/bench-go-dump.json"
"$SMOKE_VENV/bin/python" "$HERE/compare.py" "$ROOT/bench-py-dump.json" "$ROOT/bench-go-dump.json" "$ROOT/bench-py-rounds.json" "$ROOT/bench-go-rounds.json"
