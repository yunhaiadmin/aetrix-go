"""List projection parity/bench seed. Usage:
  seed.py parity <img_dir> <outside_dir>
  seed.py bench  <img_dir>
Env: DATABASE_URL (target fixture DB), CEDAR_REF (cedar worktree).
Both sides seed the same DB content; cover files live in ONE shared
img_dir (same mtime both sides, pinned with os.utime).

NOTE (seed trap): Library.item_count has Column(default=0), and
SQLAlchemy applies that Python-side default when the attribute is
None -- passing item_count=None via ORM still inserts 0. The
live-count branch needs a real NULL, so the seed NULLs it out with
raw SQL after insert and asserts it (fail loudly, never silently
cover the wrong branch).

Parity libraries (expected rebuild: libraries=6 updated=6 deleted=2):
  A id=1 enabled, item_count=42 -> child_count 42 verbatim, earliest
        = min(date_added) of its 2 movies (2024-01-02).
  B id=2 enabled, item_count NULL -> live count; items: 2 movies + 1
        series count, 1 episode / 1 soft-deleted / 1 merged do not;
        earliest = 2024-01-01 (the MERGED movie: Python earliest has
        no merged filter, Go neither -- same quirk, asserted here).
        The soft-deleted movie (2023-12-01) must NOT drag earliest.
  C id=3 enabled, no items -> child_count 0, earliest NULL.
  D id=4 DISABLED -> not projected; stale live row pre-placed -> deleted.
  E id=5 VIRTUAL -> not projected; stale live row pre-placed -> deleted.
  F id=6 cover_path="covers/f.jpg" (relative) -> cover_tag = mtime
        of <img_dir>/covers/f.jpg (pinned 1700000000).
  G id=7 cover_path="covers/missing.jpg" (missing file) -> "1".
  H id=8 cover_path=<absolute outside path> -> cover_tag = that
        file's mtime (pinned 1700000001).
Also a junk staging row (library_id 999) is pre-placed: rebuild must
clear staging entirely, so it must be gone on both sides.
"""
import hashlib
import os
import sys
from datetime import datetime

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from sqlalchemy import text

from backend.database import Base, engine, SessionLocal
import backend.models as bm  # noqa: F401
from backend.emby_server import models as em


def _dt(y, m, d):
    return datetime(y, m, d, 3, 4, 5)


def _guid(kind, ident):
    return hashlib.md5(("fixture:%s:%s" % (kind, ident)).encode()).hexdigest()


def _lib(db, lid, name, item_count=None, enabled=True, virtual=False, cover=None):
    db.add(em.Library(
        id=lid, guid=_guid("library", lid), name=name,
        item_count=item_count, is_enabled=enabled,
        is_virtual=virtual, cover_path=cover,
    ))


def _item(db, iid, lib, name, itype="movie", date=None, **kw):
    db.add(em.MediaItem(
        id=iid, library_id=lib, guid=_guid("item", iid),
        item_type=itype, name=name,
        file_path="/fixture/lib%d/item%d.mkv" % (lib, iid),
        date_added=date if date is not None else _dt(2024, 1, 2),
        **kw
    ))


def _null_item_count(db, ids):
    """Force real NULL item_count (ORM None would be defaulted to 0).

    ids are ints from our own code, so the IN list is inlined as
    literals (a bound tuple would need expanding=True).
    """
    in_list = ",".join(str(int(i)) for i in ids)
    db.flush()
    db.execute(text(
        "UPDATE emby_libraries SET item_count = NULL WHERE id IN (%s)"
        % in_list))
    db.flush()
    got = {
        row[0]
        for row in db.execute(text(
            "SELECT id FROM emby_libraries"
            " WHERE id IN (%s) AND item_count IS NULL" % in_list))
    }
    missing = sorted(set(ids) - got)
    if missing:
        raise RuntimeError("item_count not NULL for libs: %s" % missing)


def seed_parity(img_dir, outside_dir):
    os.makedirs(os.path.join(img_dir, "covers"), exist_ok=True)
    os.makedirs(outside_dir, exist_ok=True)
    f_cover = os.path.join(img_dir, "covers", "f.jpg")
    with open(f_cover, "wb") as fh:
        fh.write(b"fake cover bytes")
    os.utime(f_cover, (1700000000, 1700000000))
    abs_cover = os.path.join(outside_dir, "abs.jpg")
    with open(abs_cover, "wb") as fh:
        fh.write(b"fake absolute cover bytes")
    os.utime(abs_cover, (1700000001, 1700000001))

    db = SessionLocal()
    try:
        _lib(db, 1, "A", item_count=42)
        _lib(db, 2, "B", item_count=None)
        _lib(db, 3, "C", item_count=None)
        _lib(db, 4, "D", item_count=5, enabled=False)
        _lib(db, 5, "E", item_count=5, virtual=True)
        _lib(db, 6, "F", item_count=7, cover="covers/f.jpg")
        _lib(db, 7, "G", item_count=None, cover="covers/missing.jpg")
        _lib(db, 8, "H", item_count=None, cover=abs_cover)
        _null_item_count(db, [2, 3, 7, 8])
        # A: item_count wins, earliest still computed from items.
        _item(db, 101, 1, "A movie 1", date=_dt(2024, 1, 2))
        _item(db, 102, 1, "A movie 2", date=_dt(2024, 1, 5))
        # B: live count = 3 (201, 203, 204); earliest = 2024-01-01
        # from merged 202 (no merged filter in earliest, both sides).
        _item(db, 201, 2, "B target movie", date=_dt(2024, 3, 1))
        _item(db, 202, 2, "B merged movie", date=_dt(2024, 1, 1),
              merged_into_id=201)
        _item(db, 203, 2, "B movie 2", date=_dt(2024, 2, 1))
        _item(db, 204, 2, "B series", itype="series", date=_dt(2024, 1, 15))
        _item(db, 205, 2, "B episode", itype="episode", date=_dt(2024, 1, 10))
        _item(db, 206, 2, "B deleted movie", date=_dt(2023, 12, 1),
              deleted_at=_dt(2024, 6, 1))
        # C: no items.
        # D/E: items exist but libs are not targets.
        _item(db, 401, 4, "D movie", date=_dt(2024, 1, 2))
        _item(db, 501, 5, "E movie", date=_dt(2024, 1, 2))
        # F/G/H items.
        _item(db, 601, 6, "F movie", date=_dt(2024, 5, 6))
        _item(db, 701, 7, "G movie", date=_dt(2024, 7, 7))
        # Stale live rows for non-target libs D/E (must be deleted).
        old = datetime(2020, 1, 1, 0, 0, 0)
        db.add(em.LibraryListProjection(
            library_id=4, child_count=99, earliest_added=_dt(2020, 1, 1),
            cover_tag="9", computed_at=old))
        db.add(em.LibraryListProjection(
            library_id=5, child_count=88, earliest_added=_dt(2020, 1, 1),
            cover_tag="8", computed_at=old))
        # Junk staging row (must be cleared by rebuild).
        db.add(em.LibraryListProjectionStaging(
            library_id=999, child_count=1, earliest_added=None,
            cover_tag="1", computed_at=old))
        db.commit()
    finally:
        db.close()
    print("SEEDED parity libs=8 items=11")


def seed_bench(img_dir, lib_count=50, per_lib=200):
    db = SessionLocal()
    try:
        iid = 1
        for lib in range(1, lib_count + 1):
            _lib(db, lib, "Bench %d" % lib, item_count=None)
            for j in range(per_lib):
                _item(db, iid, lib, "Bench lib%d item%d" % (lib, j),
                      date=_dt(2024, 1, 2))
                iid += 1
            if lib % 10 == 0:
                db.commit()
        _null_item_count(db, list(range(1, lib_count + 1)))
        db.commit()
    finally:
        db.close()
    print("SEEDED bench libs=%d items=%d" % (lib_count, lib_count * per_lib))


def main():
    Base.metadata.create_all(bind=engine)
    mode = sys.argv[1]
    if mode == "parity":
        seed_parity(sys.argv[2], sys.argv[3])
    else:
        seed_bench(sys.argv[2])

if __name__ == "__main__":
    main()
