#!/bin/sh
# Run the Go worker (ONCE mode) once; capture the "missing episodes round" log line.
# Env: DATABASE_URL, WORKER_BIN, OUT; MISSING_EPISODES_*/TMDB_* default to the fixture spec.
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
OUT="${OUT:-/tmp/missingepisodes-parity/go-rounds.json}"
BIN="${WORKER_BIN:-/tmp/missingepisodes-parity/worker-missing}"
LOG="${OUT%.json}.log"
export GO_WORKER_MISSING_EPISODES_ENABLED=1 GO_WORKER_ONCE=1
export MISSING_EPISODES_ENABLED=1
export MISSING_EPISODES_REFRESH_DAYS=7
export MISSING_EPISODES_MAX_SERIES_PER_ROUND=200
export MISSING_EPISODES_MAX_TMDB_CALLS_PER_ROUND=400
export MISSING_EPISODES_ROUND_BUDGET_SEC=600
export MISSING_EPISODES_INCLUDE_SPECIALS=0
export MISSING_EPISODES_JITTER_SEC=0
export MISSING_EPISODES_BUSY_PLAYS_5MIN=30
export MISSING_EPISODES_LOAD_RATIO=10
export TMDB_API_BASE="${TMDB_API_BASE:-http://127.0.0.1:18721}"
export TMDB_API_KEYS="${TMDB_API_KEYS:-test-key}"
export EMBY_TMDB_CACHE_DIR="${EMBY_TMDB_CACHE_DIR:-/tmp/missingepisodes-parity/go-tmdb-cache}"
"$BIN" >"$LOG" 2>&1 || { echo "GO WORKER EXITED NONZERO; LOG TAIL:"; tail -50 "$LOG"; exit 1; }
python3 "$HERE/parse_go_log.py" "$LOG" "$OUT" "missing episodes round" "checked,opened,kept_open,resolved,clean,tmdb_skipped,skipped_no_tmdb,invalidated,requests_closed,tmdb_calls,elapsed_sec"
