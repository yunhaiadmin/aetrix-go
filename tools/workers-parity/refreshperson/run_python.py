"""Run Python refresh_person_worker.run_once(db) once; write [stats] to OUT.
Env: DATABASE_URL, CEDAR_REF, OUT (default /tmp/refreshperson-parity/py-rounds.json).
TMDB is redirected via env TMDB_API_BASE (default http://127.0.0.1:18723);
Douban is redirected by monkeypatching douban.SUGGEST_URL + DoubanClient._get
(fake base http://127.0.0.1:18724) -- production code untouched.
Env must be set before importing backend modules (tmdb singleton reads env).
"""
import json
import os
import sys

os.environ.setdefault("TMDB_API_BASE", "http://127.0.0.1:18723")
os.environ.setdefault("TMDB_API_KEYS", "test-key")
os.environ.setdefault("EMBY_TMDB_CACHE_DIR",
                      "/tmp/refreshperson-parity/py-tmdb-cache")

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

import backend.emby_server.douban as douban

FAKE_DOUBAN = "http://127.0.0.1:18724"
douban.SUGGEST_URL = FAKE_DOUBAN + "/j/subject_suggest"
_orig_get = douban.DoubanClient._get


def _patched_get(self, url):
    return _orig_get(
        self, url.replace("https://movie.douban.com", FAKE_DOUBAN))


douban.DoubanClient._get = _patched_get

from backend.database import SessionLocal
from backend.emby_server import refresh_person_worker as rpw

out_path = os.environ.get("OUT", "/tmp/refreshperson-parity/py-rounds.json")
db = SessionLocal()
try:
    stats = rpw.run_once(db)
finally:
    db.close()
stats = {k: stats.get(k)
         for k in ("deduplicated", "images_fixed", "elapsed_sec")}
print(json.dumps(stats), flush=True)
with open(out_path, "w") as fh:
    json.dump([stats], fh)
print("ROUNDS_SAVED", out_path)
