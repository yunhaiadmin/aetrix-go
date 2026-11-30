#!/bin/sh
# Missing episodes parity: rebuild both sides from scratch and compare.
# 前置：pg-repro 容器在跑（0.0.0.0:54399），muse 上 gate-shell-repo 在
# /data/home/gate-shell-repo；smoke-venv 有 cedar 依赖。
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=/tmp/missingepisodes-parity
mkdir -p "$ROOT"
PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | grep '^POSTGRES_PASSWORD=' | cut -d= -f2-)
PY_DB="postgresql://repro:${PW}@localhost:54399/workers_missingepisodes_py"
GO_DB="postgresql://repro:${PW}@localhost:54399/workers_missingepisodes_go"
for db in workers_missingepisodes_py workers_missingepisodes_go; do
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db" >/dev/null
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
done
rm -rf "$ROOT/py-tmdb-cache" "$ROOT/go-tmdb-cache"
mkdir -p "$ROOT/py-tmdb-cache" "$ROOT/go-tmdb-cache"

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

python3 "$HERE/fake_tmdb.py" 18721 >"$ROOT/fake-tmdb.log" 2>&1 &
FAKE_PID=$!
trap 'kill $FAKE_PID 2>/dev/null || true' EXIT
for i in $(seq 1 50); do
  if curl -fsS -o /dev/null "http://127.0.0.1:18721/tv/1001" 2>/dev/null; then break; fi
  sleep 0.1
done

echo "== seed python side =="
DATABASE_URL="$PY_DB" EMBY_TMDB_CACHE_DIR="$ROOT/py-tmdb-cache" "$SMOKE_VENV/bin/python" "$HERE/seed.py" parity
echo "== seed go side =="
DATABASE_URL="$GO_DB" EMBY_TMDB_CACHE_DIR="$ROOT/go-tmdb-cache" "$SMOKE_VENV/bin/python" "$HERE/seed.py" parity

echo "== run python =="
DATABASE_URL="$PY_DB" EMBY_TMDB_CACHE_DIR="$ROOT/py-tmdb-cache" OUT="$ROOT/py-rounds.json" "$SMOKE_VENV/bin/python" "$HERE/run_python.py"

echo "== build + run go =="
cd /data/home/worktrees/step3-light-workers
go build -o "$ROOT/worker-missing" ./cmd/worker
DATABASE_URL="$GO_DB" EMBY_TMDB_CACHE_DIR="$ROOT/go-tmdb-cache" OUT="$ROOT/go-rounds.json" WORKER_BIN="$ROOT/worker-missing" sh "$HERE/run_go.sh"

echo "== dump both sides =="
"$SMOKE_VENV/bin/python" "$HERE/dump.py" "$PY_DB" "$ROOT/py-dump.json"
"$SMOKE_VENV/bin/python" "$HERE/dump.py" "$GO_DB" "$ROOT/go-dump.json"

echo "== compare =="
"$SMOKE_VENV/bin/python" "$HERE/compare.py" "$ROOT/py-dump.json" "$ROOT/go-dump.json" "$ROOT/py-rounds.json" "$ROOT/go-rounds.json"
