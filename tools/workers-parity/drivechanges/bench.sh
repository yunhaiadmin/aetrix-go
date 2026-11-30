#!/bin/sh
# drivechanges 基准：单轮 1 万条变化集（100 目录 × 100 文件，10 页）
# 两侧耗时 + 峰值内存（/usr/bin/time -v）。判据见规格 §6 S1：
# 只记数字，另验两侧 stats 全等（changes=10000、libraries=1）。
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=$(cd "$HERE/../../.." && pwd)
WORK=/tmp/dc-bench
PY=/data/home/smoke-venv/bin/python
PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^POSTGRES_PASSWORD=//p')
PY_DB="postgresql://repro:${PW}@localhost:54399/workers_drivechanges_bench_py"
GO_DB="postgresql://repro:${PW}@localhost:54399/workers_drivechanges_bench_go"
for db in workers_drivechanges_bench_py workers_drivechanges_bench_go; do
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
DATABASE_URL="$PY_DB" "$PY" "$HERE/seed.py" bench
DATABASE_URL="$GO_DB" "$PY" "$HERE/seed.py" bench
"$PY" "$HERE/fake_drive.py" 18751 "$WORK/fixture/scenario.json" "$WORK/requests.jsonl" &
FD=$!
"$PY" "$HERE/fake_redis.py" 18752 &
FR=$!
trap 'kill $FD $FR 2>/dev/null || true' EXIT
sleep 1
(cd "$ROOT" && go build -o "$WORK/godriver" ./tools/workers-parity/drivechanges/godriver)

echo "== python: 1 round x 10000 changes =="
/usr/bin/time -v env DATABASE_URL="$PY_DB" ROUNDS=1 \
  "$PY" "$HERE/run_python.py" "$WORK/bench_captures.json" \
  > "$WORK/py_out.txt" 2> "$WORK/py_time.txt" || true
grep -E 'Elapsed \(wall|Maximum resident' "$WORK/py_time.txt"
grep '^{' "$WORK/py_out.txt" > "$WORK/py_round.jsonl"

echo "== go: 1 round x 10000 changes =="
/usr/bin/time -v env DATABASE_URL="$GO_DB" ROUNDS=1 \
  "$WORK/godriver" > "$WORK/go_round.jsonl" 2> "$WORK/go_time.txt" || true
grep -E 'Elapsed \(wall|Maximum resident' "$WORK/go_time.txt"

"$PY" - "$WORK/py_round.jsonl" "$WORK/go_round.jsonl" <<'PYEOF'
import json, sys
py = json.loads(open(sys.argv[1]).readline())
go = json.loads(open(sys.argv[2]).readline())
gk = {"drives": "Drives", "changes": "Changes", "libraries": "Libraries",
      "errors": "Errors", "removed_marked": "RemovedMarked"}
bad = [k for k in gk if py["stats"][k] != go["stats"][gk[k]]]
assert not bad, (bad, py["stats"], go["stats"])
assert py["stats"]["changes"] == 10000 and py["stats"]["libraries"] == 1, py["stats"]
print("BENCH STATS EQUAL:", py["stats"])
PYEOF

echo "== phase 2: drive_api_qps=200（抬掉共享限流，看 walk 本身） =="
for db in workers_drivechanges_bench_py workers_drivechanges_bench_go; do
  docker exec -e PGPASSWORD="<redacted>" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db" >/dev/null
  docker exec -e PGPASSWORD="<redacted>" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
  docker exec -e PGPASSWORD="<redacted>" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
done
DATABASE_URL="$PY_DB" "$PY" "$HERE/seed.py" bench
DATABASE_URL="$GO_DB" "$PY" "$HERE/seed.py" bench
for db in workers_drivechanges_bench_py workers_drivechanges_bench_go; do
  docker exec -e PGPASSWORD="<redacted>" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "INSERT INTO system_configs (key, value, description) VALUES ('drive_api_qps', '200', 'bench')" >/dev/null
done
echo "-- python (qps=200) --"
/usr/bin/time -v env DATABASE_URL="$PY_DB" ROUNDS=1 \
  "$PY" "$HERE/run_python.py" "$WORK/bench_captures2.json" \
  > "$WORK/py_out2.txt" 2> "$WORK/py_time2.txt" || true
grep -E 'Elapsed \(wall|Maximum resident' "$WORK/py_time2.txt"
grep '^{' "$WORK/py_out2.txt" > "$WORK/py_round2.jsonl"
echo "-- go (qps=200) --"
/usr/bin/time -v env DATABASE_URL="$GO_DB" ROUNDS=1 DRIVE_API_QPS=200 \
  "$WORK/godriver" > "$WORK/go_round2.jsonl" 2> "$WORK/go_time2.txt" || true
grep -E 'Elapsed \(wall|Maximum resident' "$WORK/go_time2.txt"
"$PY" - "$WORK/py_round2.jsonl" "$WORK/go_round2.jsonl" <<'PYEOF'
import json, sys
py = json.loads(open(sys.argv[1]).readline())
go = json.loads(open(sys.argv[2]).readline())
gk = {"drives": "Drives", "changes": "Changes", "libraries": "Libraries",
      "errors": "Errors", "removed_marked": "RemovedMarked"}
bad = [k for k in gk if py["stats"][k] != go["stats"][gk[k]]]
assert not bad, (bad, py["stats"], go["stats"])
print("BENCH PHASE2 STATS EQUAL:", py["stats"])
PYEOF
