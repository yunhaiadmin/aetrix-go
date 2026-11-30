"""Thumb backfill parity/bench seed. Usage:
  seed.py parity <img_dir> <outside_dir>
  seed.py bench  <img_dir> <count>
Env: DATABASE_URL (target fixture DB), CEDAR_REF (cedar worktree).
Deterministic photo-like images (gradient + texture + grain); both sides
generate identical bytes from the same seed function.
"""
import hashlib
import os
import shutil
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/worktrees/cedar-tip"))

from PIL import Image

from backend.database import Base, engine, SessionLocal
import backend.models as bm  # noqa: F401
from backend.emby_server import models as em


def photo_image(w, h, seed):
    img = Image.new("RGB", (w, h))
    px = img.load()
    for y in range(h):
        for x in range(w):
            r = (x * 255 // max(w - 1, 1) + seed * 13) % 256
            g = (y * 255 // max(h - 1, 1) + seed * 7) % 256
            b = ((x + y) * 255 // max(w + h - 2, 1)) % 256
            if (x // 24 + y // 24 + seed) % 3 == 0:
                r = (r + 48) % 256
                g = (g + 24) % 256
            n = ((x * 1103515245 + y * 12345 + seed * 97) >> 8) % 17 - 8
            px[x, y] = (max(0, min(255, r + n)), max(0, min(255, g + n)), max(0, min(255, b + n)))
    return img


def save(img, path, fmt, **kw):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    img.save(path, fmt, **kw)


def add_item(db, iid, poster, backdrop):
    db.add(em.MediaItem(
        id=iid,
        library_id=1,
        guid=hashlib.md5(("fixture:item:" + str(iid)).encode()).hexdigest(),
        item_type="movie",
        name="Fixture %d" % iid,
        file_path="/fixture/movie%d.mkv" % iid,
        poster_path=poster,
        backdrop_path=backdrop,
    ))


def ensure_library(db):
    if db.query(em.Library).filter(em.Library.id == 1).first() is None:
        db.add(em.Library(id=1, guid=hashlib.md5(b"fixture:library:1").hexdigest(), name="Fixture"))
        db.commit()


def seed_parity(img_dir, outside_dir):
    p1 = os.path.join(img_dir, "aa", "p1.jpg")
    save(photo_image(480, 320, 1), p1, "JPEG", quality=90)
    b1 = os.path.join(img_dir, "bb", "b1.png")
    save(photo_image(640, 360, 2), b1, "PNG")
    already = os.path.join(img_dir, "dd", "already.webp")
    save(photo_image(300, 200, 3), already, "WEBP", quality=85)
    corrupt = os.path.join(img_dir, "ee", "corrupt.jpg")
    os.makedirs(os.path.dirname(corrupt), exist_ok=True)
    with open(corrupt, "wb") as fh:
        fh.write(b"this is not an image at all" * 8)
    gif = os.path.join(img_dir, "ff", "anim.gif")
    save(photo_image(200, 120, 4), gif, "GIF")
    p2 = os.path.join(img_dir, "aa", "p2.jpg")
    save(photo_image(480, 320, 5), p2, "JPEG", quality=90)
    b2 = os.path.join(img_dir, "bb", "b2.jpg")
    save(photo_image(640, 360, 6), b2, "JPEG", quality=90)
    tiny = os.path.join(img_dir, "gg", "tiny.png")
    save(Image.new("RGB", (16, 16), (200, 30, 30)), tiny, "PNG")
    alpha = os.path.join(img_dir, "hh", "alpha.png")
    save(photo_image(320, 200, 7).convert("RGBA"), alpha, "PNG")
    big = os.path.join(img_dir, "ii", "big.jpg")
    save(photo_image(2000, 1500, 8), big, "JPEG", quality=90)
    bigb = os.path.join(img_dir, "jj", "bigb.png")
    save(photo_image(1920, 1080, 9), bigb, "PNG")
    bmp = os.path.join(img_dir, "kk", "b16.bmp")
    save(photo_image(800, 600, 10), bmp, "BMP")
    out = os.path.join(outside_dir, "out.jpg")
    save(photo_image(320, 200, 12), out, "JPEG", quality=90)

    db = SessionLocal()
    try:
        ensure_library(db)
        add_item(db, 1, p1, None)                        # 可转 w160/320
        add_item(db, 2, p1, None)                        # 与 1 共用同图
        add_item(db, 3, None, b1)                        # backdrop w160/320/600
        add_item(db, 4, os.path.join(img_dir, "cc", "missing.jpg"), None)  # 缺失
        add_item(db, 5, already, None)                   # WebP 源 → w160
        add_item(db, 6, "https://img.example.test/x.jpg", None)  # 远程
        add_item(db, 7, out, None)                       # 图床外
        add_item(db, 8, corrupt, None)                   # 坏字节
        add_item(db, 9, gif, None)                       # GIF 首帧 → w160
        add_item(db, 10, p2, b2)                         # 双图齐全
        add_item(db, 11, None, None)                     # 双 NULL
        add_item(db, 12, tiny, None)                     # 极小图 → 已够小
        add_item(db, 13, alpha, None)                    # alpha PNG → w160
        add_item(db, 14, big, None)                      # 大图 → 全部 5 档
        add_item(db, 15, None, bigb)                     # 大背景 → 全部 5 档
        add_item(db, 16, bmp, None)                      # BMP → w160/320/600/640
        db.commit()
    finally:
        db.close()
    print("SEEDED parity items=16")


def seed_bench(img_dir, count):
    first = os.path.join(img_dir, "bench", "p0001.jpg")
    save(photo_image(640, 424, 11), first, "JPEG", quality=90)
    db = SessionLocal()
    try:
        ensure_library(db)
        for i in range(1, count + 1):
            p = os.path.join(img_dir, "bench", "p%04d.jpg" % i)
            if i > 1:
                os.makedirs(os.path.dirname(p), exist_ok=True)
                shutil.copyfile(first, p)
            add_item(db, i, p, None)
            if i % 100 == 0:
                db.commit()
        db.commit()
    finally:
        db.close()
    print("SEEDED bench items=%d" % count)


def main():
    Base.metadata.create_all(bind=engine)
    mode = sys.argv[1]
    if mode == "parity":
        seed_parity(sys.argv[2], sys.argv[3])
    else:
        seed_bench(sys.argv[2], int(sys.argv[3]))


if __name__ == "__main__":
    main()
