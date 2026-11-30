#!/bin/sh
# Cover mirror bench: 100 hint rows, same data both sides.
# Prints /usr/bin/time -v wall + max RSS for Python (1 round) and Go (1 round).
# 前置同 rerun.sh（bench 只有 hint 行，不起假 HTTP 服务器）。
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=/tmp/cm-parity
mkdir -p "$ROOT"
PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^POSTGRES_PASSWORD=//p')
PY_DB="postgresql://repro:${PW}@localhost:54399/workers_covermirror_bench_py"
GO_DB="postgresql://repro:${PW}@localhost:54399/workers_covermirror_bench_go"
for db in workers_covermirror_bench_py workers_covermirror_bench_go; do
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db" >/dev/null
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
done
rm -rf "$ROOT/bench-shared" "$ROOT/bench-py-images" "$ROOT/bench-go-images"
mkdir -p "$ROOT/bench-shared" "$ROOT/bench-py-images" "$ROOT/bench-go-images"

export CEDAR_REF=/data/home/gate-shell-repo
export SMOKE_VENV=/data/home/smoke-venv
echo "== seed bench (100 each) =="
DATABASE_URL="$PY_DB" \
  "$SMOKE_VENV/bin/python" "$HERE/seed.py" bench "$ROOT/bench-shared" "$ROOT/bench-py-images" 100
DATABASE_URL="$GO_DB" \
  "$SMOKE_VENV/bin/python" "$HERE/seed.py" bench "$ROOT/bench-shared" "$ROOT/bench-go-images" 100

echo "== bench python (1 round) =="
DATABASE_URL="$PY_DB" OUT="$ROOT/bench-py-rounds.json" \
  COVER_MIRROR_ENABLED=1 COVER_MIRROR_RETRY_MAX=3 COVER_MIRROR_WORKER_CONCURRENCY=1 \
  EMBY_IMAGE_DIR="$ROOT/bench-py-images" \
  /usr/bin/time -v "$SMOKE_VENV/bin/python" "$HERE/run_python.py" 2>&1 | grep -E '^\{|Elapsed|Maximum resident'

echo "== build go =="
cd /data/home/worktrees/step3-light-workers
go build -o "$ROOT/worker-cm" ./cmd/worker

echo "== bench go (1 round) =="
DATABASE_URL="$GO_DB" OUT="$ROOT/bench-go-rounds.json" \
  EMBY_IMAGE_DIR="$ROOT/bench-go-images" \
  WORKER_BIN="$ROOT/worker-cm" /usr/bin/time -v sh "$HERE/run_go.sh" 2>&1 | grep -E '^\[|Elapsed|Maximum resident'

echo "== dump + compare bench final state =="
"$SMOKE_VENV/bin/python" "$HERE/dump.py" "$PY_DB" "$ROOT/bench-py-images" "$ROOT/bench-py-dump.json"
"$SMOKE_VENV/bin/python" "$HERE/dump.py" "$GO_DB" "$ROOT/bench-go-images" "$ROOT/bench-go-dump.json"
"$SMOKE_VENV/bin/python" "$HERE/compare.py" "$ROOT/bench-py-dump.json" "$ROOT/bench-go-dump.json" "$ROOT/bench-py-rounds.json" "$ROOT/bench-go-rounds.json"
