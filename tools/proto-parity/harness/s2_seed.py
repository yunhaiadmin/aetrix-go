"""S2 对拍夹具种子：在 proto_seed 的用户/令牌之上补媒体库数据。

在 proto_seed.py 之后运行（同一夹具库）。阶段由 env 控制：
- S2_FACETS=ready：写 item_facets_backfill_max_id 水位 = MAX(id)
  （facets 就绪路径）；off（缺省）：水位 0（文本列回退路径，
  runner 另在夹具库挂 INSERT 触发器钉死 ensure_ready 的整表
  排干式回填，保阶段内不翻转）。
- S2_SEGMENTS_OFF=1：写 media_segments_enabled=false 配置行。

判别性数据（对拍要能分出实现差异）：
- 条目 108 软删且带独有流派/厂牌/标签/分级/年份——验列直查
  路径（_menu_names 回退、_filters_payload 回退）与关联表路径
  对软删行的口径；
- 单集 205 软删且落在剧集组预期集号内——验 compute_missing
  本地集列查询的软删口径；
- 3000 行填充电影（id 1000-3999，文本列全空、date_added 为
  NULL）：把 MAX(id) 顶高，配水位 0 时 ensure_ready 在预算内
  追不上（回退路径稳定），且不污染任何期望输出。
TMDB 磁盘缓存用 cedar 自身 tmdb_cache.save_details 写（格式
保真），目录由 EMBY_TMDB_CACHE_DIR 指向夹具目录，两边同读。
"""
import os
import sys
from datetime import datetime

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from backend.database import Base, engine, SessionLocal
import backend.models as bm
from backend.emby_server import models as em
from backend.emby_server import tmdb_cache
from backend.emby_server import facets  # noqa: F401  注册 Session flush 事件：种子写条目时同步关联表（与生产扫描器同口径）


def item(id, guid, library_id, item_type, name, **kw):
    return em.MediaItem(id=id, guid=guid, library_id=library_id,
                        item_type=item_type, name=name, **kw)


def main():
    Base.metadata.create_all(bind=engine)
    facets_ready = os.environ.get("S2_FACETS", "off") == "ready"
    segments_off = os.environ.get("S2_SEGMENTS_OFF", "") == "1"
    db = SessionLocal()
    try:
        # 幂等：清掉本种子自有行再写（用户/令牌归 proto_seed 管）。
        for model in (em.MediaSegment, em.UserMediaData, em.EmbyPerson,
                      em.ItemFacet, em.MediaItem, em.Library):
            db.query(model).delete()
        db.query(bm.SystemConfig).filter(bm.SystemConfig.key.in_([
            "item_facets_backfill_max_id", "tmdb_episode_group_3001",
            "library_scope_user_overrides", "media_segments_enabled",
        ])).delete()
        db.flush()
        if os.environ.get("S2_CLEAN_ONLY") == "1":
            # 只清理（runner 在 proto_seed 之前先跑一遍：proto_seed
            # 删用户会撞本种子的 UMD 外键，重跑时先清 S2 表）。
            db.commit()
            print("s2 seed clean-only ok")
            return

        db.add_all([
            em.Library(id=1, guid="s2lib1", name="电影库",
                       collection_type="movies", merge_same=True,
                       enable_merge=False, is_enabled=True),
            em.Library(id=2, guid="s2lib2", name="剧集库",
                       collection_type="tvshows", merge_same=True,
                       enable_merge=True, is_enabled=True),
            em.Library(id=3, guid="s2lib3", name="电影二库",
                       collection_type="movies", merge_same=True,
                       enable_merge=True, is_enabled=True),
            em.Library(id=4, guid="s2lib4", name="禁用库",
                       collection_type="movies", merge_same=True,
                       enable_merge=False, is_enabled=False),
        ])
        db.flush()

        D = datetime
        movies = [
            item(101, "s2-101", 1, "movie", "相似源片", genres="动作,科幻",
                 tmdb_id="1001", community_rating=8.0, production_year=2020,
                 official_rating="PG-13", tags="热门", studios="甲厂",
                 duration_ticks=10000, primary_image_url="http://img/m1.jpg",
                 date_added=D(2026, 1, 10)),
            item(102, "s2-102", 1, "movie", "动作二", genres="动作",
                 tmdb_id="1002", community_rating=9.0, production_year=2021,
                 studios="乙厂", date_added=D(2026, 1, 11)),
            item(103, "s2-103", 1, "movie", "动作剧情三", genres="动作,剧情",
                 tmdb_id="1003", community_rating=7.0, production_year=2019,
                 official_rating="R", date_added=D(2026, 1, 12)),
            item(104, "s2-104", 1, "movie", "科幻四", genres="科幻",
                 tmdb_id="1004", community_rating=9.0, production_year=2022,
                 date_added=D(2026, 1, 13)),
            item(105, "s2-105", 1, "movie", "无流派五", genres="",
                 tmdb_id="1005", community_rating=6.0,
                 date_added=D(2026, 1, 14)),
            item(106, "s2-106", 1, "movie", "隐藏六", genres="动作",
                 tmdb_id="1006", is_hidden=True),
            item(107, "s2-107", 1, "movie", "副本七", genres="动作",
                 tmdb_id="1007", merged_into_id=102),
            item(108, "s2-108", 1, "movie", "已删八", genres="动作,已删流派",
                 tmdb_id="1008", studios="已删厂", tags="已删签",
                 official_rating="NC-17", production_year=1977,
                 deleted_at=D(2026, 2, 1)),
            item(109, "s2-109", 1, "movie", "同片九", genres="动作",
                 tmdb_id="1002", community_rating=9.5,
                 primary_image_url="http://img/m9.jpg",
                 date_added=D(2026, 1, 15)),
            item(116, "s2-116", 1, "movie", "未绑定片", genres="动作",
                 community_rating=5.0, date_added=D(2026, 1, 16)),
            # 版本组：110 主、111/112 物理合并链、113 同库未合并、
            # 115 跨库合并（L1 enable_merge 关 → 不展示）。
            item(110, "s2-110", 1, "movie", "版本片", genres="动作",
                 tmdb_id="2001", community_rating=8.5,
                 file_path="/media/Movie - 2160p.mkv", height=2160,
                 width=3840, size=8000000000, container="mkv",
                 video_codec="hevc", audio_codec="aac",
                 bitrate=30000000, video_resolution="2160p",
                 media_source="BluRay", date_added=D(2026, 1, 17)),
            item(111, "s2-111", 1, "movie", "版本片", genres="动作",
                 tmdb_id="2001", merged_into_id=110,
                 file_path="/media/movie.1080p.mkv", height=1080,
                 width=1920, size=3000000000, container="mkv",
                 video_codec="h264", audio_codec="aac",
                 bitrate=10000000, video_resolution="1080p",
                 media_source="WEB-DL"),
            item(112, "s2-112", 1, "movie", "版本片", genres="动作",
                 tmdb_id="2001", merged_into_id=111,
                 file_path="/media/movie.720p.mkv", height=720,
                 width=1280, size=1500000000, container="mkv",
                 video_codec="h264", audio_codec="aac",
                 bitrate=5000000, video_resolution="720p",
                 media_source="WEB-DL"),
            item(113, "s2-113", 1, "movie", "版本片", genres="动作",
                 tmdb_id="2001", community_rating=8.5,
                 file_path="/media/movie.alt.mkv", height=1080,
                 width=1920, size=1200000000, container="mkv",
                 video_codec="h264", audio_codec="aac", bitrate=None,
                 duration_ticks=48000000000, video_resolution="1080p",
                 media_source="HDTV", date_added=D(2026, 1, 18)),
            item(115, "s2-115", 3, "movie", "版本片", genres="动作",
                 tmdb_id="2001", merged_into_id=110,
                 file_path="/media/movie.540p.mkv", height=540,
                 size=900000000, container="mkv", video_codec="h264",
                 audio_codec="aac", bitrate=3000000,
                 video_resolution="540p", media_source="WEB-DL"),
        ]
        series = [
            item(201, "s2-201", 2, "series", "剧一", genres="剧情",
                 tmdb_id="3001", date_added=D(2026, 2, 1)),
            item(202, "s2-202", 2, "season", "第 1 季", series_id=201,
                 season_number=1),
            item(203, "s2-203", 2, "episode", "E1", series_id=201,
                 parent_id=202, season_number=1, episode_number=1),
            item(204, "s2-204", 2, "episode", "E2", series_id=201,
                 parent_id=202, season_number=1, episode_number=2),
            item(205, "s2-205", 2, "episode", "E3", series_id=201,
                 parent_id=202, season_number=1, episode_number=3,
                 deleted_at=D(2026, 2, 2)),
            item(206, "s2-206", 2, "episode", "SP1", series_id=201,
                 parent_id=202, season_number=0, episode_number=1),
            item(207, "s2-207", 2, "episode", "E0", series_id=201,
                 parent_id=202, season_number=1, episode_number=0),
            item(208, "s2-208", 2, "episode", "E9", series_id=201,
                 parent_id=202, season_number=None, episode_number=9),
            item(210, "s2-210", 2, "series", "剧二", genres="剧情",
                 tmdb_id="3002", date_added=D(2026, 2, 2)),
            item(211, "s2-211", 2, "episode", "E1", series_id=210,
                 season_number=1, episode_number=1),
            item(212, "s2-212", 2, "series", "剧三", genres="剧情",
                 date_added=D(2026, 2, 3)),
        ]
        fillers = [
            item(1000 + i, f"s2-f{i}", 1, "movie", f"填充{i}",
                 genres="", date_added=None)
            for i in range(3000)
        ]
        db.add_all(movies + series + fillers)
        db.flush()

        db.add_all([
            em.EmbyPerson(id=1, item_id=101, name="演员甲",
                          image="http://img/a.jpg"),
            em.EmbyPerson(id=2, item_id=102, name="演员甲", image=None),
            em.EmbyPerson(id=3, item_id=101, name="演员乙", image=None),
            em.EmbyPerson(id=4, item_id=103, name="Actor Bob",
                          image="http://img/b.jpg"),
        ])
        db.add_all([
            em.MediaSegment(id=1, item_id=101, segment_type="intro",
                            start_ticks=100, end_ticks=200, source="manual",
                            source_detail="手动标记"),
            em.MediaSegment(id=2, item_id=101, segment_type="intro",
                            start_ticks=50, end_ticks=150, source="chapter",
                            source_detail="章节"),
            em.MediaSegment(id=3, item_id=101, segment_type="outro",
                            start_ticks=9000, end_ticks=None, source="fixed",
                            source_detail="固定规则"),
            em.MediaSegment(id=4, item_id=101, segment_type="recap",
                            start_ticks=300, end_ticks=400,
                            source="fingerprint", is_suppressed=True),
            em.MediaSegment(id=5, item_id=101, segment_type="preview",
                            start_ticks=500, end_ticks=None, source="chapter"),
        ])
        db.add_all([
            em.UserMediaData(user_id=2, item_id=102, play_count=5),
            em.UserMediaData(user_id=2, item_id=103, play_count=3),
            em.UserMediaData(user_id=2, item_id=201, play_count=2),
            em.UserMediaData(user_id=3, item_id=104, play_count=7),
        ])
        if facets_ready:
            # 关联表独有值（任何条目文本列都没有）：就绪路径的
            # Genres 应多出它、回退路径不应有。
            db.add(em.ItemFacet(item_id=101, kind="genre", value="冷门"))
        db.flush()

        max_id = db.query(em.MediaItem.id).order_by(
            em.MediaItem.id.desc()).first()[0]
        db.add_all([
            bm.SystemConfig(key="item_facets_backfill_max_id",
                            value=str(max_id) if facets_ready else "0"),
            bm.SystemConfig(key="tmdb_episode_group_3001", value="g1"),
            bm.SystemConfig(
                key="library_scope_user_overrides",
                value='{"3": {"enabled": true, "libraries": [1]}}'),
        ])
        if segments_off:
            db.add(bm.SystemConfig(key="media_segments_enabled",
                                   value="false"))
        db.commit()
        print(f"s2 seed ok facets_ready={facets_ready} "
              f"segments_off={segments_off} max_id={max_id}")
    finally:
        db.close()

    # TMDB 磁盘缓存（cedar 自身 save_details，格式保真）。
    tmdb_cache.save_details("tv", "3002", {
        "id": 3002, "name": "剧二",
        "seasons": [
            {"season_number": 1, "episode_count": 3},
            {"season_number": 0, "episode_count": 2},
        ],
    }, "zh-CN")
    tmdb_cache.save_details("episode_groups", "3001", [
        {"id": "g1", "name": "DVD顺序", "type": "DVD", "episode_count": 3},
    ], "en-US")
    tmdb_cache.save_details("episode_group", "g1", {
        "id": "g1", "name": "DVD顺序",
        "groups": [{
            "id": "s1", "name": "Season 1",
            "episodes": [
                {"season_number": 1, "episode_number": 1, "order": 0},
                {"season_number": 1, "episode_number": 2, "order": 1},
                {"season_number": 1, "episode_number": 3, "order": 2},
            ],
        }],
    }, "en-US")
    print("s2 tmdb cache ok")


if __name__ == "__main__":
    main()
