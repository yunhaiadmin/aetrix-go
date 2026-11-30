#!/bin/sh
# Missing episodes bench: 100 series, same data both sides.
# Prints /usr/bin/time -v wall + max RSS for Python and Go (both TMDB
# rate-limited at 4 req/s: 300 calls ~= 75s per side).
# 前置同 rerun.sh。
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=/tmp/missingepisodes-parity
mkdir -p "$ROOT"
PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | grep '^POSTGRES_PASSWORD=' | cut -d= -f2-)
PY_DB="postgresql://repro:${PW}@localhost:54399/workers_missingepisodes_bench_py"
GO_DB="postgresql://repro:${PW}@localhost:54399/workers_missingepisodes_bench_go"
for db in workers_missingepisodes_bench_py workers_missingepisodes_bench_go; do
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db" >/dev/null
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
done
rm -rf "$ROOT/bench-py-tmdb-cache" "$ROOT/bench-go-tmdb-cache"
mkdir -p "$ROOT/bench-py-tmdb-cache" "$ROOT/bench-go-tmdb-cache"

export CEDAR_REF=/data/home/gate-shell-repo
export SMOKE_VENV=/data/home/smoke-venv
export TMDB_API_BASE=http://127.0.0.1:18721
export TMDB_API_KEYS=test-key
export MISSING_EPISODES_ENABLED=1
export MISSING_EPISODES_REFRESH_DAYS=7
export MISSING_EPISODES_MAX_SERIES_PER_ROUND=200
export MISSING_EPISODES_MAX_TMDB_CALLS_PER_ROUND=400
export MISSING_EPISODES_ROUND_BUDGET_SEC=600
export MISSING_EPISODES_INCLUDE_SPECIALS=0
export MISSING_EPISODES_JITTER_SEC=0
export MISSING_EPISODES_BUSY_PLAYS_5MIN=30
export MISSING_EPISODES_LOAD_RATIO=10

python3 "$HERE/fake_tmdb.py" 18721 >"$ROOT/bench-fake-tmdb.log" 2>&1 &
FAKE_PID=$!
trap 'kill $FAKE_PID 2>/dev/null || true' EXIT
for i in $(seq 1 50); do
  if curl -fsS -o /dev/null "http://127.0.0.1:18721/tv/2000" 2>/dev/null; then break; fi
  sleep 0.1
done

echo "== seed bench (100 each) =="
DATABASE_URL="$PY_DB" EMBY_TMDB_CACHE_DIR="$ROOT/bench-py-tmdb-cache" "$SMOKE_VENV/bin/python" "$HERE/seed.py" bench 100
DATABASE_URL="$GO_DB" EMBY_TMDB_CACHE_DIR="$ROOT/bench-go-tmdb-cache" "$SMOKE_VENV/bin/python" "$HERE/seed.py" bench 100

echo "== bench python =="
DATABASE_URL="$PY_DB" EMBY_TMDB_CACHE_DIR="$ROOT/bench-py-tmdb-cache" OUT="$ROOT/bench-py-rounds.json" /usr/bin/time -v "$SMOKE_VENV/bin/python" "$HERE/run_python.py" 2>&1 | grep -E '^\{|Elapsed|Maximum resident'

echo "== build go =="
cd /data/home/worktrees/step3-light-workers
go build -o "$ROOT/worker-missing" ./cmd/worker

echo "== bench go =="
DATABASE_URL="$GO_DB" EMBY_TMDB_CACHE_DIR="$ROOT/bench-go-tmdb-cache" OUT="$ROOT/bench-go-rounds.json" WORKER_BIN="$ROOT/worker-missing" /usr/bin/time -v sh "$HERE/run_go.sh" 2>&1 | grep -E '^\[|Elapsed|Maximum resident'

echo "== dump + compare bench final state =="
"$SMOKE_VENV/bin/python" "$HERE/dump.py" "$PY_DB" "$ROOT/bench-py-dump.json"
"$SMOKE_VENV/bin/python" "$HERE/dump.py" "$GO_DB" "$ROOT/bench-go-dump.json"
"$SMOKE_VENV/bin/python" "$HERE/compare.py" "$ROOT/bench-py-dump.json" "$ROOT/bench-go-dump.json" "$ROOT/bench-py-rounds.json" "$ROOT/bench-go-rounds.json"
