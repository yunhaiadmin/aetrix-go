"""changewatcher 基准种子：放量树（RC 100 目录×10 文件=1000、
Drive 50 目录×10 文件=500、本地 200 个新文件），测单轮全量
列举+快照落库耗时（基线轮）。

Env 同 seed.py，另加 BENCH_DIR（树文件落点，与 FIXTURE_DIR 同）。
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
MT = "2024-01-01T00:00:00.000Z"


def guid(n):
    return hashlib.md5(("fixture:cwb:%s" % n).encode()).hexdigest()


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

rc_dirs = {"": [{"name": "剧集", "dir": True, "size": 0, "modtime": MT, "id": ""}],
           "剧集": []}
for d in range(100):
    dname = "剧%03d" % d
    rc_dirs["剧集"].append({"name": dname, "dir": True, "size": 0,
                            "modtime": MT, "id": ""})
    rc_dirs["剧集/" + dname] = [
        {"name": "E%02d.mkv" % e, "dir": False, "size": 100 + e,
         "modtime": MT, "id": "rc-%d-%d" % (d, e)} for e in range(10)]
with open(os.path.join(FIXTURE, "rc_tree.json"), "w") as f:
    json.dump({"dirs": rc_dirs}, f, ensure_ascii=False)

files = [{"id": "fld_movie", "name": "电影", "parent": "DRIVE_C",
          "mime": FOLDER, "size": "0", "modified": MT}]
for d in range(50):
    fid = "fld%03d" % d
    files.append({"id": fid, "name": "片%03d" % d, "parent": "fld_movie",
                  "mime": FOLDER, "size": "0", "modified": MT})
    for e in range(10):
        files.append({"id": "df-%d-%d" % (d, e), "name": "M%02d.mkv" % e,
                      "parent": fid, "mime": "video/x-matroska",
                      "size": str(200 + e), "modified": MT})
with open(os.path.join(FIXTURE, "drive_tree.json"), "w") as f:
    json.dump({"files": files}, f, ensure_ascii=False)

with open(os.path.join(FIXTURE, "rclone.conf"), "w") as f:
    f.write("[gdrive]\ntype = drive\nscope = drive.readonly\n")
print("bench seeded")
