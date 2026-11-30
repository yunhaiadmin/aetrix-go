"""Run one Python item-sort-projection rebuild.
Env: DATABASE_URL, CEDAR_REF, OUT=<redacted>
rebuild_projection() does NOT commit (caller owns it); prints the
single-round stats line and writes [stats] to OUT.
NOTE: ITEM_CURSOR_PAGINATION_ENABLED=1 must be set by the caller --
the rebuild itself does not check the switch, but parity runs with
the feature on, as the Go runner does (its Enabled flag reads the
same env key).
"""
import json
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from backend.database import SessionLocal
from backend.emby_server.item_sort_projection import rebuild_projection

out_path = os.environ.get("OUT", "/tmp/itemproj-parity/py-rounds.json")
db = SessionLocal()
try:
    res = rebuild_projection(db)
    db.commit()
finally:
    db.close()
res = {k: res.get(k) for k in ("libraries", "updated", "deleted")}
print(json.dumps(res), flush=True)
with open(out_path, "w") as fh:
    json.dump([res], fh)
print("ROUNDS_SAVED", out_path)
