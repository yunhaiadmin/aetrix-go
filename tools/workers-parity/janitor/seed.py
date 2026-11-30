#!/usr/bin/env python3
"""Seed the janitor parity/bench databases and file trees.

Parity mode plants a small, fully determined world exercising every
janitor sub-duty on both sides of its keep/delete boundary.  Bench
mode plants volume.  File trees are per-side (both implementations
delete files), with identical names/sizes/mtimes.

Env (set by rerun.sh / bench.sh):
  DATABASE_URL     scratch database for this side
  JANITOR_IMG_DIR  image cache root for this side
  JANITOR_SUB_DIR  subtitle cache root for this side
  JANITOR_TMDB_DIR tmdb cache root for this side
"""
import hashlib
import os
import sys
from datetime import datetime, timedelta

sys.path.insert(0, "/data/home/gate-shell-repo")

from sqlalchemy import text  # noqa: E402

from backend.database import Base, engine, SessionLocal  # noqa: E402
import backend.models  # noqa: E402,F401  (registers web_users etc.)
from backend.emby_server import models as em  # noqa: E402
from backend import models as bm  # noqa: E402

NOW = datetime.now()


def _dt(**kw):
    return NOW + timedelta(**kw)


def _write(root, rel, size, mtime):
    path = os.path.join(root, rel)
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "wb") as fh:
        fh.write(b"x" * size)
    ts = mtime.timestamp()
    os.utime(path, (ts, ts))
    return path


def _guid(kind, iid):
    return hashlib.md5(("rb:%s:%d" % (kind, iid)).encode()).hexdigest()


def _lib(db, lid, name):
    db.add(em.Library(id=lid, guid=_guid("lib", lid), name=name))


def _item(db, iid, lib, itype="movie", **kw):
    kw.setdefault("date_added", datetime(2024, 1, 2))
    db.add(em.MediaItem(
        id=iid, library_id=lib, guid=_guid("item", iid),
        item_type=itype, name="item-%d" % iid,
        file_path="/fixture/item%d.mkv" % iid, **kw))


def seed_files(img, sub, tmdb):
    A = "a" * 40
    B = "b" * 40
    C = "c" * 40
    X = "e" * 40
    F = "f" * 40
    G = "0" * 40
    # --- subtitle cache: age prune (>7d) + count prune (keep 4) ---
    _write(sub, "old.vtt", 10, _dt(days=-10))
    _write(sub, "a.vtt", 10, _dt(hours=-4))
    _write(sub, "b.vtt", 10, _dt(hours=-3))
    _write(sub, "c.vtt", 10, _dt(hours=-2))
    _write(sub, "d.vtt", 10, _dt(hours=-1))
    _write(sub, os.path.join("sub", "e.vtt"), 10, _dt(minutes=-30))
    # --- tmdb cache: expired json + cap eviction (cap 1MiB) ---
    _write(tmdb, "expired.json", 100, _dt(days=-40))
    _write(tmdb, "k1.json", 400_000, _dt(hours=-3))
    _write(tmdb, "k2.json", 400_000, _dt(hours=-2))
    _write(tmdb, "k3.json", 400_000, _dt(hours=-1))
    _write(tmdb, "orphan.tmp", 100, _dt(hours=-2))
    _write(tmdb, "young.tmp", 100, _dt(minutes=-10))
    # --- image cache (cap 1MiB) ---
    _write(img, os.path.join("aa", A + ".jpg"), 500_000, _dt(hours=-5))
    _write(img, A + "_w320.jpg", 10_000, _dt(hours=-5))
    _write(img, A + "_w999.jpg", 80_000, _dt(hours=-3))
    _write(img, B + ".jpg", 500_000, _dt(hours=-5))
    _write(img, C + ".jpg", 60_000, _dt(hours=-2))
    _write(img, C + "_w320.jpg", 5_000, _dt(hours=-2))
    _write(img, X + "_w320.jpg", 5_000, _dt(hours=-2))
    _write(img, F + ".jpg", 10_000, _dt(hours=+1))
    _write(img, G + ".jpg", 30_000, _dt(minutes=-10))
    url = "https://example.com/p/xyz.jpg"
    digest = hashlib.sha1(url.encode()).hexdigest()[:24]
    _write(img, os.path.join(digest[:2], digest + ".jpg"), 10_000,
           _dt(hours=-5))
    _write(img, os.path.join(digest[:2], digest + ".webp"), 10_000,
           _dt(hours=-5))
    return A, B, url


def seed_parity(img, sub, tmdb):
    A, B, person_url = seed_files(img, sub, tmdb)
    db = SessionLocal()
    try:
        db.add(bm.WebUser(id=1, username="fix", password_hash="x"))
        _lib(db, 1, "L1")
        _lib(db, 2, "L2")
        # facets: 90 below watermark (untouched), 101/102 above.
        _item(db, 90, 1, genres="动作,冒险",
              last_content_added_at=datetime(2024, 1, 2))
        _item(db, 101, 1, genres="剧情, 剧情 ,悬疑",
              studios="Studio A,Studio B", platforms="Netflix",
              last_content_added_at=datetime(2024, 1, 2))
        _item(db, 102, 1, last_content_added_at=datetime(2024, 1, 2))
        # last_content set: series 110 + episodes + plain 114.
        _item(db, 110, 1, itype="series", date_added=datetime(2024, 1, 1))
        _item(db, 111, 1, itype="episode", series_id=110,
              date_added=datetime(2024, 3, 1))
        _item(db, 112, 1, itype="episode", series_id=110,
              date_added=datetime(2024, 2, 1))
        _item(db, 113, 1, itype="episode", series_id=110,
              date_added=datetime(2024, 12, 1),
              deleted_at=datetime(2024, 12, 2))
        _item(db, 114, 1, date_added=datetime(2024, 5, 5))
        # image references for prune
        _item(db, 120, 1, poster_path=os.path.join(img, "aa", A + ".jpg"),
              backdrop_path=os.path.join(img, B + ".jpg"),
              last_content_added_at=datetime(2024, 1, 2))
        _item(db, 121, 1, poster_path="https://example.com/x.jpg",
              last_content_added_at=datetime(2024, 1, 2))
        db.flush()
        db.add(em.EmbyPerson(id=1, item_id=101, name="P1",
                             image=person_url))
        db.flush()
        # facets pre-state
        db.add(em.ItemFacet(item_id=90, kind="genre", value="动作"))
        db.add(em.ItemFacet(item_id=90, kind="genre", value="冒险"))
        db.add(em.ItemFacet(item_id=101, kind="genre", value="过时值"))
        db.execute(text("SET session_replication_role = replica"))
        db.add(em.ItemFacet(item_id=999999, kind="genre", value="孤儿"))
        db.flush()
        db.execute(text("SET session_replication_role = DEFAULT"))
        # watermark
        db.add(bm.SystemConfig(key="item_facets_backfill_max_id",
                               value="100"))
        db.add(bm.SystemConfig(
            key="drive_api_error_events_retention_days", value="10"))
        # sessions
        def sess(sid, **kw):
            kw.setdefault("session_key", "sk-%d" % sid)
            kw.setdefault("user_id", 1)
            kw.setdefault("item_id", 101)
            kw.setdefault("start_time", _dt(hours=-2))
            db.add(em.PlaybackSession(id=sid, **kw))
        fixed_stale = datetime(2026, 11, 29, 12, 0, 0)
        sess(1, last_update_at=fixed_stale, position_ticks=100)
        sess(2, last_update_at=fixed_stale,
             rewards_settled_at=datetime(2026, 11, 29, 11, 0, 0))
        sess(3, last_update_at=_dt(minutes=-1))
        sess(4)
        db.flush()
        # 模型默认值会填 last_update_at；强制 NULL 才测得到
        # 「无心跳」回收分支。
        db.execute(text(
            "UPDATE emby_playback_sessions SET last_update_at = NULL"
            " WHERE id = 4"))
        sess(5, start_time=datetime(2026, 10, 20),
             ended_at=datetime(2026, 10, 21))
        sess(6, start_time=datetime(2026, 11, 19),
             ended_at=datetime(2026, 11, 20))
        # tokens
        db.add(em.EmbyApiToken(id=1, user_id=1, token="h1",
                               expires_at=_dt(days=-1)))
        db.add(em.EmbyApiToken(id=2, user_id=1, token="h2",
                               expires_at=_dt(days=+1)))
        db.add(em.EmbyApiToken(id=3, user_id=1, token="h3"))
        # scan dirs / runs
        db.add(em.ScanDirState(library_id=1, dir_key="d1",
                               fingerprint="v2:x"))
        db.add(em.ScanDirState(library_id=999, dir_key="dX",
                               fingerprint="v2:x"))
        for rid in range(10, 35):
            db.add(em.ScanRun(id=rid, library_id=1, status="done"))
        db.add(em.ScanRun(id=40, library_id=2, status="done"))
        db.add(em.ScanRun(id=41, library_id=2, status="done"))
        db.add(em.ScanRun(id=42, library_id=2, status="running"))
        db.add(em.ScanRun(id=50, library_id=999, status="done"))
        db.add(em.ScanRun(id=51, library_id=999, status="done"))
        # retention tables
        db.add(em.TransferDecisionRound(
            id=1, scope="s", resource_key="r1", policy_hash="p", decision="keep",
            created_at=_dt(days=-40)))
        db.add(em.TransferDecisionRound(
            id=2, scope="s", resource_key="r2", policy_hash="p", decision="keep",
            created_at=_dt(days=-10)))
        db.add(em.DriveApiErrorEvent(id=1, status_code=500,
                                     created_at=_dt(days=-14)))
        db.add(em.DriveApiErrorEvent(id=2, status_code=500,
                                     created_at=_dt(days=-5)))
        db.add(em.DrivePlayAccessEvent(id=1, created_at=_dt(days=-31)))
        db.add(em.DrivePlayAccessEvent(id=2, created_at=_dt(days=-2)))
        old_day = "2026-08-15"
        new_day = "2026-11-20"
        db.add(bm.AiUsage(user_id=1, day=old_day, count=3))
        db.add(bm.AiUsage(user_id=1, day=new_day, count=5))
        db.commit()
    finally:
        db.close()


def seed_bench(img, sub, tmdb):
    db = SessionLocal()
    try:
        db.add(bm.WebUser(id=1, username="fix", password_hash="x"))
        _lib(db, 1, "L1")
        _item(db, 1, 1)
        db.flush()
        for sid in range(1, 301):
            db.add(em.PlaybackSession(
                id=sid, session_key="sk-%d" % sid, user_id=1, item_id=1,
                start_time=_dt(hours=-3), last_update_at=_dt(hours=-2)))
        for tid in range(1, 2001):
            db.add(em.EmbyApiToken(id=tid, user_id=1, token="h%d" % tid,
                                   expires_at=_dt(days=-1)))
        for eid in range(1, 3001):
            db.add(em.DriveApiErrorEvent(id=eid, status_code=500,
                                         created_at=_dt(days=-40)))
        for iid in range(1000, 4000):
            _item(db, iid, 1, genres="剧情,悬疑")
        db.add(bm.SystemConfig(key="item_facets_backfill_max_id",
                               value="0"))
        for rid in range(1, 3001):
            db.add(em.ScanRun(id=rid, library_id=1, status="done"))
        db.commit()
    finally:
        db.close()
    for i in range(300):
        _write(sub, "s%03d.vtt" % i, 100, _dt(days=-30))
    for i in range(300):
        _write(tmdb, "t%03d.json" % i, 100, _dt(days=-40))
    for i in range(300):
        _write(img, "%040x.jpg" % (i + 1), 100, _dt(hours=-5))


def main():
    Base.metadata.create_all(engine)
    img = os.environ["JANITOR_IMG_DIR"]
    sub = os.environ["JANITOR_SUB_DIR"]
    tmdb = os.environ["JANITOR_TMDB_DIR"]
    mode = sys.argv[1] if len(sys.argv) > 1 else "parity"
    if mode == "bench":
        seed_bench(img, sub, tmdb)
    else:
        seed_parity(img, sub, tmdb)
    print("seeded", mode)


if __name__ == "__main__":
    main()
