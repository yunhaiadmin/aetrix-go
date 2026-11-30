#!/bin/sh
# mergeversions 对拍一键复跑（在测试机 muse 上）。
# 前置：pg-repro 容器在跑（0.0.0.0:54399），cedar-stack 克隆在
# /data/home/gate-shell-repo，smoke-venv 有 cedar 依赖。
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=$(cd "$HERE/../../.." && pwd)
WORK=/tmp/mv-parity
PY=/data/home/smoke-venv/bin/python
PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^POSTGRES_PASSWORD=//p')
PY_DB="postgresql://repro:${PW}@localhost:54399/workers_mergeversions_py"
GO_DB="postgresql://repro:${PW}@localhost:54399/workers_mergeversions_go"
for db in workers_mergeversions_py workers_mergeversions_go; do
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db" >/dev/null
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
done
rm -rf "$WORK"
mkdir -p "$WORK"
export CEDAR_REF="${CEDAR_REF:-/data/home/gate-shell-repo}"

echo "== seed both sides =="
DATABASE_URL="${PY_DB}" "$PY" "$HERE/seed.py"
DATABASE_URL="${GO_DB}" "$PY" "$HERE/seed.py"

echo "== run python (1 round) =="
DATABASE_URL="${PY_DB}" "$PY" "$HERE/run_python.py" > "$WORK/py_round.json" 2>"$WORK/py_stderr.txt"
cat "$WORK/py_round.json"

echo "== build + run go (1 round) =="
(cd "$ROOT" && /usr/local/bin/go build -o "$WORK/godriver" ./tools/workers-parity/mergeversions/godriver)
DATABASE_URL="${GO_DB}" "$WORK/godriver" > "$WORK/go_round.json" 2>"$WORK/go_stderr.txt"
cat "$WORK/go_round.json"

echo "== dump both sides =="
"$PY" "$HERE/dump.py" "$PY_DB" "$WORK/py_dump.json"
"$PY" "$HERE/dump.py" "$GO_DB" "$WORK/go_dump.json"

echo "== compare =="
"$PY" "$HERE/compare.py" "$WORK/py_dump.json" "$WORK/go_dump.json" \
  "$WORK/py_round.json" "$WORK/go_round.json"
