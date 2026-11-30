"""Refresh person parity/bench seed. Usage:
  seed.py parity
  seed.py bench
Env: DATABASE_URL (target fixture DB), CEDAR_REF (cedar worktree).

Parity (expected run_once: deduplicated=2, images_fixed=8):
  dedup: (201,5001) imageless p1 deleted, keep p2 with image;
         (201,5002) both imaged, keep smaller id p3, delete p4;
         (201,'none') rows p5/p6 NOT deduped.
  with-id TMDB: p7 5007 -> image; p8 5008 -> no profile, unchanged;
         p9 5009 -> 404, unchanged; p10 5010 -> image.
  without-id search: p11 unique -> id+image; p12 twin -> with-image hit;
         p13 no results -> 'none'; p14 non-exact only -> 'none';
         p15 exact without profile -> id only.
  douban: item 201 (CJK) -> p5/p6 image+role, p2 role Actor->班长;
         item 203 (movie) -> p16 image+role, p17 director row skipped,
         p18 image only (Chinese role kept);
         item 204 -> search miss; item 202/205 -> non-CJK, never searched.
Bench: 200 person rows (100 with tmdb id 7000-7099, 100 by name
  BenchPerson0-99), all fillable. One round fills only FillBatch=50 per
  phase -> deduplicated=0, images_fixed=100 (top 50 by id each phase);
  the other 100 fill on the next round, by design.
"""
import hashlib
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from backend.database import Base, engine, SessionLocal
import backend.models as bm  # noqa: F401
from backend.emby_server import models as em


def guid(tag):
    return hashlib.md5(("fixture:refreshperson:%s" % tag).encode()).hexdigest()


def ensure_library(db):
    if db.query(em.Library).filter(em.Library.id == 1).first() is None:
        db.add(em.Library(id=1, guid=guid("library:1"), name="Fixture"))
        db.commit()


def add_item(db, iid, item_type, name, year):
    db.add(em.MediaItem(
        id=iid, library_id=1, guid=guid("item:%d" % iid),
        item_type=item_type, name=name, production_year=year,
        file_path="/fixture/item%d" % iid,
    ))


def add_person(db, pid, item_id, name, role, image, tmdb):
    db.add(em.EmbyPerson(
        id=pid, item_id=item_id, name=name, role=role, image=image,
        sort_order=pid, person_tmdb_id=tmdb,
    ))


def seed_configs(db):
    for key, value in (("douban_enabled", "1"), ("douban_min_interval", "0")):
        if db.query(bm.SystemConfig).filter(
                bm.SystemConfig.key == key).first() is None:
            db.add(bm.SystemConfig(key=key, value=value))
    db.commit()


def seed_parity():
    db = SessionLocal()
    try:
        ensure_library(db)
        seed_configs(db)
        add_item(db, 201, "series", "红星照耀中国", 2020)
        add_item(db, 202, "series", "The Great Show", 2021)
        add_item(db, 203, "movie", "山河故人", 2019)
        add_item(db, 204, "series", "无人生还", 2021)
        add_item(db, 205, "series", "No CJK Here", 2022)
        db.flush()  # items must exist before emby_people FK flush
        # dedup group on item 201
        add_person(db, 1, 201, "李雷", "Actor", None, "5001")
        add_person(db, 2, 201, "李雷", "Actor",
                   "https://image.tmdb.org/t/p/w185/old.jpg", "5001")
        add_person(db, 3, 201, "韩梅梅", "Actress", "https://img/a.jpg", "5002")
        add_person(db, 4, 201, "韩梅梅", "Actress", "https://img/b.jpg", "5002")
        add_person(db, 5, 201, "王五", "", None, "none")
        add_person(db, 6, 201, "王五", "", None, "none")
        # with-id TMDB fill (item 202/203)
        add_person(db, 7, 202, "Tom Hanks", "Actor", None, "5007")
        add_person(db, 8, 202, "NoPhoto", "Actor", None, "5008")
        add_person(db, 9, 202, "Ghost", "Actor", None, "5009")
        add_person(db, 10, 203, "张艺谋", "Actor", None, "5010")
        # without-id TMDB search (item 202)
        add_person(db, 11, 202, "Unique Name", "Actor", None, None)
        add_person(db, 12, 202, "Twin Star", "Actor", None, None)
        add_person(db, 13, 202, "Nobody Here", "Actor", None, None)
        add_person(db, 14, 202, "Near Miss", "Actor", None, None)
        add_person(db, 15, 202, "NoPhoto Star", "Actor", None, None)
        # douban fallback (item 203/204/205)
        add_person(db, 16, 203, "赵涛", "", None, None)
        add_person(db, 17, 203, "贾樟柯", "导演", None, None)
        add_person(db, 18, 203, "已有角色", "沈涛", None, None)
        add_person(db, 19, 204, "孤岛人", "", None, None)
        add_person(db, 20, 205, "王小明", "", None, None)
        db.commit()
    finally:
        db.close()
    print("SEEDED parity persons=20 items=5")


def seed_bench():
    db = SessionLocal()
    try:
        ensure_library(db)
        seed_configs(db)
        for i in range(10):
            add_item(db, 300 + i, "series", "Bench Series %d" % i, 2020)
        db.flush()  # items must exist before emby_people FK flush
        pid = 0
        for i in range(100):
            pid += 1
            add_person(db, pid, 300 + (i % 10), "BenchActor%d" % i,
                       "Actor", None, str(7000 + i))
        for i in range(100):
            pid += 1
            add_person(db, pid, 300 + (i % 10), "BenchPerson%d" % i,
                       "Actor", None, None)
        db.commit()
    finally:
        db.close()
    print("SEEDED bench persons=200")


def main():
    Base.metadata.create_all(bind=engine)
    if sys.argv[1] == "parity":
        seed_parity()
    else:
        seed_bench()


if __name__ == "__main__":
    main()
