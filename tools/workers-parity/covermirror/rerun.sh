#!/bin/sh
# Cover mirror parity: rebuild both sides from scratch and compare.
# 前置：pg-repro 容器在跑（0.0.0.0:54399），muse 上 gate-shell-repo 在
# /data/home/gate-shell-repo；smoke-venv 有 cedar 依赖。假 HTTP 源只在
# 对拍期间跑（127.0.0.1:18711），跑完即停。
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=/tmp/cm-parity
mkdir -p "$ROOT"
PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^POSTGRES_PASSWORD=//p')
PY_DB="postgresql://repro:${PW}@localhost:54399/workers_covermirror_py"
GO_DB="postgresql://repro:${PW}@localhost:54399/workers_covermirror_go"
for db in workers_covermirror_py workers_covermirror_go; do
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db" >/dev/null
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
done
rm -rf "$ROOT/shared" "$ROOT/py-images" "$ROOT/go-images"
mkdir -p "$ROOT/shared" "$ROOT/py-images" "$ROOT/go-images"

export CEDAR_REF=/data/home/gate-shell-repo
export SMOKE_VENV=/data/home/smoke-venv
echo "== seed python side =="
DATABASE_URL="$PY_DB" \
  "$SMOKE_VENV/bin/python" "$HERE/seed.py" parity "$ROOT/shared" "$ROOT/py-images"
echo "== seed go side =="
DATABASE_URL="$GO_DB" \
  "$SMOKE_VENV/bin/python" "$HERE/seed.py" parity "$ROOT/shared" "$ROOT/go-images"

echo "== start fake http origin (127.0.0.1:18711) =="
"$SMOKE_VENV/bin/python" "$HERE/fake_http.py" "$ROOT/shared" 18711 &
SRV=$!
trap 'kill $SRV 2>/dev/null || true' EXIT
i=0
while [ "$i" -lt 50 ]; do
  i=$((i+1))
  if curl -s -o /dev/null "http://127.0.0.1:18711/ok.jpg"; then break; fi
  sleep 0.1
done
curl -s -o /dev/null "http://127.0.0.1:18711/ok.jpg" || { echo "fake http origin did not come up"; exit 1; }

echo "== run python (1 round) =="
DATABASE_URL="$PY_DB" OUT="$ROOT/py-rounds.json" \
  COVER_MIRROR_ENABLED=1 COVER_MIRROR_RETRY_MAX=3 COVER_MIRROR_WORKER_CONCURRENCY=1 \
  EMBY_IMAGE_DIR="$ROOT/py-images" \
  "$SMOKE_VENV/bin/python" "$HERE/run_python.py"

echo "== build + run go (1 round) =="
cd /data/home/worktrees/step3-light-workers
go build -o "$ROOT/worker-cm" ./cmd/worker
DATABASE_URL="$GO_DB" OUT="$ROOT/go-rounds.json" \
  EMBY_IMAGE_DIR="$ROOT/go-images" \
  WORKER_BIN="$ROOT/worker-cm" sh "$HERE/run_go.sh"

echo "== dump both sides =="
"$SMOKE_VENV/bin/python" "$HERE/dump.py" "$PY_DB" "$ROOT/py-images" "$ROOT/py-dump.json"
"$SMOKE_VENV/bin/python" "$HERE/dump.py" "$GO_DB" "$ROOT/go-images" "$ROOT/go-dump.json"

echo "== compare =="
"$SMOKE_VENV/bin/python" "$HERE/compare.py" "$ROOT/py-dump.json" "$ROOT/go-dump.json" "$ROOT/py-rounds.json" "$ROOT/go-rounds.json"
