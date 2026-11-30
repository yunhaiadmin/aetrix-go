#!/bin/sh
# Thumb backfill bench: 300 items, same data both sides.
# Prints /usr/bin/time -v wall + max RSS for Python (serial) and Go (conc 4).
# 前置同 rerun.sh。
set -eu
HERE=$(dirname "$0")
ROOT=/tmp/thumb-parity
mkdir -p "$ROOT"
PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^POSTGRES_PASSWORD=//p')
PY_DB="postgresql://repro:${PW}@localhost:54399/workers_thumb_bench_py"
GO_DB="postgresql://repro:${PW}@localhost:54399/workers_thumb_bench_go"
for db in workers_thumb_bench_py workers_thumb_bench_go; do
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db" >/dev/null
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
done
rm -rf "$ROOT/bench-py-images" "$ROOT/bench-go-images"
mkdir -p "$ROOT/bench-py-images" "$ROOT/bench-go-images"

export CEDAR_REF=/data/home/gate-shell-repo
export SMOKE_VENV=/data/home/smoke-venv
echo "== seed bench (300 each) =="
DATABASE_URL="$PY_DB" "$SMOKE_VENV/bin/python" "$HERE/seed.py" bench "$ROOT/bench-py-images" 300
DATABASE_URL="$GO_DB" "$SMOKE_VENV/bin/python" "$HERE/seed.py" bench "$ROOT/bench-go-images" 300

echo "== bench python (serial + 0.05s/item sleep) =="
DATABASE_URL="$PY_DB" EMBY_LOCALIZE_IMAGES=1 EMBY_IMAGE_DIR="$ROOT/bench-py-images" OUT="$ROOT/bench-py-rounds.json" \
  /usr/bin/time -v "$SMOKE_VENV/bin/python" "$HERE/run_python.py" 2>&1 | grep -E '^\{|Elapsed|Maximum resident'

echo "== build go =="
cd /data/home/worktrees/go-step3-thumb
go build -o "$ROOT/worker-thumb" ./cmd/worker

echo "== bench go (concurrency 4) =="
DATABASE_URL="$GO_DB" EMBY_IMAGE_DIR="$ROOT/bench-go-images" OUT="$ROOT/bench-go-rounds.json" \
  WORKER_BIN="$ROOT/worker-thumb" /usr/bin/time -v sh "$HERE/run_go.sh" 2>&1 | grep -E '^\[|Elapsed|Maximum resident'

echo "== dump + compare bench final state =="
DATABASE_URL="$PY_DB" "$SMOKE_VENV/bin/python" "$HERE/dump.py" "$PY_DB" "$ROOT/bench-py-images" "$ROOT/bench-py-dump.json"
DATABASE_URL="$GO_DB" "$SMOKE_VENV/bin/python" "$HERE/dump.py" "$GO_DB" "$ROOT/bench-go-images" "$ROOT/bench-go-dump.json"
"$SMOKE_VENV/bin/python" "$HERE/compare.py" "$ROOT/bench-py-dump.json" "$ROOT/bench-go-dump.json" "$ROOT/bench-py-rounds.json" "$ROOT/bench-go-rounds.json"
