#!/bin/sh
# Subtitle scan parity: rebuild both sides from scratch and compare.
# 前置：pg-repro 容器在跑（0.0.0.0:54399），muse 上 gate-shell-repo 在
# /data/home/gate-shell-repo；smoke-venv 有 cedar 依赖。共享字幕目录在
# /tmp/sub-parity/shared（两边读同一目录，目录序才可比）。
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=/tmp/sub-parity
mkdir -p "$ROOT"
PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^POSTGRES_PASSWORD=//p')
PY_DB="postgresql://repro:${PW}@localhost:54399/workers_subtitlescan_py"
GO_DB="postgresql://repro:${PW}@localhost:54399/workers_subtitlescan_go"
for db in workers_subtitlescan_py workers_subtitlescan_go; do
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db" >/dev/null
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
done
rm -rf "$ROOT/shared"
mkdir -p "$ROOT/shared"

export CEDAR_REF=/data/home/gate-shell-repo
export SMOKE_VENV=/data/home/smoke-venv
echo "== seed python side =="
DATABASE_URL="$PY_DB" \
  "$SMOKE_VENV/bin/python" "$HERE/seed.py" parity "$ROOT/shared"
echo "== seed go side =="
DATABASE_URL="$GO_DB" \
  "$SMOKE_VENV/bin/python" "$HERE/seed.py" parity "$ROOT/shared"

echo "== run python (2 rounds) =="
DATABASE_URL="$PY_DB" OUT="$ROOT/py-rounds.json" \
  SUBTITLE_SCAN_ENABLED=1 SUBTITLE_SCAN_BATCH_LIMIT=10000 \
  "$SMOKE_VENV/bin/python" "$HERE/run_python.py"

echo "== build + run go (2 rounds) =="
cd /data/home/worktrees/step3-light-workers
go build -o "$ROOT/worker-sub" ./cmd/worker
DATABASE_URL="$GO_DB" OUT="$ROOT/go-rounds.json" \
  WORKER_BIN="$ROOT/worker-sub" sh "$HERE/run_go.sh"

echo "== dump both sides =="
DATABASE_URL="$PY_DB" \
  "$SMOKE_VENV/bin/python" "$HERE/dump.py" "$PY_DB" "$ROOT/py-dump.json"
DATABASE_URL="$GO_DB" \
  "$SMOKE_VENV/bin/python" "$HERE/dump.py" "$GO_DB" "$ROOT/go-dump.json"

echo "== compare =="
"$SMOKE_VENV/bin/python" "$HERE/compare.py" "$ROOT/py-dump.json" "$ROOT/go-dump.json" "$ROOT/py-rounds.json" "$ROOT/go-rounds.json"
