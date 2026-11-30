"""Run Python _scan_once() twice (round 2 exercises wraparound).
Env: DATABASE_URL, CEDAR_REF, OUT, SUBTITLE_SCAN_ENABLED,
SUBTITLE_SCAN_BATCH_LIMIT (read at import time, must be exported
before this process starts).
Writes rounds [{checked, updated}] to OUT.
"""
import json
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from backend.emby_server.subtitle_scan_worker import _scan_once

out_path = os.environ.get("OUT", "/tmp/sub-parity/py-rounds.json")
rounds = []
for _ in range(2):
    checked, updated = _scan_once()
    rounds.append({"checked": checked, "updated": updated})
    print(json.dumps(rounds[-1]), flush=True)
with open(out_path, "w") as fh:
    json.dump(rounds, fh)
print("ROUNDS_SAVED", out_path)
