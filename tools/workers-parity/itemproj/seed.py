"""Item sort projection parity/bench seed. Usage:
  seed.py parity
  seed.py bench
Env: DATABASE_URL (target fixture DB), CEDAR_REF (cedar worktree).

Parity items (expected rebuild: libraries=2 updated=11 deleted=6):
  lib 1/2 enabled non-virtual (targets); lib 3 disabled (not a target).
  live rows built (9): 1 三体/santi/2023, 2 红楼梦/hongloumeng/1987,
    3 庆余年2/qingyunian2/2024, 4 Dune/dune/2021,
    5 流浪地球 The Wandering Earth/liulangdiqiuthewanderingearth/2019,
    6 "" (empty name)/""/NULL, 7 繁花/fanhua/NULL,
    12 去有风的地方/quyoufengdedifang/2023 (lib 2),
    13 我的阿勒泰/wodealeitai/2024 (lib 2).
  never built (5): 8 is_hidden, 9 merged_into_id, 10 deleted_at,
    11 episode type, 14 in disabled lib 3.
  stale rows pre-placed (8): 8/9/10/11/14/999 -> deleted (6);
    15 title_key WRONGOLD -> recomputed (updated);
    16 library_id=1 but item lives in lib 2 -> library fixed (updated).
  updated = 9 new + 2 recomputed = 11; deleted = 6.
Names avoid polyphone disputes; Python pinyin_full outputs above were
verified directly against smoke-venv before writing this seed.
"""
import hashlib
import os
import sys
from datetime import datetime

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from backend.database import Base, engine, SessionLocal
import backend.models as bm  # noqa: F401
from backend.emby_server import models as em


def _guid(kind, ident):
    return hashlib.md5(("fixture:%s:%s" % (kind, ident)).encode()).hexdigest()


def _lib(db, lid, name, enabled=True, virtual=False):
    db.add(em.Library(
        id=lid, guid=_guid("library", lid), name=name,
        is_enabled=enabled, is_virtual=virtual,
    ))


def _item(db, iid, lib, name, itype="movie", year=None, **kw):
    db.add(em.MediaItem(
        id=iid, library_id=lib, guid=_guid("item", iid),
        item_type=itype, name=name, production_year=year,
        file_path="/fixture/lib%d/item%d.mkv" % (lib, iid),
        date_added=datetime(2024, 1, 2, 3, 4, 5),
        **kw
    ))


def _stale(db, item_id, lib, title_key, year_key):
    db.add(em.MediaItemSortProjection(
        item_id=item_id, library_id=lib, title_key=title_key,
        year_key=year_key, computed_at=datetime(2020, 1, 1, 0, 0, 0)))


def seed_parity():
    db = SessionLocal()
    try:
        _lib(db, 1, "Lib1")
        _lib(db, 2, "Lib2")
        _lib(db, 3, "Lib3-disabled", enabled=False)
        _item(db, 1, 1, "三体", year=2023)
        _item(db, 2, 1, "红楼梦", itype="series", year=1987)
        _item(db, 3, 1, "庆余年2", year=2024)
        _item(db, 4, 1, "Dune", year=2021)
        _item(db, 5, 1, "流浪地球 The Wandering Earth", year=2019)
        _item(db, 6, 1, "", year=None)
        _item(db, 7, 1, "繁花", year=None)
        _item(db, 8, 1, "大江大河", year=2018, is_hidden=True)
        _item(db, 9, 1, "甄嬛传", itype="series", year=2011,
              merged_into_id=1)
        _item(db, 10, 1, "狂飙", year=2023,
              deleted_at=datetime(2024, 6, 1, 0, 0, 0))
        _item(db, 11, 1, "漫长的季节", itype="episode", year=2023)
        _item(db, 12, 2, "去有风的地方", itype="series", year=2023)
        _item(db, 13, 2, "我的阿勒泰", year=2024)
        _item(db, 14, 3, "山花烂漫时", year=2024)
        _item(db, 15, 1, "长安十二时辰", year=2022)
        _item(db, 16, 2, "山花烂漫时", year=2024)
        # Stale rows: 6 to delete, 2 to recompute in place.
        _stale(db, 8, 1, "dajiangdahe", 2018)     # hidden -> delete
        _stale(db, 9, 1, "zhenhuanchuan", 2011)   # merged -> delete
        _stale(db, 10, 1, "kuangbiao", 2023)      # deleted -> delete
        _stale(db, 11, 1, "manchangdejijie", 2023)  # episode -> delete
        _stale(db, 14, 3, "shanhualanmanshi", 2024)  # disabled lib -> delete
        _stale(db, 999, 1, "ghost", 2000)         # orphan item -> delete
        _stale(db, 15, 1, "WRONGOLD", 2022)       # title changed -> update
        _stale(db, 16, 1, "shanhualanmanshi", 2024)  # moved lib 1->2 -> update
        db.commit()
    finally:
        db.close()
    print("SEEDED parity libs=3 items=16 stale_rows=8")


_BASES = ["三体", "Dune", "庆余年2", "红楼梦",
          "流浪地球 The Wandering Earth", "繁花", "大江大河",
          "去有风的地方", "我的阿勒泰", "长安十二时辰"]


def seed_bench(lib_count=2, per_lib=5000):
    db = SessionLocal()
    try:
        iid = 1
        for lib in range(1, lib_count + 1):
            _lib(db, lib, "Bench %d" % lib)
            for j in range(per_lib):
                name = _BASES[j % len(_BASES)] + str(j)
                year = None if j % 7 == 0 else 2000 + (j % 25)
                itype = "series" if j % 3 == 0 else "movie"
                _item(db, iid, lib, name, itype=itype, year=year)
                iid += 1
            db.commit()
        db.commit()
    finally:
        db.close()
    print("SEEDED bench libs=%d items=%d" % (lib_count, lib_count * per_lib))


def main():
    Base.metadata.create_all(bind=engine)
    mode = sys.argv[1]
    if mode == "parity":
        seed_parity()
    else:
        seed_bench()

if __name__ == "__main__":
    main()
