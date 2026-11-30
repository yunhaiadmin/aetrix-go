"""Run Python process_mirror_batch(db) once; write rounds [{claimed, success, failed}].
Env: DATABASE_URL, CEDAR_REF, OUT, COVER_MIRROR_ENABLED,
COVER_MIRROR_RETRY_MAX, COVER_MIRROR_WORKER_CONCURRENCY, EMBY_IMAGE_DIR
(module constants are read at import time, so env must be exported
before this process starts).
"""
import json
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from backend.database import SessionLocal
from backend.emby_server import cover_mirror as cm

out_path = os.environ.get("OUT", "/tmp/cm-parity/py-rounds.json")
db = SessionLocal()
try:
    res = cm.process_mirror_batch(db)
finally:
    db.close()
res = {k: res.get(k) for k in ("claimed", "success", "failed")}
rounds = [res]
print(json.dumps(res), flush=True)
with open(out_path, "w") as fh:
    json.dump(rounds, fh)
print("ROUNDS_SAVED", out_path)
