"""mergeversions 对拍种子（第 4 步 S3-B1）。

Env: DATABASE_URL（当侧夹具库）, CEDAR_REF。

场景（全在 lib1，id/guid 确定性）：
  严格电影组 101/102（同 tmdb=100）→ 102 并入 101。
  宽松剧组 201/202/203（同名「测试剧」、202 与 201 无 tmdb、
  203 有 tmdb=555）→ 主记录取已绑定的 203，201/202 并入。
  宽松修复 204「孤剧」（无 tmdb、无年份）+ 孪生 205（tmdb=777、
  无年份）：同名组被 require_year 守卫否决（年份不齐），修复
  通道严格孪生命中 → 204 补 tmdb=777 + enrich pending + 打戳。
  按季折叠 301「折叠剧」（tmdb=900）+ 302「折叠剧第二季」
  （无 tmdb）+ 302 名下 S2E1/S2E2 → 302 并入 301、新建
  「第 2 季」季行、两集改挂。
  单集版本 401「单集剧」（tmdb=901）+ S1E1 两份 411（1080p）/
  412（720p）→ 412 并入 411。
"""
import hashlib
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from backend.database import Base, engine, SessionLocal  # noqa: E402
import backend.models as bm  # noqa: F401,E402
from backend.emby_server import models as em  # noqa: E402


def guid(n):
    return hashlib.md5(("fixture:mv:%s" % n).encode()).hexdigest()


def item(id_, type_, name, **kw):
    return em.MediaItem(id=id_, guid=guid(str(id_)), library_id=1,
                        item_type=type_, name=name, **kw)


Base.metadata.create_all(engine)
db = SessionLocal()
db.add(em.Library(id=1, guid=guid("lib1"), name="库一", is_enabled=True))
db.add_all([
    item(101, "movie", "同片电影", tmdb_id="100", poster_path="/p.jpg",
         overview="简介", file_path="/media/a.mkv", enrich_status="done"),
    item(102, "movie", "同片电影", tmdb_id="100", enrich_status="pending"),
    item(201, "series", "测试剧", production_year=2020, enrich_status="pending"),
    item(202, "series", "测试剧", production_year=2020, enrich_status="pending"),
    item(203, "series", "测试剧", tmdb_id="555", production_year=2020,
         enrich_status="done"),
    item(204, "series", "孤剧", enrich_status="pending"),
    item(205, "series", "孤剧", tmdb_id="777", enrich_status="done"),
    item(301, "series", "折叠剧", tmdb_id="900", production_year=2022,
         enrich_status="done"),
    item(302, "series", "折叠剧第二季", production_year=2022,
         enrich_status="pending"),
    item(310, "episode", "折叠剧 S1E1", series_id=301, season_number=1,
         episode_number=1, enrich_status="done"),
    item(311, "episode", "折叠剧 S2E1", series_id=302, season_number=2,
         episode_number=1, enrich_status="done"),
    item(312, "episode", "折叠剧 S2E2", series_id=302, season_number=2,
         episode_number=2, enrich_status="done"),
    item(401, "series", "单集剧", tmdb_id="901", enrich_status="done"),
    item(411, "episode", "单集剧 S1E1", series_id=401, season_number=1,
         episode_number=1, file_path="/media/e.1080p.mkv", size=100,
         enrich_status="done"),
    item(412, "episode", "单集剧 S1E1", series_id=401, season_number=1,
         episode_number=1, file_path="/media/e.720p.mkv", size=50,
         enrich_status="pending"),
])
db.commit()
db.close()
print("seeded")
