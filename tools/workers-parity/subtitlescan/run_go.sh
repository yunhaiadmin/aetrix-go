#!/bin/sh
# Run the Go worker binary twice (ONCE mode), one round each.
# Env: DATABASE_URL, WORKER_BIN, OUT.
# Parses the slog JSON "subtitle scan round" lines into [{checked, updated}].
set -eu
OUT="${OUT:-/tmp/sub-parity/go-rounds.json}"
BIN="${WORKER_BIN:-/tmp/sub-parity/worker-sub}"
ND="${OUT%.json}.ndjson"
export GO_WORKER_SUBTITLE_SCAN_ENABLED=1 GO_WORKER_ONCE=1
export SUBTITLE_SCAN_ENABLED=1 SUBTITLE_SCAN_BATCH_LIMIT=10000
export FOREGROUND_ACTIVE_SECONDS=0
i=0
: > "$ND"
while [ "$i" -lt 2 ]; do
  i=$((i+1))
  "$BIN" 2>&1 | grep -F '"msg":"subtitle scan round"' | tee -a "$ND" || true
done
OUT="$OUT" ND="$ND" python3 -c "
import json, os, sys
rounds = []
with open(os.environ['ND']) as fh:
    for line in fh:
        if not line.strip():
            continue
        d = json.loads(line)
        rounds.append({'checked': d['checked'], 'updated': d['updated']})
if len(rounds) != 2:
    print('expected 2 round log lines, got %d' % len(rounds), file=sys.stderr)
    sys.exit(1)
with open(os.environ['OUT'], 'w') as out:
    json.dump(rounds, out)
print(json.dumps(rounds))
"
echo "ROUNDS_SAVED $OUT"
