#!/bin/sh
# Refresh person parity: rebuild both sides from scratch and compare.
# 前置：pg-repro 容器在跑（0.0.0.0:54399），muse 上 gate-shell-repo 在
# /data/home/gate-shell-repo；smoke-venv 有 cedar 依赖。
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=/tmp/refreshperson-parity
mkdir -p "$ROOT"
PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | grep '^POSTGRES_PASSWORD=' | cut -d= -f2-)
PY_DB="postgresql://repro:${PW}@localhost:54399/workers_refreshperson_py"
GO_DB="postgresql://repro:${PW}@localhost:54399/workers_refreshperson_go"
for db in workers_refreshperson_py workers_refreshperson_go; do
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db" >/dev/null
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
done
rm -rf "$ROOT/py-tmdb-cache" "$ROOT/go-tmdb-cache"
mkdir -p "$ROOT/py-tmdb-cache" "$ROOT/go-tmdb-cache"

export CEDAR_REF=/data/home/gate-shell-repo
export SMOKE_VENV=/data/home/smoke-venv
export TMDB_API_BASE=http://127.0.0.1:18723
export TMDB_API_KEYS=test-key
export DOUBAN_BASE_URL=http://127.0.0.1:18724

python3 "$HERE/fake_tmdb.py" 18723 >"$ROOT/fake-tmdb.log" 2>&1 &
FAKE_TMDB_PID=$!
python3 "$HERE/fake_douban.py" 18724 >"$ROOT/fake-douban.log" 2>&1 &
FAKE_DOUBAN_PID=$!
trap 'kill $FAKE_TMDB_PID $FAKE_DOUBAN_PID 2>/dev/null || true' EXIT
for i in $(seq 1 50); do
  if curl -fsS -o /dev/null "http://127.0.0.1:18723/person/5007" 2>/dev/null && curl -fsS -o /dev/null "http://127.0.0.1:18724/j/subject_suggest?q=%E7%BA%A2%E6%98%9F%E7%85%A7%E8%80%80%E4%B8%AD%E5%9B%BD" 2>/dev/null; then break; fi
  sleep 0.1
done

echo "== seed python side =="
DATABASE_URL="$PY_DB" "$SMOKE_VENV/bin/python" "$HERE/seed.py" parity
echo "== seed go side =="
DATABASE_URL="$GO_DB" "$SMOKE_VENV/bin/python" "$HERE/seed.py" parity

echo "== run python =="
DATABASE_URL="$PY_DB" OUT="$ROOT/py-rounds.json" \
  EMBY_TMDB_CACHE_DIR="$ROOT/py-tmdb-cache" \
  "$SMOKE_VENV/bin/python" "$HERE/run_python.py"

echo "== build + run go =="
cd /data/home/worktrees/step3-light-workers
go build -o "$ROOT/worker-refresh" ./cmd/worker
DATABASE_URL="$GO_DB" WORKER_BIN="$ROOT/worker-refresh" OUT="$ROOT/go-rounds.json" \
  EMBY_TMDB_CACHE_DIR="$ROOT/go-tmdb-cache" \
  sh "$HERE/run_go.sh"

echo "== dump both sides =="
"$SMOKE_VENV/bin/python" "$HERE/dump.py" "$PY_DB" "$ROOT/py-dump.json"
"$SMOKE_VENV/bin/python" "$HERE/dump.py" "$GO_DB" "$ROOT/go-dump.json"

echo "== compare =="
"$SMOKE_VENV/bin/python" "$HERE/compare.py" "$ROOT/py-dump.json" "$ROOT/go-dump.json" "$ROOT/py-rounds.json" "$ROOT/go-rounds.json"
