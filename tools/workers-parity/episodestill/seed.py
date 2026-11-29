"""episode_still 对拍种子。用法：
  seed.py parity
  seed.py bench <count>
Env: DATABASE_URL（当侧夹具库）, CEDAR_REF, MEDIA_DIR。

parity 21 条（id 升序即处理序；单轮上限 20 条，故第 21 条落在
第二轮——两侧跑满两轮，终态才可比）：
 1  bright 60s 无图 → landed
 2  dark 60s → failed（两处都黑）
 3  halfdark 60s → landed（1/3 黑 → 1/2 亮回退）
 4  short 20s → landed（固定 10s 取帧）
 5  corrupt → failed
 6  novideo（无视频轨）→ failed
 7  缺失文件 → failed「截帧失败」（非「无法解析读取地址」）
 8  已有 poster_path → skipped
 9  已有 primary_image_url → skipped
 10 已有 backdrop_path → skipped
 11 已有 backdrop_image_url → skipped
 12 movie（非单集）→ skipped
 13 metadata_locked → skipped
 14 file_path NULL → skipped
 15 container=iso → skipped
 16 昨日 failed 1 次 → landed（重试，attempts→2/done）
 17 今日 failed 1 次 → skipped（今天已试过）
 18 昨日 failed 2 次 → skipped（已满 2 次）
 19 done → skipped（已补成）
 20 deleted_at → skipped
 21 merged_into_id → skipped（第二轮）
"""
import hashlib
import os
import sys
from datetime import datetime, timedelta

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/worktrees/cedar-tip"))

from backend.database import Base, engine, SessionLocal  # noqa: E402
import backend.models as bm  # noqa: F401,E402
from backend.emby_server import models as em  # noqa: E402

MEDIA = os.environ["MEDIA_DIR"]
T60 = 600_000_000
T20 = 200_000_000


def guid(n):
    return hashlib.md5(("fixture:es:%s" % n).encode()).hexdigest()


def item(db, iid, **kw):
    base = dict(id=iid, library_id=1, guid=guid(iid), item_type="episode",
                name="ES %d" % iid, duration_ticks=T60)
    base.update(kw)
    db.add(em.MediaItem(**base))


def attempt(db, iid, attempts, status, last):
    now = datetime.now()
    db.add(em.EpisodeStillAttempt(
        item_id=iid, attempts=attempts, status=status,
        last_attempt_at=last, last_error="截帧失败" if status == "failed" else None,
        created_at=now, updated_at=now))


def seed_parity(db):
    db.add(em.Library(id=1, guid=hashlib.md5(b"fixture:library:1").hexdigest(),
                      name="Fixture"))
    mp = lambda n: os.path.join(MEDIA, n)  # noqa: E731
    now = datetime.now()
    yesterday = now - timedelta(days=1)
    item(db, 1, file_path=mp("bright.mp4"),
         size=os.path.getsize(mp("bright.mp4")), container="mp4")
    item(db, 2, file_path=mp("dark.mp4"),
         size=os.path.getsize(mp("dark.mp4")), container="mp4")
    item(db, 3, file_path=mp("halfdark.mp4"),
         size=os.path.getsize(mp("halfdark.mp4")), container="mp4")
    item(db, 4, file_path=mp("short.mp4"),
         size=os.path.getsize(mp("short.mp4")), container="mp4",
         duration_ticks=T20)
    item(db, 5, file_path=mp("corrupt.mp4"),
         size=os.path.getsize(mp("corrupt.mp4")), container="mp4")
    item(db, 6, file_path=mp("novideo.mp4"),
         size=os.path.getsize(mp("novideo.mp4")), container="mp4")
    item(db, 7, file_path=mp("missing.mp4"), size=12345, container="mp4")
    item(db, 8, file_path=mp("bright.mp4"),
         size=os.path.getsize(mp("bright.mp4")), container="mp4",
         poster_path="/x/existing.jpg")
    item(db, 9, file_path=mp("bright.mp4"),
         size=os.path.getsize(mp("bright.mp4")), container="mp4",
         primary_image_url="http://x/y.jpg")
    item(db, 10, file_path=mp("bright.mp4"),
         size=os.path.getsize(mp("bright.mp4")), container="mp4",
         backdrop_path="/x/b.jpg")
    item(db, 11, file_path=mp("bright.mp4"),
         size=os.path.getsize(mp("bright.mp4")), container="mp4",
         backdrop_image_url="http://x/b.jpg")
    item(db, 12, item_type="movie", file_path=mp("bright.mp4"),
         size=os.path.getsize(mp("bright.mp4")), container="mp4")
    item(db, 13, file_path=mp("bright.mp4"),
         size=os.path.getsize(mp("bright.mp4")), container="mp4",
         metadata_locked=True)
    item(db, 14, file_path=None, container="mp4")
    item(db, 15, file_path=mp("bright.mp4"),
         size=os.path.getsize(mp("bright.mp4")), container="iso")
    item(db, 16, file_path=mp("bright.mp4"),
         size=os.path.getsize(mp("bright.mp4")), container="mp4")
    attempt(db, 16, 1, "failed", yesterday)
    item(db, 17, file_path=mp("bright.mp4"),
         size=os.path.getsize(mp("bright.mp4")), container="mp4")
    attempt(db, 17, 1, "failed", now)
    item(db, 18, file_path=mp("bright.mp4"),
         size=os.path.getsize(mp("bright.mp4")), container="mp4")
    attempt(db, 18, 2, "failed", yesterday)
    item(db, 19, file_path=mp("bright.mp4"),
         size=os.path.getsize(mp("bright.mp4")), container="mp4")
    attempt(db, 19, 1, "done", yesterday)
    item(db, 20, file_path=mp("bright.mp4"),
         size=os.path.getsize(mp("bright.mp4")), container="mp4",
         deleted_at=now)
    item(db, 21, file_path=mp("bright.mp4"),
         size=os.path.getsize(mp("bright.mp4")), container="mp4",
         merged_into_id=1)
    db.commit()
    print("parity seeded 21 items")


def seed_bench(db, count):
    db.add(em.Library(id=1, guid=hashlib.md5(b"fixture:library:1").hexdigest(),
                      name="Fixture"))
    for i in range(count):
        p = os.path.join(MEDIA, "bench", f"b{i:03d}.mp4")
        item(db, 1000 + i, file_path=p, size=os.path.getsize(p),
             container="mp4")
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
