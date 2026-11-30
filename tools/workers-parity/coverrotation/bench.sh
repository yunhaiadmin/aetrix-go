#!/bin/sh
# Cover daily rotation bench: 30 daily libraries, all rendered.
# Prints /usr/bin/time -v wall + max RSS for Python (serial queue) and
# Go (serial default). Final states are compared with the same rules.
# 前置同 rerun.sh。
set -eu
HERE=$(dirname "$0")
ROOT=/tmp/cr-parity
mkdir -p "$ROOT"
PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^POSTGRES_PASSWORD=//p')
PY_DB="postgresql://repro:${PW}@localhost:54399/workers_cover_bench_py"
GO_DB="postgresql://repro:${PW}@localhost:54399/workers_cover_bench_go"
export CEDAR_REF=/data/home/gate-shell-repo
export SMOKE_VENV=/data/home/smoke-venv
WT=/data/home/worktrees/step3-cover-rotation
for db in workers_cover_bench_py workers_cover_bench_go; do
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db" >/dev/null
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
done
PY_IMG="$ROOT/bench-py-images"; GO_IMG="$ROOT/bench-go-images"; SRC="$ROOT/bench-src"
rm -rf "$PY_IMG" "$GO_IMG" "$SRC"
mkdir -p "$PY_IMG" "$GO_IMG" "$SRC"
echo "== seed bench (30 libraries each) =="
DATABASE_URL="$PY_DB" "$SMOKE_VENV/bin/python" "$HERE/seed.py" bench "$PY_IMG" "$SRC" 30
DATABASE_URL="$GO_DB" "$SMOKE_VENV/bin/python" "$HERE/seed.py" bench "$GO_IMG" "$SRC" 30

echo "== bench python (serial, COVER_MIN_INTERVAL_SEC=0) =="
DATABASE_URL="$PY_DB" EMBY_IMAGE_DIR="$PY_IMG" FIXED_NOW="2026-12-01T06:30:00" \
  COVER_MIN_INTERVAL_SEC=0 OUT="$ROOT/bench-py-rounds.json" \
  /usr/bin/time -v "$SMOKE_VENV/bin/python" "$HERE/run_python.py" 2>&1 | grep -E 'enqueued|Elapsed|Maximum resident'

echo "== build go =="
cd "$WT" && go build -o "$ROOT/worker-cover" ./cmd/worker
echo "== bench go (serial default) =="
DATABASE_URL="$GO_DB" EMBY_IMAGE_DIR="$GO_IMG" FAKE_NOW="2026-12-01T06:30:00+08:00" \
  OUT="$ROOT/bench-go-rounds.json" WORKER_BIN="$ROOT/worker-cover" \
  /usr/bin/time -v sh "$HERE/run_go.sh" 2>&1 | grep -E 'selected|Elapsed|Maximum resident'

echo "== dump + compare bench final state =="
"$SMOKE_VENV/bin/python" "$HERE/dump.py" "$PY_DB" "$PY_IMG" "$ROOT/bench-py-dump.json"
"$SMOKE_VENV/bin/python" "$HERE/dump.py" "$GO_DB" "$GO_IMG" "$ROOT/bench-go-dump.json"
"$SMOKE_VENV/bin/python" "$HERE/compare.py" \
  "$ROOT/bench-py-dump.json" "$ROOT/bench-go-dump.json" \
  "$ROOT/bench-py-rounds.json" "$ROOT/bench-go-rounds.json" \
  "$PY_IMG" "$GO_IMG" bench
