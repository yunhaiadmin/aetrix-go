"""probe 对拍种子。用法：
  seed.py parity
  seed.py bench <count>
Env: DATABASE_URL（当侧夹具库）, CEDAR_REF, MEDIA_DIR, HTTP_BASE,
     PERSIST_DIR（当侧 mediainfo JSON 目录）。
"""
import hashlib
import json
import os
import sys
from datetime import datetime, timedelta

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/worktrees/cedar-tip"))

from backend.database import Base, engine, SessionLocal  # noqa: E402
import backend.models as bm  # noqa: F401,E402
from backend.emby_server import models as em  # noqa: E402

MEDIA = os.environ["MEDIA_DIR"]
HTTP = os.environ["HTTP_BASE"]
PERSIST = os.environ["PERSIST_DIR"]


def guid(n):
    return hashlib.md5(("fixture:probe:%s" % n).encode()).hexdigest()


def item(db, iid, **kw):
    base = dict(id=iid, library_id=1, guid=guid(iid), item_type="movie",
                name="Probe %d" % iid)
    base.update(kw)
    db.add(em.MediaItem(**base))


def write_strm(name, url):
    d = os.path.join(MEDIA, "strm")
    os.makedirs(d, exist_ok=True)
    p = os.path.join(d, name)
    with open(p, "w", encoding="utf-8") as f:
        f.write(url + "\n")
    return p


def seed_parity(db):
    db.add(em.Library(id=1, guid=hashlib.md5(b"fixture:library:1").hexdigest(),
                      name="Fixture"))
    mount = em.StorageMount(name="fixture-rc", mount_type="rclone", path="fx",
                            config=json.dumps({"mode": "rc", "rc_url": HTTP,
                                               "fs": "fx"}),
                            is_enabled=True)
    db.add(mount)
    db.flush()
    mid = mount.id
    now = datetime.now()
    mp = lambda n: os.path.join(MEDIA, n)  # noqa: E731

    item(db, 1, file_path=mp("plain.mp4"), size=os.path.getsize(mp("plain.mp4")),
         container="mp4", probe_status="pending")
    item(db, 2, file_path=mp("multi.mkv"), size=os.path.getsize(mp("multi.mkv")),
         container="mkv", probe_status="pending")
    item(db, 3, file_path=mp("hole.mkv"), size=os.path.getsize(mp("hole.mkv")),
         container="mkv", probe_status="pending")
    item(db, 4, file_path=mp("corrupt.mkv"),
         size=os.path.getsize(mp("corrupt.mkv")), container="mkv",
         probe_status="pending", probe_attempts=2)
    item(db, 5, item_type="series", file_path=mp("plain.mp4"),
         size=1, container="mp4")  # NULL 状态 → triage skipped
    item(db, 6, file_path=None)     # 无文件 → triage skipped
    item(db, 7, file_path=mp("plain.mp4"), size=1, container="mp4",
         probe_status="pending", deleted_at=now)  # 已删：认领排除
    item(db, 8, file_path=mp("plain.mp4"), size=1, container="mp4",
         probe_status="pending", merged_into_id=1)  # 已合并：认领排除
    item(db, 9, file_path=mp("plain.mp4"), size=1, container="mp4",
         probe_status="pending",
         probe_next_retry_at=now + timedelta(hours=1))  # 未到期
    item(db, 10, file_path=mp("plain.mp4"), size=1, container="mp4",
         probe_status="failed", probe_attempts=3,
         probe_last_error="[quota] 远端配额耗尽（HTTP 403）（约24h后重试）")
    item(db, 11, file_path=mp("plain.mp4"),
         size=os.path.getsize(mp("plain.mp4")), container="mp4",
         probe_status="pending", video_codec="H264", width=320, height=240,
         duration_ticks=20000000, last_probed_at=datetime(2000, 1, 1))
    item(db, 12, file_path=mp("plain.mp4"), size=1, container="mp4",
         video_codec="H264", width=320, duration_ticks=20000000,
         last_probed_at=now)  # 信息齐全 → triage done
    item(db, 13, item_type="episode", file_path=mp("plain2.mp4"),
         size=os.path.getsize(mp("plain2.mp4")), container="mp4",
         probe_status="pending")
    item(db, 14, item_type="episode", file_path=mp("plain2.mp4"),
         size=os.path.getsize(mp("plain2.mp4")), container="mp4",
         probe_status="pending")
    item(db, 15, file_path=mp("multi2.mkv"),
         size=os.path.getsize(mp("multi2.mkv")), container="mkv",
         probe_status="pending")
    db.flush()
    db.add(em.MediaSegment(item_id=15, segment_type="intro", source="chapter",
                           start_ticks=0, end_ticks=20000000, is_suppressed=True,
                           source_detail="章节名：Opening"))
    db.add(em.MediaSegment(item_id=15, segment_type="intro", source="manual",
                           start_ticks=0, end_ticks=10000000,
                           source_detail="手动"))
    # .strm → HTTP 夹具各结局
    item(db, 16, file_path=write_strm("ok.strm", HTTP + "/ok"), size=60000,
         container="mkv", probe_status="pending")
    item(db, 17, file_path=write_strm("login.strm", HTTP + "/login"), size=100,
         container="mkv", probe_status="pending")
    item(db, 18, file_path=write_strm("e403.strm", HTTP + "/e403"), size=100,
         container="mkv", probe_status="pending")
    item(db, 19, file_path=write_strm("e404.strm", HTTP + "/e404"), size=100,
         container="mkv", probe_status="pending")
    item(db, 20, file_path=write_strm("e429.strm", HTTP + "/e429"), size=100,
         container="mkv", probe_status="pending")
    item(db, 21, file_path=write_strm("e500.strm", HTTP + "/e500"), size=100,
         container="mkv", probe_status="pending")
    # rclone 挂载条目
    item(db, 22, file_path=f"mount://{mid}/multi.mkv", size=60000,
         container="mkv", probe_status="pending")
    # persist 恢复：条目本身无信息，盘上有 mediainfo JSON
    restore_src = mp("plain.mp4")
    restore_path = mp("restore.mp4")
    with open(restore_src, "rb") as f:
        data = f.read()
    with open(restore_path, "wb") as f:
        f.write(data)
    item(db, 23, file_path=restore_path, size=len(data), container="mp4",
         probe_status="pending")
    db.flush()
    payload = {
        "version": 1, "item_guid": guid(23),
        "probed_at": "2026-01-01T00:00:00",
        "file_mtime": os.path.getmtime(restore_path),
        "file_size": len(data),
        "media": {"video_codec": "H264", "audio_codec": "AAC", "width": 320,
                  "height": 240, "bitrate": 12345, "duration_ticks": 20000000,
                  "container": "mp4", "moov_position": "front"},
        "streams": [
            {"stream_index": 0, "stream_type": "Video", "codec": "h264",
             "language": "", "channels": None, "bit_rate": 10000},
            {"stream_index": 1, "stream_type": "Audio", "codec": "aac",
             "language": "eng", "channels": 2, "bit_rate": 2000},
        ],
        "chapters": [],
    }
    shard = guid(23)[:2]
    d = os.path.join(PERSIST, shard)
    os.makedirs(d, exist_ok=True)
    with open(os.path.join(d, f"{guid(23)}-mediainfo.json"), "w",
              encoding="utf-8") as f:
        json.dump(payload, f, ensure_ascii=False)
    # 残留 probing（启动回收后被探）
    item(db, 24, file_path=mp("plain3.mp4"),
         size=os.path.getsize(mp("plain3.mp4")), container="mp4",
         probe_status="probing", probe_claimed_at=now - timedelta(hours=2))
    # 变体探活采样事件
    db.add(em.PlayStartEvent(item_id=22, variant="mount_relay", mount_id=mid,
                             result="ok", created_at=now))
    item(db, 25, file_path=mp("plain.mp4"), size=1, container="mp4",
         probe_status="done", drive_file_id="")
    db.add(em.PlayStartEvent(item_id=25, variant="drive_relay", mount_id=None,
                             result="ok", created_at=now))
    db.commit()
    print("parity seeded, mount_id=", mid)


def seed_bench(db, count):
    db.add(em.Library(id=1, guid=hashlib.md5(b"fixture:library:1").hexdigest(),
                      name="Fixture"))
    for i in range(count):
        p = os.path.join(MEDIA, "bench", f"b{i:03d}.mp4")
        item(db, 1000 + i, file_path=p, size=os.path.getsize(p),
             container="mp4", probe_status="pending")
    db.commit()
    print("bench seeded", count)


def main():
    Base.metadata.create_all(engine)
    db = SessionLocal()
    try:
        if sys.argv[1] == "parity":
            seed_parity(db)
        else:
            seed_bench(db, int(sys.argv[2]))
    finally:
        db.close()


if __name__ == "__main__":
    main()
