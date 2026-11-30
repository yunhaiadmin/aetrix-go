"""S4 前置清理（run-proto-parity-s4.sh 的 seed() 首步）：在 s2_seed
清 emby_items 之前，先删掉引用它的 S4 行（会话/守卫事件/站内信/
feed/转存变体），否则外键约束会挡住清理。不碰其它夹具态。
"""
import os

import psycopg2

TABLES = [
    "emby_playback_sessions",
    "share_guard_events",
    "station_messages",
    "panel_activity",
    "emby_transfer_variants",
]

with psycopg2.connect(os.environ["DATABASE_URL"]) as conn:
    cur = conn.cursor()
    for table in TABLES:
        cur.execute(f"DELETE FROM {table}")
    # 权益行（plan 900 + 用户 3 的订阅）也清：上一轮 guard-enforce
    # 的用例种子会留下它，下次调用 seed() 时 proto_seed 删 web_users
    # 会撞 user_subscriptions_user_id_fkey（跨调用残留，实测）。
    cur.execute("DELETE FROM user_subscriptions WHERE plan_id = 900")
    cur.execute("DELETE FROM subscription_plans WHERE id = 900")
    conn.commit()
print("s4 preclean ok")
