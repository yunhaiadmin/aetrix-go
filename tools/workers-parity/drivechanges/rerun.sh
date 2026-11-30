#!/bin/sh
# drivechanges 对拍一键复跑（在测试机 muse 上）。
# 前置：pg-repro 容器在跑（0.0.0.0:54399），cedar-stack 克隆在
# /data/home/gate-shell-repo，smoke-venv 有 cedar 依赖。
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=$(cd "$HERE/../../.." && pwd)
WORK=/tmp/dc-parity
PY=/data/home/smoke-venv/bin/python
PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^POSTGRES_PASSWORD=//p')
PY_DB="postgresql://repro:${PW}@localhost:54399/workers_drivechanges_py"
GO_DB="postgresql://repro:${PW}@localhost:54399/workers_drivechanges_go"
for db in workers_drivechanges_py workers_drivechanges_go; do
  docker exec -e PGPASSWORD="<redacted>" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db" >/dev/null
  docker exec -e PGPASSWORD="<redacted>" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
  docker exec -e PGPASSWORD="<redacted>" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
done
rm -rf "$WORK"
mkdir -p "$WORK/fixture" "$WORK/sa"
export CEDAR_REF="${CEDAR_REF:-/data/home/gate-shell-repo}"
export FIXTURE_DIR="$WORK/fixture"
export SA_DIR="$WORK/sa"
export FAKE_BASE="http://127.0.0.1:18751"
export REDIS_ADDR="127.0.0.1:18752"

"$PY" "$HERE/gen_sa.py" "$WORK/sa" >/dev/null
echo "== seed python side =="
DATABASE_URL="$PY_DB" "$PY" "$HERE/seed.py" parity
echo "== seed go side =="
DATABASE_URL="$GO_DB" "$PY" "$HERE/seed.py" parity

echo "== start fake drive (18751) + fake redis (18752) =="
"$PY" "$HERE/fake_drive.py" 18751 "$WORK/fixture/scenario.json" "$WORK/requests.jsonl" &
FD=$!
"$PY" "$HERE/fake_redis.py" 18752 &
FR=$!
trap 'kill $FD $FR 2>/dev/null || true' EXIT
sleep 1

echo "== run python (2 rounds) =="
DATABASE_URL="$PY_DB" ROUNDS=2 "$PY" "$HERE/run_python.py" "$WORK/py_captures.json" \
  > "$WORK/py_all_stdout.txt" 2>"$WORK/py_stderr.txt"
grep '^{' "$WORK/py_all_stdout.txt" > "$WORK/py_rounds.jsonl" || true
wc -l < "$WORK/py_rounds.jsonl"

echo "== build + run go (2 rounds) =="
(cd "$ROOT" && go build -o "$WORK/godriver" ./tools/workers-parity/drivechanges/godriver)
DATABASE_URL="$GO_DB" ROUNDS=2 "$WORK/godriver" \
  > "$WORK/go_rounds.jsonl" 2>"$WORK/go_stderr.txt"

echo "== dump both sides =="
"$PY" "$HERE/dump.py" "$PY_DB" "$WORK/py_dump.json"
"$PY" "$HERE/dump.py" "$GO_DB" "$WORK/go_dump.json"

echo "== compare =="
"$PY" "$HERE/compare.py" "$WORK/py_dump.json" "$WORK/go_dump.json" \
  "$WORK/py_rounds.jsonl" "$WORK/go_rounds.jsonl"
