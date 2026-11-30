#!/bin/sh
# Bench: 300 bound movies pending in the fill queue; measure drain
# wall-clock + peak RSS for the Python worker vs the Go worker.
# Red line (spec section 6): Go drain speed must not be lower than Python.
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
GO_ROOT="${GO_ROOT:-$(cd "$HERE/../../.." && pwd)}"
PG_PORT="${PG_PORT:-54399}"
CEDAR_REF="${CEDAR_REF:-/data/home/worktrees/cedar-step4-read}"
SMOKE_VENV="${SMOKE_VENV:-/data/home/smoke-venv}"
WORK=/tmp/enrich-parity
mkdir -p "$WORK"
export FIXTURE_MEDIA="$WORK/media"

PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^POSTGRES_PASSWORD=//p')
PGU="postgresql://repro:${PW}@127.0.0.1:${PG_PORT}"
PY_URL="${PGU}/workers_enrich_py"
GO_URL="${PGU}/workers_enrich_go"

for spec in "fake_tmdb.py 18741 tmdb" "fake_douban.py 18742 douban"; do
  set -- $spec
  if ! curl -s -o /dev/null "http://127.0.0.1:$2/"; then
    nohup python3 "$HERE/$1" "$2" >"$WORK/fake-$3.log" 2>&1 &
  fi
done
sleep 1
(cd "$GO_ROOT" && go build -tags parityfixture -o "$WORK/worker-enrich" ./cmd/worker)

seed_db() {
  docker exec pg-repro psql -U repro -c "DROP DATABASE IF EXISTS $1" >/dev/null
  docker exec pg-repro psql -U repro -c "CREATE DATABASE $1" >/dev/null
  docker exec pg-repro psql -U repro -d "$1" -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
  DATABASE_URL="$2" CEDAR_REF="$CEDAR_REF" "$SMOKE_VENV/bin/python" "$HERE/seed.py" bench
}

rm -rf "$WORK/py-images" "$WORK/py-tmdb-cache"
echo "== bench python (300 bound movies, fill queue) =="
seed_db workers_enrich_py "$PY_URL"
/usr/bin/time -v env DATABASE_URL="$PY_URL" CEDAR_REF="$CEDAR_REF" \
  EMBY_IMAGE_DIR="$WORK/py-images" EMBY_TMDB_CACHE_DIR="$WORK/py-tmdb-cache" \
  "$SMOKE_VENV/bin/python" "$HERE/run_python.py" \
  >"$WORK/bench-py.log" 2>"$WORK/bench-py.time"
grep -E "Elapsed|Maximum resident" "$WORK/bench-py.time"

rm -rf "$WORK/go-images" "$WORK/go-tmdb-cache"
echo "== bench go =="
seed_db workers_enrich_go "$GO_URL"
/usr/bin/time -v env DATABASE_URL="$GO_URL" WORKER_BIN="$WORK/worker-enrich" \
  EMBY_IMAGE_DIR="$WORK/go-images" EMBY_TMDB_CACHE_DIR="$WORK/go-tmdb-cache" \
  sh "$HERE/run_go.sh" \
  >"$WORK/bench-go.log" 2>"$WORK/bench-go.time"
grep -E "Elapsed|Maximum resident" "$WORK/bench-go.time"
