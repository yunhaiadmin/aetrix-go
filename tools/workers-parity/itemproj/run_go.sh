#!/bin/sh
# Run the Go worker (ONCE mode) for item sort projection, one round.
# Env: DATABASE_URL, OUT=<redacted>
# WORKER_BIN defaults to the binary built by rerun.sh.
set -eu
OUT="${OUT:-/tmp/itemproj-parity/go-rounds.json}"
BIN="${WORKER_BIN:-/tmp/itemproj-parity/worker-itemproj}"
ROOT=/tmp/itemproj-parity
export GO_WORKER_ITEM_SORT_PROJECTION_ENABLED=1 GO_WORKER_ONCE=1
# Go runner Enabled reads ITEM_CURSOR_PAGINATION_ENABLED (default 0):
# parity runs with the feature explicitly on.
export ITEM_CURSOR_PAGINATION_ENABLED=1
# 前台闸在对拍环境无 Redis 写权限时按不活跃降级；显式关掉以求确定性
export FOREGROUND_ACTIVE_SECONDS=0
"$BIN" 2>&1 | grep -E '"msg":"item sort projection round"' | tee "$ROOT/go-rounds.ndjson" || true
python3 -c "
import json
rounds = []
with open('$ROOT/go-rounds.ndjson') as fh:
    for line in fh:
        if not line.strip():
            continue
        d = json.loads(line)
        rounds.append({k: d.get(k) for k in ('libraries','updated','deleted')})
with open('$OUT', 'w') as out:
    json.dump(rounds, out)
print(json.dumps(rounds))
"
echo "ROUNDS_SAVED $OUT"
