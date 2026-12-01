"""S4 对拍种子（E 簇：通知 + TG 本体）：按 DATABASE_URL 建全量
表（cedar ORM create_all）并写入确定性夹具行（双库同构）。

用法：DATABASE_URL=<pgurl> python s4_seed.py

夹具要点：
- 用户：1 admin1（super，TG 111111）/ 2 member（TG 222222，
  有效订阅）/ 3 plain（无 TG）/ 4 staff2（admin，TG 444444）。
- 冻结时间口径：榜单/简报 tick 由 driver 传 now=2026-01-05
  （周一）20:35 / 21:35 (Asia/Shanghai)；播放记录落在该日
  上海帧内（start_time 存 UTC naive）。
- 外部服务全指向 py harness 假服务（127.0.0.1:18111）与假
  SMTP（127.0.0.1:18465，TLS）。
"""
import os
import sys
from datetime import datetime, timedelta

sys.path.insert(0, os.environ.get("CEDAR_REF", os.path.expanduser("~/workspace/tmp/cedar-ref")))

from sqlalchemy import create_engine, text  # noqa: E402

from backend.database import Base  # noqa: E402
import backend.models  # noqa: E402,F401
import backend.emby_server.models  # noqa: E402,F401

T0 = datetime(2026, 1, 1, 10, 0, 0)
FAKE = "http://127.0.0.1:18111"
GROUP = "-100123"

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


with engine.begin() as conn:
    conn.execute(text("DROP TABLE IF EXISTS fake_http_log"))
    conn.execute(text(
        "CREATE TABLE fake_http_log ("
        " id SERIAL PRIMARY KEY, kind TEXT, method TEXT, path TEXT,"
        " headers TEXT, payload TEXT)"))

# ---- 基础配置 ----
cfg("site_url", "http://fixture.local")
cfg("telegram_bot_token", "fake-token-123")
cfg("telegram_bot_username", "paritybot")
cfg("bot_group_ids", GROUP)
cfg("bot_enabled", "true")
# seek.li（email_provider 由 driver 在用例间切换）
cfg("email_enabled", "true")
cfg("email_provider", "seekli")
cfg("seekli_api_key", "fake-seekli-key")
cfg("seekli_mailbox_id", "82449")
# SMTP（假服务器 18465/TLS）
cfg("email_smtp_host", "127.0.0.1")
cfg("email_smtp_port", "465")
cfg("email_smtp_user", "notify@fixture.local")
cfg("email_smtp_password", "smtppass")
cfg("email_from_name", "Aetrix 夹具")
cfg("email_from_email", "notify@fixture.local")
# webhook
cfg("webhook_alert_url", FAKE + "/fake-hook")
cfg("webhook_alert_secret", "hook-secret")
# 入库播报
cfg("new_media_notify_enabled", "1")
cfg("new_media_notify_channels", "telegram")
# digest：已播种基线、水位在 1 月 3 日、backfill 刚跑过（主轨）
cfg("bot_update_digest_enabled", "1")
cfg("bot_update_digest_chat_id", GROUP)
cfg("bot_update_digest_seeded", "1")
cfg("bot_update_digest_watermark", '{"t": "2026-01-03T00:00:00", "id": 0}')
cfg("bot_update_digest_backfill_last_run", "2026-01-05T20:00:00")
cfg("bot_update_digest_last_run", "2026-01-01T00:00:00")
# playrank：默认关 → 种子显式开，推送时间 21:30
cfg("bot_playrank_enabled", "1")
cfg("bot_playrank_time", "21:30")

# ---- 用户 ----
def user(uid, username, tg, staff=False, role=None, email=None):
    ins("web_users", id=uid, username=username, password_hash="x",
        email=email or f"{username}@fixture.test", telegram_id=tg,
        is_active=True, is_staff=staff, admin_role=role,
        created_at=T0, token_version=0, show_on_leaderboard=True,
        tg_notify_seek=True, tg_notify_expiry=True)


user(1, "admin1", 111111, staff=True, role="super")
user(2, "member", 222222)
user(3, "plain", None)
user(4, "staff2", 444444, staff=True, role="admin")

ins("subscription_plans", id=1, name="Global 国际版", price=1.2,
    duration_days=30, is_active=True, created_at=T0)
ins("user_subscriptions", id=1, user_id=2, plan_id=1, status="active",
    start_date=T0, end_date=datetime(2027, 6, 1, 10, 0, 0),
    created_at=T0)

# ---- 媒体库 ----
ins("emby_libraries", id=1, guid="lib-1", name="电影库", collection_type="movies",
    created_at=T0)
ins("emby_libraries", id=2, guid="lib-2", name="剧集库", collection_type="tvshows",
    created_at=T0)


def item(iid, name, itype, lib, added, **kw):
    row = dict(id=iid, guid=f"guid-{iid}", name=name, item_type=itype,
               library_id=lib, date_added=added, has_identity=True,
               is_hidden=False, sort_name=name)
    row.update(kw)
    ins("emby_items", **row)


SEC = 10_000_000
# 播放榜素材（时长 ticks）
item(101, "电影甲", "movie", 1, datetime(2025, 12, 20, 10, 0, 0),
     duration_ticks=7200 * SEC, production_year=2024)
item(102, "电影乙", "movie", 1, datetime(2025, 12, 21, 10, 0, 0),
     duration_ticks=5400 * SEC, production_year=2023)
item(103, "剧集甲", "series", 2, datetime(2025, 12, 20, 10, 0, 0),
     production_year=2025)
item(201, "剧集甲 S01E01", "episode", 2, datetime(2025, 12, 20, 10, 0, 0),
     series_id=103, season_number=1, episode_number=1,
     duration_ticks=3000 * SEC)
item(202, "剧集甲 S01E02", "episode", 2, datetime(2025, 12, 20, 10, 0, 0),
     series_id=103, season_number=1, episode_number=2,
     duration_ticks=3000 * SEC)

# digest 素材（水位 1/3 之后入库）
item(301, "简报电影一", "movie", 1, datetime(2026, 1, 4, 10, 0, 0),
     production_year=2025)
item(302, "简报电影二", "movie", 1, datetime(2026, 1, 4, 12, 0, 0),
     production_year=2024)
item(401, "追更剧", "series", 2, datetime(2026, 1, 4, 9, 0, 0),
     production_year=2025)
item(411, "追更剧 第 1 季", "season", 2, datetime(2026, 1, 4, 9, 0, 0),
     series_id=401, season_number=1)
for n, eid in enumerate((421, 422, 423), start=1):
    item(eid, f"追更剧 S01E{n}", "episode", 2,
         datetime(2026, 1, 4, 11, 0, 0), series_id=401, parent_id=411,
         season_number=1, episode_number=n)

# 入库播报素材（started_at=2026-01-05T09:00:00 之后）
item(501, "新入库电影", "movie", 1, datetime(2026, 1, 5, 10, 0, 0),
     production_year=2026)
item(601, "新剧首播", "series", 2, datetime(2026, 1, 5, 10, 30, 0),
     production_year=2026)
item(611, "新剧首播 第 1 季", "season", 2, datetime(2026, 1, 5, 10, 30, 0),
     series_id=601, season_number=1)
for n, eid in enumerate((621, 622), start=1):
    item(eid, f"新剧首播 S01E{n}", "episode", 2,
         datetime(2026, 1, 5, 10, 30, 0), series_id=601, parent_id=611,
         season_number=1, episode_number=n)

# ---- 播放记录（2026-01-05 上海日间 = UTC 02:00–12:00）----
def play(pid, uid, iid, start_utc, seconds):
    ins("emby_playback_sessions", id=pid, session_key=f"ps-{pid}",
        user_id=uid, item_id=iid, start_time=start_utc,
        last_update_at=start_utc, position_ticks=seconds * SEC,
        is_paused=False)


play(1, 2, 101, datetime(2026, 1, 5, 3, 0, 0), 3600)   # member 电影甲 60 分
play(2, 1, 101, datetime(2026, 1, 5, 4, 0, 0), 1800)   # admin1 电影甲 30 分
play(3, 2, 201, datetime(2026, 1, 5, 5, 0, 0), 2400)   # member 剧集甲 40 分
play(4, 2, 102, datetime(2026, 1, 5, 6, 0, 0), 600)    # member 电影乙 10 分

# ---- 绑定码 ----
ins("tg_bind_codes", id=1, code="654321", user_id=3,
    created_at=T0, expires_at=datetime(2027, 1, 1, 0, 0, 0),
    fail_count=0)
ins("tg_bind_codes", id=2, code="222222", user_id=2,
    created_at=T0, expires_at=datetime(2027, 1, 1, 0, 0, 0),
    fail_count=0)

print("s4 seed done")
