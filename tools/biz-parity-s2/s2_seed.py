"""S2 对拍种子：按 DATABASE_URL 建全量表（cedar ORM
create_all）并写入确定性夹具行。双库同构、行内容逐字一致
（时间戳写死；密码哈希由 bcrypt 随机盐生成——只验行为不验
哈希串本身）。

用法：DATABASE_URL=<redacted>
      SECRET_KEY=biz-parity-secret python s2_seed.py
"""
import os
import sys
from datetime import datetime, timedelta

sys.path.insert(0, os.environ.get("CEDAR_REF", os.path.expanduser("~/workspace/tmp/cedar-ref")))

from sqlalchemy import create_engine  # noqa: E402

from backend.database import Base  # noqa: E402
import backend.models  # noqa: E402,F401
import backend.emby_server.models  # noqa: E402,F401
from backend.security import hash_password  # noqa: E402
from backend.emby_server.secret_sealing import seal_secret  # noqa: E402

T0 = datetime(2026, 1, 1, 10, 0, 0)
END = datetime(2027, 1, 1, 10, 0, 0)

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


# ---- 基础配置 ----
cfg("site_url", "http://fixture.local")

# ---- 服 / 套餐 ----
ins("server_realms", id=1, name="默认服", slug="main", url="",
    description="", allow_download=None, is_active=True, sort_order=0,
    created_at=T0, updated_at=T0)
ins("subscription_plans", id=1, name="Global 国际版", description="",
    price=120, duration_days=30, features={}, realm_id=1, is_active=True,
    is_popular=False, sort_order=0,
    entitlements={"sub_account_limit": 2, "concurrent_streams": 1,
                  "media_seek_monthly_limit": 5,
                  "monthly_traffic_bytes": 536870912000,
                  "line_category": "global"},
    created_at=T0, updated_at=T0)

# ---- 用户 ----
# 1 admin1 super / 2 alice（有订阅、绑 TG）/ 3 bob（无邮箱）/
# 4 carol operator / 5 vera viewer / 6 dave 已禁用 /
# 7 parent（有订阅）/ 8 subkid（parent 的子账号）/
# 9 totpuser（TOTP 已启用）/ 10 lonely（无订阅）
ins("web_users", id=1, username="admin1", password_hash=hash_password("admin-pass-1"),
    email="admin@example.com", is_staff=True, is_active=True,
    admin_role="super", token_version=0, public_id="pubadmin01",
    register_channel="open", created_at=T0, updated_at=T0)
ins("web_users", id=2, username="alice", password_hash=hash_password("alice-pass-1"),
    email="alice@example.com", telegram_id=3003, is_staff=False,
    is_active=True, token_version=0, public_id="pubalice02",
    register_channel="open", created_at=T0, updated_at=T0)
ins("web_users", id=3, username="bob", password_hash=hash_password("bob-pass-123"),
    email=None, is_staff=False, is_active=True, token_version=0,
    public_id="pubbob0003", register_channel="open",
    created_at=T0, updated_at=T0)
ins("web_users", id=4, username="carol", password_hash=hash_password("carol-pass-1"),
    email="carol@example.com", is_staff=True, is_active=True,
    admin_role="operator", token_version=0, public_id="pubcarol04",
    register_channel="open", created_at=T0, updated_at=T0)
ins("web_users", id=5, username="vera", password_hash=hash_password("vera-pass-12"),
    email="vera@example.com", is_staff=True, is_active=True,
    admin_role="viewer", token_version=0, public_id="pubvera005",
    register_channel="open", created_at=T0, updated_at=T0)
ins("web_users", id=6, username="dave", password_hash=hash_password("dave-pass-12"),
    email="dave@example.com", is_staff=False, is_active=False,
    token_version=0, public_id="pubdave006", register_channel="open",
    created_at=T0, updated_at=T0)
ins("web_users", id=7, username="parent", password_hash=hash_password("parent-pass1"),
    email="parent@example.com", is_staff=False, is_active=True,
    token_version=0, public_id="pubparent7", register_channel="open",
    created_at=T0, updated_at=T0)
ins("web_users", id=8, username="subkid", password_hash=hash_password("subkid-pass1"),
    email=None, is_staff=False, is_active=True, token_version=0,
    public_id="pubsubkid8", register_channel="open", parent_user_id=7,
    created_at=T0, updated_at=T0)
ins("web_users", id=9, username="totpuser", password_hash=hash_password("totp-pass-12"),
    email="totp@example.com", is_staff=False, is_active=True,
    token_version=0, public_id="pubtotp009", register_channel="open",
    created_at=T0, updated_at=T0)
ins("web_users", id=10, username="lonely", password_hash=hash_password("lonely-pass1"),
    email="lonely@example.com", is_staff=False, is_active=True,
    token_version=0, public_id="publonely1", register_channel="open",
    created_at=T0, updated_at=T0)

# ---- 订阅（alice / parent 生效中） ----
for uid in (2, 7):
    ins("user_subscriptions", id=100 + uid, user_id=uid, plan_id=1,
        realm_id=1, start_date=T0, end_date=END, status="active",
        auto_renew=False, created_at=T0, updated_at=T0)

# ---- TOTP（totpuser，固定 secret 密封） ----
ins("user_totp", id=1, user_id=9,
    secret_sealed=seal_secret("JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP"), enabled=True,
    last_used_counter=None, confirmed_at=T0, created_at=T0,
    updated_at=T0)

# ---- 媒体条目（play status / WT） ----
# library_id 在现行模型为 NOT NULL + FK，须先种一个库再挂条目。
ins("emby_libraries", id=1, guid="libmovie1", name="电影",
    created_at=T0, updated_at=T0)
ins("emby_items", id=1, guid="itemmovie1", library_id=1, name="Movie 1",
    item_type="movie", series_id=None, file_path="mount://1/movie.mkv",
    deleted_at=None, merged_into_id=None)
ins("emby_items", id=2, guid="itemseries1", library_id=1, name="Series 1",
    item_type="series", series_id=None, file_path=None,
    deleted_at=None, merged_into_id=None)
ins("emby_items", id=3, guid="itemep001", library_id=1, name="Episode 1",
    item_type="episode", series_id=2, file_path="mount://1/ep1.mkv",
    deleted_at=None, merged_into_id=None)

# alice 在 movie 上有 ready 本人副本；parent 在 episode 上有
ins("emby_transfer_variants", id=1, item_id=1, source_file_id="src1",
    variant_file_id="fidcopy1", variant_drive_id="userdrive:drv1",
    pickcode=None, owner_scope="user", owner_ref="2", status="ready",
    size_bytes=1000, created_at=T0, last_played_at=None,
    share_revoked_at=None, share_revoke_pending_at=None)
ins("emby_transfer_variants", id=2, item_id=3, source_file_id="src2",
    variant_file_id="fidcopy2", variant_drive_id="userdrive:drv2",
    pickcode=None, owner_scope="user", owner_ref="7", status="ready",
    size_bytes=1000, created_at=T0, last_played_at=None,
    share_revoked_at=None, share_revoke_pending_at=None)

# bob 在 movie 上有 pending 转存单（交付 50%）；lonely 有 failed 单
ins("emby_transfer_jobs", id=1, item_id=1, owner_scope="user",
    owner_ref="3", status="pending", error_kind=None, trigger="playback",
    created_at=T0, updated_at=T0)
ins("transfer_deliveries", id=1, job_id=1, size=2000,
    committed_offset=1000, content_key="contentkey1")
ins("emby_transfer_jobs", id=2, item_id=1, owner_scope="user",
    owner_ref="10", status="failed", error_kind="auth_error", trigger="playback",
    created_at=T0, updated_at=T0)

# ---- 设备 / emby 令牌（bob 一枚，改密时应被吊销） ----
ins("user_devices", id=1, user_id=2, device_id="dev-1", name="Alice Phone",
    client="Rex", app_version="1.0", ip="10.0.0.1", first_seen_at=T0,
    last_seen_at=T0, is_blocked=False, locked=False)
ins("emby_api_tokens", id=1, token="f" * 64, user_id=3,
    device_id="dev-bob", app_name="Rex", app_version="1.0",
    last_ip="10.0.0.2", created_at=T0, last_used_at=T0,
    is_revoked=False, expires_at=None)

# ---- 序列对齐：显式 id 种入后把各表 serial 序列推到 max(id)，
# 否则运行时 ORM 自增插入必撞主键（注册首撞点）。 ----
from sqlalchemy import text  # noqa: E402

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

print("s2 seed done")
