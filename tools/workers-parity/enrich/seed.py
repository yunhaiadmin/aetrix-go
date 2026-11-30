"""Enrich parity/bench seed. Usage:
  seed.py parity
  seed.py bench
Env: DATABASE_URL, CEDAR_REF, FIXTURE_MEDIA (dir with nfofilm/ created
by rerun.sh), FAKE_TMDB (default http://127.0.0.1:18741).

Parity items (id -> scenario):
  1  series 苍兰诀        identify: TMDB search hit -> bound+done+cast
  2  movie  流浪地球      identify: TMDB hit (imdb from details)
  3  series 无 TMDB 的国产剧 identify: TMDB miss -> douban rich fallback
  4  movie  纯搜无命中虚构剧名xyz identify: all miss -> terminal none
  5  series 瞬态失败剧    identify: TMDB 500, attempts 4 -> failed
  6  series 继承父剧      done parent (tmdb 900003, poster set)
  7  episode S1E1         pure inherit from 6
  8  series 阴性父剧      done, source none
  9  episode S1E1         negative inherit from 8
  10 movie  NFO 电影      local NFO + external subtitle file
  11 series 季海报剧      identify hit; season posters fetched for 12
  12 season 第 1 季       child of 11, imageless season
  13 movie  补资料电影    fill: bound, overview/genres/cast filled
  14 series 回填剧        fill: bound, overview/genres/cast filled
  15 series 被封禁的剧    identify: TMDB miss + douban 403 -> ban requeue
                          (priority -20, pending, attempts unchanged)
  16 series 锁定剧        locked -> never claimed, stays pending
  17 movie  解绑电影      fill: manual_unbound bound item still fills
  18 series 假完成剧      janitor fake_done -> pending prio 50
  19 movie  合并副本      janitor merged_pending -> done
  20 movie  none回捞片    janitor none rescue -> pending prio 50, rounds 1
  21 movie  failed回捞片  janitor failed rescue -> pending prio 50, rounds 1
  22 series 已刮剧        suppress_flood at startup -> done
  23 movie  崩溃恢复电影  crashed enriching -> recovered -> fill -> done
  24 movie  图补电影      janitor image backlog (played signal) -> poster
  25 movie  哈希电影      janitor blurhash -> poster_blur_hash set
  26 episode S1E2         pure inherit + episode still lands
Bench: 300 bound movies (tmdb 900005 details) pending in fill queue.
"""
import hashlib
import os
import sys
from datetime import datetime, timedelta

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from backend.database import Base, engine, SessionLocal
import backend.models as bm
from backend.emby_server import models as em

FAKE = os.environ.get("FAKE_TMDB", "http://127.0.0.1:18741")
MEDIA = os.environ.get("FIXTURE_MEDIA", "/tmp/enrich-parity/media")
NOW = datetime.now()


def guid(tag):
    return hashlib.md5(("fixture:enrich:%s" % tag).encode()).hexdigest()


def item(db, iid, lib, itype, name, year, **kw):
    row = em.MediaItem(
        id=iid, library_id=lib, guid=guid("item:%d" % iid),
        item_type=itype, name=name, production_year=year,
        enrich_status=kw.pop("status", "pending"),
        enrich_attempts=kw.pop("attempts", 0),
        enrich_priority=kw.pop("priority", 0),
        file_path=kw.pop("file_path", "/media/%s/%s.mkv" % (name, name)),
        date_added=NOW - timedelta(days=30),
    )
    for k, v in kw.items():
        setattr(row, k, v)
    db.add(row)


def seed_parity():
    db = SessionLocal()
    try:
        db.add(em.Library(id=1, guid=guid("lib:1"), name="电影库"))
        db.add(em.Library(id=2, guid=guid("lib:2"), name="剧集库"))
        db.add(bm.WebUser(id=1, username="fixture", password_hash="x"))
        db.add(bm.SystemConfig(key="tmdb_image_base", value=FAKE + "/t/p"))
        db.add(bm.SystemConfig(key="douban_enabled", value="1"))
        db.add(bm.SystemConfig(key="douban_min_interval", value="0"))
        db.flush()

        item(db, 1, 2, "series", "苍兰诀", 2022)
        item(db, 2, 1, "movie", "流浪地球", 2019)
        item(db, 3, 2, "series", "无 TMDB 的国产剧", 2023, priority=10)
        item(db, 4, 1, "movie", "纯搜无命中虚构剧名xyz", 2024)
        item(db, 5, 2, "series", "瞬态失败剧", 2023, attempts=4)
        item(db, 6, 2, "series", "继承父剧", 2021, status="done",
             tmdb_id="900003", poster_path="parent-local.jpg",
             primary_image_url=FAKE + "/t/p/w500/parent.jpg",
             metadata_source="tmdb", last_scraped_at=NOW)
        item(db, 7, 2, "episode", "第1集", 2021, series_id=6,
             season_number=1, episode_number=1,
             file_path="/media/继承父剧/第1集.mkv")
        item(db, 8, 2, "series", "阴性父剧", 2020, status="done",
             metadata_source="none", last_scraped_at=NOW)
        item(db, 9, 2, "episode", "第1集", 2020, series_id=8,
             season_number=1, episode_number=1,
             file_path="/media/阴性父剧/第1集.mkv")
        item(db, 10, 1, "movie", "NFO电影文件", None,
             file_path=os.path.join(MEDIA, "nfofilm", "影片.mkv"))
        item(db, 11, 2, "series", "季海报剧", 2021)
        item(db, 12, 2, "season", "第 1 季", 2021, series_id=11,
             season_number=1, file_path="/media/季海报剧")
        item(db, 13, 1, "movie", "补资料电影", 2018, tmdb_id="900005",
             primary_image_url=FAKE + "/t/p/w500/bu.jpg")
        item(db, 14, 2, "series", "回填剧", 2020, tmdb_id="900006",
             primary_image_url=FAKE + "/t/p/w500/hui.jpg")
        item(db, 15, 2, "series", "被封禁的剧", 2022)
        item(db, 16, 2, "series", "锁定剧", 2022, metadata_locked=True)
        item(db, 17, 1, "movie", "解绑电影", 2016, tmdb_id="900008",
             manual_unbound=True)
        item(db, 18, 2, "series", "假完成剧", 2019, status="done",
             file_fingerprint="fp18")
        item(db, 19, 1, "movie", "合并副本", 2015, merged_into_id=2)
        item(db, 20, 1, "movie", "none回捞片", 2010, status="done",
             metadata_source="none", file_fingerprint="fp20",
             enrich_next_retry_at=NOW - timedelta(days=20),
             enrich_none_reschedules=0)
        item(db, 21, 1, "movie", "failed回捞片", 2010, status="failed",
             enrich_failed_reschedules=0)
        item(db, 22, 2, "series", "已刮剧", 2018, tmdb_id="900099",
             last_scraped_at=NOW)
        item(db, 23, 1, "movie", "崩溃恢复电影", 2017, status="enriching",
             tmdb_id="900007", enrich_claimed_at=NOW - timedelta(hours=2),
             enrich_claim_token="tok23")
        item(db, 24, 1, "movie", "图补电影", 2019, status="done",
             primary_image_url=FAKE + "/t/p/w500/backlog.jpg",
             metadata_source="tmdb", last_scraped_at=NOW)
        item(db, 25, 1, "movie", "哈希电影", 2019, status="done",
             poster_path="fixture/blur.jpg",
             metadata_source="tmdb", last_scraped_at=NOW)
        item(db, 26, 2, "episode", "第2集", 2021, series_id=6,
             season_number=1, episode_number=2,
             file_path="/media/继承父剧/第2集.mkv")
        db.flush()
        db.add(em.UserMediaData(user_id=1, item_id=24, played=True,
                                playback_position_ticks=0, play_count=1))
        db.commit()
    finally:
        db.close()
    print("SEEDED parity items=26")


def seed_bench():
    db = SessionLocal()
    try:
        db.add(em.Library(id=1, guid=guid("lib:1"), name="电影库"))
        db.add(bm.SystemConfig(key="tmdb_image_base", value=FAKE + "/t/p"))
        db.add(bm.SystemConfig(key="douban_enabled", value="1"))
        db.add(bm.SystemConfig(key="douban_min_interval", value="0"))
        db.flush()
        for i in range(300):
            item(db, 1000 + i, 1, "movie", "补资料电影", 2018,
                 tmdb_id="900005",
                 primary_image_url=FAKE + "/t/p/w500/bu.jpg",
                 date_added=NOW - timedelta(days=30))
        db.commit()
    finally:
        db.close()
    print("SEEDED bench items=300")


def main():
    Base.metadata.create_all(bind=engine)
    if sys.argv[1] == "parity":
        seed_parity()
    else:
        seed_bench()


if __name__ == "__main__":
    main()
