"""S5b 对拍种子：按 DATABASE_URL 建全量表（cedar ORM create_all）
并写入确定性夹具行（双库同构）。时间以 Asia/Shanghai 今日为锚。

用法：DATABASE_URL=postgresql+psycopg2://... python s5b_seed.py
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
    return sh_dt.astimezone(timezone.utc).replace(tzinfo=None)


def day(offset, h=10, m=0):
    return utc_naive(today_sh + timedelta(days=offset, hours=h, minutes=m))


T0 = day(-10)
FAKE = "http://127.0.0.1:18121"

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


# ---- 用户 ----
users = [
    (1, "admin1", "admin-pass-1", True, "super", None),
    (2, "staff2", "staff-pass-1", True, "operator", None),
    (3, "viewer1", "viewer-pass-1", True, "viewer", None),
    (4, "user1", "user-pass-1", False, None, None),
    (5, "user2", "user-pass-2", False, None, None),
    (6, "user3", "user-pass-3", False, None, None),
    (7, "subkid", "sub-pass-1", False, None, 4),
    (8, "idle8", "idle-pass-1", False, None, None),
]
for uid, name, pw, staff, role, parent in users:
    ins("web_users", id=uid, username=name, password_hash=hash_password(pw),
        email=f"{name}@example.com", is_active=(uid != 8), is_staff=staff,
        admin_role=role, created_at=day(-10 if uid <= 3 else -5),
        register_channel="web", parent_user_id=parent,
        public_id=f"pub-{uid:04d}", last_login_at=day(-1, 9))

# ---- 服 / 线路 / 节点 ----
ins("server_realms", id=1, name="主服", slug="main", url="",
    is_active=True, sort_order=0, created_at=T0, updated_at=T0)
ins("server_realms", id=2, name="备服", slug="backup", url="",
    is_active=False, sort_order=1, created_at=T0, updated_at=T0)
ins("server_realm_lines", id=1, realm_id=1, category="stream",
    name="线路A", url="https://line-a.example.com", quota_bytes=1099511627776,
    usage_offset_bytes=1024, is_active=True, sort_order=0,
    created_at=T0, updated_at=T0)
ins("server_realm_lines", id=2, realm_id=1, category="stream",
    name="线路B", url="https://line-b.example.com", quota_bytes=0,
    usage_offset_bytes=0, is_active=False, sort_order=1,
    created_at=T0, updated_at=T0)
ins("remote_servers", id=1, name="EA节点A", kind="ea", url=FAKE + "/fake-ea",
    is_enabled=True, is_active=True, last_check_ok=True, node_key="node-a",
    created_at=T0, updated_at=T0)
ins("remote_servers", id=3, name="MP一号", kind="moviepilot",
    url=FAKE + "/fake-mp", config=json.dumps({"api_key": "mpkey123"}),
    is_enabled=True, is_active=False, last_check_ok=True, node_key=None,
    created_at=T0, updated_at=T0)
ins("storage_mounts", id=1, name="主力盘", mount_type="drive",
    path="drive:0SHARED", config="{}", is_enabled=True)
ins("storage_mounts", id=2, name="本地盘", mount_type="local", is_enabled=False)

ins("subscription_plans", id=1, name="Global 国际版", price=120,
    duration_days=30, is_active=True, created_at=day(-10))
ins("subscription_plans", id=2, name="Global 家庭版", price=360,
    duration_days=30, is_active=True, created_at=day(-10))
ins("user_subscriptions", id=1, user_id=4, plan_id=2, status="active",
    realm_id=1, created_at=day(-5), start_date=day(-5), end_date=day(30))
ins("user_subscriptions", id=2, user_id=5, plan_id=1, status="active",
    realm_id=1, created_at=day(-5), start_date=day(-5), end_date=day(3))
ins("user_subscriptions", id=3, user_id=6, plan_id=1, status="expired",
    realm_id=1, created_at=day(-40), start_date=day(-40), end_date=day(-10))

# ---- 媒体库 / 条目 / 人物 ----
ins("emby_libraries", id=1, guid="lib-guid-1", name="电影库",
    collection_type="movies", kind="local", paths="/media/movies",
    mount_ids="", is_enabled=True, item_count=3)
ins("emby_libraries", id=2, guid="lib-guid-2", name="剧集库",
    collection_type="tvshows", kind="local", paths="/media/tv",
    mount_ids="", is_enabled=True, item_count=2)


def item(id, **kw):
    base = dict(id=id, guid=f"item-guid-{id}", created_at=day(-5),
                updated_at=day(-5))
    base.update(kw)
    ins("emby_items", **base)


item(101, name="测试电影甲", item_type="movie", library_id=1,
     tmdb_id="6001", overview="甲的简介", poster_path="/p6001.jpg",
     primary_image_url="/p6001.jpg", date_added=day(0, 8),
     enrich_status="done", probe_status="done")
item(102, name="无海报电影", item_type="movie", library_id=1,
     date_added=day(-1, 8), enrich_status="pending", probe_status="pending")
item(104, name="已删电影", item_type="movie", library_id=1,
     poster_path="/p7002.jpg", primary_image_url="/p7002.jpg",
     date_added=day(-2, 9), deleted_at=day(-1, 9),
     enrich_status="done", probe_status="done")
item(105, name="隐藏电影", item_type="movie", library_id=1, is_hidden=True,
     poster_path="/p7003.jpg", primary_image_url="/p7003.jpg",
     date_added=day(-2, 10), enrich_status="done", probe_status="done")
item(201, name="测试剧", item_type="series", library_id=2,
     tmdb_id="5001", overview="剧简介", poster_path="/p5001.jpg",
     primary_image_url="/p5001.jpg", date_added=day(0, 7),
     enrich_status="done", probe_status="done")
item(203, name="测试剧 S01E01", item_type="episode", library_id=2,
     series_id=201, date_added=day(0, 7), enrich_status="done",
     probe_status="done")
ins("emby_people", id=1, item_id=101, name="演员乙", role="主演")
ins("emby_people", id=2, item_id=201, name="演员乙", role="主演")
ins("emby_people", id=3, item_id=101, name="演员甲", role="配角")
ins("emby_user_person_favorites", id=1, user_id=4, person_key="tmdb:101",
    person_tmdb_id=101, name="演员乙", created_at=day(-3))
ins("emby_user_person_favorites", id=2, user_id=4, person_key="tmdb:102",
    person_tmdb_id=102, name="演员甲", created_at=day(-2))

# ---- 账号安全（passkey / totp） ----
ins("user_passkeys", id=1, user_id=8, credential_id="cred-aaa",
    public_key="pk-aaa", sign_count=3, device_name="iPhone 15",
    created_at=day(-5), last_used_at=day(-1, 8))
ins("user_passkeys", id=2, user_id=8, credential_id="cred-bbb",
    public_key="pk-bbb", sign_count=0, device_name="MacBook",
    created_at=day(-4), last_used_at=None)
ins("user_totp", id=1, user_id=8, secret_sealed="sealed-4", enabled=True,
    confirmed_at=day(-5), created_at=day(-5), updated_at=day(-5))
ins("user_totp", id=2, user_id=5, secret_sealed="sealed-5", enabled=False,
    confirmed_at=None, created_at=day(-5), updated_at=day(-5))

# ---- 公告 ----
ins("announcements", id=1, title="维护通知", content="本周六凌晨维护",
    type="system", is_active=True, is_pinned=True,
    created_at=day(-2), updated_at=day(-2))
ins("announcements", id=2, title="旧公告", content="已过期",
    type="system", is_active=False, is_pinned=False,
    created_at=day(-9), updated_at=day(-9))

# ---- 卡码 / 兑换 / 白名单 ----
ins("registration_codes", id=1, code="REG-AAAA", code_type=1,
    balance_value=500, max_uses=10, use_count=2, is_active=True,
    note="余额码", created_by=1, created_at=day(-5), realm_id=1,
    batch_id="batch-1", batch_name="批次甲", per_user_limit=1)
ins("registration_codes", id=2, code="REG-BBBB", code_type=2, days=30,
    max_uses=5, use_count=0, is_active=True, note="订阅码",
    created_by=1, created_at=day(-5), realm_id=1,
    batch_id="batch-1", batch_name="批次甲", per_user_limit=1)
ins("registration_codes", id=3, code="REG-WWWW", code_type=3,
    max_uses=1, use_count=1, is_active=True, note="白名单码",
    used_by="4", created_by=1, created_at=day(-6), realm_id=1,
    batch_id="batch-2", batch_name="批次乙", per_user_limit=1)
ins("registration_codes", id=4, code="REG-DDDD", code_type=1,
    balance_value=100, max_uses=3, use_count=0, is_active=False,
    note="停用码", created_by=1, created_at=day(-7), realm_id=1,
    batch_id="batch-2", batch_name="批次乙", per_user_limit=1)
ins("code_redemptions", id=1, code_kind="registration", code_id=1,
    user_id=4, created_at=day(-4))
ins("code_redemptions", id=2, code_kind="registration", code_id=1,
    user_id=5, created_at=day(-3))
ins("code_redemptions", id=3, code_kind="registration", code_id=3,
    user_id=4, created_at=day(-6))

# ---- 设备 / 令牌 / 登录日志 ----
ins("user_devices", id=1, user_id=4, device_id="dev-1", name="iPhone",
    client="Rex", app_version="1.0", ip="1.2.3.4",
    first_seen_at=day(-5), last_seen_at=day(0, 9), is_blocked=False)
ins("user_devices", id=2, user_id=5, device_id="dev-2", name="TV",
    client="feflix", app_version="2.0", ip="5.6.7.8",
    first_seen_at=day(-5), last_seen_at=day(-1, 9), is_blocked=False)
ins("user_devices", id=3, user_id=4, device_id="dev-3", name="旧手机",
    client="Rex", app_version="0.9", ip="1.2.3.9",
    first_seen_at=day(-9), last_seen_at=day(-8, 9), is_blocked=True)
ins("emby_api_tokens", id=1, token="tok-aaa", user_id=4, device_id="dev-1",
    app_name="Rex", app_version="1.0", last_ip="1.2.3.4",
    created_at=day(-5), last_used_at=day(0, 9), is_revoked=False)
ins("emby_api_tokens", id=2, token="tok-bbb", user_id=5, device_id="dev-2",
    app_name="feflix", app_version="2.0", last_ip="5.6.7.8",
    created_at=day(-5), last_used_at=day(-1, 9), is_revoked=True)
ins("login_logs", id=1, user_id=4, username="user1", ip="1.2.3.4",
    user_agent="Rex/1.0", success=True, reason="ok", created_at=day(0, 9))
ins("login_logs", id=2, user_id=4, username="user1", ip="1.2.3.4",
    user_agent="Rex/1.0", success=False, reason="bad_password",
    detail="密码错误", created_at=day(0, 8))
ins("login_logs", id=3, user_id=5, username="user2", ip="5.6.7.8",
    user_agent="feflix/2.0", success=True, reason="ok",
    created_at=day(-1, 20))
ins("login_logs", id=4, user_id=None, username="ghost", ip="9.9.9.9",
    user_agent="curl/8", success=False, reason="user_not_found",
    created_at=day(-1, 21))

# ---- 邀请码 / 存储绑定 ----
ins("invitation_codes", id=1, code="INV-U4", user_id=4, max_uses=5,
    use_count=1, is_active=True, whitelist=False, created_at=day(-5))
ins("invitation_codes", id=2, code="INV-U5", user_id=5, max_uses=0,
    use_count=0, is_active=True, whitelist=True, created_at=day(-5))
ins("mount_credentials", id=101, scope="user", owner_user_id=4,
    status="active", created_at=day(-6))
ins("mount_credentials", id=102, scope="user", owner_user_id=5,
    status="active", created_at=day(-6))
ins("user_storage_bindings", id=1, user_id=4, provider="drive",
    account_label="主号", credential_id=101, status="active", created_at=day(-5),
    last_verified_at=day(-1))
ins("user_storage_bindings", id=2, user_id=5, provider="drive",
    account_label="副号", credential_id=102, status="invalid", last_error_kind="token_revoked",
    created_at=day(-6))

# ---- 求片（治理举报目标，v1 仅求片） ----
ins("movie_requests", id=1, user_id=5, movie_name="问题片", type="movie",
    tmdb_id="6001", status="pending", created_at=day(-1, 5))
ins("movie_requests", id=2, user_id=4, movie_name="被举报片", type="movie",
    tmdb_id=None, status="pending", created_at=day(-1, 6))

# ---- 治理 ----
ins("governance_reports", id=1, reporter_id=4, target_type="movie_request",
    target_id="1", reason="spam", detail="到处发广告",
    status="pending", created_at=day(-1, 10), updated_at=day(-1, 10))
ins("governance_reports", id=2, reporter_id=5, target_type="movie_request",
    target_id="2", reason="violation", detail="",
    status="escalated", escalated_at=day(-1, 12),
    created_at=day(-2, 10), updated_at=day(-1, 12))
ins("governance_review_votes", id=1, report_id=2, reviewer_id=2,
    decision="approve", weight=1, created_at=day(-1, 12))
ins("governance_suspensions", id=1, user_id=5, reason="违规发言",
    note="", created_by_id=1, starts_at=day(-2), ends_at=day(5),
    created_at=day(-2))
ins("governance_suspensions", id=2, user_id=6, reason="误封",
    note="", created_by_id=1, starts_at=day(-9), ends_at=day(-3),
    revoked_at=day(-4), revoked_by_id=1, created_at=day(-9))
ins("governance_freezes", id=1, user_id=5, reason="风险核查",
    expires_at=day(3), created_by=1, created_at=day(-1))
ins("governance_freezes", id=2, user_id=6, reason="已解除",
    expires_at=day(-1), created_by=1, created_at=day(-8),
    released_at=day(-2), released_by=1)
ins("governance_audit_logs", id=1, action="freeze", actor_user_id=1,
    target_user_id=5, target_ref="", detail='{"reason": "风险核查"}',
    created_at=day(-1))

# ---- 弹幕 / danmu ----
ins("danmaku_comments", id=1, user_id=4, item_id=101,
    position_seconds=12.5, text="好弹幕", created_at=day(0, 9))
ins("danmaku_comments", id=2, user_id=5, item_id=101,
    position_seconds=30.0, text="第二条", created_at=day(0, 9, 5))
ins("danmaku_comments", id=3, user_id=4, item_id=201,
    position_seconds=3.0, text="剧集弹幕", created_at=day(0, 9, 10))
ins("danmaku_mutes", id=1, user_id=5, muted_until=day(2), reason="刷屏",
    created_by=1, created_at=day(-1), updated_at=day(-1))
ins("danmu_api_tokens", id=1, user_id=4, token="danmu-token-aaa",
    created_at=day(-5), expires_at=day(30))

# ---- 告警 ----
ins("alert_rules", id=1, name="CPU 指标", metric_name="cpu",
    condition="gt", threshold=90.0, severity="warning",
    notification_channels=json.dumps(["in_app"]), is_active=True,
    created_at=day(-5), event_type=None, recipients=None, cooldown_sec=3600)
ins("alerts", id=1, rule_id=1, severity="warning", title="测试告警",
    message="CPU 过高", status="open", created_at=day(0, 7),
    notified_ok=True)
ins("alerts", id=2, rule_id=1, severity="info", title="已确认告警",
    message="已知悉", status="acknowledged", created_at=day(-1, 7),
    notified_ok=True, acknowledged_at=day(-1, 8))

# ---- 插件注册表（/api/site/plugins） ----
ins("plugin_registry", id="tg-bot", name="TG 机器人", version="1.0.0",
    status="enabled", runtime="builtin", signature_status="builtin",
    source="builtin", installed_at=T0, updated_at=T0)
ins("plugin_registry", id="seek-helper", name="求片助手", version="0.9.0",
    status="disabled", runtime="builtin", signature_status="builtin",
    source="builtin", installed_at=T0, updated_at=T0)
# aetrix.seek-center：Python 侧只是消费面常量、无内置清单行；
# Go 侧 S4 起登记为内置插件行。种子预置一行代表「已登记」
# 的部署现实，两侧同口径。
ins("plugin_registry", id="aetrix.seek-center", name="求片中心",
    version="1.0.0", status="enabled", runtime="builtin",
    signature_status="builtin", source="builtin",
    installed_at=T0, updated_at=T0)

# ---- 播放事件（审计事件流） ----
ins("emby_play_start_events", id=1, created_at=day(0, 9), user_id=4,
    item_id=101, provider="drive", method="relay", result="success")
ins("emby_play_start_events", id=2, created_at=day(0, 10), user_id=5,
    item_id=101, provider="drive", method="relay", result="denied",
    error_kind="no_subscription")
ins("drive_play_access_events", id=1, created_at=day(0, 9), user_id=4,
    item_id=101, entry="portal", action="play", result="allowed")
ins("drive_play_access_events", id=2, created_at=day(-1, 9), user_id=6,
    item_id=201, entry="portal", action="play", result="denied",
    reason="no_subscription")

# ---- 配置 ----
cfg("active_realm_id", "1")
cfg("emby_active_mode", "managed_ea")
cfg("emby_managed_url", FAKE + "/fake-emby")
cfg("emby_managed_api_key", "emby-key-123")
cfg("emby_external_url", "")
cfg("emby_server_name", "测试服")
# 弹幕/软解默认开：Python 配置读走 store 60s TTL 缓存（DV-74），
# 用例序列依赖写后可见性，种子先把两开关置开、首读即缓存开态，
# 后续 PUT 同值写入不改变可见状态。
cfg("danmaku_enabled", "true")
cfg("web_softdecode_enabled", "true")
# Go 侧 bizcfg 启动把 schema 默认值落行（S3/S5a 家族键）；种子
# 预置同值，两库起点一致（Python 读这些键走默认值回落，不落行）。
cfg("auto_scan_enabled", "1")
cfg("auto_scan_time", "03:00")
cfg("chase_new_enabled", "1")
cfg("chase_new_interval", "10")
cfg("chase_new_libraries", "")
cfg("drive_direct_play_enabled", "true")
cfg("meta_sources_enabled", "1")
cfg("meta_sources_order", '["bangumi", "douban", "anilist", "tvmaze", "omdb", "tvdb", "tmdb"]')
cfg("meta_sources_prefer_chinese", "1")
cfg("tmdb_api_base", "")
cfg("tmdb_api_keys", "")
cfg("tmdb_image_base", "")
cfg("tmdb_key_cooldown_sec", "900")
cfg("tmdb_key_invalid_cooldown_sec", "21600")

# ---- 序列对齐 ----
with engine.begin() as conn:
    rows = conn.execute(text(
        "SELECT table_name FROM information_schema.columns "
        "WHERE column_name = 'id' AND table_schema = 'public' "
        "AND data_type IN ('integer', 'bigint')")).fetchall()
    for (tname,) in rows:
        seq = conn.execute(text(
            "SELECT pg_get_serial_sequence(:t, 'id')"), {"t": tname}).scalar()
        if seq:
            conn.execute(text(
                f"SELECT setval('{seq}', COALESCE((SELECT MAX(id) FROM \"{tname}\"), 0) + 1, false)"))
print("seed ok")
