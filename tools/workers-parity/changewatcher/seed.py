"""changewatcher 对拍种子（第 4 步 S3-A5）。

Env: DATABASE_URL, CEDAR_REF, FIXTURE_DIR（树文件/rclone.conf
落点）, MEDIA_DIR, RC_URL（假 RC 基址）, SA_DIR。

场景（三库各一个来源）：
  lib1 本地来源 MEDIA_DIR/libA（内含 old.mkv，mtime 设为
  2024 年 → 首轮 find 窗口外、基线为空）；
  lib2 RC 挂载 mount1 子目录 /剧集（树：旧剧/E01.mkv）；
  lib3 Drive 挂载 mount2 子目录 /电影（树：旧片.mkv）。
首轮全基线（零入队、快照落行），两轮之间由驱动变出新文件
（本地新文件 + 两棵树各加一个文件 + 远程源状态回拨 2 小时
绕过 1 小时快照节流），次轮应各入队一次定向扫描。
"""
import hashlib
import json
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from backend.database import Base, engine, SessionLocal  # noqa: E402
import backend.models as bm  # noqa: F401,E402
from backend.emby_server import models as em  # noqa: E402

FIXTURE = os.environ["FIXTURE_DIR"]
MEDIA = os.environ["MEDIA_DIR"]
RC_URL = os.environ["RC_URL"]
FOLDER = "application/vnd.google-apps.folder"


def guid(n):
    return hashlib.md5(("fixture:cw:%s" % n).encode()).hexdigest()


Base.metadata.create_all(engine)
db = SessionLocal()
db.add_all([
    em.StorageMount(id=1, name="假RC", mount_type="rclone",
                    path="rclone:gdrive:",
                    config=json.dumps({"rc_url": RC_URL}),
                    is_enabled=True),
    em.StorageMount(id=2, name="假Drive", mount_type="drive",
                    path="drive:DRIVE_C",
                    config=json.dumps({"drive_id": "DRIVE_C"}),
                    is_enabled=True),
    em.Library(id=1, guid=guid("lib1"), name="本地库", is_enabled=True),
    em.Library(id=2, guid=guid("lib2"), name="RC库", is_enabled=True),
    em.Library(id=3, guid=guid("lib3"), name="Drive库", is_enabled=True),
    em.LibrarySource(library_id=1, mount_id=None,
                     sub_path=MEDIA + "/libA", is_enabled=True),
    em.LibrarySource(library_id=2, mount_id=1, sub_path="/剧集",
                     is_enabled=True),
    em.LibrarySource(library_id=3, mount_id=2, sub_path="/电影",
                     is_enabled=True),
])
db.commit()
db.close()

rc_tree = {"dirs": {
    "": [{"name": "剧集", "dir": True, "size": 0,
          "modtime": "2024-01-01T00:00:00.000Z", "id": ""}],
    "剧集": [{"name": "旧剧", "dir": True, "size": 0,
              "modtime": "2024-01-01T00:00:00.000Z", "id": ""}],
    "剧集/旧剧": [{"name": "E01.mkv", "dir": False, "size": 100,
                   "modtime": "2024-01-01T00:00:00.000Z", "id": "rc-f1"}],
}}
with open(os.path.join(FIXTURE, "rc_tree.json"), "w") as f:
    json.dump(rc_tree, f, ensure_ascii=False)

drive_tree = {"files": [
    {"id": "fld_movie", "name": "电影", "parent": "DRIVE_C",
     "mime": FOLDER, "size": "0", "modified": "2024-01-01T00:00:00.000Z"},
    {"id": "f_old", "name": "旧片.mkv", "parent": "fld_movie",
     "mime": "video/x-matroska", "size": "300",
     "modified": "2024-01-01T00:00:00.000Z"},
]}
with open(os.path.join(FIXTURE, "drive_tree.json"), "w") as f:
    json.dump(drive_tree, f, ensure_ascii=False)

with open(os.path.join(FIXTURE, "rclone.conf"), "w") as f:
    f.write("[gdrive]\ntype = drive\nscope = drive.readonly\n")
print("seeded")
