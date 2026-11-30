#!/bin/sh
# Enrich parity rerun: build both DBs, seed identical fixtures, run the
# Python worker (cedar) and the Go worker over the same fake TMDB/Douban
# data, dump end state, compare field by field.
#
# Env overrides: PG_PORT (default 54399), CEDAR_REF (default the
# cedar-step4-read worktree), SMOKE_VENV (default /data/home/smoke-venv),
# GO_ROOT (default this repo checkout).
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
GO_ROOT="${GO_ROOT:-$(cd "$HERE/../../.." && pwd)}"
PG_PORT="${PG_PORT:-54399}"
CEDAR_REF="${CEDAR_REF:-/data/home/worktrees/cedar-step4-read}"
SMOKE_VENV="${SMOKE_VENV:-/data/home/smoke-venv}"
WORK=/tmp/enrich-parity
mkdir -p "$WORK"
export FIXTURE_MEDIA="$WORK/media"
export PY_IMAGE_DIR="$WORK/py-images"
export GO_IMAGE_DIR="$WORK/go-images"

PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^POSTGRES_PASSWORD=//p')
[ -n "$PW" ] || { echo "cannot read pg-repro password" >&2; exit 1; }
PGU="postgresql://repro:${PW}@127.0.0.1:${PG_PORT}"
PY_URL="${PGU}/workers_enrich_py"
GO_URL="${PGU}/workers_enrich_go"

for db in workers_enrich_py workers_enrich_go; do
  docker exec pg-repro psql -U repro -c "DROP DATABASE IF EXISTS $db" >/dev/null
  docker exec pg-repro psql -U repro -c "CREATE DATABASE $db" >/dev/null
  docker exec pg-repro psql -U repro -d "$db" -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
done

# fake upstream servers (idempotent)
for spec in "fake_tmdb.py 18741 tmdb" "fake_douban.py 18742 douban"; do
  set -- $spec
  if ! curl -s -o /dev/null "http://127.0.0.1:$2/"; then
    nohup python3 "$HERE/$1" "$2" >"$WORK/fake-$3.log" 2>&1 &
  fi
done
sleep 1

rm -rf "$WORK/media" "$WORK/py-images" "$WORK/go-images" \
       "$WORK/py-tmdb-cache" "$WORK/go-tmdb-cache"
python3 "$HERE/prep_media.py"

(cd "$GO_ROOT" && go build -tags parityfixture -o "$WORK/worker-enrich" ./cmd/worker)

echo "== seed py =="
DATABASE_URL="$PY_URL" CEDAR_REF="$CEDAR_REF" \
  "$SMOKE_VENV/bin/python" "$HERE/seed.py" parity
echo "== seed go =="
DATABASE_URL="$GO_URL" CEDAR_REF="$CEDAR_REF" \
  "$SMOKE_VENV/bin/python" "$HERE/seed.py" parity

echo "== run python =="
DATABASE_URL="$PY_URL" CEDAR_REF="$CEDAR_REF" \
  EMBY_IMAGE_DIR="$PY_IMAGE_DIR" EMBY_TMDB_CACHE_DIR="$WORK/py-tmdb-cache" \
  "$SMOKE_VENV/bin/python" "$HERE/run_python.py" 2>&1 | tail -3

echo "== run go =="
DATABASE_URL="$GO_URL" WORKER_BIN="$WORK/worker-enrich" \
  EMBY_IMAGE_DIR="$GO_IMAGE_DIR" EMBY_TMDB_CACHE_DIR="$WORK/go-tmdb-cache" \
  sh "$HERE/run_go.sh" 2>&1 | tail -3

"$SMOKE_VENV/bin/python" "$HERE/dump.py" "$PY_URL" "$WORK/py.json"
"$SMOKE_VENV/bin/python" "$HERE/dump.py" "$GO_URL" "$WORK/go.json"
"$SMOKE_VENV/bin/python" "$HERE/compare.py" "$WORK/py.json" "$WORK/go.json"
