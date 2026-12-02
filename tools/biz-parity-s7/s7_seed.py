"""S7 对拍种子：按 DATABASE_URL 建全量表（cedar ORM create_all）
并写入确定性经济夹具行（双库同构）。时间以 Asia/Shanghai 今日为锚。

用法：DATABASE_URL=postgresql+psycopg2://... python s7_seed.py
"""
import json
import os
import sys
from datetime import datetime, timedelta, timezone

sys.path.insert(0, os.environ.get("CEDAR_REF", os.path.expanduser("~/workspace/tmp/cedar-ref")))

from sqlalchemy import create_engine  # noqa: E402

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
    (9, "subkid2", "sub2-pass-1", False, None, 4),
]
for uid, name, pw, staff, role, parent in users:
    ins("web_users", id=uid, username=name, password_hash=hash_password(pw),
        email=f"{name}@example.com", is_active=(uid != 8), is_staff=staff,
        admin_role=role, created_at=day(-10 if uid <= 3 else -5),
        register_channel="web", parent_user_id=parent,
        public_id=f"pub-{uid:04d}", last_login_at=day(-1, 9))

# ---- 服 ----
ins("server_realms", id=1, name="主服", slug="main", url="",
    is_active=True, sort_order=0, created_at=T0, updated_at=T0)
ins("server_realms", id=2, name="备服", slug="backup", url="",
    is_active=False, sort_order=1, created_at=T0, updated_at=T0)
cfg("active_realm_id", "1")

# ---- 套餐 ----
ENT1 = {"monthly_traffic_bytes": 536870912000, "device_limit": 10,
        "concurrent_streams": 1, "sub_account_limit": 0,
        "download_allowed": True}
ENT2 = {"monthly_traffic_bytes": 1649267441664, "device_limit": 10,
        "concurrent_streams": 2, "sub_account_limit": 2,
        "download_allowed": True}
ins("subscription_plans", id=1, name="Global 国际版", price=120,
    duration_days=30, is_active=True, sort_order=0, realm_id=1,
    features=["4K", "下载"], entitlements=ENT1, created_at=day(-10))
ins("subscription_plans", id=2, name="Global 家庭版", price=360,
    duration_days=30, is_active=True, sort_order=1, realm_id=1,
    features=["4K", "子账号"], entitlements=ENT2, created_at=day(-10))
ins("subscription_plans", id=3, name="下架套餐", price=999,
    duration_days=30, is_active=False, sort_order=2, realm_id=1,
    features=[], entitlements={}, created_at=day(-10))
ins("subscription_plans", id=4, name="免费套餐", price=0,
    duration_days=30, is_active=True, sort_order=3, realm_id=1,
    features=[], entitlements={}, created_at=day(-10))
ins("subscription_plans", id=5, name="备服套餐", price=240,
    duration_days=30, is_active=True, sort_order=0, realm_id=2,
    features=[], entitlements=ENT1, created_at=day(-10))

# ---- 订阅 ----
ins("user_subscriptions", id=1, user_id=4, plan_id=2, status="active",
    realm_id=1, created_at=day(-5), start_date=day(-5), end_date=day(30))
ins("user_subscriptions", id=2, user_id=5, plan_id=1, status="active",
    realm_id=1, created_at=day(-36000), start_date=day(-36000),
    end_date=day(3))
ins("user_subscriptions", id=3, user_id=6, plan_id=1, status="expired",
    realm_id=1, created_at=day(-40), start_date=day(-40), end_date=day(-10))
ins("user_subscriptions", id=4, user_id=4, plan_id=1, status="active",
    realm_id=1, created_at=day(-20), start_date=day(-20), end_date=day(10))
ins("user_subscriptions", id=5, user_id=6, plan_id=1, status="active",
    realm_id=1, created_at=day(-32), start_date=day(-32), end_date=day(-2))
ins("user_subscriptions", id=6, user_id=7, plan_id=1, status="active",
    realm_id=1, created_at=day(-5), start_date=day(-5), end_date=day(25))

# ---- 优惠券 ----
ins("coupon_codes", id=1, code="SAVE10", kind="subscription",
    discount_type="percent", value=10, min_amount=0, max_discount=0,
    realm_id=None, plan_id=None, max_uses=100, use_count=1,
    per_user_limit=1, valid_from=day(-10), valid_until=day(30),
    is_active=True, note="九折券", created_at=day(-10))
ins("coupon_codes", id=2, code="FLAT5", kind="all",
    discount_type="fixed", value=5, min_amount=50, max_discount=0,
    realm_id=None, plan_id=None, max_uses=0, use_count=0,
    per_user_limit=0, valid_from=day(-10), valid_until=day(30),
    is_active=True, note="", created_at=day(-10))
ins("coupon_codes", id=3, code="DEAD20", kind="subscription",
    discount_type="percent", value=20, min_amount=0, max_discount=0,
    realm_id=None, plan_id=None, max_uses=10, use_count=0,
    per_user_limit=0, valid_from=day(-10), valid_until=day(30),
    is_active=False, note="已停用", created_at=day(-10))
ins("coupon_codes", id=4, code="FUTURE30", kind="subscription",
    discount_type="percent", value=30, min_amount=0, max_discount=0,
    realm_id=None, plan_id=None, max_uses=10, use_count=0,
    per_user_limit=0, valid_from=day(10), valid_until=day(30),
    is_active=True, note="", created_at=day(-10))
ins("coupon_usages", id=1, coupon_id=1, user_id=4, order_id="ord-001",
    kind="subscription", status="consumed", list_price=360,
    discount_amount=36, paid_amount=324, created_at=day(-5),
    closed_at=day(-5, 11))
ins("coupon_usages", id=2, coupon_id=2, user_id=5, order_id="ord-pending",
    kind="subscription", status="reserved", list_price=120,
    discount_amount=5, paid_amount=115, created_at=day(-1))
ins("coupon_usages", id=3, coupon_id=1, user_id=5, order_id="ord-x",
    kind="subscription", status="released", list_price=120,
    discount_amount=12, paid_amount=108, created_at=day(-6),
    closed_at=day(-6, 12))

# ---- 订阅订单 ----
ins("subscription_orders", id=1, order_id="ord-001", user_id=4, plan_id=2,
    item_name="Global 家庭版", kind="subscription", list_price=360,
    discount_amount=36, amount=324, status="paid", coupon_usage_id=1,
    days_granted=30, subscription_id=1, payment_method="yipay",
    created_at=day(-5), paid_at=day(-5, 11))
ins("subscription_orders", id=2, order_id="ord-002", user_id=5, plan_id=1,
    item_name="Global 国际版", kind="subscription", list_price=120,
    discount_amount=0, amount=120, status="paid",
    days_granted=30, subscription_id=2, payment_method="wallet",
    created_at=day(-4), paid_at=day(-4, 11))
ins("subscription_orders", id=7, order_id="ord-007", user_id=6, plan_id=1,
    item_name="Global 国际版", kind="subscription", list_price=120,
    discount_amount=0, amount=120, status="pending",
    days_granted=30, payment_method="yipay", created_at=day(-1))
ins("subscription_orders", id=3, order_id="ord-003", user_id=4, plan_id=1,
    item_name="Global 国际版", kind="subscription", list_price=120,
    discount_amount=0, amount=120, status="pending", created_at=day(-1))
ins("subscription_orders", id=4, order_id="ord-004", user_id=6, plan_id=1,
    item_name="Global 国际版", kind="subscription", list_price=120,
    discount_amount=0, amount=120, status="refunded",
    created_at=day(-20), paid_at=day(-20, 11), refunded_at=day(-19),
    refund_reason="不想要了")
ins("subscription_orders", id=5, order_id="ord-005", user_id=5, plan_id=1,
    item_name="Global 国际版", kind="subscription", list_price=120,
    discount_amount=0, amount=120, status="closed",
    created_at=day(-15), closed_at=day(-14))
ins("subscription_orders", id=6, order_id="ord-006", user_id=6, plan_id=5,
    item_name="备服套餐", kind="subscription", list_price=240,
    discount_amount=0, amount=240, status="paid",
    created_at=day(-3), paid_at=day(-3, 11))

# ---- 折扣权益 ----
ins("exchange_discount_credits", id=1, user_id=4, discount_pct=85,
    status="unused", expires_at=day(10), created_at=day(-3))
ins("exchange_discount_credits", id=2, user_id=4, discount_pct=90,
    status="used", expires_at=day(10), created_at=day(-4))
ins("exchange_discount_credits", id=3, user_id=5, discount_pct=80,
    status="unused", expires_at=day(-1), created_at=day(-4))

# ---- 钱包 ----
# S7：流水用真实 kind 与真实 SHA-256 哈希链（record_hash 列；
# S6 种子误传 entry_hash 被 ins() 静默过滤、链恒空，见 S7 规格
# §20 的 harness 勘误）。链公式与 wallet.py 一致：
# sha256(f"{uid}|{kind}|{amount:.2f}|{balance_after:.2f}|{ref or ''}|{prev or ''}")
import hashlib


def _chain(uid, kind, amount, balance_after, ref_id, prev):
    payload = f"{uid}|{kind}|{amount:.2f}|{balance_after:.2f}|{ref_id or ''}|{prev or ''}"
    return hashlib.sha256(payload.encode()).hexdigest()


_h1 = _chain(4, 'recharge', 600, 600, 'tp-001', '')
_h2 = _chain(4, 'subscription_purchase', -99.50, 500.50, 'ord-001', _h1)
_h3 = _chain(5, 'recharge', 20, 20, 'tp-002', '')
_h4 = _chain(4, 'admin_adjust', 10, 510.50, None, _h2)
ins("user_wallet_balances", user_id=4, balance=510.50, updated_at=day(-1))
ins("user_wallet_balances", user_id=5, balance=20.00, updated_at=day(-1))
ins("wallet_ledger", id=1, user_id=4, kind="recharge", amount=600,
    balance_after=600, ref_id="tp-001", note="在线充值",
    prev_hash="", record_hash=_h1, created_at=day(-3))
ins("wallet_ledger", id=2, user_id=4, kind="subscription_purchase",
    amount=-99.50, balance_after=500.50, ref_id="ord-001",
    note="购买订阅", prev_hash=_h1, record_hash=_h2,
    created_at=day(-2))
ins("wallet_ledger", id=3, user_id=5, kind="recharge", amount=20,
    balance_after=20, ref_id="tp-002", note="在线充值",
    prev_hash="", record_hash=_h3, created_at=day(-4))
ins("wallet_ledger", id=4, user_id=4, kind="admin_adjust", amount=10,
    balance_after=510.50, ref_id=None, note="管理员调整", operator_id=1,
    prev_hash=_h2, record_hash=_h4, created_at=day(-1))

ins("wallet_topup_orders", id=1, order_no="tp-001", user_id=4,
    amount_cny_fen=72000, credit_usd_fen=10000, amount_usd_fen=10000, rate_snapshot="7.242",
    status="paid",
    created_at=day(-3), paid_at=day(-3, 11))
ins("wallet_topup_orders", id=2, order_no="tp-002", user_id=5,
    amount_cny_fen=14400, credit_usd_fen=2000, amount_usd_fen=2000, rate_snapshot="7.242",
    status="pending",
    created_at=day(-1))

# ---- 礼品卡（registration_codes source=gift） ----
ins("registration_codes", id=201, code="GIFT-UNUSED-1", code_type=2,
    source="gift", reward_type="balance", balance_value=25,
    max_uses=1, use_count=0, is_active=True, created_by=4,
    created_at=day(-3), expires_at=day(30))
ins("registration_codes", id=202, code="GIFT-USED-1", code_type=2,
    source="gift", reward_type="balance", balance_value=25,
    max_uses=1, use_count=1, is_active=True, created_by=4,
    used_by="4", created_at=day(-3), expires_at=day(30))
ins("registration_codes", id=203, code="GIFT-EXPIRED-1", code_type=2,
    source="gift", reward_type="balance", balance_value=50,
    max_uses=1, use_count=0, is_active=True, created_by=4,
    created_at=day(-30), expires_at=day(-1))
ins("registration_codes", id=204, code="GIFT-OTHER-1", code_type=2,
    source="gift", reward_type="balance", balance_value=25,
    max_uses=1, use_count=0, is_active=True, created_by=5,
    created_at=day(-3), expires_at=day(30))

# ---- 邀请 ----
ins("invitation_codes", id=1, user_id=4, code="INVU4X", max_uses=0,
    use_count=2, is_active=True, reward_points=0, created_at=day(-9))
ins("invitation_codes", id=2, user_id=2, code="INVST2", max_uses=0,
    use_count=1, is_active=True, reward_points=0, created_at=day(-9))
ins("invitation_records", id=1, inviter_id=4, invitee_id=5,
    code_id=1, created_at=day(-4))
ins("invitation_records", id=2, inviter_id=4, invitee_id=6,
    code_id=1, created_at=day(-3))
ins("invitation_records", id=3, inviter_id=2, invitee_id=4,
    code_id=2, created_at=day(-5))
ins("invite_rebate_accruals", id=1, inviter_id=4, invitee_id=5,
    source="wallet_topup", source_ref="tp-001", paid_amount=200,
    rebate_amount=6.00, percent=5, status="credited",
    created_at=day(-3), credited_at=day(-3, 12))
ins("invite_rebate_accruals", id=2, inviter_id=4, invitee_id=6,
    source="subscription_order", source_ref="ord-006", paid_amount=240,
    rebate_amount=12.00, percent=5, status="pending", created_at=day(-3))
ins("invite_rebate_accruals", id=3, inviter_id=4, invitee_id=5,
    source="wallet_topup", source_ref="tp-001-b", paid_amount=100,
    rebate_amount=5.00, percent=5, status="credited",
    reversal_owed=True, created_at=day(-2), credited_at=day(-2, 12))
ins("invite_rebate_accruals", id=4, inviter_id=2, invitee_id=4,
    source="subscription_order", source_ref="ord-001", paid_amount=360,
    rebate_amount=18.00, percent=5, status="reversed",
    created_at=day(-5), credited_at=day(-5, 12), reversed_at=day(-4))
ins("invite_rebate_accruals", id=5, inviter_id=5, invitee_id=4,
    source="wallet_topup", source_ref="tp-009", paid_amount=60,
    rebate_amount=3.00, percent=5, status="credited",
    reversal_owed=True, created_at=day(-2), credited_at=day(-2, 12))
ins("invite_rebate_accruals", id=6, inviter_id=4, invitee_id=5,
    source="subscription_order", source_ref="ord-002", paid_amount=120,
    rebate_amount=6.00, percent=5, status="credited",
    created_at=day(-4), credited_at=day(-4, 12))
ins("invite_promoter_profiles", user_id=4, rebate_percent_override=8,
    is_disabled=False, note="头部推广", updated_at=day(-2),
    created_at=day(-9))
ins("invite_promoter_profiles", user_id=5, rebate_percent_override=None,
    is_disabled=True, note="", updated_at=day(-2), created_at=day(-9))
ins("invite_trial_codes", id=1, code="TRIAL1", creator_id=4, plan_id=1,
    days=7, status="pending", created_at=day(-2), expires_at=day(5))
ins("invite_trial_codes", id=2, code="TRIAL2", creator_id=4, plan_id=1,
    days=7, status="used", used_by=5, created_at=day(-4),
    used_at=day(-3), expires_at=day(3))
ins("invite_trial_codes", id=3, code="TRIAL3", creator_id=5, plan_id=None,
    days=3, status="pending", created_at=day(-9), expires_at=day(-1))
ins("invite_trial_codes", id=4, code="TRIAL4", creator_id=4, plan_id=2,
    days=14, status="expired", created_at=day(-20), expires_at=day(-10))
ins("invite_trial_grants", id=1, inviter_id=4, invitee_id=5,
    days=7, realm_id=1, code_id=2, created_at=day(-3))

# ---- 代理 ----
ins("agent_levels", id=1, name="金牌代理", discount_rate="0.8",
    sort_order=0, is_active=True, created_at=day(-10))
ins("agent_levels", id=2, name="银牌代理", discount_rate="0.9",
    sort_order=1, is_active=True, created_at=day(-10))
ins("agents", id=1, user_id=5, level_id=1, balance=500, is_active=True,
    note="主力代理", created_at=day(-9))
ins("agents", id=2, user_id=6, level_id=2, balance=0, is_active=False,
    note="", created_at=day(-9))
ins("agent_balance_logs", id=1, agent_id=1, kind="admin_adjust",
    amount=500, balance_after=500, note="初始充值", operator_id=1,
    created_at=day(-9))
ins("agent_balance_logs", id=2, agent_id=1, kind="purchase",
    amount=-576, balance_after=-76, note="进货", ref_id=1,
    created_at=day(-8))
ins("agent_purchases", id=1, agent_id=1, plan_id=2, plan_name="Global 家庭版",
    realm_id=1, code_type=2, quantity=2, face_value=360,
    discount_rate="0.8", unit_cost=288, total_cost=576, created_at=day(-8))
ins("registration_codes", id=301, code="AGENTCODE1", code_type=2,
    source="agent", agent_id=1, agent_purchase_id=1, max_uses=1,
    use_count=1, is_active=True, used_by="4", created_by=5,
    created_at=day(-8))

ins("agent_sales", id=1, agent_id=1, code_id=301, purchase_id=1,
    buyer_user_id=4, face_value=360, unit_cost=288, created_at=day(-7))
# ---- 团队 ----
GB = 1024 ** 3
ins("teams", id=1, name="一队", owner_id=4, status="active",
    plan_line="global", plan_traffic_gb=10000,
    plan_traffic_bytes=10000 * GB, plan_member_limit=100, plan_streams=2,
    plan_price_fen=10000, plan_started_at=day(-20),
    plan_expires_at=day(10), plan_period_anchor_day=20, created_at=day(-20))
ins("teams", id=2, name="二队", owner_id=6, status="pending_activation",
    plan_line="premium", plan_traffic_gb=5000,
    plan_traffic_bytes=5000 * GB, plan_member_limit=50, plan_streams=1,
    plan_price_fen=20000, plan_started_at=day(-2),
    plan_expires_at=day(28), plan_period_anchor_day=None,
    created_at=day(-2))
ins("teams", id=3, name="散队", owner_id=6, status="dissolved",
    plan_line="global", plan_traffic_gb=10000,
    plan_traffic_bytes=10000 * GB, plan_member_limit=100, plan_streams=0,
    plan_price_fen=10000, plan_started_at=day(-60),
    plan_expires_at=day(-30), plan_period_anchor_day=None,
    created_at=day(-60))
ins("team_members", id=1, team_id=1, user_id=4, role="owner",
    joined_at=day(-20))
ins("team_members", id=2, team_id=1, user_id=5, role="member",
    joined_at=day(-19))
ins("team_members", id=3, team_id=2, user_id=6, role="owner",
    joined_at=day(-2))
ins("team_members", id=4, team_id=2, user_id=7, role="member",
    joined_at=day(-2))
ins("team_members", id=5, team_id=1, user_id=9, role="member",
    joined_at=day(-2))
ins("team_orders", id=1, order_id="team-ord-1", team_id=1, user_id=4, line="global",
    traffic_gb=10000, months=1, streams=2, list_price_fen=10000,
    credit_fen=0, amount_fen=10000, status="paid", created_at=day(-20))

# ---- 流量 ----
ins("user_traffic_usage_daily", user_id=4, day=day(-1).date(),
    relay_bytes=1000, local_bytes=500, direct_plays=1)
ins("user_traffic_usage_daily", user_id=4, day=day(0).date(),
    relay_bytes=2000, local_bytes=0, direct_plays=0)
ins("user_traffic_usage_daily", user_id=5, day=day(-1).date(),
    relay_bytes=3000, local_bytes=0, direct_plays=2)
_anchor_day = day(-5).day
if _anchor_day <= today_sh.day:
    _pstart = today_sh.replace(day=_anchor_day).date()
else:
    _prev = today_sh.replace(day=1) - timedelta(days=1)
    _pstart = _prev.replace(day=_anchor_day).date()
ins("user_traffic_exchange_logs", id=1, user_id=4, kind="time_exchange",
    days_deducted=15, bytes_credited=53687091200,
    period_start=_pstart, period_end=_pstart + timedelta(days=30),
    created_at=day(-1))

# ---- 追更 / 提醒 / 工单 / 求片 ----
ins("emby_libraries", id=1, guid="lib-guid-1", name="电影库",
    collection_type="movies", kind="local", paths="/media/movies",
    mount_ids="", is_enabled=True, item_count=5)


def item(id, **kw):
    base = dict(id=id, guid=f"item-guid-{id}", library_id=1,
                created_at=day(-5), updated_at=day(-5), date_added=day(-5))
    base.update(kw)
    ins("emby_items", **base)


item(1, name="电影甲", item_type="movie", production_year=2024,
     duration_ticks=54000000000)
item(2, name="剧集甲", item_type="series", production_year=2023)
item(3, name="第 1 集", item_type="episode", series_id=2,
     duration_ticks=27000000000)
item(4, name="今日新片", item_type="movie", production_year=2025,
     date_added=day(0, 7), duration_ticks=36000000000)
item(5, name="下架片", item_type="movie", production_year=2020,
     deleted_at=day(-1), duration_ticks=36000000000)
ins("emby_series_follows", id=1, user_id=4, series_item_id=2,
    status="active", created_at=day(-3), updated_at=day(-3))
ins("emby_series_follows", id=2, user_id=5, series_item_id=2,
    status="cancelled", created_at=day(-4), updated_at=day(-2))
ins("emby_series_follows", id=3, user_id=6, series_item_id=1,
    status="active", created_at=day(-2), updated_at=day(-2))
ins("subscription_reminders", id=1, subscription_id=2, user_id=5,
    kind="7d", sent_at=day(-1))
ins("subscription_reminders", id=2, subscription_id=1, user_id=4,
    kind="1d", sent_at=day(-3))
ins("tickets", id=1, user_id=4, title="播放卡顿", status="open",
    created_at=day(-1))
ins("movie_requests", id=1, user_id=4, movie_name="想看的片", status="pending",
    created_at=day(-1))
ins("emby_playback_sessions", id=1, user_id=4, item_id=1,
    client_name="Rex", device_name="iPhone", is_paused=False,
    position_ticks=100000000, start_time=day(0, 9),
    last_update_at=day(0, 9, 30), ended_at=None)
ins("emby_playback_sessions", id=2, user_id=4, item_id=3,
    client_name="Rex", device_name="iPhone", is_paused=True,
    position_ticks=200000000, start_time=day(0, 8),
    last_update_at=day(0, 8, 30), ended_at=day(0, 8, 45))
ins("emby_playback_sessions", id=3, user_id=5, item_id=1,
    client_name="feflix", device_name="TV", is_paused=False,
    position_ticks=0, start_time=day(-2), last_update_at=day(-2),
    ended_at=day(-2, 11))
ins("emby_playback_sessions", id=4, user_id=5, item_id=3,
    client_name="feflix", device_name="TV", is_paused=False,
    position_ticks=0, start_time=day(-1), last_update_at=day(-1),
    ended_at=day(-1, 11))
ins("emby_playback_sessions", id=5, user_id=4, item_id=5,
    client_name="Rex", device_name="iPhone", is_paused=False,
    position_ticks=0, start_time=day(-1), last_update_at=day(-1),
    ended_at=day(-1, 11))
ins("emby_user_media_data", user_id=4, item_id=1, played=True,
    play_count=1)
ins("mount_credentials", id=1, scope="user", owner_user_id=4,
    status="active", created_at=day(-9))
ins("mount_credentials", id=2, scope="user", owner_user_id=5,
    status="active", created_at=day(-9))
ins("user_storage_bindings", id=1, user_id=4, provider="drive",
    status="expired", account_label="我的谷歌盘", credential_id=1, created_at=day(-9))
ins("user_storage_bindings", id=2, user_id=5, provider="pan115",
    status="active", account_label="115盘", credential_id=2, created_at=day(-9))

# ---- 转存队列 ----
ins("emby_transfer_jobs", id=1, item_id=1, trigger="auto", status="pending",
    created_at=day(-1))
ins("emby_transfer_jobs", id=2, item_id=1, trigger="auto", status="running",
    created_at=day(-1))
ins("emby_transfer_jobs", id=3, item_id=2, trigger="manual", status="done",
    created_at=day(-2))
ins("emby_transfer_jobs", id=4, item_id=2, trigger="auto", status="failed",
    error_kind="network", error_detail="超时了", created_at=day(-2))
ins("emby_transfer_jobs", id=5, item_id=3, trigger="auto", status="failed",
    error_kind="ops_cancelled", error_detail="运维取消", created_at=day(-2))
ins("emby_transfer_jobs", id=6, item_id=3, trigger="auto", status="failed",
    error_kind=None, error_detail="", created_at=day(-3))

# ---- 配置 ----
cfg("payment_partner_id", "2088")
cfg("payment_partner_key", "secretkey123")
cfg("payment_gateway_url", "https://pay.example.com/submit")
cfg("payment_qqpay_enabled", "true")
cfg("hotlink_protection_enabled", "true")
cfg("hotlink_referer_ttl_seconds", "900")
cfg("hotlink_allowed_referers", "example.com, a.example.com")
cfg("items_dedup_cache_enabled", "true")
cfg("recharge_ratio", "1.5")
cfg("team_premium_enabled", "true")
cfg("expiry_reminder_days", "7,3,1")
cfg("invite_trial_enabled", "true")
cfg("invite_trial_days", "7")
cfg("invite_welfare_monthly_limit", "5")
cfg("invite_welfare_min_paid_fen", "1000")
cfg("invite_trial_plan_id", "1")
cfg("wallet_topup_rate_auto", "7.10")
cfg("wallet_topup_rate_fetched_at", datetime.now().isoformat())
cfg("coupon_reserve_hours", "48")

# Go 侧 bizcfg 启动把 schema 默认值落行（S3/S5a 家族键）；种子
# 预置同值，两库起点一致（Python 读这些键走默认值回落，不落行）。
cfg("auto_scan_enabled", "1")
cfg("auto_scan_time", "03:00")
cfg("chase_new_enabled", "1")
cfg("chase_new_interval", "10")
cfg("chase_new_libraries", "")
cfg("drive_direct_play_enabled", "true")
cfg("meta_sources_enabled", "1")
cfg("meta_sources_order",
    '["bangumi", "douban", "anilist", "tvmaze", "omdb", "tvdb", "tmdb"]')
cfg("meta_sources_prefer_chinese", "1")
cfg("tmdb_api_base", "")
cfg("tmdb_api_keys", "")
cfg("tmdb_image_base", "")
cfg("tmdb_key_cooldown_sec", "900")
cfg("tmdb_key_invalid_cooldown_sec", "21600")



# ---- S7 追加：兑换码夹具 ----
ins("registration_codes", id=401, code="BALCODE10", code_type=2,
    source="admin", reward_type="balance", balance_value=10,
    max_uses=1, use_count=0, is_active=True, created_by=1,
    created_at=day(-3), expires_at=day(30))
ins("registration_codes", id=402, code="SUBCODE30", code_type=2,
    source="admin", reward_type="subscription", days=30,
    max_uses=1, use_count=0, is_active=True, created_by=1,
    created_at=day(-3), expires_at=day(30))
ins("registration_codes", id=403, code="DISC85", code_type=2,
    source="admin", reward_type="discount", discount_pct=85,
    max_uses=1, use_count=0, is_active=True, created_by=1,
    created_at=day(-3), expires_at=day(30))
ins("registration_codes", id=404, code="NAMEDU2", code_type=2,
    source="admin", reward_type="balance", balance_value=7,
    target_username="user2", max_uses=1, use_count=0, is_active=True,
    created_by=1, created_at=day(-3), expires_at=day(30))
ins("registration_codes", id=405, code="BATCHA1", code_type=2,
    source="admin", reward_type="balance", balance_value=3,
    batch_id="batch-x7", batch_name="批次七", max_uses=1, use_count=0,
    is_active=True, created_by=1, created_at=day(-3),
    expires_at=day(30))
ins("registration_codes", id=406, code="BATCHB1", code_type=2,
    source="admin", reward_type="balance", balance_value=3,
    batch_id="batch-x7", batch_name="批次七", max_uses=1, use_count=0,
    is_active=True, created_by=1, created_at=day(-3),
    expires_at=day(30))
ins("registration_codes", id=407, code="EXPCODE1", code_type=2,
    source="admin", reward_type="balance", balance_value=3,
    max_uses=1, use_count=0, is_active=True, created_by=1,
    created_at=day(-30), expires_at=day(-1))
ins("registration_codes", id=408, code="USEDUP1", code_type=2,
    source="admin", reward_type="balance", balance_value=3,
    max_uses=1, use_count=1, is_active=True, created_by=1,
    created_at=day(-3), expires_at=day(30))
ins("registration_codes", id=409, code="HONEY-TRAP1", code_type=2,
    source="admin", reward_type="balance", balance_value=3,
    max_uses=1, use_count=0, is_active=True, created_by=1,
    created_at=day(-3), expires_at=day(30))
ins("registration_codes", id=410, code="REGONLY1", code_type=1,
    source="admin", reward_type="subscription", days=30,
    max_uses=1, use_count=0, is_active=True, created_by=1,
    created_at=day(-3), expires_at=day(30))
ins("registration_codes", id=411, code="WHITE1", code_type=3,
    source="admin", reward_type="subscription", days=0,
    max_uses=1, use_count=0, is_active=True, created_by=1,
    created_at=day(-3), expires_at=day(30))
ins("registration_codes", id=412, code="WALLETC1", code_type=2,
    source="admin", reward_type="balance", balance_value=5,
    max_uses=1, use_count=0, is_active=True, created_by=1,
    created_at=day(-3), expires_at=day(30))
ins("registration_codes", id=413, code="SUBFORWALLET", code_type=2,
    source="admin", reward_type="subscription", days=30,
    max_uses=1, use_count=0, is_active=True, created_by=1,
    created_at=day(-3), expires_at=day(30))

# ---- S7 追加：追剧单集与挂载 ----
ins("storage_mounts", id=1, name="主挂载", mount_type="drive",
    path="/mnt/main", created_at=day(-10), updated_at=day(-10))
item(6, name="第 2 集", item_type="episode", series_id=2,
     date_added=day(-1), file_path="/media/show/ep2.mkv",
     duration_ticks=27000000000)
item(7, name="第 3 集", item_type="episode", series_id=2,
     date_added=day(-1), file_path="115:/show/ep3.mkv",
     duration_ticks=27000000000)

# ---- S7 追加：站点与支付配置 ----
cfg("site_url", "https://www.example.com")
cfg("wallet_topup_fee_pct", "5")
cfg("wallet_topup_rate_buffer_pct", "2")


# ---- 序列推进：显式 id 入种后把各表 serial 序列推到 max(id)，
# 否则运行时 INSERT 撞 pkey（S7 首轮实测教训） ----
from sqlalchemy import text as _text

_SEQ_TABLES = [
    "web_users", "server_realms", "subscription_plans",
    "user_subscriptions", "coupon_codes", "coupon_usages",
    "subscription_orders", "exchange_discount_credits",
    "wallet_ledger", "wallet_topup_orders", "registration_codes",
    "code_redemptions", "code_batch_claims", "invitation_codes",
    "invitation_records", "invite_rebate_accruals",
    "invite_trial_codes", "invite_trial_grants", "agents",
    "agent_levels", "agent_balance_logs", "agent_purchases",
    "agent_sales", "teams", "team_members", "team_orders",
    "user_traffic_exchange_logs", "emby_libraries", "emby_items",
    "emby_series_follows", "subscription_reminders", "tickets",
    "movie_requests", "emby_playback_sessions", "mount_credentials",
    "user_storage_bindings", "emby_transfer_jobs", "storage_mounts",
    "system_configs", "admin_logs", "station_messages",
]
with engine.begin() as conn:
    for _t in _SEQ_TABLES:
        if _t not in md:
            continue
        conn.execute(_text(
            "SELECT setval(pg_get_serial_sequence('" + _t + "', 'id'), "
            "COALESCE((SELECT MAX(id) FROM \"" + _t + "\"), 1))"))
print("s7 seed done")


