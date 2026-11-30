"""Run Python cover daily rotation once with a fixed 'now', then drain
the in-process cover queue and report per-library final states.

Env: DATABASE_URL, CEDAR_REF, EMBY_IMAGE_DIR, OUT (rounds json path),
     FIXED_NOW (ISO local datetime), COVER_MIN_INTERVAL_SEC=0 and
     COVER_DAILY_ROTATION_MAX_LIBS are read by the cedar modules from
     the process env (set by rerun.sh before launch).
"""
import json
import os
import sys
import time
from datetime import datetime

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from backend.database import SessionLocal
from backend.api import library_cover as lc
from backend.emby_server import cover_rotation as cr

out_path = os.environ.get("OUT", "/tmp/cr-parity/py-rounds.json")
fixed_now = datetime.fromisoformat(os.environ["FIXED_NOW"])

db = SessionLocal()
try:
    enqueued = cr.run_daily_rotation(db, now=fixed_now)
finally:
    db.close()

deadline = time.time() + 300
while time.time() < deadline:
    with lc._COVER_LOCK:
        busy = bool(lc._COVER_PENDING or lc._COVER_RUNNING)
    if not busy:
        break
    time.sleep(0.2)
else:
    raise SystemExit("cover queue did not drain in 300s")

statuses = {str(i): lc.cover_status(i).get("state", "idle")
            for i in range(1, 200)}
statuses = {k: v for k, v in statuses.items() if v != "idle"}
result = {"enqueued": enqueued, "statuses": statuses}
with open(out_path, "w") as fh:
    json.dump(result, fh)
print(json.dumps(result))
print("ROUNDS_SAVED", out_path)
