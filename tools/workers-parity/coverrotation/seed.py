"""Cover daily rotation parity/bench seed.

Usage:
  seed.py parity <img_dir> <src_dir> [marker_date]
  seed.py bench  <img_dir> <src_dir> <count>
Env: DATABASE_URL (target fixture DB), CEDAR_REF (cedar worktree).

img_dir 是本侧的图片目录（预置旧封面文件）；src_dir 是两侧共享的条目
海报来源目录（只读输入，两侧读同一批文件）。marker_date 给定时把
system_configs 的日轮换日期标记预置为该日期（测「今天已跑过」相位）。
"""
import hashlib
import os
import sys
from datetime import datetime, timedelta

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from PIL import Image

from backend.database import Base, engine, SessionLocal
import backend.models as bm  # noqa: F401
from backend.emby_server import models as em

MARKER_KEY = "library_cover_daily_rotation_last_date"
NOW = datetime(2026, 11, 30, 12, 0, 0)


def photo_image(w, h, seed):
    img = Image.new("RGB", (w, h))
    px = img.load()
    for y in range(h):
        for x in range(w):
            r = (x * 255 // max(w - 1, 1) + seed * 29) % 256
            g = (y * 255 // max(h - 1, 1) + seed * 47) % 256
            b = ((x + y) * 255 // max(w + h - 2, 1) + seed * 11) % 256
            n = ((x * 1103515245 + y * 12345 + seed * 97) >> 8) % 13 - 6
            px[x, y] = (max(0, min(255, r + n)), max(0, min(255, g + n)),
                        max(0, min(255, b + n)))
    return img


def save(img, path, fmt="JPEG", **kw):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    img.save(path, fmt, **kw)


def add_lib(db, lid, name, **kw):
    lib = em.Library(
        id=lid,
        guid=hashlib.md5(("fixture:library:%d" % lid).encode()).hexdigest(),
        name=name,
        collection_type=kw.pop("collection_type", "movies"),
        kind=kw.pop("kind", "local"),
        **kw,
    )
    db.add(lib)
    return lib


def add_item(db, iid, lib_id, poster=None, backdrop=None, hours_ago=1):
    db.add(em.MediaItem(
        id=iid,
        library_id=lib_id,
        guid=hashlib.md5(("fixture:item:%d" % iid).encode()).hexdigest(),
        item_type="movie",
        name="Fixture %d" % iid,
        file_path="/fixture/movie%d.mkv" % iid,
        poster_path=poster,
        backdrop_path=backdrop,
        last_scraped_at=NOW - timedelta(hours=hours_ago),
    ))


def old_cover(img_dir, name):
    rel = "library-covers/%s" % name
    save(photo_image(480, 270, 99), os.path.join(img_dir, rel), "WEBP", quality=80)
    return rel


def seed_parity(img_dir, src_dir, marker=None):
    # 共享来源图：每个条目一张海报（500x750），部分带 backdrop（1280x720）
    def poster(i):
        p = os.path.join(src_dir, "p%02d.jpg" % i)
        save(photo_image(500, 750, i), p, quality=90)
        return p

    def backdrop(i):
        p = os.path.join(src_dir, "b%02d.jpg" % i)
        save(photo_image(1280, 720, 50 + i), p, quality=90)
        return p

    db = SessionLocal()
    try:
        # 1: daily + poster，已有生成封面 → 应渲染出新封面，旧文件保留
        add_lib(db, 1, "轮换电影", cover_template="poster",
                cover_refresh_mode="daily", cover_source="generated",
                cover_path=old_cover(img_dir, "old-1.webp"),
                cover_title="{library}", cover_subtitle="每日上新")
        # 2: daily + visual，但封面是手传 → 保护跳过
        add_lib(db, 2, "手传封面", cover_template="visual",
                cover_refresh_mode="daily", cover_source="upload",
                cover_path=old_cover(img_dir, "old-2.webp"))
        # 3: daily 但无模板 → 跳过
        add_lib(db, 3, "无模板", cover_template=None,
                cover_refresh_mode="daily", cover_source="generated",
                cover_path=old_cover(img_dir, "old-3.webp"))
        # 4: on_new → 跳过
        add_lib(db, 4, "仅新增", cover_template="poster",
                cover_refresh_mode="on_new", cover_source="generated")
        # 5: off → 跳过
        add_lib(db, 5, "已关闭", cover_template="poster",
                cover_refresh_mode="off", cover_source="generated")
        # 6: mode NULL + auto_regen 关 → 推导 off → 跳过
        add_lib(db, 6, "推导关", cover_template="poster",
                cover_refresh_mode=None, cover_auto_regen=False,
                cover_source="generated")
        # 7: mode NULL + auto_regen 开 → 推导 on_new → 跳过
        add_lib(db, 7, "推导新增", cover_template="poster",
                cover_refresh_mode=None, cover_auto_regen=True,
                cover_source="generated")
        # 8: daily + filmstrip，只有 2 张可用海报 → 渲染（2 卡）
        add_lib(db, 8, "胶片库", cover_template="filmstrip",
                cover_refresh_mode="daily", cover_source="generated",
                cover_title="{library}", cover_subtitle="经典胶片")
        # 9: daily + poster，无可用海报 → 渲染失败，旧封面不动
        add_lib(db, 9, "无海报", cover_template="poster",
                cover_refresh_mode="daily", cover_source="generated",
                cover_path=old_cover(img_dir, "old-9.webp"))
        # 10: 动态库 daily + poster，成员按 rank 取图 → 渲染
        add_lib(db, 10, "动态精选", kind="dynamic", cover_template="poster",
                cover_refresh_mode="daily", cover_source="generated",
                cover_title="{library}")
        # 11: daily + poster，cover_source NULL + 有旧封面 + 有模板
        #     → 推导 generated → 渲染
        add_lib(db, 11, "存量库", cover_template="poster",
                cover_refresh_mode="daily", cover_source=None,
                cover_path=old_cover(img_dir, "old-11.webp"))
        # 12: daily + visual，带 backdrop + 3 海报 → 渲染
        add_lib(db, 12, "视觉库", cover_template="visual",
                cover_refresh_mode="daily", cover_source="generated",
                cover_title="{library}", cover_subtitle="本周必看")

        # 条目：id 与库对应编排，海报按 last_scraped_at 倒序取
        iid = 100
        for lib_id, n_posters, with_bd in (
                (1, 3, True), (2, 3, True), (3, 2, False), (4, 2, False),
                (5, 2, False), (6, 2, False), (7, 2, False), (8, 2, False),
                (11, 3, False), (12, 3, True)):
            for k in range(n_posters):
                iid += 1
                add_item(db, iid, lib_id, poster=poster(iid),
                         backdrop=backdrop(iid) if (with_bd and k == 0) else None,
                         hours_ago=k + 1)
        # 9 号库：条目无任何图
        iid += 1
        add_item(db, iid, 9, poster=None, backdrop=None)
        # 10 号动态库的成员条目（挂在 1 号库下，动态成员表引用）
        member_ids = []
        for k in range(3):
            iid += 1
            add_item(db, iid, 1, poster=poster(iid), hours_ago=10 + k)
            member_ids.append(iid)
        db.flush()
        for rank, mid in enumerate(member_ids):
            db.add(em.DynamicLibraryItem(
                library_id=10, item_id=mid, rank=rank,
                generation=1, source="local"))
        if marker:
            db.add(bm.SystemConfig(key=MARKER_KEY, value=marker))
        db.commit()
    finally:
        db.close()
    print("SEEDED parity libraries=12")


def seed_bench(img_dir, src_dir, count):
    p = os.path.join(src_dir, "bench-poster.jpg")
    save(photo_image(500, 750, 7), p, quality=90)
    b = os.path.join(src_dir, "bench-backdrop.jpg")
    save(photo_image(1280, 720, 8), b, quality=90)
    db = SessionLocal()
    try:
        for lid in range(1, count + 1):
            add_lib(db, lid, "基准库%d" % lid, cover_template="poster",
                    cover_refresh_mode="daily", cover_source="generated",
                    cover_title="{library}", cover_subtitle="基准")
            for k in range(3):
                add_item(db, lid * 100 + k, lid, poster=p,
                         backdrop=b if k == 0 else None, hours_ago=k + 1)
        db.commit()
    finally:
        db.close()
    print("SEEDED bench libraries=%d" % count)


def main():
    Base.metadata.create_all(bind=engine)
    mode = sys.argv[1]
    if mode == "parity":
        seed_parity(sys.argv[2], sys.argv[3],
                    sys.argv[4] if len(sys.argv) > 4 else None)
    else:
        seed_bench(sys.argv[2], sys.argv[3], int(sys.argv[4]))


if __name__ == "__main__":
    main()
