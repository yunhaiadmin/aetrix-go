"""驱动 Python 现行 probe 工人跑一轮完整消化（确定性串行版）：
启动回收 → triage → 配额复活 → 循环认领+process_item 到队列见底
→ 变体探活一轮 → 导出终态 JSON。

用法：run_python.py <out.json>
Env: DATABASE_URL, CEDAR_REF, MEDIAINFO_JSON_DIR,
     VARIANT_AVAILABILITY_PROBE_ENABLED=1。
"""
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/worktrees/cedar-tip"))

from backend.database import SessionLocal  # noqa: E402
from backend.emby_server import probe_worker as pw  # noqa: E402
from backend.emby_server import variant_availability as va  # noqa: E402


def main():
    db = SessionLocal()
    try:
        pw.reclaim_stale(db, ttl_sec=None)
        pw.triage(db)
        pw.revive_quota_failed(db)
    finally:
        db.close()
    for _ in range(100):
        db = SessionLocal()
        try:
            rows = pw._claim_rows(db, 20, exclude_prefixes=())
        finally:
            db.close()
        if not rows:
            break
        for item_id, fp in rows:
            pw.process_item(item_id, pw.mount_key(fp))
    va.probe_variants_once(SessionLocal)
    sys.argv = [sys.argv[0], sys.argv[1]]
    import dump as d
    d.main()


if __name__ == "__main__":
    main()
