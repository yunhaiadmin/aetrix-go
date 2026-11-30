#!/bin/sh
# Cover daily rotation parity: four phases, both sides from scratch.
#   A: 正常到期（12 个种子库，渲染/跳过/失败/动态库全覆盖）
#   B: COVER_DAILY_ROTATION_MAX_LIBS=1（只处理第一个到期库）
#   C: 日期标记已是今天（两边都不动，标记不变）
#   D: 未到轮换时点（凌晨 3 点，两边都不动，不写标记）
# 前置：pg-repro 容器在跑（0.0.0.0:54399），gate-shell-repo 在
# /data/home/gate-shell-repo，smoke-venv 有 cedar 依赖。
set -eu
HERE=$(dirname "$0")
ROOT=/tmp/cr-parity
mkdir -p "$ROOT"
PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^POSTGRES_PASSWORD=//p')
PY_DB="postgresql://repro:${PW}@localhost:54399/workers_cover_py"
GO_DB="postgresql://repro:${PW}@localhost:54399/workers_cover_go"
export CEDAR_REF=/data/home/gate-shell-repo
export SMOKE_VENV=/data/home/smoke-venv
WT=/data/home/worktrees/step3-cover-rotation

echo "== build go worker =="
cd "$WT" && go build -o "$ROOT/worker-cover" ./cmd/worker

phase() {
  name=$1; marker=$2; fixed_now=$3; fake_now=$4; max_libs=${5:-}
  echo "===== phase $name ====="
  for db in workers_cover_py workers_cover_go; do
    docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db" >/dev/null
    docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
    docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
  done
  PY_IMG="$ROOT/$name-py-images"; GO_IMG="$ROOT/$name-go-images"; SRC="$ROOT/src-images"
  rm -rf "$PY_IMG" "$GO_IMG" "$SRC"
  mkdir -p "$PY_IMG" "$GO_IMG" "$SRC"
  if [ "$marker" = "none" ]; then
    DATABASE_URL="$PY_DB" "$SMOKE_VENV/bin/python" "$HERE/seed.py" parity "$PY_IMG" "$SRC"
    DATABASE_URL="$GO_DB" "$SMOKE_VENV/bin/python" "$HERE/seed.py" parity "$GO_IMG" "$SRC"
  else
    DATABASE_URL="$PY_DB" "$SMOKE_VENV/bin/python" "$HERE/seed.py" parity "$PY_IMG" "$SRC" "$marker"
    DATABASE_URL="$GO_DB" "$SMOKE_VENV/bin/python" "$HERE/seed.py" parity "$GO_IMG" "$SRC" "$marker"
  fi
  echo "-- run python ($name) --"
  DATABASE_URL="$PY_DB" EMBY_IMAGE_DIR="$PY_IMG" FIXED_NOW="$fixed_now" \
    COVER_MIN_INTERVAL_SEC=0 COVER_DAILY_ROTATION_MAX_LIBS="${max_libs:-200}" \
    OUT="$ROOT/$name-py-rounds.json" \
    "$SMOKE_VENV/bin/python" "$HERE/run_python.py"
  echo "-- run go ($name) --"
  DATABASE_URL="$GO_DB" EMBY_IMAGE_DIR="$GO_IMG" FAKE_NOW="$fake_now" \
    COVER_DAILY_ROTATION_MAX_LIBS="${max_libs:-200}" \
    OUT="$ROOT/$name-go-rounds.json" WORKER_BIN="$ROOT/worker-cover" \
    sh "$HERE/run_go.sh"
  "$SMOKE_VENV/bin/python" "$HERE/dump.py" "$PY_DB" "$PY_IMG" "$ROOT/$name-py-dump.json"
  "$SMOKE_VENV/bin/python" "$HERE/dump.py" "$GO_DB" "$GO_IMG" "$ROOT/$name-go-dump.json"
  "$SMOKE_VENV/bin/python" "$HERE/compare.py" \
    "$ROOT/$name-py-dump.json" "$ROOT/$name-go-dump.json" \
    "$ROOT/$name-py-rounds.json" "$ROOT/$name-go-rounds.json" \
    "$PY_IMG" "$GO_IMG" "$name" || echo "PHASE $name COMPARE FAILED"
}

phase A none "2026-12-01T06:30:00" "2026-12-01T06:30:00+08:00"
phase B none "2026-12-01T06:30:00" "2026-12-01T06:30:00+08:00" 1
phase C "2026-12-01" "2026-12-01T06:30:00" "2026-12-01T06:30:00+08:00"
phase D none "2026-12-01T03:00:00" "2026-12-01T03:00:00+08:00"
echo "ALL PHASES DONE"
grep -c "PARITY OK" "$ROOT"/../cr-parity-rerun.log 2>/dev/null || true
