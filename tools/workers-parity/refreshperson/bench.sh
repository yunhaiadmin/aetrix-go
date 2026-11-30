#!/bin/sh
# Refresh person bench: 200 person rows (100 with tmdb id, 100 by name).
# Prints /usr/bin/time -v wall + max RSS for Python and Go (both TMDB
# rate-limited at 4 req/s: 200 calls ~= 50s per side).
# 前置同 rerun.sh。
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=/tmp/refreshperson-parity
mkdir -p "$ROOT"
PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | grep '^POSTGRES_PASSWORD=' | cut -d= -f2-)
PY_DB="postgresql://repro:${PW}@localhost:54399/workers_refreshperson_bench_py"
GO_DB="postgresql://repro:${PW}@localhost:54399/workers_refreshperson_bench_go"
for db in workers_refreshperson_bench_py workers_refreshperson_bench_go; do
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db" >/dev/null
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
done
rm -rf "$ROOT/bench-py-tmdb-cache" "$ROOT/bench-go-tmdb-cache"
mkdir -p "$ROOT/bench-py-tmdb-cache" "$ROOT/bench-go-tmdb-cache"

export CEDAR_REF=/data/home/gate-shell-repo
export SMOKE_VENV=/data/home/smoke-venv
export TMDB_API_BASE=http://127.0.0.1:18723
export TMDB_API_KEYS=test-key
export DOUBAN_BASE_URL=http://127.0.0.1:18724

python3 "$HERE/fake_tmdb.py" 18723 >"$ROOT/bench-fake-tmdb.log" 2>&1 &
FAKE_TMDB_PID=$!
python3 "$HERE/fake_douban.py" 18724 >"$ROOT/bench-fake-douban.log" 2>&1 &
FAKE_DOUBAN_PID=$!
trap 'kill $FAKE_TMDB_PID $FAKE_DOUBAN_PID 2>/dev/null || true' EXIT
for i in $(seq 1 50); do
  if curl -fsS -o /dev/null "http://127.0.0.1:18723/person/5007" 2>/dev/null && curl -fsS -o /dev/null "http://127.0.0.1:18724/j/subject_suggest?q=x" 2>/dev/null; then break; fi
  sleep 0.1
done

echo "== seed bench (200 each) =="
DATABASE_URL="$PY_DB" "$SMOKE_VENV/bin/python" "$HERE/seed.py" bench
DATABASE_URL="$GO_DB" "$SMOKE_VENV/bin/python" "$HERE/seed.py" bench

echo "== bench python =="
DATABASE_URL="$PY_DB" OUT="$ROOT/bench-py-rounds.json" \
  EMBY_TMDB_CACHE_DIR="$ROOT/bench-py-tmdb-cache" \
  /usr/bin/time -v "$SMOKE_VENV/bin/python" "$HERE/run_python.py" 2>"$ROOT/bench-py-time.txt"
grep -E "Elapsed \(wall clock\)|Maximum resident" "$ROOT/bench-py-time.txt"

echo "== build go =="
cd /data/home/worktrees/step3-light-workers
go build -o "$ROOT/worker-refresh" ./cmd/worker

echo "== bench go =="
DATABASE_URL="$GO_DB" WORKER_BIN="$ROOT/worker-refresh" OUT="$ROOT/bench-go-rounds.json" \
  EMBY_TMDB_CACHE_DIR="$ROOT/bench-go-tmdb-cache" \
  /usr/bin/time -v sh "$HERE/run_go.sh" 2>"$ROOT/bench-go-time.txt"
grep -E "Elapsed \(wall clock\)|Maximum resident" "$ROOT/bench-go-time.txt"

echo "== dump + compare bench final state =="
"$SMOKE_VENV/bin/python" "$HERE/dump.py" "$PY_DB" "$ROOT/bench-py-dump.json"
"$SMOKE_VENV/bin/python" "$HERE/dump.py" "$GO_DB" "$ROOT/bench-go-dump.json"
"$SMOKE_VENV/bin/python" "$HERE/compare.py" "$ROOT/bench-py-dump.json" "$ROOT/bench-go-dump.json" "$ROOT/bench-py-rounds.json" "$ROOT/bench-go-rounds.json"
