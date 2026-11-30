#!/bin/sh
# scanner 基准：3000 文件同一棵树，两侧各首扫 + 二扫（增量），
# /usr/bin/time -v 量墙钟与峰值内存。结果打到 stdout。
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=$(cd "$HERE/../../.." && pwd)
WORK=/tmp/s4-bench
PY=/data/home/smoke-venv/bin/python
PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^POSTGRES_PASSWORD=//p')
PY_DB="postgresql://repro:${PW}@localhost:54399/workers_scanner_bench_py"
GO_DB="postgresql://repro:${PW}@localhost:54399/workers_scanner_bench_go"
for db in workers_scanner_bench_py workers_scanner_bench_go; do
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db" >/dev/null
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
done
rm -rf "$WORK"
mkdir -p "$WORK/tree" "$WORK/img_py" "$WORK/img_go"
export CEDAR_REF="${CEDAR_REF:-/data/home/worktrees/cedar-step4-read}"
export SECRET_KEY=fixture-secret
export TZ=UTC
unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY all_proxy || true

# 造 3000 个小视频（同一内容、不同名），mtime 冻结
"$PY" - "$WORK/tree" <<'PYEOF'
import os, subprocess, sys
tree = sys.argv[1]
os.makedirs(tree, exist_ok=True)
proto = os.path.join(tree, "proto.mkv")
subprocess.run(["ffmpeg", "-y", "-v", "error", "-f", "lavfi",
                "-i", "color=c=black:s=64x64:r=25", "-f", "lavfi",
                "-i", "sine=frequency=440:sample_rate=44100",
                "-t", "0.5", "-c:v", "libx264", "-pix_fmt", "yuv420p",
                "-c:a", "aac", "-shortest", proto], check=True)
data = open(proto, "rb").read()
os.remove(proto)
for i in range(3000):
    d = os.path.join(tree, f"Bench {i:04d} (2020)")
    os.makedirs(d, exist_ok=True)
    p = os.path.join(d, f"Bench {i:04d}.2020.1080p.mkv")
    with open(p, "wb") as f:
        f.write(data)
    os.utime(p, (1700000000, 1700000000))
    os.utime(d, (1700000000, 1700000000))
PYEOF

# 两侧各建一个只含此树的库（seed.py 建两库，基准只扫 movies 库 id=1，
# 其 paths 在 seed 后改指 bench 树）
DATABASE_URL="${PY_DB}" "$PY" "$HERE/seed.py" "$WORK/seedtree" >/dev/null
DATABASE_URL="${GO_DB}" SKIP_TREE=1 "$PY" "$HERE/seed.py" "$WORK/seedtree" >/dev/null
for db in workers_scanner_bench_py workers_scanner_bench_go; do
  docker exec -e PGPASSWORD="${PW}" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 \
    -c "UPDATE emby_libraries SET paths='$WORK/tree' WHERE id=1" >/dev/null
done

(cd "$ROOT" && go build -o "$WORK/godriver" ./tools/workers-parity/scanner/godriver)

echo "== bench python first scan =="
/usr/bin/time -v env DATABASE_URL="${PY_DB}" EMBY_IMAGE_DIR="$WORK/img_py" \
  "$PY" "$HERE/run_python.py" 1 2>&1 | grep -E '"added"|Elapsed|Maximum resident' || true
echo "== bench python second scan =="
/usr/bin/time -v env DATABASE_URL="${PY_DB}" EMBY_IMAGE_DIR="$WORK/img_py" \
  "$PY" "$HERE/run_python.py" 1 2>&1 | grep -E '"added"|Elapsed|Maximum resident' || true
echo "== bench go first scan =="
/usr/bin/time -v env DATABASE_URL="${GO_DB}" EMBY_IMAGE_DIR="$WORK/img_go" \
  "$WORK/godriver" 1 2>&1 | grep -E '"added"|Elapsed|Maximum resident' || true
echo "== bench go second scan =="
/usr/bin/time -v env DATABASE_URL="${GO_DB}" EMBY_IMAGE_DIR="$WORK/img_go" \
  "$WORK/godriver" 1 2>&1 | grep -E '"added"|Elapsed|Maximum resident' || true
echo "BENCH DONE"
