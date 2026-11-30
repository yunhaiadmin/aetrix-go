"""Step-4 S4 scanner parity seed.

Usage: seed.py <tree_root>
Env: DATABASE_URL (fixture DB), CEDAR_REF (cedar-stack checkout).

建全表（cedar ORM）+ 两条媒体库（电影 movies / 剧集 tvshows，本机
路径来源）+ 确定性媒体树。媒体文件用 ffmpeg 生成 0.5s 小视频（真实
可探），全部文件 mtime 钉在固定值，保证两侧指纹一致。树只生成一
次，Go 侧由 rerun.sh 复制（cp -a 保 mtime）。
"""
import os
import subprocess
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/worktrees/cedar-step4-read"))

from backend.database import Base, engine, SessionLocal  # noqa: E402
import backend.models as bm  # noqa: E402,F401
from backend.emby_server import models as em  # noqa: E402

FIXED_MTIME = 1700000000  # 2023-11-14T22:13:20Z


def make_video(path, seconds=0.5):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    subprocess.run(
        ["ffmpeg", "-y", "-v", "error",
         "-f", "lavfi", "-i", "color=c=black:s=64x64:r=25",
         "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100",
         "-t", str(seconds), "-c:v", "libx264", "-pix_fmt", "yuv420p",
         "-c:a", "aac", "-shortest", path],
        check=True)


def write(path, content):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w", encoding="utf-8") as f:
        f.write(content)


def freeze_mtimes(root):
    for dirpath, _dirs, files in os.walk(root):
        for name in files:
            os.utime(os.path.join(dirpath, name), (FIXED_MTIME, FIXED_MTIME))
        os.utime(dirpath, (FIXED_MTIME, FIXED_MTIME))


def build_tree(tree):
    movies = os.path.join(tree, "movies")
    shows = os.path.join(tree, "shows")
    # ---- 电影库 ----
    d = os.path.join(movies, "流浪地球 (2019)")
    make_video(os.path.join(d, "流浪地球.2019.1080p.mkv"))
    write(os.path.join(d, "流浪地球.2019.1080p.nfo"),
          '<?xml version="1.0" encoding="UTF-8"?>\n<movie>\n'
          "  <title>流浪地球</title>\n  <year>2019</year>\n"
          "  <tmdbid>535167</tmdbid>\n"
          "  <plot>太阳即将毁灭，人类开启流浪地球计划。</plot>\n"
          "  <actor><name>吴京</name><role>刘培强</role></actor>\n"
          "</movie>\n")
    write(os.path.join(d, "流浪地球.2019.1080p.chs.ass"),
          "[Script Info]\nTitle: fixture\n[Events]\nDialogue: 0,0:00:00.00,0:00:01.00,Default,,0,0,0,,你好\n")
    make_video(os.path.join(movies, "无年份电影.mp4"))
    make_video(os.path.join(movies, "脏标题.WEB-DL.2160p.H265-GRP.mkv"))
    write(os.path.join(movies, "远程样片.strm"),
          "http://example.invalid/media/remote-sample.mkv\n")
    # ---- 剧集库 ----
    s = os.path.join(shows, "庆余年 (2019)", "Season 1")
    make_video(os.path.join(s, "庆余年 S01E01.mkv"))
    make_video(os.path.join(s, "庆余年 S01E02.mkv"))
    make_video(os.path.join(s, "庆余年 S01E03-E04.mkv"))
    write(os.path.join(shows, "庆余年 (2019)", "tvshow.nfo"),
          '<?xml version="1.0" encoding="UTF-8"?>\n<tvshow>\n'
          "  <title>庆余年</title>\n  <year>2019</year>\n"
          "  <tmdbid>95213</tmdbid>\n"
          "  <plot>范闲的成长故事。</plot>\n"
          "  <actor><name>张若昀</name><role>范闲</role></actor>\n"
          "</tvshow>\n")
    write(os.path.join(s, "season.nfo"),
          '<?xml version="1.0" encoding="UTF-8"?>\n<season>\n'
          "  <title>第一季</title>\n</season>\n")
    flat = os.path.join(shows, "无季剧场")
    make_video(os.path.join(flat, "无季剧场 第01集.mkv"))
    make_video(os.path.join(flat, "无季剧场 第02集.mkv"))
    freeze_mtimes(tree)


def main():
    tree = sys.argv[1]
    Base.metadata.create_all(engine)
    if not os.environ.get("SKIP_TREE"):
        build_tree(tree)
    db = SessionLocal()
    try:
        db.query(em.Library).delete()
        db.commit()
        lib_movies = em.Library(guid="parity-movies",
            name="对拍电影", collection_type="movies",
            paths=os.path.join(tree, "movies"), mount_ids="",
            scrape_policy="missing_only", incremental_scan=True)
        lib_shows = em.Library(guid="parity-shows",
            name="对拍剧集", collection_type="tvshows",
            paths=os.path.join(tree, "shows"), mount_ids="",
            scrape_policy="missing_only", incremental_scan=True)
        db.add_all([lib_movies, lib_shows])
        db.commit()
        print(f"libs: movies={lib_movies.id} shows={lib_shows.id}")
    finally:
        db.close()


if __name__ == "__main__":
    main()
