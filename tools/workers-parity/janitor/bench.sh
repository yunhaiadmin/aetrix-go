#!/bin/bash
# Janitor benchmark: same seeded volume, one tick per side,
# wall time + peak RSS via /usr/bin/time -v.
# Volume: 300 stale sessions, 2000 expired tokens, 3000 expired
# drive error events, 3000 items awaiting facets backfill,
# 3000 excess scan runs, 300 aged files per cache tree.
set -euo pipefail
HERE=/data/home/worktrees/step3-janitor/tools/workers-parity/janitor
SMOKE_VENV=${SMOKE_VENV:-/data/home/smoke-venv}
PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | grep '^POSTGRES_PASSWORD' | cut -d '=' -f 2-)
PG_BASE="postgresql://repro:${PW}@localhost:54399"
WORK=$(mktemp -d /tmp/janitor-bench.XXXXXX)
echo "workdir: $WORK"

export EMBY_LOCALIZE_IMAGES=1
export EMBY_THUMB_BACKFILL_IN_JANITOR=0

bench_side() {
    local side=$1 db=$2
    local root="$WORK/$side"
    mkdir -p "$root/img" "$root/sub" "$root/tmdb"
    docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres \
        -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db" >/dev/null
    docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres \
        -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
    docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d "$db" \
        -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
    export DATABASE_URL="$PG_BASE/$db"
    export JANITOR_IMG_DIR="$root/img"
    export JANITOR_SUB_DIR="$root/sub"
    export JANITOR_TMDB_DIR="$root/tmdb"
    export EMBY_IMAGE_DIR="$root/img"
    export EMBY_SUBTITLE_DIR="$root/sub"
    export EMBY_TMDB_CACHE_DIR="$root/tmdb"
    "$SMOKE_VENV/bin/python" "$HERE/seed.py" bench
    echo "== $side tick =="
    if [ "$side" = py ]; then
        /usr/bin/time -v "$SMOKE_VENV/bin/python" "$HERE/run_python.py" \
            "$WORK/py_rounds.json" >"$WORK/py.out" 2>"$WORK/py.time"
    else
        /usr/bin/time -v "$HERE/run_go.sh" "$WORK/go_rounds.json" \
            >"$WORK/go.out" 2>"$WORK/go.time"
    fi
    grep -E "Elapsed \(wall|Maximum resident" "$WORK/$side.time" || true
    cat "$WORK/$side.out" | tail -1
}

bench_side py workers_janitor_bench_py
bench_side go workers_janitor_bench_go
echo "== rounds side by side =="
"$SMOKE_VENV/bin/python" - "$WORK/py_rounds.json" "$WORK/go_rounds.json" <<'PYEOF'
import json
import sys

py = json.load(open(sys.argv[1]))
go = json.load(open(sys.argv[2]))
for k in sorted(set(py) | set(go)):
    mark = "" if py.get(k) == go.get(k) else "  <-- DIFF"
    print("%-28s py=%-12r go=%-12r%s" % (k, py.get(k), go.get(k), mark))
PYEOF
