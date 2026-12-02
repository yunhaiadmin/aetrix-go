"""G9c 自动续费影子验证：Python 侧单轮驱动（灰度设计稿 §4.6）。

以固定 now 调 process_auto_renewals——即生产调度入口
run_auto_renewals_async 的同步本体——再走同一条
send_fulfill_notifications 在事务提交后统一发站内信。与生产调度
的唯一差别是 now 固定，以便与 Go 侧双跑逐项对齐。

环境：DATABASE_URL、Cedar CEDAR_REF、FIXTURE_NOW、FIXTURE_OUT。
输出 JSON：{renewed, failed, skipped, pending[]}。
"""
import asyncio
import json
import os
import sys
import time

os.environ.setdefault("TZ", "Asia/Shanghai")
time.tzset()

sys.path.insert(0, os.environ.get(
    "CEDAR_REF", os.path.expanduser("~/workspace/tmp/cedar-ref")))

from datetime import datetime  # noqa: E402

from backend.auto_renew import process_auto_renewals  # noqa: E402
from backend.api.economy import send_fulfill_notifications  # noqa: E402
from backend.database import SessionLocal  # noqa: E402

now = datetime.fromisoformat(os.environ["FIXTURE_NOW"])
db = SessionLocal()
try:
    result = process_auto_renewals(db, now=now)
finally:
    db.close()

asyncio.run(send_fulfill_notifications(result["pending_notifications"]))

out = {
    "renewed": result["renewed"],
    "failed": result["failed"],
    "skipped": result["skipped"],
    "pending": [
        {
            "event_type": p.get("event_type"),
            "user_id": p.get("user_id"),
            "title": p.get("title"),
            "content": p.get("content"),
            "related_id": p.get("related_id"),
        }
        for p in result["pending_notifications"]
    ],
}
with open(os.environ["FIXTURE_OUT"], "w", encoding="utf-8") as f:
    json.dump(out, f, ensure_ascii=False, indent=1)
print(f"py runner: renewed={out['renewed']} failed={out['failed']} "
      f"skipped={out['skipped']} pending={len(out['pending'])}")
