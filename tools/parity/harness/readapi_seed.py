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
        # 演员丙：源图只落了 WebP 兄弟文件（localize 开 WebP 时的形态），
        # landed 命中走 webp sibling 分支——生产人物图 404 差异的覆盖形态。
        person2_url = "https://img.example.test/people/p2.png"
        p2_local = landed_path_for(person2_url)
        p2_webp = os.path.splitext(p2_local)[0] + ".webp"
        os.makedirs(os.path.dirname(p2_webp), exist_ok=True)
        try:
            Image.new("RGB", (300, 300), (40, 90, 200)).save(p2_webp, "WEBP", quality=85)
        except Exception:
            make_image(p2_webp, (300, 300), (40, 90, 200))
        # 动态库封面文件（cover_path 相对路径，与生产同形）
        dyn_cover = os.path.join(IMG_DIR, "library-covers", "fixture-dyn-cover.webp")
        os.makedirs(os.path.dirname(dyn_cover), exist_ok=True)
        try:
            Image.new("RGB", (600, 900), (120, 40, 140)).save(dyn_cover, "WEBP", quality=88)
        except Exception:
            make_image(dyn_cover, (600, 900), (120, 40, 140))
        dyn_borrow_poster = os.path.join(IMG_DIR, "posters", "dyn-borrow.jpg")
        make_image(dyn_borrow_poster, (600, 900), (70, 160, 190))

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
        lib_dyn_cover = em.Library(
            id=3, guid="paritylibdyncover0000000000003",
            name="动态·有封面", is_enabled=True, is_virtual=False,
            kind="dynamic", sort_order=0, item_count=2,
            cover_path="library-covers/fixture-dyn-cover.webp",
            cover_template="poster",
            created_at=datetime(2023, 1, 3, 0, 0, 0))
        lib_dyn_derive = em.Library(
            id=4, guid="paritylibdynderive000000000004",
            name="动态·派生", is_enabled=True, is_virtual=False,
            kind="dynamic", sort_order=0, item_count=3,
            created_at=datetime(2023, 1, 4, 0, 0, 0))
        lib_dyn_empty = em.Library(
            id=5, guid="paritylibdynempty0000000000005",
            name="动态·空", is_enabled=True, is_virtual=False,
            kind="dynamic", sort_order=0, item_count=0,
            created_at=datetime(2023, 1, 5, 0, 0, 0))
        lib_virtual = em.Library(
            id=6, guid="paritylibvirtual00000000000006",
            name="虚拟·平台", is_enabled=True, is_virtual=True,
            platform="TestFlix", kind="virtual", sort_order=0,
            created_at=datetime(2023, 1, 6, 0, 0, 0))
        db.add_all([lib_movie, lib_tv, lib_dyn_cover, lib_dyn_derive,
                    lib_dyn_empty, lib_virtual])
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
            platforms="TestFlix",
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
            width=1280, height=720, container="mkv", platforms="OtherFlix",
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
            overview="一部用于对拍的剧集。", genres="科幻", platforms="TestFlix",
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

        # 流字段给全（ffprobe 探测字段整套）：第 2 步生产抽查抓到 Go
        # streamDTO 漏发 VideoRange/Profile/PixelFormat/BitRate/
        # ChannelLayout/DisplayTitle/SampleFormat/SampleRate 等字段，
        # 根因是旧种子流没给这些列、夹具对拍照不出来——本节补齐。
        stream(m1.id, stream_index=0, stream_type="Video", codec="h264",
               width=1920, height=1080, is_default=True,
               display_title="1080p H264", bit_rate=7_000_000,
               frame_rate="30000/1001", video_range="SDR", profile="High",
               level="51", pixel_format="yuv420p", aspect_ratio="16:9",
               bit_depth=8)
        stream(m1.id, stream_index=1, stream_type="Audio", codec="aac",
               language="chi", channels=6, is_default=True,
               display_title="中文 5.1", bit_rate=640_000,
               sample_rate=48000, channel_layout="5.1",
               sample_format="fltp")
        stream(m1.id, stream_index=2, stream_type="Subtitle", codec="subrip",
               language="chi", is_default=False)
        # 非文本字幕轨（PGS）：IsTextSubtitleStream/SupportsExternalStream
        # 应为 false、DeliveryMethod=External、无 DeliveryUrl。
        stream(m1.id, stream_index=3, stream_type="Subtitle",
               codec="hdmv_pgs_subtitle", language="chi", is_default=False)
        # display_title 与 language 皆空串的音频轨：Python 的
        # display_title or language 给出 ""、且 _strip_nulls 只去
        # None → DisplayTitle 发空串；Go 旧实现吞键（生产抽查抓到，
        # 见规格 §19.5）。本行即该形态的回归覆盖。
        stream(m1.id, stream_index=4, stream_type="Audio", codec="ac3",
               language="", display_title="", channels=2,
               is_default=False)
        # EP1 流（HDR 整套字段，详情深比对覆盖）
        stream(ep1.id, stream_index=0, stream_type="Video", codec="hevc",
               is_default=True, display_title="1080p HEVC HDR10",
               bit_rate=15_000_000, frame_rate="24000/1001",
               video_range="HDR10", profile="Main 10", level="51",
               pixel_format="yuv420p10le", aspect_ratio="16:9",
               bit_depth=10)
        stream(ep1.id, stream_index=1, stream_type="Audio", codec="eac3",
               language="chi", channels=6, is_default=True,
               bit_rate=768_000, sample_rate=48000, channel_layout="5.1",
               sample_format="fltp")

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
        db.add(em.EmbyPerson(item_id=m1.id, name="演员丙", role="配角",
                             image=person2_url, sort_order=1))

        # ---------- 动态库成员（lib 4 派生封面） ----------
        # 成员本体是 lib 1 里的普通条目（与生产同形：动态库只存引用）。
        dn1_path = "/mnt/media/movies/dyn-no-poster.mkv"
        dn1 = item(
            guid=guid_for(dn1_path), name="动态成员·无海报",
            sort_name="动态成员·无海报", item_type="movie", library_id=1,
            file_path=dn1_path, tmdb_id="9001", production_year=2024,
            date_added=base_time, has_identity=True, is_hidden=False,
        )
        dn2_path = "/mnt/media/movies/dyn-borrow.mkv"
        dn2 = item(
            guid=guid_for(dn2_path), name="动态成员·借图",
            sort_name="动态成员·借图", item_type="movie", library_id=1,
            file_path=dn2_path, tmdb_id="9002", production_year=2024,
            poster_path=dyn_borrow_poster, platforms="TestFlix",
            primary_image_url="https://img.example.test/posters/dyn-borrow.jpg",
            date_added=base_time, has_identity=True, is_hidden=False,
        )
        dn3_path = "/mnt/media/movies/dyn-remote.mkv"
        dn3 = item(
            guid=guid_for(dn3_path), name="动态成员·远程海报",
            sort_name="动态成员·远程海报", item_type="movie", library_id=1,
            file_path=dn3_path, tmdb_id="9003", production_year=2024,
            primary_image_url="https://img.example.test/posters/dyn-remote.jpg",
            date_added=base_time, has_identity=True, is_hidden=False,
        )

        def dyn_member(lib_id, item_id, rank, generation):
            db.add(em.DynamicLibraryItem(library_id=lib_id,
                                         item_id=item_id, rank=rank,
                                         generation=generation))

        # lib 3（有封面文件）：成员只影响列表口径，给当前代两行
        dyn_member(3, dn2.id, 0, 1)
        dyn_member(3, dn3.id, 1, 1)
        # lib 4（派生）：gen 1 是旧代（应被忽略）；gen 2 当前代：
        # rank0 无海报、rank1 本地海报（借图目标、poster_key=file:）、
        # rank2 远程海报。
        dyn_member(4, m2.id, 0, 1)
        dyn_member(4, dn1.id, 0, 2)
        dyn_member(4, dn2.id, 1, 2)
        dyn_member(4, dn3.id, 2, 2)
        db.flush()

        # ---------- 分类关联表（facets）+ 回填水位 ----------
        # 水位 = 最大条目 id → facets 就绪，筛选/虚拟库走关联表口径。
        # genre/studio 行与现行夹具库一致（保住 Genres 筛选用例的命中
        # 路径）；platform 行 + 上面的虚拟库构成「facets 就绪 + 平台
        # 非空 + 虚拟库有成员」场景，钉住虚拟库成员/计数/派生封面：
        # facetCondition 的 EXISTS 子查询若把未限定的 id 绑到
        # emby_item_facets.id，成员会恒空（Views 里 ChildCount=0、
        # 封面退化为 SVG 占位），与 Python 对拍即现形。
        def facet(item_id, kind, value):
            db.add(em.ItemFacet(item_id=item_id, kind=kind, value=value))

        facet(m1.id, "genre", "剧情")
        facet(m1.id, "genre", "犯罪")
        facet(m1.id, "studio", "Castle Rock Entertainment")
        facet(s1.id, "genre", "科幻")
        facet(m1.id, "platform", "TestFlix")
        facet(s1.id, "platform", "TestFlix")
        facet(dn2.id, "platform", "TestFlix")
        facet(m2.id, "platform", "OtherFlix")
        max_item_id = max(m1.id, m2.id, m3.id, s1.id, season.id,
                          ep1.id, ep2.id, dn1.id, dn2.id, dn3.id)
        db.add(bm.SystemConfig(key="item_facets_backfill_max_id",
                               value=str(max_item_id)))
        db.flush()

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
        print("DN2_GUID", dn2.guid)
        print("M1_GUID", m1.guid)
        print("M3_GUID", m3.guid)
        print("S1_GUID", s1.guid)
        print("EP1_GUID", ep1.guid)
    finally:
        db.close()


if __name__ == "__main__":
    main()
