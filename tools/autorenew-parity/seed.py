"""G9c 自动续费影子验证种子（灰度设计稿 §4.6）。

按 DATABASE_URL 建全量表（cedar ORM create_all）并写入确定性
续费夹具行；同一份种子灌进 Go 库与 Python 库（双库同构），两边
引擎各跑一轮后由 compare.py 逐项比对终态。

夹具格（NOW 为固定锚点，分钟截断，Asia/Shanghai naive）：
  case1 sub101 年付将到期（+12h）＋余额足 → 续 12 个月（11×月价）
  case2 sub102 月付将到期（+6h）＋余额足 → 续 1 个月
  case3 sub103 将到期（+3h）＋余额不足 → closed 单＋失败站内信
  case4 sub104 auto_renew 关 → 不动
  case5 sub105 未到期（+10d）→ 不动
  case6 sub106 已过期 1 天（宽限内）＋余额足 → 新建行续费＋开关跟随
  case7 sub107 已过期 4 天（超宽限）→ 不动

用法：DATABASE_URL=postgresql+psycopg2://... FIXTURE_NOW=... \
  python seed.py
"""
import os
import sys
from datetime import datetime, timedelta

sys.path.insert(0, os.environ.get(
    "CEDAR_REF", os.path.expanduser("~/workspace/tmp/cedar-ref")))

from sqlalchemy import create_engine, text  # noqa: E402

from backend.database import Base  # noqa: E402
import backend.models  # noqa: E402,F401
import backend.emby_server.models  # noqa: E402,F401

NOW = datetime.fromisoformat(os.environ["FIXTURE_NOW"])
T0 = NOW - timedelta(days=40)

engine = create_engine(os.environ["DATABASE_URL"])
Base.metadata.drop_all(engine)
Base.metadata.create_all(engine)
md = Base.metadata.tables


def ins(table, **kw):
    cols = md[table].columns
    kw = {k: v for k, v in kw.items() if k in cols}
    with engine.begin() as conn:
        conn.execute(md[table].insert().values(**kw))


def cfg(key, value):
    ins("system_configs", key=key, value=value,
        description="autorenew-parity fixture", updated_at=T0)


# ---- 服与配置 ----
ins("server_realms", id=1, name="默认服", slug="main", url="",
    description="", is_active=True, sort_order=0,
    created_at=T0, updated_at=T0)
cfg("wallet_enabled", "true")
cfg("wallet_auto_renew_enabled", "true")

# ---- 套餐（月价口径：国际版 $1.20/30 天；家庭版 $39.60/365 天，
# plan_base_months 分别折 1 与 12，月价 $1.20 与 $3.30）----
ins("subscription_plans", id=1, name="Global 国际版", price="1.20",
    duration_days=30, realm_id=1, is_active=True, is_popular=False,
    sort_order=1, created_at=T0, updated_at=T0)
ins("subscription_plans", id=2, name="Global 家庭版", price="39.60",
    duration_days=365, realm_id=1, is_active=True, is_popular=False,
    sort_order=2, created_at=T0, updated_at=T0)

# ---- 用户与余额 ----
balances = {11: "100.00", 12: "5.00", 13: "0.50", 14: "100.00",
            15: "100.00", 16: "10.00", 17: "100.00"}
for uid, bal in balances.items():
    ins("web_users", id=uid, username=f"fxuser{uid}",
        password_hash="fixture-hash", is_active=True, is_staff=False,
        created_at=T0)
    ins("user_wallet_balances", user_id=uid, balance=bal, updated_at=T0)


def sub(sid, uid, plan, start_off, end_off, auto_renew):
    ins("user_subscriptions", id=sid, user_id=uid, plan_id=plan,
        realm_id=1, start_date=NOW + start_off, end_date=NOW + end_off,
        status="active", auto_renew=auto_renew,
        created_at=T0, updated_at=T0)


D = timedelta(days=1)
H = timedelta(hours=1)
sub(101, 11, 2, -364 * D, +12 * H, True)    # case1 年付将到期
sub(102, 12, 1, -29 * D, +6 * H, True)      # case2 月付将到期
sub(103, 13, 1, -29 * D, +3 * H, True)      # case3 余额不足
sub(104, 14, 1, -29 * D, +2 * H, False)     # case4 开关关
sub(105, 15, 1, -20 * D, +10 * D, True)     # case5 未到期
sub(106, 16, 1, -31 * D, -1 * D, True)      # case6 宽限内过期
sub(107, 17, 1, -34 * D, -4 * D, True)      # case7 超宽限


def prior_order(oid, uid, plan, name, amount, days, sid, when):
    ins("subscription_orders", id=oid, order_id=f"SEED-PRIOR-{sid}",
        user_id=uid, plan_id=plan, item_name=name, amount=amount,
        list_price=amount, discount_amount=0, payment_method="balance",
        status="paid", paid_at=when, created_at=when,
        subscription_id=sid, days_granted=days)


prior_order(201, 11, 2, "Global 家庭版", "39.60", 365, 101, NOW - 364 * D)
prior_order(202, 12, 1, "Global 国际版", "1.20", 30, 102, NOW - 29 * D)
prior_order(203, 13, 1, "Global 国际版", "1.20", 30, 103, NOW - 29 * D)
prior_order(206, 16, 1, "Global 国际版", "1.20", 30, 106, NOW - 31 * D)

# case1 顺延时应被清掉的提醒去重行（两边都须清）
ins("subscription_reminders", id=301, subscription_id=101, user_id=11,
    realm_id=1, kind="3d", sent_at=NOW - 1 * D)

# 显式 id 种子后把序列推到最大值，新建行双库同号
with engine.begin() as conn:
    for table in ("server_realms", "web_users", "subscription_plans",
                  "user_subscriptions", "subscription_orders",
                  "subscription_reminders", "wallet_ledger",
                  "station_messages"):
        conn.execute(text(
            f"SELECT setval(pg_get_serial_sequence('{table}', 'id'), "
            f"COALESCE((SELECT MAX(id) FROM {table}), 1))"))

print(f"seeded {os.environ['DATABASE_URL'].rsplit('/', 1)[-1]} @ {NOW}")
