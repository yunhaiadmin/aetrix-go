"""drivechanges 对拍种子。

用法：seed.py parity | seed.py bench
Env: DATABASE_URL（当侧夹具库）, CEDAR_REF, FIXTURE_DIR（共享产物：
rclone.conf / scenario.json，两侧读同一份）。

parity 场景（7 个盘）：
  DRIVE_A   两页变化：视频/文件夹/无关目录/非视频/删除/回收站/跨盘
            子目录不命中；映射到 lib1、lib5；软删 movie+episode。
  DRIVE_A2  变化命中 lib2（FUSE + mount 两种 fs 前缀）与 lib6。
  DRIVE_F   与 A2 同轮命中 lib6 → Redis 桥 dedup 差异（D-S1-2）。
  myDrive:pers 个人盘（spaces=drive），命中 lib1 的 /动画 来源。
  DRIVE_D   list 404 → 标 dead，次轮跳过。
  DRIVE_E   list 410 → 恢复新 token 不计 errors，次轮正常。
  DRIVE_B   无 token → 首轮只初始化，次轮拉到变化但无候选库。
两侧各跑两轮（轮间 Go 侧 FLUSHALL 模拟消费者 ACK 完一轮）。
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
FOLDER = "application/vnd.google-apps.folder"


def guid(n):
    return hashlib.md5(("fixture:dc:%s" % n).encode()).hexdigest()


def video(fid, name, parent):
    return {"fileId": fid, "file": {"id": fid, "name": name,
                                    "parents": [parent], "mimeType": "video/mp4"}}


def folder(fid, name, parent):
    return {"fileId": fid, "file": {"id": fid, "name": name,
                                    "parents": [parent], "mimeType": FOLDER}}


def meta(fid, name, parents):
    return {"status": 200, "body": {"id": fid, "name": name, "parents": parents}}


def page(changes, next_token=None, new_start=None):
    body = {"changes": changes}
    if next_token:
        body["nextPageToken"] = next_token
    if new_start:
        body["newStartPageToken"] = new_start
    return {"status": 200, "body": body}


def write_shared(scenario, rclone_conf):
    os.makedirs(FIXTURE, exist_ok=True)
    with open(os.path.join(FIXTURE, "scenario.json"), "w") as f:
        json.dump(scenario, f, ensure_ascii=False)
    with open(os.path.join(FIXTURE, "rclone.conf"), "w") as f:
        f.write(rclone_conf)


def seed_parity(db):
    # ---- 挂载 ----
    mounts = [
        em.StorageMount(id=1, name="fx-mp", mount_type="rclone",
                        path="rclone:MP", config="{}", is_enabled=True),
        em.StorageMount(id=2, name="fx-pers", mount_type="drive",
                        path="drive:myDrive:pers", config="{}", is_enabled=True),
        em.StorageMount(id=3, name="fx-paul", mount_type="rclone",
                        path="rclone:paul", config="{}", is_enabled=True),
        em.StorageMount(id=4, name="fx-paul-fuse", mount_type="rclone",
                        path="/mnt/paul", is_enabled=True,
                        config=json.dumps({"fuse_mount_point": "/mnt/paul",
                                           "remote": "paul"})),
        em.StorageMount(id=5, name="fx-mp-fuse", mount_type="rclone",
                        path="rclone:MP", is_enabled=True,
                        config=json.dumps({"fuse_mount_point": "/mnt/mp"})),
        em.StorageMount(id=6, name="fx-f", mount_type="rclone",
                        path="rclone:F", config="{}", is_enabled=True),
    ]
    db.add_all(mounts)
    # ---- 库 ----
    db.add_all([
        em.Library(id=1, guid=guid("lib1"), name="库一", is_enabled=True),
        em.Library(id=2, guid=guid("lib2"), name="库二", is_enabled=True,
                   paths="/mnt/paul/剧集, mount://3/电影", mount_ids="3"),
        em.Library(id=3, guid=guid("lib3"), name="停用库", is_enabled=False),
        em.Library(id=4, guid=guid("lib4"), name="虚拟库", is_enabled=True,
                   is_virtual=True),
        em.Library(id=5, guid=guid("lib5"), name="库五", is_enabled=True),
        em.Library(id=6, guid=guid("lib6"), name="库六", is_enabled=True),
    ])
    # ---- 来源行（新表）：lib1/lib5/lib6 有行；lib2 无行走旧配置派生 ----
    db.add_all([
        em.LibrarySource(library_id=1, mount_id=1, sub_path="/剧集", is_enabled=True),
        em.LibrarySource(library_id=1, mount_id=2, sub_path="/动画", is_enabled=True),
        em.LibrarySource(library_id=1, mount_id=1, sub_path="/禁区", is_enabled=False),
        em.LibrarySource(library_id=3, mount_id=1, sub_path="/剧集", is_enabled=True),
        em.LibrarySource(library_id=4, mount_id=1, sub_path="/剧集", is_enabled=True),
        em.LibrarySource(library_id=5, mount_id=1, sub_path="/剧集", is_enabled=True),
        em.LibrarySource(library_id=6, mount_id=3, sub_path="/电影", is_enabled=True),
        em.LibrarySource(library_id=6, mount_id=6, sub_path="/电影", is_enabled=True),
    ])
    # ---- 条目 ----
    def item(iid, lib, itype, fid, path, merged=None):
        db.add(em.MediaItem(id=iid, library_id=lib, guid=guid("item%d" % iid),
                            item_type=itype, name="条目%d" % iid,
                            file_path=path, drive_file_id=fid,
                            merged_into_id=merged))
    item(101, 1, "movie", "f_del1", "mount://1/剧集/旧片.mkv")
    item(102, 1, "series", "f_del2", "mount://1/剧集/某剧")
    item(103, 5, "episode", "f_del3", "mount://1/剧集/剧/e01.mkv")
    item(104, 2, "movie", "f_del4", "/mnt/paul/剧集/老片.mkv")
    item(105, 1, "movie", "f_kept", "mount://1/剧集/保留.mkv")
    item(106, 3, "movie", "f_del1", "mount://1/剧集/停用库副本.mkv")
    item(107, 1, "movie", "f_del1", "mount://1/剧集/合并副本.mkv", merged=105)
    # ---- page token 预置 ----
    for drive_id, tok in [("DRIVE_A", "tokA0"), ("DRIVE_A2", "tokA20"),
                          ("myDrive:pers", "tokP0"), ("DRIVE_D", "tokD0"),
                          ("DRIVE_E", "tokE0"), ("DRIVE_F", "tokF0")]:
        db.add(bm.SystemConfig(key="drive_changes_page_token_" + drive_id,
                               value=tok, description="fixture"))
    db.commit()

    # ---- 假 Drive 场景 ----
    scenario = {
        "start": {
            "DRIVE_B": {"status": 200, "body": {"startPageToken": "tokB0"}},
            "DRIVE_E": {"status": 200, "body": {"startPageToken": "tokE1"}},
        },
        "list": {
            "DRIVE_A|tokA0": page([
                video("f_new1", "新剧01.mkv", "dirEp"),
                folder("f_dir1", "新剧", "dirShows"),
                video("f_out", "外来.mkv", "dirOther"),
                {"fileId": "f_txt", "file": {"id": "f_txt", "name": "说明.txt",
                                             "parents": ["dirShows"],
                                             "mimeType": "text/plain"}},
                {"fileId": "f_del1", "removed": True},
                {"fileId": "f_del2", "file": {"id": "f_del2", "name": "某剧",
                                              "mimeType": FOLDER,
                                              "trashed": True}},
            ], next_token="tokA1"),
            "DRIVE_A|tokA1": page([
                video("f_new2", "动画片.mkv", "dirAnim"),
                video("f_new9", "电影片.mkv", "dirMovieA"),
                {"fileId": "f_del3", "removed": True},
            ], new_start="tokA2"),
            "DRIVE_A|tokA2": page([
                video("f_new8", "第二轮.mkv", "dirShows"),
            ], new_start="tokA3"),
            "DRIVE_A2|tokA20": page([
                video("f_new3", "剧场版.mkv", "dirMovie"),
                video("f_new4", "新集.mkv", "dirEp2"),
                {"fileId": "f_del4", "removed": True},
            ], new_start="tokA21"),
            "DRIVE_A2|tokA21": page([], new_start="tokA21"),
            "pers|tokP0": page([
                video("f_new6", "番剧.mkv", "dirAnimP"),
            ], new_start="tokP1"),
            "pers|tokP1": page([], new_start="tokP1"),
            "DRIVE_D|tokD0": {"status": 404, "body": {"error": {"code": 404,
                                                                "message": "not found"}}},
            "DRIVE_E|tokE0": {"status": 410, "body": {"error": {"code": 410,
                                                                "message": "gone"}}},
            "DRIVE_E|tokE1": page([], new_start="tokE1"),
            "DRIVE_F|tokF0": page([
                video("f_new5", "续作.mkv", "dirSeq"),
            ], new_start="tokF1"),
            "DRIVE_F|tokF1": page([], new_start="tokF1"),
            "DRIVE_B|tokB0": page([
                video("f_new7", "首测.mkv", "DRIVE_B"),
            ], new_start="tokB1"),
        },
        "files": {
            "dirEp": meta("dirEp", "新剧", ["dirShows"]),
            "dirShows": meta("dirShows", "剧集", ["DRIVE_A"]),
            "dirOther": meta("dirOther", "其他", ["DRIVE_A"]),
            "dirAnim": meta("dirAnim", "动画", ["DRIVE_A"]),
            "dirMovieA": meta("dirMovieA", "电影", ["DRIVE_A"]),
            "dirMovie": meta("dirMovie", "电影", ["DRIVE_A2"]),
            "dirEp2": meta("dirEp2", "新剧", ["dirShows2"]),
            "dirShows2": meta("dirShows2", "剧集", ["DRIVE_A2"]),
            "dirAnimP": meta("dirAnimP", "动画", ["root"]),
            "dirSeq": meta("dirSeq", "续作", ["dirMovieF"]),
            "dirMovieF": meta("dirMovieF", "电影", ["DRIVE_F"]),
        },
    }
    rclone_conf = """[MP]
type = drive
team_drive = DRIVE_A

[paul]
type = drive
team_drive = DRIVE_A2

[pers]
type = drive
client_id = fixture-client
client_secret = fixture-secret
token = {"refresh_token": "fixture-refresh"}

[DEAD]
type = drive
team_drive = DRIVE_D

[EXP]
type = drive
team_drive = DRIVE_E

[F]
type = drive
team_drive = DRIVE_F

[INIT]
type = drive
team_drive = DRIVE_B

[local]
type = local
"""
    write_shared(scenario, rclone_conf)
    print("SEEDED parity")


def seed_bench(db):
    db.add(em.StorageMount(id=1, name="bench-m", mount_type="rclone",
                           path="rclone:BENCHM", config="{}", is_enabled=True))
    db.add(em.Library(id=1, guid=guid("benchlib"), name="基准库", is_enabled=True))
    db.add(em.LibrarySource(library_id=1, mount_id=1, sub_path="/剧集",
                            is_enabled=True))
    db.add(bm.SystemConfig(key="drive_changes_page_token_BENCHD",
                           value="btok0", description="fixture"))
    db.commit()
    files = {"broot": meta("broot", "剧集", ["BENCHD"])}
    for j in range(100):
        files["bdir%d" % j] = meta("bdir%d" % j, "目录%d" % j, ["broot"])
    listing = {}
    total = 10000
    per_page = 1000
    for p in range(total // per_page):
        changes = []
        for i in range(p * per_page, (p + 1) * per_page):
            changes.append(video("bf%d" % i, "片%d.mkv" % i, "bdir%d" % (i % 100)))
        tok = "btok%d" % p
        nxt = "btok%d" % (p + 1) if p < total // per_page - 1 else None
        new_start = "btokF" if nxt is None else None
        listing["BENCHD|" + tok] = page(changes, next_token=nxt,
                                        new_start=new_start)
    scenario = {"start": {}, "list": listing, "files": files}
    write_shared(scenario, "[BENCHM]\ntype = drive\nteam_drive = BENCHD\n")
    print("SEEDED bench 10000")


def main():
    Base.metadata.create_all(bind=engine)
    db = SessionLocal()
    try:
        if sys.argv[1] == "parity":
            seed_parity(db)
        else:
            seed_bench(db)
    finally:
        db.close()


if __name__ == "__main__":
    main()
