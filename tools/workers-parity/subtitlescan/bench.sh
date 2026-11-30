#!/bin/sh
# Subtitle scan bench: 300 items, same data both sides.
# Prints /usr/bin/time -v wall + max RSS for Python (2 rounds) and Go (2 rounds).
# 前置同 rerun.sh。
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=/tmp/sub-parity
mkdir -p "$ROOT"
PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^POSTGRES_PASSWORD=//p')
PY_DB="postgresql://repro:${PW}@localhost:54399/workers_subtitlescan_bench_py"
GO_DB="postgresql://repro:${PW}@localhost:54399/workers_subtitlescan_bench_go"
for db in workers_subtitlescan_bench_py workers_subtitlescan_bench_go; do
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db" >/dev/null
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
done
rm -rf "$ROOT/bench-shared"
mkdir -p "$ROOT/bench-shared"

export CEDAR_REF=/data/home/gate-shell-repo
export SMOKE_VENV=/data/home/smoke-venv
echo "== seed bench (300 each) =="
DATABASE_URL="$PY_DB" \
  "$SMOKE_VENV/bin/python" "$HERE/seed.py" bench "$ROOT/bench-shared" 300
DATABASE_URL="$GO_DB" \
  "$SMOKE_VENV/bin/python" "$HERE/seed.py" bench "$ROOT/bench-shared" 300

echo "== bench python (2 rounds) =="
DATABASE_URL="$PY_DB" OUT="$ROOT/bench-py-rounds.json" \
  SUBTITLE_SCAN_ENABLED=1 SUBTITLE_SCAN_BATCH_LIMIT=10000 \
  /usr/bin/time -v "$SMOKE_VENV/bin/python" "$HERE/run_python.py" 2>&1 | grep -E '^\{|Elapsed|Maximum resident'

echo "== build go =="
cd /data/home/worktrees/step3-light-workers
go build -o "$ROOT/worker-sub" ./cmd/worker

echo "== bench go (2 rounds) =="
DATABASE_URL="$GO_DB" OUT="$ROOT/bench-go-rounds.json" \
  WORKER_BIN="$ROOT/worker-sub" /usr/bin/time -v sh "$HERE/run_go.sh" 2>&1 | grep -E '^\[|Elapsed|Maximum resident'

echo "== dump + compare bench final state =="
DATABASE_URL="$PY_DB" \
  "$SMOKE_VENV/bin/python" "$HERE/dump.py" "$PY_DB" "$ROOT/bench-py-dump.json"
DATABASE_URL="$GO_DB" \
  "$SMOKE_VENV/bin/python" "$HERE/dump.py" "$GO_DB" "$ROOT/bench-go-dump.json"
"$SMOKE_VENV/bin/python" "$HERE/compare.py" "$ROOT/bench-py-dump.json" "$ROOT/bench-go-dump.json" "$ROOT/bench-py-rounds.json" "$ROOT/bench-go-rounds.json"
