#!/bin/sh
# Thumb backfill parity: rebuild both sides from scratch and compare.
# 前置：pg-repro 容器在跑（0.0.0.0:54399），muse 上 gate-shell-repo 在
# /data/home/gate-shell-repo；smoke-venv 有 cedar 依赖。
set -eu
HERE=$(dirname "$0")
ROOT=/tmp/thumb-parity
mkdir -p "$ROOT"
PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^POSTGRES_PASSWORD=//p')
PY_DB="postgresql://repro:${PW}@localhost:54399/workers_thumb_py"
GO_DB="postgresql://repro:${PW}@localhost:54399/workers_thumb_go"
for db in workers_thumb_py workers_thumb_go; do
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db" >/dev/null
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
done
rm -rf "$ROOT/py-images" "$ROOT/go-images" "$ROOT/outside"
mkdir -p "$ROOT/py-images" "$ROOT/go-images" "$ROOT/outside"

export CEDAR_REF=/data/home/gate-shell-repo
export SMOKE_VENV=/data/home/smoke-venv
echo "== seed python side =="
DATABASE_URL="$PY_DB" "$SMOKE_VENV/bin/python" "$HERE/seed.py" parity "$ROOT/py-images" "$ROOT/outside"
echo "== seed go side =="
DATABASE_URL="$GO_DB" "$SMOKE_VENV/bin/python" "$HERE/seed.py" parity "$ROOT/go-images" "$ROOT/outside"

echo "== run python =="
DATABASE_URL="$PY_DB" EMBY_LOCALIZE_IMAGES=1 EMBY_IMAGE_DIR="$ROOT/py-images" OUT="$ROOT/py-rounds.json" \
  "$SMOKE_VENV/bin/python" "$HERE/run_python.py"

echo "== build + run go =="
cd /data/home/worktrees/go-step3-thumb
go build -o "$ROOT/worker-thumb" ./cmd/worker
DATABASE_URL="$GO_DB" EMBY_IMAGE_DIR="$ROOT/go-images" OUT="$ROOT/go-rounds.json" \
  WORKER_BIN="$ROOT/worker-thumb" sh "$HERE/run_go.sh"

echo "== dump both sides =="
DATABASE_URL="$PY_DB" "$SMOKE_VENV/bin/python" "$HERE/dump.py" "$PY_DB" "$ROOT/py-images" "$ROOT/py-dump.json"
DATABASE_URL="$GO_DB" "$SMOKE_VENV/bin/python" "$HERE/dump.py" "$GO_DB" "$ROOT/go-images" "$ROOT/go-dump.json"

echo "== compare =="
"$SMOKE_VENV/bin/python" "$HERE/compare.py" "$ROOT/py-dump.json" "$ROOT/go-dump.json" "$ROOT/py-rounds.json" "$ROOT/go-rounds.json"
