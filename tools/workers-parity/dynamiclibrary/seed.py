"""dynamiclibrary 对拍种子（第 4 步 S3-D1）。

Env: DATABASE_URL（当侧夹具库）, CEDAR_REF。

场景：
  lib1（kind=local）里 7 条电影/剧集（见下），动态库 lib2 规则
  「movie + rating>=8 + 按评分排序」→ 成员恰 [101, 102]：
    103 评分不够、104 已合并、105 无身份（身份门）、
    106 是剧集、107 被隐藏。
  动态库 lib3 规则用 TMDB 趋势榜：夹具未配 TMDB 密钥 →
  规则校验失败「榜单源暂不可用：未配置 TMDB API Key」，
  status=failed 且 next_refresh_at 保持 claim 租约值。
两动态库 next_refresh_at 都设为过去时刻，可被 claim。
"""
import hashlib
import json
import os
import sys
from datetime import datetime

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from backend.database import Base, engine, SessionLocal  # noqa: E402
import backend.models as bm  # noqa: F401,E402
from backend.emby_server import models as em  # noqa: E402

PAST = datetime(2020, 1, 1, 0, 0, 0)


def guid(n):
    return hashlib.md5(("fixture:dl:%s" % n).encode()).hexdigest()


def item(id_, type_, name, **kw):
    return em.MediaItem(id=id_, guid=guid(str(id_)), library_id=1,
                        item_type=type_, name=name, **kw)


Base.metadata.create_all(engine)
db = SessionLocal()
db.add_all([
    em.Library(id=1, guid=guid("lib1"), name="本地库", is_enabled=True, kind="local"),
    em.Library(id=2, guid=guid("lib2"), name="高分电影", is_enabled=True, kind="dynamic",
               dynamic_rule=json.dumps({
                   "content_types": ["movie"], "source_library_ids": [1],
                   "filters": {"rating_min": 8.0}, "sort": "rating",
                   "limit": 10, "refresh": {"mode": "daily", "time": "04:30"},
               }, ensure_ascii=False),
               next_refresh_at=PAST),
    em.Library(id=3, guid=guid("lib3"), name="趋势榜", is_enabled=True, kind="dynamic",
               dynamic_rule=json.dumps({
                   "chart": {"source": "tmdb_trending", "media_kind": "all",
                             "window": "week", "pages": 1},
                   "sort": "chart",
                   "refresh": {"mode": "daily", "time": "04:30"},
               }, ensure_ascii=False),
               next_refresh_at=PAST),
    item(101, "movie", "高分一", tmdb_id="11", community_rating=9.0,
         production_year=2020, has_identity=True, enrich_status="done"),
    item(102, "movie", "高分二", tmdb_id="22", community_rating=8.5,
         production_year=2021, has_identity=True, enrich_status="done"),
    item(103, "movie", "低分", tmdb_id="33", community_rating=7.0,
         production_year=2022, has_identity=True, enrich_status="done"),
    item(104, "movie", "已合并高分", tmdb_id="44", community_rating=9.5,
         has_identity=True, merged_into_id=101, enrich_status="done"),
    # 无身份：无 tmdb/imdb/external_ids（has_identity 经 ORM 钩子
    # 按绑定判据物化，给 tmdb 就会被重算为 True，故此处全空）。
    item(105, "movie", "无身份高分", community_rating=9.9,
         has_identity=False, enrich_status="done"),
    item(106, "series", "剧集", tmdb_id="66", community_rating=9.9,
         has_identity=True, enrich_status="done"),
    item(107, "movie", "隐藏高分", tmdb_id="77", community_rating=9.9,
         has_identity=True, is_hidden=True, enrich_status="done"),
])
db.commit()
db.close()
print("seeded")
