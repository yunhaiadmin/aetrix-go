#!/bin/sh
# Run the Go enrich worker in ONCE mode (startup recovery + drain +
# one full janitor pass at round 1440).
# Env: DATABASE_URL, WORKER_BIN; fake base URLs default to the fixture.
set -eu
BIN="${WORKER_BIN:-/tmp/enrich-parity/worker-enrich}"
export GO_WORKER_ENRICH_ENABLED=1 GO_WORKER_ONCE=1
export TMDB_API_BASE="${TMDB_API_BASE:-http://127.0.0.1:18741}"
export TMDB_API_KEYS="${TMDB_API_KEYS:-test-key}"
export DOUBAN_BASE_URL="${DOUBAN_BASE_URL:-http://127.0.0.1:18742}"
export EMBY_TMDB_CACHE_DIR="${EMBY_TMDB_CACHE_DIR:-/tmp/enrich-parity/go-tmdb-cache}"
export EMBY_IMAGE_DIR="${EMBY_IMAGE_DIR:-/tmp/enrich-parity/go-images}"
export EMBY_LOCALIZE_IMAGES=1
export IDENTIFY_UNFILLED_RETRY_SEC=0
"$BIN"
echo "GO_DONE"
