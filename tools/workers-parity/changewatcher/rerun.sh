#!/bin/sh
# changewatcher 对拍一键复跑（在测试机 muse 上）。
# 前置：pg-repro 容器在跑（0.0.0.0:54399），cedar-stack 克隆在
# /data/home/gate-shell-repo，smoke-venv 有 cedar 依赖。
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=$(cd "$HERE/../../.." && pwd)
WORK=/tmp/cw-parity
PY=/data/home/smoke-venv/bin/python
PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^POSTGRES_PASSWORD=//p')
PY_DB="postgresql://repro:${PW}@localhost:54399/workers_changewatcher_py"
GO_DB="postgresql://repro:${PW}@localhost:54399/workers_changewatcher_go"
for db in workers_changewatcher_py workers_changewatcher_go; do
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db" >/dev/null
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
done
rm -rf "$WORK"
mkdir -p "$WORK/fixture" "$WORK/sa" "$WORK/media/libA"
printf 'old' > "$WORK/media/libA/old.mkv"
touch -d '2024-01-01 00:00:00' "$WORK/media/libA/old.mkv"
export CEDAR_REF="${CEDAR_REF:-/data/home/gate-shell-repo}"
export FIXTURE_DIR="$WORK/fixture"
export MEDIA_DIR="$WORK/media"
export SA_DIR="$WORK/sa"
export FAKE_BASE="http://127.0.0.1:18765"
export RC_URL="http://127.0.0.1:18766"
export REDIS_ADDR="127.0.0.1:18767"

"$PY" "$HERE/gen_sa.py" "$WORK/sa" >/dev/null
echo "== seed both sides =="
DATABASE_URL="${PY_DB}" "$PY" "$HERE/seed.py"
DATABASE_URL="${GO_DB}" "$PY" "$HERE/seed.py"
cp "$WORK/fixture/rc_tree.json" "$WORK/rc_tree.r1.json"
cp "$WORK/fixture/drive_tree.json" "$WORK/drive_tree.r1.json"

echo "== start fake drive (18765) + fake rc (18766) + fake redis (18767) =="
"$PY" "$HERE/fake_drive.py" 18765 "$WORK/fixture/drive_tree.json" &
FD=$!
"$PY" "$HERE/fake_rc.py" 18766 "$WORK/fixture/rc_tree.json" &
FC=$!
"$PY" "$HERE/fake_redis.py" 18767 &
FR=$!
trap 'kill $FD $FC $FR 2>/dev/null || true' EXIT
sleep 1

echo "== run python (2 rounds) =="
MOUNT_LIST_CACHE_SECONDS=0 DATABASE_URL="${PY_DB}" "$PY" "$HERE/run_python.py" > "$WORK/py_rounds.jsonl" 2>"$WORK/py_stderr.txt"
cat "$WORK/py_rounds.jsonl"

echo "== restore round-1 fixture state for go side =="
cp "$WORK/rc_tree.r1.json" "$WORK/fixture/rc_tree.json"
cp "$WORK/drive_tree.r1.json" "$WORK/fixture/drive_tree.json"
rm -f "$WORK/media/libA/new1.mkv"

echo "== build + run go (2 rounds) =="
(cd "$ROOT" && /usr/local/bin/go build -o "$WORK/godriver" ./tools/workers-parity/changewatcher/godriver)
DATABASE_URL="${GO_DB}" "$WORK/godriver" > "$WORK/go_rounds.jsonl" 2>"$WORK/go_stderr.txt"
cat "$WORK/go_rounds.jsonl"

echo "== dump both sides =="
"$PY" "$HERE/dump.py" "$PY_DB" "$WORK/py_dump.json"
"$PY" "$HERE/dump.py" "$GO_DB" "$WORK/go_dump.json"

echo "== compare =="
"$PY" "$HERE/compare.py" "$WORK/py_dump.json" "$WORK/go_dump.json" \
  "$WORK/py_rounds.jsonl" "$WORK/go_rounds.jsonl" "$WORK/media"
