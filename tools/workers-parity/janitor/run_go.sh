#!/bin/bash
# Run the Go janitor once (GO_WORKER_ONCE) and extract the rounds
# dict from the "janitor round" slog line into $1 (JSON file).
set -euo pipefail
WT=/data/home/worktrees/step3-janitor
OUT_JSON="$1"
LOG=$(mktemp)
cd "$WT"
go build -o /tmp/janitor-parity-worker ./cmd/worker
GO_WORKER_ONCE=1 GO_WORKER_JANITOR_ENABLED=1 \
    /tmp/janitor-parity-worker >"$LOG" 2>&1 || {
        echo "go worker failed"; cat "$LOG"; exit 1; }
python3 - "$LOG" "$OUT_JSON" <<'PYEOF'
import json
import sys

keys = [
    "sessions_reaped", "sessions_pruned",
    "emby_tokens_purged", "item_facets_backfilled",
    "item_facets_orphans", "scan_dir_states_pruned",
    "scan_runs_pruned", "decision_rounds_pruned",
    "drive_error_events_pruned", "play_access_events_pruned",
    "images_pruned", "images_freed_bytes", "thumbs_backfilled",
    "thumbs_backfill_done", "subtitle_cache_pruned",
    "tmdb_cache_pruned", "ai_usage_pruned",
    "query_plans_optimized", "idle_gc_done",
]
rounds = None
for line in open(sys.argv[1]):
    if '"msg":"janitor round"' not in line:
        continue
    rec = json.loads(line)
    rounds = {k: rec[k] for k in keys}
if rounds is None:
    print("no janitor round line found")
    sys.exit(1)
with open(sys.argv[2], "w") as fh:
    json.dump(rounds, fh, sort_keys=True)
print("go rounds:", json.dumps(rounds, sort_keys=True))
PYEOF
