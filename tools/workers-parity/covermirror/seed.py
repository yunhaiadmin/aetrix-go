"""Covermirror parity/bench seed. Usage:
  seed.py parity <shared_dir> <image_dir>
  seed.py bench  <shared_dir> <image_dir> <count>
Env: DATABASE_URL (target fixture DB), CEDAR_REF (cedar worktree).

Shared dir holds hint / library-cover / http-origin files read by BOTH
sides. Files are written only if missing, so the second seed run (go
side) never changes content/mtime -- hint fingerprints (size+mtime_ns)
stay identical across sides. The per-side image_dir holds that side's
item-poster copy (poster_path must be inside image_dir to be accepted)
and its mirror output (<image_dir>/cover-mirrors).

Parity rows (16): claimed=14, success=8, failed=6; failed-not-due and
dead rows untouched. See README.md for the row table.
"""
import hashlib
import io
import os
import sys
from datetime import datetime, timedelta

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from PIL import Image

from backend.database import Base, engine, SessionLocal
import backend.models as bm  # noqa: F401
from backend.emby_server import models as em
from backend.emby_server import cover_mirror as cm

LIB_GUID = "lib-cover-guid-0001"
ITEM_GUID = "item-poster-guid-0001"
BASE_CREATED = datetime(2026, 1, 2, 0, 0, 0)


def w(path, data):
    if os.path.exists(path):
        return
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "wb") as fh:
        fh.write(data)


def jpeg_bytes(seed, size=(64, 48)):
    img = Image.new("RGB", size)
    px = img.load()
    for y in range(size[1]):
        for x in range(size[0]):
            px[x, y] = ((x * 4 + seed * 11) % 256, (y * 5 + seed * 7) % 256,
                        ((x + y) + seed * 3) % 256)
    buf = io.BytesIO()
    img.save(buf, "JPEG", quality=90)
    return buf.getvalue()


def png_bytes(seed, size=(64, 48)):
    img = Image.new("RGB", size, (seed * 13 % 256, seed * 7 % 256, 40))
    buf = io.BytesIO()
    img.save(buf, "PNG")
    return buf.getvalue()


def write_shared(shared):
    w(os.path.join(shared, "hint1.jpg"), jpeg_bytes(1))
    w(os.path.join(shared, "hint2.png"), png_bytes(2))
    # hint3: stored hash is a FIXED value that never equals the live
    # fingerprint (asserted below), so both sides see source_changed.
    w(os.path.join(shared, "hint3.jpg"), jpeg_bytes(3, (80, 60)))
    w(os.path.join(shared, "libcover.jpg"), jpeg_bytes(5, (96, 64)))
    w(os.path.join(shared, "poster.jpg"), jpeg_bytes(6, (96, 64)))
    w(os.path.join(shared, "hint11.jpg"), jpeg_bytes(11))
    w(os.path.join(shared, "hint12.jpg"), jpeg_bytes(12))
    w(os.path.join(shared, "hint13.jpg"), jpeg_bytes(13))
    w(os.path.join(shared, "weird.xyz"), jpeg_bytes(15))
    w(os.path.join(shared, "upper.PNG"), png_bytes(16))
    w(os.path.join(shared, "http", "ok.jpg"), jpeg_bytes(7, (48, 32)))
    if not os.path.exists(os.path.join(shared, "http", "big.bin")):
        with open(os.path.join(shared, "http", "big.bin"), "wb") as fh:
            fh.write(b"\xff\xd8\xff\xe0" + b"\x00" * (9 * 1024 * 1024 - 4))


def add_row(db, idx, source_hash, url, source, status, hint=None,
            attempts=0, next_attempt_at=None):
    db.add(em.CoverMirror(
        source_hash=source_hash,
        source_url=url,
        source=source,
        backend="local",
        status=status,
        local_path_hint=hint,
        attempts=attempts,
        last_error_kind=None,
        next_attempt_at=next_attempt_at,
        created_at=BASE_CREATED + timedelta(seconds=idx * 10),
    ))


def seed_parity(shared, image_dir):
    write_shared(shared)
    # Per-side item-poster copy: must live inside THIS side's image_dir.
    poster_dir = os.path.join(image_dir, "poster")
    os.makedirs(poster_dir, exist_ok=True)
    poster_path = os.path.join(poster_dir, "item-poster.jpg")
    with open(poster_path, "wb") as fh:
        fh.write(jpeg_bytes(6, (96, 64)))

    h = lambda url, hint=None: cm.source_hash(url, hint)
    changed_hash = hashlib.sha256(b"fixture:covermirror:changed").hexdigest()
    live3 = h("local://hint-changed-1", os.path.join(shared, "hint3.jpg"))
    assert live3 != changed_hash, "changed-row fixture hash collided"
    lib_url = "/emby/Items/%s/Images/Primary" % LIB_GUID
    item_url = "/emby/Items/%s/Images/Primary" % ITEM_GUID

    db = SessionLocal()
    try:
        # NOTE: SessionLocal is autoflush=False: a just-added object is
        # invisible to a later query in the same session, so hold the
        # object reference instead of re-querying it.
        lib = db.query(em.Library).filter(em.Library.id == 1).first()
        if lib is None:
            lib = em.Library(id=1, guid=LIB_GUID, name="Fixture")
            db.add(lib)
        lib.cover_path = os.path.join(shared, "libcover.jpg")
        item = db.query(em.MediaItem).filter(em.MediaItem.id == 101).first()
        if item is None:
            item = em.MediaItem(
                id=101, library_id=1,
                guid=hashlib.md5(b"fixture:cm:item:101").hexdigest(),
                item_type="movie", name="Poster Item",
                file_path="/fixture/poster-item.mkv")
            db.add(item)
        # Item guid must equal the guid in the Images-route URL, and its
        # poster_path must be inside this side's image_dir.
        item.guid = ITEM_GUID
        item.poster_path = poster_path
        db.flush()

        add_row(db, 0, h("local://hint-jpg-1", os.path.join(shared, "hint1.jpg")),
                "local://hint-jpg-1", "render", "pending",
                hint=os.path.join(shared, "hint1.jpg"))
        add_row(db, 1, h("local://hint-png-1", os.path.join(shared, "hint2.png")),
                "local://hint-png-1", "render", "pending",
                hint=os.path.join(shared, "hint2.png"))
        add_row(db, 2, changed_hash, "local://hint-changed-1", "render", "pending",
                hint=os.path.join(shared, "hint3.jpg"))
        add_row(db, 3, h("local://hint-missing-1", os.path.join(shared, "nope.jpg")),
                "local://hint-missing-1", "render", "pending",
                hint=os.path.join(shared, "nope.jpg"))
        add_row(db, 4, h(lib_url), lib_url, "render", "pending")
        add_row(db, 5, h(item_url), item_url, "render", "pending")
        add_row(db, 6, h("http://127.0.0.1:18711/ok.jpg"),
                "http://127.0.0.1:18711/ok.jpg", "borrow", "pending")
        add_row(db, 7, h("http://127.0.0.1:18711/404"),
                "http://127.0.0.1:18711/404", "borrow", "pending")
        add_row(db, 8, h("http://127.0.0.1:18711/big"),
                "http://127.0.0.1:18711/big", "borrow", "pending")
        add_row(db, 9, h("http://127.0.0.1:18711/unknown"),
                "http://127.0.0.1:18711/unknown", "borrow", "pending")
        add_row(db, 10, h("local://hint-due-1", os.path.join(shared, "hint11.jpg")),
                "local://hint-due-1", "render", "failed",
                hint=os.path.join(shared, "hint11.jpg"),
                attempts=1, next_attempt_at=datetime(2026, 1, 1))
        add_row(db, 11, h("local://hint-notdue-1", os.path.join(shared, "hint12.jpg")),
                "local://hint-notdue-1", "render", "failed",
                hint=os.path.join(shared, "hint12.jpg"),
                attempts=1, next_attempt_at=datetime(2099, 1, 1))
        add_row(db, 12, h("local://hint-dead-1", os.path.join(shared, "hint13.jpg")),
                "local://hint-dead-1", "render", "dead",
                hint=os.path.join(shared, "hint13.jpg"), attempts=3)
        add_row(db, 13, h("ftp://example.invalid/x.jpg"),
                "ftp://example.invalid/x.jpg", "render", "pending")
        add_row(db, 14, h("local://hint-weird-1", os.path.join(shared, "weird.xyz")),
                "local://hint-weird-1", "render", "pending",
                hint=os.path.join(shared, "weird.xyz"))
        add_row(db, 15, h("local://hint-upper-1", os.path.join(shared, "upper.PNG")),
                "local://hint-upper-1", "render", "pending",
                hint=os.path.join(shared, "upper.PNG"))
        db.commit()
    finally:
        db.close()
    # NULL 断言（原生 SQL）：pending 行 next_attempt_at 必须真为 NULL，
    # 全行 last_error_kind 必须真为 NULL（两列均无 Column default，
    # ORM 传 None 即 NULL；断言防种子意图被悄悄改写）。
    from sqlalchemy import text as _text
    _conn = engine.connect()
    try:
        _n = _conn.execute(_text(
            "SELECT COUNT(*) FROM emby_cover_mirrors WHERE status='pending' "
            "AND next_attempt_at IS NULL")).scalar()
        assert _n == 13, "pending rows with NULL next_attempt_at: %s" % _n
        _k = _conn.execute(_text(
            "SELECT COUNT(*) FROM emby_cover_mirrors "
            "WHERE last_error_kind IS NULL")).scalar()
        assert _k == 16, "rows with NULL last_error_kind: %s" % _k
    finally:
        _conn.close()
    print("SEEDED parity rows=16")


def seed_bench(shared, image_dir, count):
    write_shared(shared)
    db = SessionLocal()
    try:
        for i in range(1, count + 1):
            path = os.path.join(shared, "bench", "hint%03d.jpg" % i)
            w(path, jpeg_bytes(i % 251, (48, 32)) + b"-%03d" % i)
            url = "local://bench-%03d" % i
            db.add(em.CoverMirror(
                source_hash=cm.source_hash(url, path),
                source_url=url, source="render", backend="local",
                status="pending", local_path_hint=path, attempts=0,
                created_at=BASE_CREATED + timedelta(seconds=i),
            ))
            if i % 100 == 0:
                db.commit()
        db.commit()
    finally:
        db.close()
    print("SEEDED bench rows=%d" % count)


def main():
    Base.metadata.create_all(bind=engine)
    mode = sys.argv[1]
    if mode == "parity":
        seed_parity(sys.argv[2], sys.argv[3])
    else:
        seed_bench(sys.argv[2], sys.argv[3], int(sys.argv[4]))


if __name__ == "__main__":
    main()
