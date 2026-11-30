#!/bin/sh
# scanner 对拍一键复跑（在测试机 muse 上）。
# 前置：pg-repro 容器在跑（0.0.0.0:54399），cedar 基线检出在
# /data/home/worktrees/cedar-step4-read，smoke-venv 有 cedar 依赖。
# 三轮：首扫对账 → 二扫（增量秒跳）对账 → 删一文件+改名一文件后三扫对账。
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=$(cd "$HERE/../../.." && pwd)
WORK=/tmp/s4-parity
PY=/data/home/smoke-venv/bin/python
PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^POSTGRES_PASSWORD=//p')
PY_DB="postgresql://repro:${PW}@localhost:54399/workers_scanner_py"
GO_DB="postgresql://repro:${PW}@localhost:54399/workers_scanner_go"
for db in workers_scanner_py workers_scanner_go; do
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db" >/dev/null
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
done
rm -rf "$WORK"
mkdir -p "$WORK/img_py" "$WORK/img_go"
export CEDAR_REF="${CEDAR_REF:-/data/home/worktrees/cedar-step4-read}"
export SECRET_KEY=fixture-secret
export TZ=UTC
export SCAN_MISSING_GRACE_SCANS=1
unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY all_proxy || true

echo "== seed python side =="
DATABASE_URL="${PY_DB}" "$PY" "$HERE/seed.py" "$WORK/tree_py"
cp -a "$WORK/tree_py" "$WORK/tree_go"
echo "== seed go side =="
DATABASE_URL="${GO_DB}" SKIP_TREE=1 "$PY" "$HERE/seed.py" "$WORK/tree_go"

echo "== build godriver =="
(cd "$ROOT" && go build -o "$WORK/godriver" ./tools/workers-parity/scanner/godriver)

run_round() {
  round=$1
  echo "== round $round: python =="
  DATABASE_URL="${PY_DB}" EMBY_IMAGE_DIR="$WORK/img_py" \
    "$PY" "$HERE/run_python.py" 1 2 > "$WORK/stats_py_$round.jsonl"
  cat "$WORK/stats_py_$round.jsonl"
  echo "== round $round: go =="
  DATABASE_URL="${GO_DB}" EMBY_IMAGE_DIR="$WORK/img_go" \
    "$WORK/godriver" 1 2 > "$WORK/stats_go_$round.jsonl"
  cat "$WORK/stats_go_$round.jsonl"
  echo "== round $round: compare =="
  "$PY" "$HERE/compare.py" "$PY_DB" "$GO_DB" "$WORK/tree_py" "$WORK/tree_go" \
    --stats-py "$WORK/stats_py_$round.jsonl" --stats-go "$WORK/stats_go_$round.jsonl"
}

run_round 1
run_round 2

echo "== mutate: delete S01E02 + rename dirty-title file =="
rm "$WORK/tree_py/shows/庆余年 (2019)/Season 1/庆余年 S01E02.mkv" \
   "$WORK/tree_go/shows/庆余年 (2019)/Season 1/庆余年 S01E02.mkv"
mv "$WORK/tree_py/movies/脏标题.WEB-DL.2160p.H265-GRP.mkv" "$WORK/tree_py/movies/脏标题.1080p.WEB-DL.mkv"
mv "$WORK/tree_go/movies/脏标题.WEB-DL.2160p.H265-GRP.mkv" "$WORK/tree_go/movies/脏标题.1080p.WEB-DL.mkv"

# 变异动了目录 mtime：两侧冻结回同值，目录指纹才可比（配方含 dir mtime_ns）
"$PY" - "$WORK/tree_py" "$WORK/tree_go" <<'PYEOF'
import os, sys
for tree in sys.argv[1:]:
    for dirpath, _dirs, _files in os.walk(tree):
        os.utime(dirpath, (1700000000, 1700000000))
PYEOF

run_round 3
echo "ALL ROUNDS PASS"
