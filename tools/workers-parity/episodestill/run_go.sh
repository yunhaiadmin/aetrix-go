#!/bin/bash
# Go 侧跑两轮（21 种子 > 单轮 20 条上限，第二轮只剩 id 21）→ 导出终态。
# 用法：run_go.sh <out.json>
# Env: GO_REF（aetrix-go worktree）, DATABASE_URL（当侧夹具库）,
#      EMBY_LOCALIZE_IMAGES=1, EMBY_IMAGE_DIR（当侧图床目录）。
set -euo pipefail
OUT="$1"
BIN="/tmp/es-parity/aetrix-worker"
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
PY="/data/home/smoke-venv/bin/python"
mkdir -p /tmp/es-parity
cd "$GO_REF"
go build -o "$BIN" ./cmd/worker
for i in 1 2; do
  echo "go round $i"
  GO_WORKER_EPISODE_STILL_ENABLED=1 GO_WORKER_ONCE=1 \
    EMBY_LOCALIZE_IMAGES=1 EMBY_IMAGE_DIR="$EMBY_IMAGE_DIR" \
    DATABASE_URL="$DATABASE_URL" "$BIN" 2>&1 | grep -E "episode still round|worker starting|once run" || true
done
cd "$SCRIPT_DIR"
DATABASE_URL="$DATABASE_URL" CEDAR_REF="${CEDAR_REF:-/data/home/worktrees/cedar-tip}" \
  EMBY_IMAGE_DIR="$EMBY_IMAGE_DIR" "$PY" dump.py "$OUT"
