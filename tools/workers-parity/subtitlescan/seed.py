"""Subtitlescan parity/bench seed. Usage:
  seed.py parity <shared_dir>
  seed.py bench  <shared_dir> <count>
Env: DATABASE_URL (target fixture DB), CEDAR_REF (cedar worktree).

Shared dir holds video + subtitle files read by BOTH sides (same
directory listing order -> same stream_index assignment). Files are
written only if missing, so the second seed run (go side) never
changes content/mtime.

Parity seeds (20 items, ids 1-20):
  checked = 15 (ids 1,2,3,4,5,7,8,9,10,11,12,13,18,19,20),
  round 1 updated = 13 (all checked except 4 no-sub/no-change and
  13 already-correct), round 2 updated = 0 (wraparound re-check).
  Cursor ends at 20. id 6 (mount://) is skipped as unknown;
  14 deleted / 15 merged / 16 series / 17 NULL path never enter
  the batch.
"""
import hashlib
import os
import sys
from datetime import datetime

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from backend.database import Base, engine, SessionLocal
import backend.models as bm  # noqa: F401
from backend.emby_server import models as em

SRT = b"1\n00:00:01,000 --> 00:00:02,000\nsubtitle line\n"


def w(path, data):
    if os.path.exists(path):
        return
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "wb") as fh:
        fh.write(data)


def guid_for(kind, n):
    return hashlib.md5(("fixture:sub:%s:%d" % (kind, n)).encode()).hexdigest()


def ensure_library(db):
    if db.query(em.Library).filter(em.Library.id == 1).first() is None:
        db.add(em.Library(id=1, guid=hashlib.md5(b"fixture:sub:library:1").hexdigest(), name="Fixture"))
        db.commit()


def add_item(db, iid, item_type, name, file_path, subtitle_languages=None,
             deleted=False, merged_into=None):
    it = em.MediaItem(
        id=iid, library_id=1, guid=guid_for("item", iid), item_type=item_type,
        name=name, file_path=file_path,
    )
    if subtitle_languages is not None:
        it.subtitle_languages = subtitle_languages
    if deleted:
        it.deleted_at = datetime(2026, 1, 1)
    if merged_into is not None:
        it.merged_into_id = merged_into
    db.add(it)
    return it


def add_stream(db, item_id, idx, stream_type, codec, language, is_external,
               is_default, external_path=None, title=None):
    db.add(em.MediaStream(
        item_id=item_id, stream_index=idx, stream_type=stream_type,
        codec=codec, language=language,
        display_title=title, title=title,
        is_default=is_default, is_external=is_external,
        external_path=external_path,
    ))


def seed_parity(shared):
    d = lambda *parts: os.path.join(shared, *parts)
    # d01: same-name .srt (chi) + .ass (eng)
    w(d("d01", "Movie.One.2024.1080p.mkv"), b"")
    w(d("d01", "Movie.One.2024.1080p.chi.srt"), SRT)
    w(d("d01", "Movie.One.2024.1080p.eng.ass"), SRT)
    # d02: E01 + E02 share one dir; E02 sub + 2160p sub must NOT match E01
    w(d("d02", "Show.S01E01.1080p.WEB-DL.mkv"), b"")
    w(d("d02", "Show.S01E01.chi.srt"), SRT)
    w(d("d02", "Show.S01E01.eng.srt"), SRT)
    w(d("d02", "Show.S01E02.chi.srt"), SRT)
    w(d("d02", "Show.S01E01.2160p.srt"), SRT)
    w(d("d02", "Show.S01E02.mkv"), b"")
    # d03: video only, no subtitles at all
    w(d("d03", "Film.NoSub.mkv"), b"")
    # d04: video only; DB holds stale external tracks pointing at deleted files
    w(d("d04", "Film.Stale.mkv"), b"")
    # d05: non-subtitle extensions ignored; bare .srt -> eng
    w(d("d05", "Docu.2023.mkv"), b"")
    w(d("d05", "Docu.2023.nfo"), b"<movie/>")
    w(d("d05", "Docu.2023.txt"), b"notes")
    w(d("d05", "Docu.2023.jpg"), b"\xff\xd8\xff\xe0fake")
    w(d("d05", "Docu.2023.srt"), SRT)
    # d06: short subtitle name (prefix / episode-key match)
    w(d("d06", "Show.S01E03.mkv"), b"")
    w(d("d06", "Show.S01E03.ass"), SRT)
    # d07: resolution gate: 2160p sub matches, 1080p sub must NOT
    w(d("d07", "Movie.Two.2024.2160p.mkv"), b"")
    w(d("d07", "Movie.Two.2024.2160p.chi.srt"), SRT)
    w(d("d07", "Movie.Two.2024.1080p.eng.srt"), SRT)
    # d08: episode + series core match, mixed release tags
    w(d("d08", "Drama.S02E05.mkv"), b"")
    w(d("d08", "Drama.S02E05.1080p.chi.ass"), SRT)
    w(d("d08", "Drama.S02E05.eng.srt"), SRT)
    # d09: rclone/GD sidecar: video full name + .zh.srt
    w(d("d09", "Side.Movie.2024.mkv"), b"")
    w(d("d09", "Side.Movie.2024.mkv.zh.srt"), SRT)
    # d10: embedded Video(0)+Audio(1) tracks; new sub must start at index 2
    w(d("d10", "Embed.Movie.mkv"), b"")
    w(d("d10", "Embed.Movie.eng.srt"), SRT)
    # d11: already-correct external track (no-op path)
    w(d("d11", "Done.Movie.mkv"), b"")
    w(d("d11", "Done.Movie.chi.srt"), SRT)
    # d12/d13/d14: skipped rows (deleted / merged / series)
    w(d("d12", "Deleted.mkv"), b"")
    w(d("d12", "Deleted.chi.srt"), SRT)
    w(d("d13", "Merged.mkv"), b"")
    w(d("d14", "SeriesItem.mkv"), b"")
    # d15: .vtt + .ssa extensions
    w(d("d15", "Multi.Sub.mkv"), b"")
    w(d("d15", "Multi.Sub.jpn.vtt"), SRT)
    w(d("d15", "Multi.Sub.kor.ssa"), SRT)
    # d16: bare .srt, no tag, no CJK -> eng (both sides; NOT "und")
    w(d("d16", "Lang.Fallback.mkv"), b"")
    w(d("d16", "Lang.Fallback.srt"), SRT)
    # d17: CJK video name -> chi via CJK fallback
    w(d("d17", "\u4e09\u4f53.S01E01.mkv"), b"")
    w(d("d17", "\u4e09\u4f53.S01E01.srt"), SRT)

    db = SessionLocal()
    try:
        ensure_library(db)
        add_item(db, 1, "movie", "Movie.One.2024.1080p",
                 d("d01", "Movie.One.2024.1080p.mkv"), subtitle_languages="eng")
        add_item(db, 2, "episode", "Show.S01E01",
                 d("d02", "Show.S01E01.1080p.WEB-DL.mkv"))
        add_item(db, 3, "episode", "Show.S01E02", d("d02", "Show.S01E02.mkv"))
        add_item(db, 4, "movie", "Film.NoSub", d("d03", "Film.NoSub.mkv"))
        add_item(db, 5, "movie", "Film.Stale", d("d04", "Film.Stale.mkv"),
                 subtitle_languages="chi,eng")
        add_stream(db, 5, 0, "Subtitle", "srt", "chi", True, True,
                   external_path="/nonexistent/old.chi.srt", title="old.chi.srt")
        add_stream(db, 5, 1, "Subtitle", "ass", "eng", True, False,
                   external_path="/nonexistent/old2.eng.ass", title="old2.eng.ass")
        add_item(db, 6, "movie", "Mount.Movie", "mount://1/Movies/Mount.Movie.mkv")
        add_item(db, 7, "movie", "Docu.2023", d("d05", "Docu.2023.mkv"))
        add_item(db, 8, "episode", "Show.S01E03", d("d06", "Show.S01E03.mkv"))
        add_item(db, 9, "movie", "Movie.Two.2024.2160p",
                 d("d07", "Movie.Two.2024.2160p.mkv"))
        add_item(db, 10, "episode", "Drama.S02E05", d("d08", "Drama.S02E05.mkv"))
        add_item(db, 11, "movie", "Side.Movie.2024", d("d09", "Side.Movie.2024.mkv"))
        add_item(db, 12, "movie", "Embed.Movie", d("d10", "Embed.Movie.mkv"))
        add_stream(db, 12, 0, "Video", "h264", None, False, True, title="Video")
        add_stream(db, 12, 1, "Audio", "aac", "eng", False, False, title="Audio")
        add_item(db, 13, "movie", "Done.Movie", d("d11", "Done.Movie.mkv"),
                 subtitle_languages="chi")
        add_stream(db, 13, 0, "Subtitle", "srt", "chi", True, True,
                   external_path=d("d11", "Done.Movie.chi.srt"),
                   title="Done.Movie.chi.srt")
        add_item(db, 14, "movie", "Deleted", d("d12", "Deleted.mkv"), deleted=True)
        add_item(db, 15, "movie", "Merged", d("d13", "Merged.mkv"), merged_into=1)
        add_item(db, 16, "series", "SeriesItem", d("d14", "SeriesItem.mkv"))
        add_item(db, 17, "movie", "NoPath", None)
        add_item(db, 18, "movie", "Multi.Sub", d("d15", "Multi.Sub.mkv"))
        add_item(db, 19, "movie", "Lang.Fallback", d("d16", "Lang.Fallback.mkv"))
        add_item(db, 20, "episode", "\u4e09\u4f53.S01E01",
                 d("d17", "\u4e09\u4f53.S01E01.mkv"))
        db.commit()
    finally:
        db.close()
    # NULL 断言（原生 SQL）：Video 轨 language 必须真为 NULL。
    # ORM 对无 default 列传 None 即 NULL；有 default 的列会吞掉 None，
    # 此处断言是防种子意图被悄悄改写。
    from sqlalchemy import text as _text
    _conn = engine.connect()
    try:
        _v = _conn.execute(_text(
            "SELECT language FROM emby_media_streams WHERE item_id=12 "
            "AND stream_type='Video'")).scalar()
        assert _v is None, "seed video language not NULL: %r" % (_v,)
    finally:
        _conn.close()
    print("SEEDED parity items=20")


def seed_bench(shared, count):
    db = SessionLocal()
    try:
        ensure_library(db)
        for i in range(1, count + 1):
            dnum = (i - 1) // 10
            ep = (i - 1) % 10 + 1
            stem = "Bench%02d.S01E%02d" % (dnum, ep)
            w(os.path.join(shared, "b%02d" % dnum, stem + ".mkv"), b"")
            w(os.path.join(shared, "b%02d" % dnum, stem + ".chi.srt"), SRT)
            add_item(db, i, "episode", stem,
                     os.path.join(shared, "b%02d" % dnum, stem + ".mkv"))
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
        seed_parity(sys.argv[2])
    else:
        seed_bench(sys.argv[2], int(sys.argv[3]))


if __name__ == "__main__":
    main()
