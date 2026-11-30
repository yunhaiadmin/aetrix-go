"""Run the Python enrich worker over the fixture DB until drained,
then run one full janitor pass (same function set as _janitor_loop,
with the 30/1440-round patrols forced once).

Env: DATABASE_URL, CEDAR_REF, OUT (log json, optional).
TMDB via env TMDB_API_BASE; Douban redirected by monkeypatching
douban.SUGGEST_URL + DoubanClient._get (refreshperson precedent) --
production code untouched.
"""
import json
import os
import sys

os.environ.setdefault("TMDB_API_BASE", "http://127.0.0.1:18741")
os.environ.setdefault("TMDB_API_KEYS", "test-key")
os.environ.setdefault("EMBY_TMDB_CACHE_DIR",
                      "/tmp/enrich-parity/py-tmdb-cache")
os.environ.setdefault("EMBY_LOCALIZE_IMAGES", "1")
# 两段写库的回队延迟在夹具里置 0（两侧同 env 同口径），使识别段
# 落库后同一轮即可被补资料队列认领，夹具不必等 300 秒。
os.environ.setdefault("IDENTIFY_UNFILLED_RETRY_SEC", "0")
os.environ.setdefault("EMBY_IMAGE_DIR", "/tmp/enrich-parity/py-images")

sys.path.insert(0, os.environ.get("CEDAR_REF",
                                  "/data/home/worktrees/cedar-step4-read"))

import backend.emby_server.douban as douban

FAKE_DOUBAN = os.environ.get("DOUBAN_BASE_URL", "http://127.0.0.1:18742")
douban.SUGGEST_URL = FAKE_DOUBAN + "/j/subject_suggest"
_orig_get = douban.DoubanClient._get


def _patched_get(self, url):
    return _orig_get(
        self, url.replace("https://movie.douban.com", FAKE_DOUBAN))


douban.DoubanClient._get = _patched_get

# 夹具假图床在回环地址：关掉图片出站守卫（生产环境图床为公网
# 地址、守卫放行）。Go 侧以 -tags parityfixture 同口径关闭。
import backend.emby_server.image_store as _image_store

_image_store.verify_outbound_url = lambda url: None

from backend.database import SessionLocal
from backend.emby_server import enrich_worker as ew

db = SessionLocal()
try:
    ew._recover_crashed(db)
    ew._suppress_flood(db)
    db.commit()
    rounds = 0
    for _ in range(10):
        batch = ew._claim_batch(db, 200, queue="identify")
        if len(batch) < 200:
            batch += ew._claim_batch(db, 200 - len(batch), queue="fill")
        if not batch:
            break
        rounds += 1
        if len(batch) > 1:
            ew._process_batch(db, batch)
        else:
            ew._process_item(db, batch[0])
    # janitor: one full pass (round + 30-round + 1440-round patrols)
    ew._reclaim_stale(db)
    ew.enrich_none_auto_reschedule(db)
    ew.enrich_failed_auto_reschedule(db)
    ew.parity_patrol_rescue(db)
    ew.fake_done_patrol(db)
    ew.merged_pending_patrol(db)
    ew.enrich_field_refill_recovery(db)
    ew.dirty_done_patrol(db)
    ew.image_backlog_patrol(db)
    ew.blurhash_patrol(db)
    db.commit()
finally:
    db.close()
print(json.dumps({"rounds": rounds}), flush=True)
print("PY_DONE")
