"""S1 对拍种子：按 DATABASE_URL 建全量表（cedar ORM create_all）
并写入确定性夹具行。两侧（Python harness / Go biz）各连一个同构
库、跑同一份种子，行内容逐字一致（时间戳全部写死）。

用法：DATABASE_URL=postgresql+psycopg2://.../biz_parity_py \
      python biz_seed.py
"""
import os
import sys
from datetime import datetime

sys.path.insert(0, os.environ.get("CEDAR_REF", os.path.expanduser("~/workspace/tmp/cedar-ref")))

from sqlalchemy import create_engine, text  # noqa: E402

from backend.database import Base  # noqa: E402
import backend.models  # noqa: E402,F401
import backend.emby_server.models  # noqa: E402,F401

T0 = datetime(2026, 1, 1, 10, 0, 0)
T1 = datetime(2026, 1, 2, 11, 30, 0)

engine = create_engine(os.environ["DATABASE_URL"])
Base.metadata.drop_all(engine)
Base.metadata.create_all(engine)

md = Base.metadata.tables


def ins(table, **kw):
    with engine.begin() as conn:
        conn.execute(md[table].insert().values(**kw))


# ---- 用户：1 管理员（super）、2 alice、3 bob（绑 TG）、
# ---- 4 carol（绑 TG 且关 seek 通知）、5 dave（绑 TG）
ins("web_users", id=1, username="admin1", password_hash="x",
    is_staff=True, is_active=True, admin_role="super", token_version=0,
    public_id="pubadmin1", created_at=T0)
ins("web_users", id=2, username="alice", password_hash="x",
    is_staff=False, is_active=True, token_version=0,
    public_id="pubalice2", created_at=T0)
ins("web_users", id=3, username="bob", password_hash="x",
    is_staff=False, is_active=True, token_version=0, telegram_id=3003,
    public_id="pubbob003", created_at=T0)
ins("web_users", id=4, username="carol", password_hash="x",
    is_staff=False, is_active=True, token_version=0, telegram_id=4004,
    tg_notify_seek=False, public_id="pubcarol4", created_at=T0)
ins("web_users", id=5, username="dave", password_hash="x",
    is_staff=False, is_active=True, token_version=0, telegram_id=5005,
    public_id="pubdave05", created_at=T0)

# ---- 配置：TG 桩 token + 站点地址（watch_url 用）
ins("system_configs", key="telegram_bot_token", value="stub-bot-token",
    description="", updated_at=T0)
ins("system_configs", key="site_url", value="https://example.test",
    description="", updated_at=T0)

# ---- 工单：1 open（alice）、2 closed（bob，含一条管理员回复）、
# ---- 3 processing（alice）
ins("tickets", id=1, user_id=2, title="播放卡顿", category="playback",
    priority="medium", status="open", created_at=T0, updated_at=T0)
ins("ticket_messages", id=1, ticket_id=1, user_id=2, admin_id=None,
    message="看剧的时候一直转圈", is_admin=False, created_at=T0)
ins("tickets", id=2, user_id=3, title="求片没到", category="seek",
    priority="low", status="closed", created_at=T0, updated_at=T1)
ins("ticket_messages", id=2, ticket_id=2, user_id=3, admin_id=None,
    message="求的片一直没入库", is_admin=False, created_at=T0)
ins("ticket_messages", id=3, ticket_id=2, user_id=1, admin_id=None,
    message="已处理，请刷新", is_admin=True, created_at=T1)
ins("tickets", id=3, user_id=2, title="账号问题", category="account",
    priority="high", status="processing", created_at=T1, updated_at=T1)

# ---- 求片：100（bob 发起，alice/carol 附议）
ins("movie_requests", id=100, user_id=3, movie_name="沙丘2",
    status="pending", vote_count=2, created_at=T0, updated_at=T0)
ins("movie_request_votes", id=1, request_id=100, user_id=2,
    weight_snapshot=1, created_at=T0)
ins("movie_request_votes", id=2, request_id=100, user_id=4,
    weight_snapshot=1, created_at=T0)

# ---- 媒体条目 + 转存任务：dave 的 store_want 已完成
ins("emby_libraries", id=1, guid="guid-lib-1", name="测试库")
ins("emby_items", id=1001, guid="guid-series-1001", library_id=1,
    name="测试剧", item_type="Series")
ins("emby_items", id=1000, guid="guid-ep-1000", library_id=1,
    name="第 1 集", item_type="Episode",
    series_id=1001, season_number=2, episode_number=3)
ins("emby_transfer_jobs", id=100, status="done", owner_scope="user",
    trigger="store_want", owner_ref="5", item_id=1000,
    created_at=T0, updated_at=T0)

# ---- 序列对齐到种子最大 id
with engine.begin() as conn:
    for tbl, col in [("web_users", "id"), ("tickets", "id"),
                     ("ticket_messages", "id"), ("movie_requests", "id"),
                     ("movie_request_votes", "id"), ("emby_items", "id"),
                     ("emby_transfer_jobs", "id"), ("system_configs", "id")]:
        conn.execute(text(
            f"SELECT setval(pg_get_serial_sequence('{tbl}', '{col}'), "
            f"(SELECT MAX({col}) FROM {tbl}))"))

print("biz seed ok:", os.environ["DATABASE_URL"].rsplit("/", 1)[-1])
