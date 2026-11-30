#!/bin/sh
# Run the Go worker (ONCE mode) once; capture the "refresh person round" log line.
# Env: DATABASE_URL, WORKER_BIN, OUT; TMDB/DOUBAN base URLs default to the fixture.
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
OUT="${OUT:-/tmp/refreshperson-parity/go-rounds.json}"
BIN="${WORKER_BIN:-/tmp/refreshperson-parity/worker-refresh}"
LOG="${OUT%.json}.log"
export GO_WORKER_REFRESH_PERSON_ENABLED=1 GO_WORKER_ONCE=1
export TMDB_API_BASE="${TMDB_API_BASE:-http://127.0.0.1:18723}"
export TMDB_API_KEYS="${TMDB_API_KEYS:-test-key}"
export EMBY_TMDB_CACHE_DIR="${EMBY_TMDB_CACHE_DIR:-/tmp/refreshperson-parity/go-tmdb-cache}"
export DOUBAN_BASE_URL="${DOUBAN_BASE_URL:-http://127.0.0.1:18724}"
"$BIN" >"$LOG" 2>&1 || { echo "GO WORKER EXITED NONZERO; LOG TAIL:"; tail -50 "$LOG"; exit 1; }
python3 "$HERE/parse_go_log.py" "$LOG" "$OUT" "refresh person round" "deduplicated,images_fixed,elapsed_sec"
