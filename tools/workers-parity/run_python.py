"""Run the real Python backfill_webp once against the fixture DB."""
import json
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/worktrees/cedar-tip"))

from backend.database import SessionLocal
from backend.emby_server import image_store

db = SessionLocal()
try:
    res = image_store.backfill_webp(db, batch_size=100000, max_seconds=1800)
finally:
    db.close()
print("PYRESULT " + json.dumps(res, sort_keys=True))
