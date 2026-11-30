"""Loop Python backfill_thumbnails until done (max 5 rounds).
Env: DATABASE_URL, CEDAR_REF, EMBY_IMAGE_DIR, OUT=rounds json path.
Prints one JSON line per round: {processed,generated,skipped,last_id,done}.
"""
import json
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/worktrees/cedar-tip"))

from backend.database import SessionLocal
from backend.emby_server.image_store import backfill_thumbnails

out_path = os.environ.get("OUT", "/tmp/thumb-parity/py-rounds.json")
rounds = []
for _ in range(5):
    db = SessionLocal()
    try:
        res = backfill_thumbnails(db)
    finally:
        db.close()
    res = {k: res.get(k) for k in ("processed", "generated", "skipped", "last_id", "done")}
    rounds.append(res)
    print(json.dumps(res), flush=True)
    if res["done"]:
        break
with open(out_path, "w") as fh:
    json.dump(rounds, fh)
print("ROUNDS_SAVED", out_path)
