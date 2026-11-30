"""Python 侧驱动：真 auto_scan._tick 跑三个场景。

Env: DATABASE_URL, CEDAR_REF。scan_queue.enqueue / snapshot 打桩
捕获——捕获点就是 Python 生产形态的入队效果（进程内队列），与
Go 侧 Redis 桥载荷对账。每场景一行 JSON 打到 stdout：
{captures: [[library_id, trigger]...], last_run: <str|null>}。

场景一：到期首轮 → 入队 lib1/lib2/lib5、写 last_run=今天。
场景二：同日再跑 → should_run_today=False，零入队、last_run 不变。
场景三：删 last_run + snapshot 忙 → 零入队，但 last_run 仍被占位
写入（Python 按代码：先写 last_run 再 _enqueue_all，忙不回滚）。
"""
import json
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from backend.database import SessionLocal  # noqa: E402
import backend.models as bm  # noqa: E402
from backend.emby_server import auto_scan, scan_queue  # noqa: E402

captures = []
busy = {"on": False}


def cap_enqueue(library, trigger="auto", **kw):
    captures.append([int(library.id), trigger])
    return {"created": True}


def fake_snapshot():
    if busy["on"]:
        return {"running": {"library_id": 99}, "waiting": []}
    return {"running": None, "waiting": []}


scan_queue.enqueue = cap_enqueue
scan_queue.snapshot = fake_snapshot


def last_run():
    db = SessionLocal()
    try:
        row = db.query(bm.SystemConfig).filter_by(key="auto_scan_last_run").first()
        return row.value if row else None
    finally:
        db.close()


def drop_last_run():
    db = SessionLocal()
    try:
        db.query(bm.SystemConfig).filter_by(key="auto_scan_last_run").delete()
        db.commit()
    finally:
        db.close()


for name in ("round1", "round2"):
    before = len(captures)
    auto_scan._tick()
    print(json.dumps({"scene": name, "captures": captures[before:],
                      "last_run": last_run()}))
    sys.stdout.flush()

drop_last_run()
busy["on"] = True
before = len(captures)
auto_scan._tick()
print(json.dumps({"scene": "busy", "captures": captures[before:],
                  "last_run": last_run()}))
sys.stdout.flush()
