"""Missing episodes parity/bench seed. Usage:
  seed.py parity
  seed.py bench <count>
Env: DATABASE_URL (target fixture DB), CEDAR_REF (cedar worktree).
Deterministic relative timestamps: D10 = now-10d (due), D1 = now-1d (not due).
"""
import hashlib
import os
import sys
from datetime import datetime, timedelta

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from backend.database import Base, engine, SessionLocal
import backend.models as bm  # noqa: F401
from backend.emby_server import models as em
from backend import missing_episodes as me

NOW = datetime.now()
D10 = NOW - timedelta(days=10)
D1 = NOW - timedelta(days=1)


def guid(tag):
    return hashlib.md5(("fixture:missing:%s" % tag).encode()).hexdigest()


def ensure_library(db):
    if db.query(em.Library).filter(em.Library.id == 1).first() is None:
        db.add(em.Library(id=1, guid=guid("library:1"), name="Fixture"))
        db.commit()


def add_series(db, iid, tmdb, name, deleted=False):
    db.add(em.MediaItem(
        id=iid, library_id=1, guid=guid("series:%d" % iid),
        item_type="series", name=name, tmdb_id=tmdb,
        file_path="/fixture/series%d" % iid,
        deleted_at=(NOW if deleted else None),
    ))


def add_episode(db, iid, series_id, sn, en):
    db.add(em.MediaItem(
        id=iid, library_id=1, guid=guid("episode:%d" % iid),
        item_type="episode", name="S%dE%d" % (sn, en),
        series_id=series_id, season_number=sn, episode_number=en,
        file_path="/fixture/s%d/e%d.mkv" % (series_id, iid),
    ))


def add_record(db, series_id, tmdb, name, detail, count, status,
               first=None, last=None, resolved=None):
    db.add(em.MissingEpisodeRecord(
        series_item_id=series_id, tmdb_id=tmdb, series_name=name,
        library_id=1, missing_detail=detail, missing_count=count,
        status=status, first_detected_at=first, last_checked_at=last,
        resolved_at=resolved,
    ))


def seed_parity():
    db = SessionLocal()
    try:
        ensure_library(db)
        # users: owner (requester + voter via vote row) + voter
        db.add(bm.WebUser(id=1, username="owner1", password_hash="x",
                          telegram_id=111111))
        db.add(bm.WebUser(id=2, username="voter2", password_hash="x",
                          telegram_id=222222))
        # A=101 new open (S1 missing 2,3; S2E1 aired+missing; S0 ignored; S2E2 unaired)
        add_series(db, 101, "1001", "剧A")
        add_episode(db, 201, 101, 1, 1)
        # B=102 fully caught up -> resolved + request completed + 2 notices
        add_series(db, 102, "1002", "剧B")
        add_episode(db, 202, 102, 1, 1)
        add_episode(db, 203, 102, 1, 2)
        add_record(db, 102, "1002", "剧B", '{"1":[2]}', 1, "open",
                   first=D10, last=D10)
        db.add(bm.MovieRequest(
            id=1, user_id=1, movie_name="剧B", tmdb_id="1002",
            status="pending", request_kind="missing_episodes",
            request_detail=me.build_request_detail(102, {1: [2]}, checked_at=D10)))
        # 先 flush 求片行：附议行有 FK 指向它，ORM 批量刷新不保证跨表顺序
        db.flush()
        db.add(bm.MovieRequestVote(request_id=1, user_id=2))
        # C=103 partial catch-up -> kept_open + snapshot refresh, no notice
        add_series(db, 103, "1003", "剧C")
        add_episode(db, 204, 103, 1, 1)
        add_episode(db, 205, 103, 1, 2)
        add_record(db, 103, "1003", "剧C", '{"1":[2,3]}', 3, "open",
                   first=D10, last=D10)
        db.add(bm.MovieRequest(
            id=2, user_id=1, movie_name="剧C", tmdb_id="1003",
            status="pending", request_kind="missing_episodes",
            request_detail=me.build_request_detail(103, {1: [2, 3]}, checked_at=D10)))
        # D=104 TMDB 404 -> tmdb_skipped
        add_series(db, 104, "1004", "剧D")
        # E=105 no tmdb_id -> skipped_no_tmdb
        add_series(db, 105, None, "剧E")
        # F=106 checked 1 day ago -> not due this round
        add_series(db, 106, "1006", "剧F")
        add_episode(db, 206, 106, 1, 1)
        add_record(db, 106, "1006", "剧F", "{}", 0, "resolved",
                   last=D1, resolved=D1)
        # G=107 soft-deleted series with open record -> invalidated
        add_series(db, 107, "1007", "剧G", deleted=True)
        add_record(db, 107, "1007", "剧G", '{"1":[1,2]}', 2, "open",
                   first=D10, last=D10)
        # H=108 previously resolved, due again -> clean
        add_series(db, 108, "1008", "剧H")
        add_episode(db, 208, 108, 1, 1)
        add_record(db, 108, "1008", "剧H", "{}", 0, "resolved",
                   last=D10, resolved=D10)
        # I=109 brand new, complete -> clean (new resolved record)
        add_series(db, 109, "1009", "剧I")
        add_episode(db, 209, 109, 1, 1)
        add_episode(db, 210, 109, 1, 2)
        db.commit()
    finally:
        db.close()
    print("SEEDED parity series=9 (A-I)")


def seed_bench(count):
    db = SessionLocal()
    try:
        ensure_library(db)
        eid = 2000
        for i in range(count):
            sid = 1000 + i
            add_series(db, sid, str(2000 + i), "Bench %d" % i)
            eid += 1
            add_episode(db, eid, sid, 1, 1)
            if i % 100 == 0:
                db.commit()
        db.commit()
    finally:
        db.close()
    print("SEEDED bench series=%d" % count)


def main():
    Base.metadata.create_all(bind=engine)
    if sys.argv[1] == "parity":
        seed_parity()
    else:
        seed_bench(int(sys.argv[2]))


if __name__ == "__main__":
    main()
