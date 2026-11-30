"""dynamiclibrary 基准（Python 侧）：lib2 单库刷新 ×5 取均值。

用法：bench.py（Env: DATABASE_URL, CEDAR_REF）
每轮先复位（删成员、状态清空、next 设过去）再计 refresh_library。
成员规模由 seed.py 决定（7 条候选）——这是调度/换代固定开销
基准；大库行为由 compute 的全表扫描主导，两侧同口径。
"""
import os
import sys
import time
from datetime import datetime

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from backend.database import SessionLocal  # noqa: E402
from backend.emby_server import dynamic_library, models as em  # noqa: E402

db = SessionLocal()
times = []
for _ in range(5):
    db.query(em.DynamicLibraryItem).filter_by(library_id=2).delete()
    lib = db.query(em.Library).filter_by(id=2).one()
    lib.last_refresh_status = None
    lib.next_refresh_at = datetime(2020, 1, 1)
    db.commit()
    t0 = time.perf_counter()
    res = dynamic_library.refresh_library(db, lib)
    times.append((time.perf_counter() - t0) * 1000)
    assert res["status"] == "ok", res
db.close()
print("python refresh_library lib2: avg %.1f ms over %d runs %s"
      % (sum(times) / len(times), len(times),
         ["%.1f" % t for t in times]))
