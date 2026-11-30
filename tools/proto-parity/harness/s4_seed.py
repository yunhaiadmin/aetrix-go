"""S4 对拍夹具种子：在 proto_seed + s2_seed + s3_seed 之上叠 S4 所需行。

- reset_s4_state()：写面对拍的「重置」函数，每条写用例跑旧/新两边
  之前各调一次，把 S4 会写到的表恢复到种子态：
  emby_playback_sessions / share_guard_events / station_messages /
  panel_activity / emby_transfer_variants 全部清空；六枚常用令牌
  （admin/user/user2/super/operator/viewer）的 is_revoked 复位为
  false（夹具自带的已吊销/过期令牌不动——它们是 S1/S2 的 401 夹具）；
  守卫五键按 env 写回（S4_GUARD_*，默认全 off）；S3 的 UMD/片段/
  配置态经 reset_s3_state 恢复。
- 权益：S4_ENTITLEMENT=1 时给用户 3 预置套餐（plan id 900，
  entitlements={"concurrent_streams": 1}）+ active 订阅
  （end_date 固定 2030-01-01，便于重置后字节一致）；默认不置。
"""
import datetime
import hashlib
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

from backend.database import Base, engine, SessionLocal
import backend.models as bm  # noqa: F401
from backend.emby_server import models as em

from s3_seed import reset_s3_state, ensure_s3_users

# S4 用例会登出吊销的令牌明文（复位时只动这六枚）。
S4_TOKENS = [
    "proto-token-admin",
    "proto-token-user",
    "proto-token-user2",
    "proto-token-super",
    "proto-token-operator",
    "proto-token-viewer",
]

GUARD_KEYS = {
    "share_concurrent_action": os.environ.get("S4_GUARD_CONCURRENT", "off"),
    "share_concurrent_limit": os.environ.get("S4_GUARD_LIMIT", "2"),
    "share_travel_action": os.environ.get("S4_GUARD_TRAVEL", "off"),
    "share_travel_window_minutes": os.environ.get("S4_GUARD_WINDOW", "30"),
    "share_guard_retention_days": os.environ.get("S4_GUARD_RETENTION", "90"),
}


def reset_s4_state(db):
    """把 S4 会写到的表恢复到种子态（不提交，调用方决定）。"""
    db.query(em.PlaybackSession).delete()
    db.query(bm.ShareGuardEvent).delete()
    db.query(bm.StationMessage).delete()
    db.query(bm.PanelActivity).delete()
    db.query(em.TransferVariant).delete()
    db.flush()
    # 六枚常用令牌复位（夹具自带的已吊销/过期令牌不动）。
    digests = [hashlib.sha256(t.encode()).hexdigest() for t in S4_TOKENS]
    db.query(em.EmbyApiToken).filter(
        em.EmbyApiToken.token.in_(digests)).update(
        {em.EmbyApiToken.is_revoked: False}, synchronize_session=False)
    db.flush()
    # 守卫五键按 env 写回。
    for key, value in GUARD_KEYS.items():
        db.query(bm.SystemConfig).filter(
            bm.SystemConfig.key == key).delete()
        db.add(bm.SystemConfig(key=key, value=value))
    db.flush()
    # 权益（run 级，S4_ENTITLEMENT=1 时预置；重置时原样重建）。
    db.query(bm.UserSubscription).filter(
        bm.UserSubscription.user_id == 3,
        bm.UserSubscription.plan_id == 900).delete()
    db.query(bm.SubscriptionPlan).filter(
        bm.SubscriptionPlan.id == 900).delete()
    db.flush()
    if os.environ.get("S4_ENTITLEMENT", "0") == "1":
        db.add(bm.SubscriptionPlan(
            id=900, name="proto-entitlement", price=0, duration_days=30,
            entitlements={"concurrent_streams": 1}))
        db.flush()
        db.add(bm.UserSubscription(
            user_id=3, plan_id=900, status="active",
            start_date=datetime.datetime(2026, 1, 1),
            end_date=datetime.datetime(2030, 1, 1)))
        db.flush()
    # S3 态（UMD/片段/配置/Redis 扫描桥三键）。
    reset_s3_state(db)


def main():
    Base.metadata.create_all(bind=engine)
    db = SessionLocal()
    try:
        # 顺序关键：先清 S4 行 + S3 态（会话/守卫事件/站内信/UMD
        # 全清），再删 users 5/6/7——上一用例若给 viewer/super/
        # operator 留了会话行，先删用户会撞
        # emby_playback_sessions_user_id_fkey（第 1 轮
        # delete-own-as-viewer 起连锁失败即为此因）。
        reset_s4_state(db)
        ensure_s3_users(db)
        db.commit()
        print("s4 seed ok")
    finally:
        db.close()


if __name__ == "__main__":
    main()
