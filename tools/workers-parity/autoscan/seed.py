"""autoscan 对拍种子（第 4 步 S3-A3）。

Env: DATABASE_URL（当侧夹具库）, CEDAR_REF。

场景：auto_scan_time=00:00（恒到期）；
  lib1/lib2 启用无归属 → 入队；lib3 停用 → 不入；
  lib4 启用、node_id=9 且 remote_servers 有 id=9 → 远程归属跳过；
  lib5 启用、node_id=77 但无对应 server 行 → owner 为 None → 入队。
NODE_KEY 两侧都不设（self_node_id=None）。
"""
import hashlib
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from backend.database import Base, engine, SessionLocal  # noqa: E402
import backend.models as bm  # noqa: F401,E402
from backend.emby_server import models as em  # noqa: E402


def guid(n):
    return hashlib.md5(("fixture:as:%s" % n).encode()).hexdigest()


Base.metadata.create_all(engine)
db = SessionLocal()
db.add_all([
    bm.RemoteServer(id=9, name="远程节点", kind="emby", node_key="node-remote", url="http://127.0.0.1:9"),
    em.Library(id=1, guid=guid("lib1"), name="库一", is_enabled=True),
    em.Library(id=2, guid=guid("lib2"), name="库二", is_enabled=True),
    em.Library(id=3, guid=guid("lib3"), name="停用库", is_enabled=False),
    em.Library(id=4, guid=guid("lib4"), name="远程库", is_enabled=True, node_id=9),
    em.Library(id=5, guid=guid("lib5"), name="悬空归属库", is_enabled=True, node_id=77),
    bm.SystemConfig(key="auto_scan_time", value="00:00"),
])
db.commit()
db.close()
print("seeded")
