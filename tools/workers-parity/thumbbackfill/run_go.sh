#!/bin/sh
# Loop the Go worker (ONCE mode) until done (max 5 rounds).
# Env: DATABASE_URL, EMBY_IMAGE_DIR, OUT=rounds json path, WORKER_BIN.
set -eu
OUT="${OUT:-/tmp/thumb-parity/go-rounds.json}"
BIN="${WORKER_BIN:-/tmp/thumb-parity/worker-thumb}"
export GO_WORKER_THUMB_BACKFILL_ENABLED=1 GO_WORKER_ONCE=1
export EMBY_LOCALIZE_IMAGES=1
# 前台闸在对拍环境无 Redis 写权限时按不活跃降级；显式关掉以求确定性
export FOREGROUND_ACTIVE_SECONDS=0
i=0
: > /tmp/thumb-parity/go-rounds.ndjson
while [ "$i" -lt 5 ]; do
  i=$((i+1))
  "$BIN" 2>&1 | grep -E '"msg":"thumb backfill round"' | tee -a /tmp/thumb-parity/go-rounds.ndjson || true
  done_flag=$(python3 -c "
import json
last = None
with open('/tmp/thumb-parity/go-rounds.ndjson') as fh:
    for line in fh:
        if line.strip():
            last = json.loads(line)
print('true' if last and last.get('done') else 'false')
")
  if [ "$done_flag" = "true" ]; then break; fi
done
python3 -c "
import json
rounds = []
with open('/tmp/thumb-parity/go-rounds.ndjson') as fh:
    for line in fh:
        if not line.strip():
            continue
        d = json.loads(line)
        rounds.append({k: d.get(k) for k in ('processed','generated','skipped','last_id','done')})
with open('$OUT', 'w') as out:
    json.dump(rounds, out)
print(json.dumps(rounds))
"
echo "ROUNDS_SAVED $OUT"
