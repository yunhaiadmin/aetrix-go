#!/bin/sh
# Cover daily rotation bench: 30 daily libraries, all rendered.
# Three runs on identical data: Python (serial queue), Go with
# GO_WORKER_COVER_ROTATION_CONCURRENCY=1, Go with default
# concurrency (4). Prints /usr/bin/time -v wall + max RSS per run.
# Final states of Python vs Go-default are compared with the parity
# rules. 前置同 rerun.sh。
set -eu
HERE=$(dirname "$0")
ROOT=/tmp/cr-parity
mkdir -p "$ROOT"
PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^POSTGRES_PASSWORD=//p')
export CEDAR_REF=/data/home/gate-shell-repo
export SMOKE_VENV=/data/home/smoke-venv
WT=/data/home/worktrees/step3-cover-rotation

mkdb() {
  db=$1
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db" >/dev/null
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
}
DBURL() { echo "postgresql://repro:${PW}@localhost:54399/$1"; }

for db in workers_cover_bench_py workers_cover_bench_go1 workers_cover_bench_go4; do
  mkdb "$db"
done
for d in bench-py-images bench-go1-images bench-go4-images bench-src; do
  rm -rf "$ROOT/$d"; mkdir -p "$ROOT/$d"
done
SRC="$ROOT/bench-src"
echo "== seed bench (30 libraries x3) =="
DATABASE_URL="$(DBURL workers_cover_bench_py)" "$SMOKE_VENV/bin/python" "$HERE/seed.py" bench "$ROOT/bench-py-images" "$SRC" 30
DATABASE_URL="$(DBURL workers_cover_bench_go1)" "$SMOKE_VENV/bin/python" "$HERE/seed.py" bench "$ROOT/bench-go1-images" "$SRC" 30
DATABASE_URL="$(DBURL workers_cover_bench_go4)" "$SMOKE_VENV/bin/python" "$HERE/seed.py" bench "$ROOT/bench-go4-images" "$SRC" 30

echo "== bench python (serial, COVER_MIN_INTERVAL_SEC=0) =="
DATABASE_URL="$(DBURL workers_cover_bench_py)" EMBY_IMAGE_DIR="$ROOT/bench-py-images" \
  FIXED_NOW="2026-12-01T06:30:00" COVER_MIN_INTERVAL_SEC=0 \
  OUT="$ROOT/bench-py-rounds.json" \
  /usr/bin/time -v "$SMOKE_VENV/bin/python" "$HERE/run_python.py" 2>&1 | grep -E 'enqueued|Elapsed|Maximum resident'

echo "== build go =="
cd "$WT" && go build -o "$ROOT/worker-cover" ./cmd/worker

echo "== bench go (concurrency=1) =="
DATABASE_URL="$(DBURL workers_cover_bench_go1)" EMBY_IMAGE_DIR="$ROOT/bench-go1-images" \
  FAKE_NOW="2026-12-01T06:30:00+08:00" GO_WORKER_COVER_ROTATION_CONCURRENCY=1 \
  OUT="$ROOT/bench-go1-rounds.json" WORKER_BIN="$ROOT/worker-cover" \
  /usr/bin/time -v sh "$HERE/run_go.sh" 2>&1 | grep -E 'selected|Elapsed|Maximum resident'

echo "== bench go (default concurrency=4) =="
DATABASE_URL="$(DBURL workers_cover_bench_go4)" EMBY_IMAGE_DIR="$ROOT/bench-go4-images" \
  FAKE_NOW="2026-12-01T06:30:00+08:00" \
  OUT="$ROOT/bench-go4-rounds.json" WORKER_BIN="$ROOT/worker-cover" \
  /usr/bin/time -v sh "$HERE/run_go.sh" 2>&1 | grep -E 'selected|Elapsed|Maximum resident'

echo "== dump + compare bench final state (python vs go default) =="
"$SMOKE_VENV/bin/python" "$HERE/dump.py" "$(DBURL workers_cover_bench_py)" "$ROOT/bench-py-images" "$ROOT/bench-py-dump.json"
"$SMOKE_VENV/bin/python" "$HERE/dump.py" "$(DBURL workers_cover_bench_go4)" "$ROOT/bench-go4-images" "$ROOT/bench-go4-dump.json"
"$SMOKE_VENV/bin/python" "$HERE/compare.py" \
  "$ROOT/bench-py-dump.json" "$ROOT/bench-go4-dump.json" \
  "$ROOT/bench-py-rounds.json" "$ROOT/bench-go4-rounds.json" \
  "$ROOT/bench-py-images" "$ROOT/bench-go4-images" bench
