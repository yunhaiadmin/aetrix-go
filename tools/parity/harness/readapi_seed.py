"""对拍夹具种子：用 cedar-stack 自身的 ORM 建表并写入确定性数据。"""
import hashlib
import json
import os
import sys
from datetime import datetime, timedelta

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/worktrees/cedar-ref"))

from PIL import Image

from backend.database import Base, engine, SessionLocal
import backend.models as bm  # noqa: F401  注册 WebUser 等表
from backend.emby_server import models as em

IMG_DIR = os.environ["EMBY_IMAGE_DIR"]


def guid_for(path: str) -> str:
    return hashlib.md5(("rb:item:" + path.lower()).encode()).hexdigest()


def make_image(path, size, color):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    Image.new("RGB", size, color).save(path, "JPEG", quality=88)


def landed_path_for(url: str) -> str:
    digest = hashlib.sha1(url.encode()).hexdigest()[:24]
    return os.path.join(IMG_DIR, digest[:2], digest + ".jpg")


def main():
    Base.metadata.create_all(bind=engine)
    db = SessionLocal()
    try:
        # ---------- 图片夹具文件 ----------
        poster = os.path.join(IMG_DIR, "posters", "shawshank.jpg")
        make_image(poster, (600, 900), (180, 30, 30))
        backdrop = os.path.join(IMG_DIR, "posters", "shawshank-bg.jpg")
        make_image(backdrop, (1280, 720), (30, 30, 180))
        series_poster = os.path.join(IMG_DIR, "posters", "series.jpg")
        make_image(series_poster, (600, 900), (30, 140, 60))
        person_url = "https://img.example.test/people/p1.jpg"
        make_image(landed_path_for(person_url), (400, 400), (200, 180, 40))

        # ---------- 用户与令牌 ----------
        user = bm.WebUser(id=1, username="parity", password_hash="x",
                          is_active=True, is_staff=False)
        db.add(user)
        db.flush()
        token_plain = "parity-token-a"
        db.add(em.EmbyApiToken(
            token=hashlib.sha256(token_plain.encode()).hexdigest(),
            user_id=1, device_id="parity-device", app_name="Parity",
            app_version="1.0", is_revoked=False, expires_at=None,
        ))

        # ---------- 媒体库 ----------
        lib_movie = em.Library(id=1, guid="paritylibmovie000000000000001",
                               name="电影", is_enabled=True, is_virtual=False,
                               kind="media", sort_order=0,
                               created_at=datetime(2023, 1, 1, 0, 0, 0))
        lib_tv = em.Library(id=2, guid="paritylibtv0000000000000000002",
                            name="剧集", is_enabled=True, is_virtual=False,
                            kind="media", sort_order=0,
                            created_at=datetime(2023, 1, 2, 0, 0, 0))
        db.add_all([lib_movie, lib_tv])
        db.flush()

        base_time = datetime(2024, 1, 1, 12, 0, 0)

        def item(**kw):
            row = em.MediaItem()
            for k, v in kw.items():
                if hasattr(row, k):
                    setattr(row, k, v)
            db.add(row)
            db.flush()
            return row

        # ---------- 电影：肖申克（主条目 + 同 tmdb 副本） ----------
        m1_path = "/mnt/media/movies/The Shawshank Redemption (1994)/shawshank.1080p.mkv"
        m1 = item(
            guid=guid_for(m1_path), name="肖申克的救赎",
            sort_name="肖申克的救赎", item_type="movie", library_id=1,
            file_path=m1_path, tmdb_id="278", imdb_id="tt0111161",
            production_year=1994, community_rating=9.7,
            overview="银行家安迪被冤入狱，在肖申克监狱中度过二十年。",
            genres="剧情,犯罪", studios="Castle Rock Entertainment",
            countries="美国", languages="英语", official_rating="R",
            duration_ticks=8520 * 10_000_000, size=8_000_000_000,
            bitrate=7_500_000, width=1920, height=1080,
            video_codec="h264", audio_codec="aac", container="mkv",
            poster_path=poster, backdrop_path=backdrop,
            primary_image_url="https://img.example.test/posters/shawshank.jpg",
            date_added=base_time, premiere_date=datetime(1994, 9, 23),
            has_identity=True, is_hidden=False,
            chapters_json=json.dumps([
                {"name": "Intro", "start_ticks": 0},
                {"name": "Main Feature", "start_ticks": 900_000_000},
            ]),
        )
        m2_path = "/mnt/media/movies2/shawshank.720p.mkv"
        m2 = item(
            guid=guid_for(m2_path), name="肖申克的救赎",
            sort_name="肖申克的救赎", item_type="movie", library_id=1,
            file_path=m2_path, tmdb_id="278", production_year=1994,
            duration_ticks=8520 * 10_000_000, size=4_000_000_000,
            width=1280, height=720, container="mkv",
            date_added=base_time + timedelta(days=1),
            has_identity=True, is_hidden=False,
        )
        # 未绑定条目（身份门应挡列表、直达放行）
        m3_path = "/mnt/media/movies/unknown.avi"
        m3 = item(
            guid=guid_for(m3_path), name="无名录像",
            sort_name="无名录像", item_type="movie", library_id=1,
            file_path=m3_path, production_year=2001,
            date_added=base_time + timedelta(days=2),
            has_identity=False, is_hidden=False,
        )

        # ---------- 剧集 ----------
        s1_path = "/mnt/media/tv/Series One"
        s1 = item(
            guid=guid_for(s1_path), name="测试剧集",
            sort_name="测试剧集", item_type="series", library_id=2,
            file_path=s1_path, tmdb_id="1001", production_year=2023,
            overview="一部用于对拍的剧集。", genres="科幻",
            poster_path=series_poster,
            date_added=base_time, has_identity=True, is_hidden=False,
        )
        season_path = s1_path + "/Season 1"
        season = item(
            guid=guid_for(season_path), name="第 1 季",
            sort_name="第 1 季", item_type="season", library_id=2,
            file_path=season_path, series_id=s1.id, season_number=1,
            date_added=base_time, has_identity=True, is_hidden=False,
        )
        ep1_path = season_path + "/S01E01.mkv"
        ep1 = item(
            guid=guid_for(ep1_path), name="S01E01 - 起始",
            sort_name="S01E01 - 起始", item_type="episode", library_id=2,
            file_path=ep1_path, series_id=s1.id, parent_id=season.id,
            season_number=1, episode_number=1,
            duration_ticks=2700 * 10_000_000, width=1920, height=1080,
            container="mkv", date_added=base_time,
            has_identity=True, is_hidden=False,
        )
        ep2_path = season_path + "/S01E02.mkv"
        ep2 = item(
            guid=guid_for(ep2_path), name="S01E02 - 推进",
            sort_name="S01E02 - 推进", item_type="episode", library_id=2,
            file_path=ep2_path, series_id=s1.id, parent_id=season.id,
            season_number=1, episode_number=2,
            duration_ticks=2700 * 10_000_000, width=1920, height=1080,
            container="mkv", date_added=base_time,
            has_identity=True, is_hidden=False,
        )

        # ---------- 媒体流（M1） ----------
        def stream(item_id, **kw):
            row = em.MediaStream(item_id=item_id)
            for k, v in kw.items():
                if hasattr(row, k):
                    setattr(row, k, v)
            db.add(row)

        stream(m1.id, stream_index=0, stream_type="Video", codec="h264",
               width=1920, height=1080, is_default=True)
        stream(m1.id, stream_index=1, stream_type="Audio", codec="aac",
               language="chi", channels=2, is_default=True)
        stream(m1.id, stream_index=2, stream_type="Subtitle", codec="subrip",
               language="chi", is_default=False)

        # ---------- 片段（M1 片头） ----------
        seg = em.MediaSegment(item_id=m1.id, segment_type="intro",
                              start_ticks=0, end_ticks=900_000_000,
                              source="manual", is_suppressed=False)
        db.add(seg)

        # ---------- 演员 ----------
        db.add(em.EmbyPerson(item_id=s1.id, name="演员甲", role="主角",
                             image=person_url, sort_order=0,
                             person_tmdb_id="5001"))
        db.add(em.EmbyPerson(item_id=m1.id, name="演员乙", role="主角",
                             image=None, sort_order=0))

        # ---------- 用户数据 ----------
        db.add(em.UserMediaData(
            user_id=1, item_id=ep1.id,
            playback_position_ticks=600 * 10_000_000,
            play_count=1, played=False, is_favorite=False,
            hide_from_resume=False,
            last_played_at=datetime(2024, 6, 1, 20, 0, 0),
            updated_at=datetime(2024, 6, 1, 20, 0, 0),
        ))
        db.add(em.UserMediaData(
            user_id=1, item_id=m1.id, playback_position_ticks=0,
            play_count=0, played=False, is_favorite=True,
            hide_from_resume=False,
            updated_at=datetime(2024, 6, 2, 20, 0, 0),
        ))

        db.commit()
        print("SEED_OK")
        print("M1_GUID", m1.guid)
        print("M3_GUID", m3.guid)
        print("S1_GUID", s1.guid)
        print("EP1_GUID", ep1.guid)
    finally:
        db.close()


if __name__ == "__main__":
    main()
