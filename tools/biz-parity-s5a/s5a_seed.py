"""S5a 对拍种子：按 DATABASE_URL 建全量表（cedar ORM create_all）
并写入确定性夹具行（双库同构）。时间以 Asia/Shanghai 今日为锚
相对放置（仪表盘 trend/detail/panel 按真实今日窗口聚合）。

用法：DATABASE_URL=postgresql+psycopg2://... python s5a_seed.py
"""
import json
import os
import sys
from datetime import datetime, timedelta, timezone

sys.path.insert(0, os.environ.get("CEDAR_REF", os.path.expanduser("~/workspace/tmp/cedar-ref")))

from sqlalchemy import create_engine, text  # noqa: E402

from backend.database import Base  # noqa: E402
import backend.models  # noqa: E402,F401
import backend.emby_server.models  # noqa: E402,F401
from backend.security import hash_password  # noqa: E402

SH = timezone(timedelta(hours=8))
now_sh = datetime.now(SH)
today_sh = now_sh.replace(hour=0, minute=0, second=0, microsecond=0)


def utc_naive(sh_dt):
    """上海墙钟 → UTC naive（DB 时间戳口径）。"""
    return sh_dt.astimezone(timezone.utc).replace(tzinfo=None)


def day(offset, h=10, m=0):
    return utc_naive(today_sh + timedelta(days=offset, hours=h, minutes=m))


T0 = day(-10)
FAKE = "http://127.0.0.1:18111"

engine = create_engine(os.environ["DATABASE_URL"])
Base.metadata.drop_all(engine)
Base.metadata.create_all(engine)
md = Base.metadata.tables


def ins(table, **kw):
    cols = md[table].columns
    kw = {k: v for k, v in kw.items() if k in cols}
    with engine.begin() as conn:
        conn.execute(md[table].insert().values(**kw))


def cfg(key, value, desc="fixture"):
    ins("system_configs", key=key, value=value, description=desc, updated_at=T0)


with engine.begin() as conn:
    conn.execute(text("DROP TABLE IF EXISTS fake_http_log"))
    conn.execute(text(
        "CREATE TABLE fake_http_log ("
        " id SERIAL PRIMARY KEY, kind TEXT, method TEXT, path TEXT,"
        " headers TEXT, payload TEXT)"))

# ---- 用户 ----
users = [
    (1, "admin1", "admin-pass-1", True, "super"),
    (2, "staff2", "staff-pass-1", True, "operator"),
    (3, "viewer1", "viewer-pass-1", True, "viewer"),
    (4, "user1", "user-pass-1", False, None),
    (5, "user2", "user-pass-2", False, None),
]
for uid, name, pw, staff, role in users:
    ins("web_users", id=uid, username=name, password_hash=hash_password(pw),
        email=f"{name}@example.com", is_active=True, is_staff=staff,
        admin_role=role, created_at=day(-10 if uid <= 3 else (0 if uid == 4 else -1)),
        register_channel="web")

# ---- 服 / 节点 / 挂载 ----
ins("server_realms", id=1, name="主服", slug="main", url="",
    is_active=True, sort_order=0)
ins("remote_servers", id=1, name="EA节点A", kind="ea", url="http://ea.local",
    is_enabled=True, is_active=True, last_check_ok=True, node_key="node-a")
ins("remote_servers", id=2, name="EA节点B", kind="ea", url="http://eb.local",
    is_enabled=True, is_active=False, last_check_ok=None, node_key="node-b")
ins("remote_servers", id=3, name="MP一号", kind="moviepilot", url=FAKE + "/fake-mp",
    is_enabled=True, is_active=False, last_check_ok=True, node_key=None)
ins("storage_mounts", id=1, name="主力盘", mount_type="drive", path="drive:0SHARED", config="{}", is_enabled=True)
ins("storage_mounts", id=2, name="本地盘", mount_type="local", is_enabled=False)

# ---- 媒体库 ----
ins("emby_libraries", id=1, guid="lib-guid-1", name="电影库",
    collection_type="movies", kind="local", paths="/media/movies",
    mount_ids="", is_enabled=True, item_count=3,
    scan_status="success", last_scan_at=day(-1, 3),
    scan_stats=json.dumps({"duration_ms": 5000, "added": 3, "updated": 1,
                           "removed": 0, "probed": 2, "scraped": 2}),
    scrape_policy="missing_only")
ins("emby_libraries", id=2, guid="lib-guid-2", name="剧集库",
    collection_type="tvshows", kind="local", paths="mount://1/剧集",
    mount_ids="", is_enabled=True, item_count=3, node_id=2,
    scan_status="failed", scan_error="挂载不可达", last_scan_at=day(-2, 3),
    scan_stats=json.dumps({"duration_ms": 9000, "added": 0}),
    scrape_policy="missing_only")
ins("emby_libraries", id=3, guid="lib-guid-3", name="动态库",
    collection_type="movies", kind="dynamic", paths="", mount_ids="",
    is_enabled=True, item_count=1,
    dynamic_rule=json.dumps({"library_ids": [1]}),
    dynamic_refresh_stats=json.dumps({"members": 1}),
    last_refresh_status="ok")
ins("emby_libraries", id=4, guid="lib-guid-4", name="演唱会库",
    collection_type="musicvideos", kind="local", paths="/media/concerts",
    mount_ids="", is_enabled=True, item_count=1,
    cover_template="poster", cover_title="演唱会现场")
ins("library_sources", id=1, library_id=2, mount_id=1,
    sub_path="剧集", display_name="剧集源")
ins("emby_library_scan_presets", library_id=1, preset="movies",
    extensions=".mkv,.mp4", path_filters='["国产"]')
ins("emby_library_list_projection", library_id=1, computed_at=day(0, 9))

# ---- 条目 ----
def item(id, **kw):
    base = dict(id=id, guid=f"item-guid-{id}", created_at=day(-5),
                updated_at=day(-5))
    base.update(kw)
    ins("emby_items", **base)

item(101, name="测试电影甲", item_type="movie", library_id=1,
     tmdb_id="6001", imdb_id="tt9002", overview="甲的简介",
     genres="动作", community_rating=7.2, production_year=2023,
     poster_path="/p6001.jpg", primary_image_url="/p6001.jpg",
     backdrop_path="/b6001.jpg", aliases="Test Movie",
     date_added=day(0, 8), enrich_status="done", probe_status="done",
     metadata_source="tmdb", file_path="mount://1/电影/甲.mkv",
     drive_file_id="drv101", duration_ticks=66000000000,
     video_codec="hevc", file_fingerprint="fp101")
item(102, name="无海报电影", item_type="movie", library_id=1,
     date_added=day(-1, 8), enrich_status="pending", probe_status="pending",
     metadata_source=None, file_path="/media/movies/乙.mkv",
     file_fingerprint="fp102")
item(103, name="锁定电影", item_type="movie", library_id=1,
     tmdb_id="7001", overview="锁定简介", poster_path="/p7001.jpg",
     primary_image_url="/p7001.jpg", date_added=day(-2, 8),
     enrich_status="done", probe_status="done", metadata_source="tmdb",
     metadata_locked=True, file_fingerprint="fp103",
     drive_file_id="drv103", file_path="mount://1/电影/丙.mkv")
item(104, name="已删电影", item_type="movie", library_id=1,
     tmdb_id="7002", date_added=day(-2, 9), deleted_at=day(-1, 9),
     enrich_status="done", probe_status="done")
item(105, name="合并电影", item_type="movie", library_id=1,
     tmdb_id="7003", date_added=day(-2, 10), merged_into_id=101,
     enrich_status="done", probe_status="done")
item(201, name="测试剧", item_type="series", library_id=2,
     tmdb_id="5001", imdb_id="tt9001", overview="剧简介",
     genres="剧情", community_rating=8.5, production_year=2024,
     poster_path="/p5001.jpg", primary_image_url="/p5001.jpg",
     backdrop_path="/b5001.jpg", date_added=day(0, 7),
     enrich_status="done", probe_status="done", metadata_source="tmdb",
     file_fingerprint="fp201")
item(202, name="未识别剧", item_type="series", library_id=2,
     date_added=day(-1, 7), enrich_status="done", probe_status="done",
     metadata_source="none", file_fingerprint="fp202")
item(203, name="测试剧 S01E01", item_type="episode", library_id=2,
     series_id=201, date_added=day(0, 7), enrich_status="done",
     probe_status="probing", file_path="mount://1/剧集/e01.mkv",
     duration_ticks=27000000000, file_fingerprint="fp203")
item(204, name="测试剧 S01E02", item_type="episode", library_id=2,
     series_id=201, date_added=day(0, 7), enrich_status="done",
     probe_status="failed", file_path="mount://1/剧集/e02.mkv",
     file_fingerprint="fp204")
item(401, name="演唱会一", item_type="movie", library_id=4,
     tmdb_id="8001", date_added=day(-3, 8), enrich_status="done",
     probe_status="done", metadata_source="tmdb",
     poster_path="/p8001.jpg", primary_image_url="/p8001.jpg")
ins("emby_people", id=1, item_id=101, name="演员乙", role="主演")
ins("emby_media_streams", id=1, item_id=101, stream_type="Subtitle",
    is_external=True, language="chi")
ins("emby_media_streams", id=2, item_id=101, stream_type="Subtitle",
    is_external=False, language="eng")
ins("emby_media_streams", id=3, item_id=101, stream_type="Video",
    is_external=False)
ins("emby_media_segments", id=1, item_id=101, segment_type="intro",
    start_ticks=0, end_ticks=900000000, source="manual",
    source_detail="管理员手动标记")
ins("emby_media_segments", id=2, item_id=101, segment_type="credits",
    start_ticks=60000000000, end_ticks=66000000000, source="auto",
    source_detail="章节识别")
ins("emby_media_segments", id=3, item_id=201, segment_type="intro",
    start_ticks=0, end_ticks=600000000, source="tmdb",
    source_detail="TMDB 章节")

# ---- 播放 / 订单 / 订阅 / 求片 ----
ins("emby_playback_sessions", id=1, user_id=4, item_id=101,
    client_name="Rex", device_name="iPhone", is_paused=False,
    position_ticks=100000000, start_time=day(0, 9),
    last_update_at=day(0, 9, 30), ended_at=None)
ins("emby_playback_sessions", id=2, user_id=4, item_id=201,
    client_name="Rex", device_name="iPhone", is_paused=False,
    position_ticks=200000000, start_time=day(0, 8),
    last_update_at=day(0, 8, 30), ended_at=day(0, 8, 40))
ins("emby_playback_sessions", id=3, user_id=5, item_id=101,
    client_name="feflix", device_name="TV", is_paused=True,
    position_ticks=300000000, start_time=day(-1, 20),
    last_update_at=day(-1, 20, 30), ended_at=day(-1, 20, 40))
ins("subscription_plans", id=1, name="Global 国际版", price=120,
    duration_days=30, is_active=True, created_at=day(-10))
ins("subscription_plans", id=2, name="Global 家庭版", price=360,
    duration_days=30, is_active=True, created_at=day(-10))
ins("subscription_orders", id=1, order_id="ord-1", user_id=4, plan_id=2, item_name="Global 家庭版",
    amount=360, status="paid", created_at=day(0, 6), paid_at=day(0, 6, 5))
ins("subscription_orders", id=2, order_id="ord-2", user_id=5, plan_id=1, item_name="Global 国际版",
    amount=120, status="pending", created_at=day(0, 7), paid_at=None)
ins("user_subscriptions", id=1, user_id=4, plan_id=2, status="active",
    created_at=day(-5), end_date=day(30))
ins("user_subscriptions", id=2, user_id=5, plan_id=1, status="active",
    created_at=day(-5), end_date=day(3))
ins("invitation_codes", id=1, code="INV-CODE-1", user_id=4, created_by=4,
    created_at=day(-5))
ins("invitation_records", id=1, inviter_id=4, invitee_id=5, code_id=1,
    created_at=day(-2))
ins("invitation_records", id=2, inviter_id=4, invitee_id=3, code_id=1,
    created_at=day(-3))
ins("movie_requests", id=1, user_id=4, movie_name="测试剧", type="series",
    tmdb_id="5001", status="pending", created_at=day(0, 5))
ins("movie_requests", id=2, user_id=5, movie_name="测试剧", type="series",
    tmdb_id="5001", status="pending", created_at=day(0, 5, 30))
ins("movie_requests", id=3, user_id=4, movie_name="无号片", type="movie",
    tmdb_id=None, status="pending", created_at=day(-1, 5))
ins("movie_requests", id=4, user_id=5, movie_name="已批片", type="movie",
    tmdb_id="6001", status="approved", created_at=day(-1, 6))
ins("tickets", id=1, user_id=4, status="open", title="求助", created_at=day(0, 4))

print("seed part 1 ok")

# ---- 热搜 ----
ins("emby_search_term_stats", id=1, term_key="测试剧", display_term="测试剧",
    day=today_sh.date(), count=5, last_seen_at=day(0, 9))
ins("emby_search_term_stats", id=2, term_key="测试电影", display_term="测试电影",
    day=today_sh.date(), count=3, last_seen_at=day(0, 8))
ins("emby_search_term_stats", id=3, term_key="测试剧", display_term="测试剧",
    day=(today_sh - timedelta(days=1)).date(), count=2,
    last_seen_at=day(-1, 9))
ins("emby_search_term_overrides", id=1, term_key="测试电影",
    display_term="测试电影", mode="pin", pin_order=0,
    created_at=day(-1), updated_at=day(-1))
ins("emby_search_term_overrides", id=2, term_key="垃圾词",
    display_term="垃圾词", mode="block", pin_order=0,
    created_at=day(-1), updated_at=day(-1))

# ---- 转存 / 决策 / Drive 错误 ----
ins("emby_transfer_jobs", id=1, item_id=101, trigger="auto", provider="drive",
    owner_scope="source", owner_ref="", status="pending", attempts=0,
    created_at=day(-1, 6), updated_at=day(-1, 6), drive_id="drv101")
ins("emby_transfer_jobs", id=2, item_id=102, trigger="auto", provider="drive",
    owner_scope="source", owner_ref="", status="running", attempts=1,
    claimed_by="worker-1", created_at=day(-1, 7), updated_at=day(-1, 7),
    drive_id="drv102")
ins("emby_transfer_jobs", id=3, item_id=103, trigger="manual", provider="drive",
    owner_scope="source", owner_ref="", status="done", attempts=1,
    created_at=day(-2, 7), updated_at=day(-2, 8), drive_id="drv103")
ins("emby_transfer_variants", id=1, item_id=101, source_file_id="drv101",
    variant_file_id="var101", variant_drive_id="drv101",
    owner_scope="source", status="ready", created_at=day(-2),
    updated_at=day(-2))
ins("transfer_decision_rounds", id=1, scope="transfer_gate",
    resource_key="item:101", policy_hash="h1", candidates_json="[]",
    decision="allow", reason="ok", execution_ref="ex1",
    created_at=day(-1, 5))
ins("transfer_decision_rounds", id=2, scope="upstream_aggregate",
    resource_key="item:102", policy_hash="h2", candidates_json='[{"id": 1}]',
    decision="skip", reason="dup", execution_ref=None,
    created_at=day(0, 5))
ins("drive_api_error_events", id=1, reason="quota", status_code=429, created_at=day(0, 3))
ins("drive_api_error_events", id=2, reason="quota", status_code=429, created_at=day(0, 4))
ins("drive_api_error_events", id=3, reason="auth", status_code=403, created_at=day(-1, 4))
ins("emby_direct_issue_logs", id=1, user_id=4, item_id=101,
    reason="no_variant", created_at=day(-1, 12))
ins("source_path_policies", id=1, mount_id=1, path_prefix="/电影",
    priority=0, max_concurrent_streams=2, created_at=day(-2),
    updated_at=day(-2))
ins("role_templates", id=1, name="User", description="普通", is_seed=True,
    created_at=day(-5))

# ---- 治理 / 认亲 ----
ins("emby_visibility_tasks", id=1, item_id=202, surface="shelf",
    status="pending", created_at=day(-1, 10), updated_at=day(-1, 10))
ins("emby_visibility_tasks", id=2, item_id=101, surface="search",
    status="pending", created_at=day(-1, 11), updated_at=day(-1, 11))
ins("emby_visibility_tasks", id=3, item_id=103, surface="direct",
    status="pending", created_at=day(-1, 12), updated_at=day(-1, 12))
ins("emby_identify_review_tasks", id=1, item_id=202, item_name="未识别剧",
    item_type="series", item_year=None, reason="no_confident_match",
    status="pending", evidence_json='{"score": 0.4}',
    created_at=day(-1, 10), updated_at=day(-1, 10))
ins("emby_identify_review_tasks", id=2, item_id=102, item_name="无海报电影",
    item_type="movie", item_year=2020, reason="no_confident_match",
    status="pending", evidence_json='{}',
    created_at=day(-1, 11), updated_at=day(-1, 11))
ins("emby_identify_review_tasks", id=3, item_id=101, item_name="测试电影甲",
    item_type="movie", item_year=2023, reason="no_confident_match",
    status="bound", resolved_by=1, resolved_at=day(-1, 12),
    resolved_tmdb_id="6001", created_at=day(-2, 10), updated_at=day(-1, 12))

# ---- 追新 / 扫描流水 ----
ins("chase_run", id=1, started_at=day(0, 6), finished_at=day(0, 6, 5),
    source="drive", libs_checked=2, files_listed=10, new_found=2,
    scans_triggered=1, status="done", error=None)
ins("chase_source_state", source_key="drive:1",
    consec_failures=5, last_error="超时", last_ok_at=day(-2))
ins("emby_scan_runs", id=1, library_id=1, status="success",
    started_at=day(-1, 3), finished_at=day(-1, 3, 10), error=None)
ins("emby_scan_runs", id=2, library_id=2, status="running",
    started_at=day(0, 2), finished_at=None, error=None)
ins("emby_missing_episode_records", id=1, series_item_id=201,
    tmdb_id="5001", series_name="测试剧", library_id=2, status="open",
    missing_detail="S01E05", missing_count=1,
    created_at=day(-1), updated_at=day(-1))
ins("emby_missing_episode_records", id=2, series_item_id=202,
    tmdb_id="", series_name="未识别剧", library_id=2, status="open",
    missing_detail="S02E01", missing_count=2,
    created_at=day(-1), updated_at=day(-1))
ins("emby_missing_episode_records", id=3, series_item_id=401,
    tmdb_id="", series_name="演唱会一", library_id=4, status="resolved",
    missing_detail="", missing_count=0,
    created_at=day(-2), updated_at=day(-1))
ins("probe_4k_results", id=1, user_id=4, item_guid="item-guid-101",
    attempt="direct", outcome="direct_ok", user_agent="Rex/1.0",
    payload='{"codec": "hevc"}', created_at=day(-1, 13))
ins("probe_4k_results", id=2, user_id=5, item_guid="item-guid-101",
    attempt="relay", outcome="relay_fallback", user_agent="feflix/2.0",
    payload='{"codec": "hevc"}', created_at=day(-1, 14))
ins("emby_item_artwork_overrides", id=1, item_id=101, kind="Primary",
    image_url="https://img.example.com/a.jpg", created_by=1,
    created_at=day(-1), updated_at=day(-1))
ins("emby_cover_mirrors", source_hash="a" * 64, source_url="https://x/a.jpg",
    source="render", backend="local", status="failed", attempts=2,
    last_error_kind="http_500", created_at=day(-1), updated_at=day(-1))
ins("emby_cover_mirrors", source_hash="b" * 64, source_url="https://x/b.jpg",
    source="render", backend="local", status="pending", attempts=0,
    created_at=day(-1), updated_at=day(-1))
ins("emby_cover_mirrors", source_hash="c" * 64, source_url="https://x/c.jpg",
    source="render", backend="local", status="dead", attempts=5,
    last_error_kind="http_404", created_at=day(-2), updated_at=day(-2))
ins("enrich_flip_events", id=1, created_at=day(0, 9), library_id=None,
    scan_run_id=None, trigger="scan", flip_count=3, threshold=100,
    details='{"reasons": {"scan": 1}}')

# ---- 配置（双库同构；动态心跳由 driver 在每阶段开跑前刷新） ----
cfg("active_realm_id", "1")
cfg("tmdb_api_keys", "key-one-1234, key-two-5678")
cfg("tmdb_api_base", FAKE + "/fake-tmdb/3")
cfg("tmdb_image_base", "")
cfg("tmdb_preferred_language", "zh-CN")
cfg("tmdb_poster_language", "system")
cfg("meta_sources_enabled", "1")
cfg("meta_sources_prefer_chinese", "1")
cfg("meta_sources_order", '["bangumi", "douban", "anilist", "tvmaze", "omdb", "tvdb", "tmdb"]')
cfg("meta_source_keys_omdb", "omdb-key-1111")
cfg("chase_new_enabled", "1")
cfg("chase_new_interval", "10")
cfg("chase_new_excluded", "")
cfg("chase_new_last_check", "2026-01-01 06:00")
cfg("chase_new_last_found", "2")
cfg("auto_scan_enabled", "1")
cfg("auto_scan_time", "03:00")
cfg("douban_enabled", "1")
cfg("douban_min_interval", "1.0")
cfg("probe_worker_paused", "0")
cfg("library_cover_strategy_order", '["render", "svg"]')
cfg("drive_direct_play_enabled", "true")
cfg("drive_changes_heartbeat", "{}")
cfg("stream_path_limits",
    '[{"mount_id": 1, "prefix": "/电影", "max_streams": 2}, '
    '{"mount_id": 1, "prefix": "/剧集", "max_streams": 3}, '
    '{"mount_id": 9, "prefix": "/不存在", "max_streams": 1}]')

# ---- 序列对齐（显式 id 插入后必做，否则后续自增插入撞主键） ----
with engine.begin() as conn:
    rows = conn.execute(text(
        "SELECT table_name FROM information_schema.columns "
        "WHERE column_name = 'id' AND table_schema = 'public'")).fetchall()
    for (tname,) in rows:
        seq = conn.execute(text(
            "SELECT pg_get_serial_sequence(:t, 'id')"), {"t": tname}).scalar()
        if seq:
            conn.execute(text(
                f"SELECT setval('{seq}', COALESCE((SELECT MAX(id) FROM \"{tname}\"), 0) + 1, false)"))
print("seed ok")
