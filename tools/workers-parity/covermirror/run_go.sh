#!/bin/sh
# Run the Go worker binary once (ONCE mode), one round.
# Env: DATABASE_URL, EMBY_IMAGE_DIR, WORKER_BIN, OUT.
# Parses the slog JSON "cover mirror round" line into [{claimed, success, failed}].
set -eu
OUT="${OUT:-/tmp/cm-parity/go-rounds.json}"
BIN="${WORKER_BIN:-/tmp/cm-parity/worker-cm}"
export GO_WORKER_COVER_MIRROR_ENABLED=1 GO_WORKER_ONCE=1
export COVER_MIRROR_ENABLED=1 COVER_MIRROR_RETRY_MAX=3 COVER_MIRROR_WORKER_CONCURRENCY=1
export FOREGROUND_ACTIVE_SECONDS=0
"$BIN" 2>&1 | grep -F '"msg":"cover mirror round"' > "${OUT%.json}.ndjson" || true
OUT="$OUT" python3 -c "
import json, os, sys
nd = os.environ['OUT'][:-5] + '.ndjson'
rounds = []
with open(nd) as fh:
    for line in fh:
        if not line.strip():
            continue
        d = json.loads(line)
        rounds.append({'claimed': d['claimed'], 'success': d['success'], 'failed': d['failed']})
if len(rounds) != 1:
    print('expected 1 round log line, got %d' % len(rounds), file=sys.stderr)
    sys.exit(1)
with open(os.environ['OUT'], 'w') as out:
    json.dump(rounds, out)
print(json.dumps(rounds))
"
echo "ROUNDS_SAVED $OUT"
