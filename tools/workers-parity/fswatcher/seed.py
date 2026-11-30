"""fswatcher 对拍种子（第 4 步 S3-A4）。

Env: DATABASE_URL, CEDAR_REF, MEDIA_DIR（两侧共用的真实目录树）。

场景：
  lib1 来源行指向 MEDIA_DIR/libA（新表路径）→ 应被监听；
  lib2 旧列 paths 指向 MEDIA_DIR/libB → 应被监听；
  lib3 旧列 paths 指向不存在的目录 → degraded「目录不存在或
  不可读」；
  lib4 旧列 paths 指向有 150 个子目录的 libD，FS_WATCH_MAX_
  SUBDIRS=100 → degraded「子目录过多（>100）」。
"""
import hashlib
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from backend.database import Base, engine, SessionLocal  # noqa: E402
import backend.models as bm  # noqa: F401,E402
from backend.emby_server import models as em  # noqa: E402

MEDIA = os.environ["MEDIA_DIR"]


def guid(n):
    return hashlib.md5(("fixture:fw:%s" % n).encode()).hexdigest()


Base.metadata.create_all(engine)
db = SessionLocal()
db.add_all([
    em.Library(id=1, guid=guid("lib1"), name="来源行库", is_enabled=True),
    em.Library(id=2, guid=guid("lib2"), name="旧列库", is_enabled=True,
               paths=MEDIA + "/libB"),
    em.Library(id=3, guid=guid("lib3"), name="缺失库", is_enabled=True,
               paths=MEDIA + "/missing"),
    em.Library(id=4, guid=guid("lib4"), name="多子目录库", is_enabled=True,
               paths=MEDIA + "/libD"),
    em.LibrarySource(library_id=1, mount_id=None,
                     sub_path=MEDIA + "/libA", is_enabled=True),
])
db.commit()
db.close()
print("seeded")
