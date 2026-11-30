#!/bin/sh
# Run the Go worker once (ONCE mode) with a faked 'now' and capture the
# cover rotation round line as JSON.
# Env: DATABASE_URL, EMBY_IMAGE_DIR, OUT (rounds json path),
#      FAKE_NOW (RFC3339), WORKER_BIN, CEDAR_REF (for the font dir).
set -eu
OUT="${OUT:-/tmp/cr-parity/go-rounds.json}"
BIN="${WORKER_BIN:-/tmp/cr-parity/worker-cover}"
export GO_WORKER_COVER_DAILY_ROTATION_ENABLED=1 GO_WORKER_ONCE=1
export GO_WORKER_COVER_ROTATION_FAKE_NOW="${FAKE_NOW:?}"
export GO_WORKER_COVER_ROTATION_FONT_DIR="${CEDAR_REF:-/data/home/gate-shell-repo}/backend/assets/fonts"
export COVER_MIN_INTERVAL_SEC=0
export FOREGROUND_ACTIVE_SECONDS=0
"$BIN" 2>&1 | grep -E '"msg":"cover rotation round"' > /tmp/cr-parity/go-round.ndjson || true
python3 -c "
import json
last = {}
with open('/tmp/cr-parity/go-round.ndjson') as fh:
    for line in fh:
        if line.strip():
            last = json.loads(line)
result = {k: last.get(k) for k in ('due', 'selected', 'rendered', 'failed', 'skipped')}
with open('$OUT', 'w') as out:
    json.dump(result, out)
print(json.dumps(result))
"
echo "ROUNDS_SAVED $OUT"
