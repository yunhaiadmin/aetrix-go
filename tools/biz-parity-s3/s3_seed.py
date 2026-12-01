"""S3 对拍种子：按 DATABASE_URL 建全量表（cedar ORM
create_all）并写入确定性夹具行（双库同构）。

用法：DATABASE_URL=<redacted>
      SECRET_KEY=biz-parity-secret python s3_seed.py

夹具要点：
- 用户：1 admin1(super) / 2 alice（套餐1，月限 5）/ 3 bob
  （套餐2，月限 2）/ 4 carol(operator) / 5 vera(viewer) /
  6 lonely（无订阅）/ 7 parent（套餐1）/ 8 subkid（parent 子
  账号）/ 9 dave（无订阅，日限场景用）。
- 时间戳一律 2026-01（不落在运行当月，额度计数不受种子污染）。
- 外部服务全指向 py harness 的假服务（127.0.0.1:18111）。
"""
import os
import sys
from datetime import datetime, timedelta

sys.path.insert(0, os.environ.get("CEDAR_REF", os.path.expanduser("~/workspace/tmp/cedar-ref")))

from sqlalchemy import create_engine, text  # noqa: E402

from backend.database import Base  # noqa: E402
import backend.models  # noqa: E402,F401
import backend.emby_server.models  # noqa: E402,F401
from backend.security import hash_password  # noqa: E402

T0 = datetime(2026, 1, 1, 10, 0, 0)
T1 = datetime(2026, 1, 2, 10, 0, 0)
END = datetime(2027, 6, 1, 10, 0, 0)
FAKE = "http://127.0.0.1:18111"

engine = create_engine(os.environ["DATABASE_URL"])
Base.metadata.drop_all(engine)
Base.metadata.create_all(engine)

md = Base.metadata.tables


def ins(table, **kw):
    with engine.begin() as conn:
        conn.execute(md[table].insert().values(**kw))


def cfg(key, value):
    ins("system_configs", key=key, value=value, description="fixture",
        updated_at=T0)


# ---- 假服务请求日志（非 ORM 表，裸 DDL） ----
with engine.begin() as conn:
    conn.execute(text("DROP TABLE IF EXISTS fake_http_log"))
    conn.execute(text(
        "CREATE TABLE fake_http_log ("
        " id SERIAL PRIMARY KEY, kind TEXT, method TEXT, path TEXT,"
        " headers TEXT, payload TEXT)"))

# ---- 基础配置 ----
cfg("site_url", "http://fixture.local")
cfg("tmdb_api_keys", "fake-tmdb-key")
cfg("tmdb_api_base", FAKE + "/fake-tmdb")
cfg("tmdb_image_base", "http://img.fixture")

# ---- 服 / 套餐 ----
ins("server_realms", id=1, name="默认服", slug="main", url="",
    description="", allow_download=None, is_active=True, sort_order=0,
    created_at=T0, updated_at=T0)
ins("subscription_plans", id=1, name="Global 国际版", description="",
    price=120, duration_days=30, features={}, realm_id=1, is_active=True,
    is_popular=False, sort_order=0,
    entitlements={"sub_account_limit": 2, "media_seek_monthly_limit": 5},
    created_at=T0, updated_at=T0)
ins("subscription_plans", id=2, name="Global 家庭版", description="",
    price=360, duration_days=30, features={}, realm_id=1, is_active=True,
    is_popular=False, sort_order=1,
    entitlements={"sub_account_limit": 2, "media_seek_monthly_limit": 2},
    created_at=T0, updated_at=T0)

# ---- 用户 ----
def user(uid, name, pw, staff=False, role=None, tg=None, parent=None):
    ins("web_users", id=uid, username=name,
        password_hash=hash_password(pw), email=f"{name}@example.com",
        telegram_id=tg, is_staff=staff, is_active=True,
        admin_role=role, token_version=0, public_id=f"pub{name}0{uid}",
        register_channel="open", parent_user_id=parent,
        created_at=T0, updated_at=T0)


user(1, "admin1", "admin-pass-1", staff=True, role="super")
user(2, "alice", "alice-pass-1", tg=3003)
user(3, "bob", "bob-pass-123")
user(4, "carol", "carol-pass-1", staff=True, role="operator")
user(5, "vera", "vera-pass-12", staff=True, role="viewer")
user(6, "lonely", "lonely-pass1")
user(7, "parent", "parent-pass1")
user(8, "subkid", "subkid-pass1", parent=7)
user(9, "dave", "dave-pass-12")

for uid, plan in ((2, 1), (3, 2), (7, 1)):
    ins("user_subscriptions", id=100 + uid, user_id=uid, plan_id=plan,
        realm_id=1, start_date=T0, end_date=END, status="active",
        auto_renew=False, created_at=T0, updated_at=T0)

# ---- 媒体库与条目 ----
ins("emby_libraries", id=1, guid="libmovie1", name="电影库",
    realm_id=1, created_at=T0, updated_at=T0)
ins("emby_libraries", id=2, guid="libseries2", name="剧集库",
    realm_id=1, created_at=T0, updated_at=T0)
ins("emby_items", id=101, guid="itemmovie101", library_id=1,
    name="库内电影", item_type="movie", tmdb_id="111",
    production_year=2020, primary_image_url="http://img.fixture/p101.jpg",
    file_path="mount://1/movie.mkv", date_added=T1)
ins("emby_items", id=102, guid="itemseries102", library_id=2,
    name="库内剧集", item_type="series", tmdb_id="222",
    production_year=2023, primary_image_url="http://img.fixture/p102.jpg",
    file_path=None, date_added=T1)
ins("emby_items", id=103, guid="itemseries103", library_id=2,
    name="缺集剧", item_type="series", tmdb_id="333",
    production_year=2024, primary_image_url="http://img.fixture/p103.jpg",
    file_path=None, date_added=T1)

# ---- 缺集台账（103 正缺 S1E3/E4） ----
ins("emby_missing_episode_records", id=1, series_item_id=103,
    tmdb_id="333", series_name="缺集剧", library_id=2,
    missing_detail='{"1": [3, 4]}', missing_count=2, status="open",
    first_detected_at=T0, last_checked_at=T1,
    created_at=T0, updated_at=T0)

# ---- 求片存量 ----
def req(rid, uid, name, status="pending", tmdb=None, rtype="movie",
        year="2021", votes=0, kind="seek", detail=None, season=None,
        emby=None, created=None):
    if created is None:
        # 种子行错开时间戳：同时间戳下 ORDER BY created_at 的并列
        # 顺序在两套库间不稳定（堆物理序受各自更新史影响）。
        created = T1 + timedelta(minutes=rid)
    ins("movie_requests", id=rid, user_id=uid, movie_name=name,
        year=year, type=rtype, tmdb_id=tmdb, season=season, note=None,
        status=status, admin_note=None, emby_item_id=emby, realm_id=1,
        vote_count=votes, title_only=tmdb is None,
        request_kind=kind, request_detail=detail,
        created_at=created, updated_at=created)


req(1, 2, "已有求片", tmdb="999", votes=1)
req(2, 3, "热门片", tmdb="888", votes=2)
req(3, 2, "已入库片", status="completed", tmdb="111", emby="itemmovie101")
req(4, 6, "已撤回片", status="withdrawn", tmdb="777")
req(5, 2, "缺集剧", rtype="series", year="2024", tmdb="333",
    kind="missing_episodes",
    detail='{"series_item_id": 103, "missing": {"1": [3, 4]}, '
           '"missing_count": 2, "checked_at": "2026-01-01T10:00:00"}')
req(6, 3, "库内剧集", rtype="series", year="2023", tmdb="222",
    kind="chase", detail=None)
ins("movie_request_votes", id=1, request_id=2, user_id=2,
    weight_snapshot=1, created_at=T1)
ins("movie_request_votes", id=2, request_id=2, user_id=7,
    weight_snapshot=1, created_at=T1)
ins("movie_request_votes", id=3, request_id=1, user_id=3,
    weight_snapshot=1, created_at=T1)

# ---- 外部服务 ----
ins("remote_servers", id=1, name="EA主节点", kind="ea",
    url=FAKE + "/fake-ea", config="{}", is_enabled=True, is_active=True,
    remark="", realm_id=1, node_key="ea-node-key-1",
    last_checked_at=None, last_check_ok=None, last_check_message=None)
ins("remote_servers", id=2, name="MP主", kind="moviepilot",
    url=FAKE + "/fake-mp",
    config='{"api_token": "good-token", "save_path": "/downloads"}',
    is_enabled=True, is_active=False, remark="", realm_id=None,
    node_key=None, last_checked_at=T0, last_check_ok=True,
    last_check_message="API 密钥可用，可查订阅也可提交订阅")
ins("remote_servers", id=3, name="qB主", kind="qbittorrent",
    url=FAKE + "/fake-qb",
    config='{"username": "qbuser", "password": "qbpass", "savepath": "/dl"}',
    is_enabled=True, is_active=False, remark="", realm_id=None,
    node_key=None, last_checked_at=T0, last_check_ok=True,
    last_check_message="已连接 qBittorrent v4.6.5（当前 2 个任务）")
ins("remote_servers", id=4, name="外部Emby", kind="emby",
    url=FAKE + "/fake-emby", config='{"api_key": "emby-key"}',
    is_enabled=True, is_active=False, remark="", realm_id=1,
    node_key=None, last_checked_at=None, last_check_ok=None,
    last_check_message=None)
ins("remote_servers", id=5, name="MP坏", kind="moviepilot",
    url=FAKE + "/fake-mp", config='{"api_token": "bad-token"}',
    is_enabled=True, is_active=False, remark="", realm_id=None,
    node_key=None, last_checked_at=T0, last_check_ok=False,
    last_check_message="API 密钥不对")

# ---- 序列对齐 ----
with engine.begin() as conn:
    for t in Base.metadata.sorted_tables:
        pks = [c for c in t.columns if c.primary_key]
        if len(pks) != 1 or not str(pks[0].type).startswith("INTEGER"):
            continue
        seq = conn.execute(text(
            "SELECT pg_get_serial_sequence(:t, :c)"),
            {"t": t.name, "c": pks[0].name}).scalar()
        if seq:
            conn.execute(text(
                f"SELECT setval(:seq, COALESCE((SELECT MAX({pks[0].name}) "
                f"FROM {t.name}), 1))"), {"seq": seq})

print("s3 seed done")
