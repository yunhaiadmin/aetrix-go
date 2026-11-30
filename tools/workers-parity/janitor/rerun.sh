#!/bin/bash
# Full janitor parity rerun: fresh scratch DBs + file trees per
# side, same seed, one tick each, hard compare.
# Prereq: pg-repro container up (0.0.0.0:54399), gate-shell-repo at
# /data/home/gate-shell-repo, smoke-venv with cedar deps.
set -euo pipefail
HERE=/data/home/worktrees/step3-janitor/tools/workers-parity/janitor
SMOKE_VENV=${SMOKE_VENV:-/data/home/smoke-venv}
PW=$(docker inspect pg-repro --format '{{range .Config.Env}}{{println .}}{{end}}' | grep '^POSTGRES_PASSWORD' | cut -d '=' -f 2-)
PG_BASE="postgresql://repro:${PW}@localhost:54399"
WORK=$(mktemp -d /tmp/janitor-parity.XXXXXX)
echo "workdir: $WORK"

export EMBY_LOCALIZE_IMAGES=1
export EMBY_IMAGE_GRACE_SECONDS=3600
export EMBY_IMAGE_CACHE_MB=1
export EMBY_TMDB_CACHE_MB=1
export EMBY_THUMB_BACKFILL_IN_JANITOR=0
export SESSION_RETENTION_DAYS=30
export SUB_CACHE_MAX_FILES=4
export SUB_CACHE_MAX_DAYS=7

run_side() {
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
    "$SMOKE_VENV/bin/python" "$HERE/seed.py" parity
    if [ "$side" = py ]; then
        "$SMOKE_VENV/bin/python" "$HERE/run_python.py" "$WORK/py_rounds.json"
    else
        "$HERE/run_go.sh" "$WORK/go_rounds.json"
    fi
    "$SMOKE_VENV/bin/python" "$HERE/dump.py" "$WORK/${side}_dump.json"
}

run_side py workers_janitor_py
run_side go workers_janitor_go
"$SMOKE_VENV/bin/python" "$HERE/compare.py" \
    "$WORK/py_dump.json" "$WORK/go_dump.json" \
    "$WORK/py_rounds.json" "$WORK/go_rounds.json"
