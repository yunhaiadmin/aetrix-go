"""S5 对拍夹具种子（第 5 步）：在 proto_seed + s2_seed 之上补 S5
可变态——用户矩阵（订阅/团队/子账号）、套餐、挂载、绑定、转存
变体/任务、流量账、S5 条目与轨道。每条用例前由 s5_parity 重置
（本脚本幂等：清自有行再写基线），保证新旧两侧同起点。

轮级配置走 env（run-proto-parity-s5.sh 导出，轮内不变）：
  S5_SUB_REQUIRED   subscription_required 配置行（缺省删行=默认开）
  S5_RELAY_ENABLED  drive_relay_enabled 配置行（缺省删行）
  S5_FALLBACK       usercopy_quota_relay_fallback_enabled（缺省删行）
  S5_LICENSE_MODE   none|code|token|expired（授权闸轮用）
  S5_TRAFFIC_OFF    =1 时 traffic_enforce_enabled=false

用户矩阵（id 101+，令牌 proto-token-s5-<id>）：
  101 无订阅 / 102 有效订阅(套餐902) / 103 过期订阅 / 104 团队长
  (active) / 105 团队成员 / 106 子账号(父102) / 107 子账号(父101)
  108 staff 无订阅 / 109 staff 有订阅 / 110 团队长(待开通)
  111 已解散团队长+active 团队成员 / 112 有效订阅+流量用尽
  113 子账号(父106,根102) / 114 他服(realm2)订阅
"""
import base64
import hashlib
import json
import os
import sys
from datetime import datetime, timedelta

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from backend.database import Base, engine, SessionLocal
import backend.models as bm
from backend.emby_server import models as em

NOW = datetime.now()
DAY = timedelta(days=1)

USER_IDS = list(range(101, 115))
ITEM_IDS = [501, 502, 503, 504, 505, 506, 507, 508, 510, 511, 513,
            541, 542]

# 授权闸测试密钥（Ed25519，固定种子派生，仅夹具用）。
LICENSE_PRIV_SEED = bytes(range(32))
LICENSE_CODE = "S5TESTCODE"
LICENSE_DOMAIN = "parity.local"


def _license_token(expires_delta_days):
    from cryptography.hazmat.primitives.asymmetric.ed25519 import (
        Ed25519PrivateKey)
    from cryptography.hazmat.primitives import serialization
    priv = Ed25519PrivateKey.from_private_bytes(LICENSE_PRIV_SEED)
    pub_raw = priv.public_key().public_bytes(
        serialization.Encoding.Raw, serialization.PublicFormat.Raw)
    with open("/data/home/proto-fixture/license_pub.txt", "w") as f:
        f.write(base64.b64encode(pub_raw).decode())
    payload = {
        "code": LICENSE_CODE,
        "domain": LICENSE_DOMAIN,
        "tier": "pro",
        "grace_days": 7,
        "expires_at": (NOW + timedelta(days=expires_delta_days)).strftime(
            "%Y-%m-%dT%H:%M:%SZ"),
    }
    canonical = json.dumps(payload, sort_keys=True,
                           separators=(",", ":"), ensure_ascii=False)
    sig = priv.sign(canonical.encode())
    return json.dumps({"license": payload,
                       "signature": base64.b64encode(sig).decode()})


def _set_config(db, key, value):
    db.query(bm.SystemConfig).filter(bm.SystemConfig.key == key).delete()
    if value is not None:
        db.add(bm.SystemConfig(key=key, value=value))


def main():
    Base.metadata.create_all(bind=engine)
    db = SessionLocal()
    try:
        # ---- 清自有行 ----
        db.query(em.EmbyApiToken).filter(
            em.EmbyApiToken.user_id.in_(USER_IDS)).delete(
            synchronize_session=False)
        db.query(em.UserMediaData).filter(
            em.UserMediaData.user_id.in_(USER_IDS)).delete(
            synchronize_session=False)
        from sqlalchemy import text as _text
        for tbl in ("drive_play_access_events", "transfer_decision_rounds",
                    "emby_direct_issue_logs"):
            db.execute(_text(f"DELETE FROM {tbl}"))
        db.query(em.PlaybackDeliveryPlan).delete(synchronize_session=False)
        db.query(em.PlaybackSession).delete(synchronize_session=False)
        db.query(em.TransferJob).delete(synchronize_session=False)
        db.query(em.TransferVariant).delete(synchronize_session=False)
        db.query(em.UserStorageBinding).filter(
            em.UserStorageBinding.user_id.in_(USER_IDS)).delete(
            synchronize_session=False)
        db.query(em.TrafficUsageDaily).delete(synchronize_session=False)
        db.query(em.TrafficExchangeLog).delete(synchronize_session=False)
        db.query(em.MediaStream).filter(
            em.MediaStream.item_id.in_(ITEM_IDS)).delete(
            synchronize_session=False)
        db.query(em.MediaItem).filter(
            em.MediaItem.id.in_(ITEM_IDS)).delete(synchronize_session=False)
        db.query(bm.TeamMember).delete(synchronize_session=False)
        db.query(bm.Team).delete(synchronize_session=False)
        db.query(bm.UserSubscription).delete(synchronize_session=False)
        db.query(bm.SubscriptionPlan).filter(
            bm.SubscriptionPlan.id.in_([901, 902])).delete(
            synchronize_session=False)
        db.query(bm.WebUser).filter(bm.WebUser.id.in_(USER_IDS)).delete(
            synchronize_session=False)
        if os.environ.get("S5_PRECLEAN"):
            db.commit()
            print("s5 preclean ok")
            return
        db.query(em.StorageMount).filter(
            em.StorageMount.id.in_([1, 2, 3])).delete(
            synchronize_session=False)
        db.flush()

        # ---- 服（realm 1 默认服 + realm 2 他服） ----
        for rid, slug in ((1, "main"), (2, "other")):
            if not db.query(bm.ServerRealm).filter(
                    bm.ServerRealm.id == rid).first():
                db.add(bm.ServerRealm(id=rid, slug=slug,
                                      name=f"服{rid}", is_active=True))
        db.flush()

        # ---- 用户矩阵 ----
        def user(uid, **kw):
            base = dict(id=uid, username=f"s5user{uid}", password_hash="x",
                        emby_username=f"s5user{uid}-emby", is_active=True,
                        is_staff=False)
            base.update(kw)
            return bm.WebUser(**base)

        db.add_all([
            user(101), user(102), user(103), user(104), user(105),
            user(106, parent_user_id=102),
            user(107, parent_user_id=101),
            user(108, is_staff=True),
            user(109, is_staff=True),
            user(110), user(111), user(112),
            user(113, parent_user_id=106),
            user(114),
        ])
        db.flush()
        for uid in USER_IDS:
            plain = f"proto-token-s5-{uid}"
            db.add(em.EmbyApiToken(
                token=hashlib.sha256(plain.encode()).hexdigest(),
                user_id=uid, device_id="proto-parity", app_name="Parity",
                app_version="1.0", is_revoked=False, expires_at=None))

        # ---- 套餐 + 订阅 ----
        db.add_all([
            bm.SubscriptionPlan(id=901, name="S5基础", price=1,
                                duration_days=30, entitlements={},
                                is_active=True),
            bm.SubscriptionPlan(id=902, name="S5家庭", price=3,
                                duration_days=30, is_active=True,
                                entitlements={"sub_account_limit": 2,
                                              "monthly_traffic_bytes": 1000}),
        ])
        db.flush()

        def sub(uid, plan, realm, end_delta):
            return bm.UserSubscription(
                user_id=uid, plan_id=plan, realm_id=realm, status="active",
                start_date=NOW - 10 * DAY, end_date=NOW + end_delta)

        db.add_all([
            sub(102, 902, 1, 20 * DAY),
            sub(103, 901, 1, -1 * DAY),      # 已过期（按 end_date 现算）
            sub(109, 901, 1, 20 * DAY),
            sub(112, 902, 1, 20 * DAY),
            sub(114, 901, 2, 20 * DAY),      # 他服订阅
        ])
        db.flush()

        # ---- 团队 ----
        db.add_all([
            bm.Team(id=61, name="S5团队", owner_id=104, status="active",
                    plan_started_at=NOW - 5 * DAY,
                    plan_expires_at=NOW + 20 * DAY),
            bm.Team(id=62, name="S5待开通", owner_id=110,
                    status="pending_activation",
                    plan_expires_at=NOW + 20 * DAY),
            bm.Team(id=63, name="S5已解散", owner_id=111, status="dissolved",
                    plan_expires_at=NOW + 20 * DAY),
        ])
        db.flush()
        db.add_all([
            bm.TeamMember(team_id=61, user_id=105, role="member"),
            bm.TeamMember(team_id=61, user_id=111, role="member"),
        ])
        db.flush()

        # ---- 挂载 ----
        db.add_all([
            em.StorageMount(id=1, name="s5drive", mount_type="drive", path="drive:maindrive",
                            config="{}", is_enabled=True),
            em.StorageMount(id=2, name="s5local", mount_type="local", path="/media",
                            config="{}", is_enabled=True),
            em.StorageMount(id=3, name="s5pan115", mount_type="115", path="115:root",
                            config="{}", is_enabled=True),
        ])
        db.flush()

        # ---- 绑定（102 有 drive 绑定；其余无） ----
        # 凭据行只作外键占位（密封内容为空，Go/Python 两边都解不开，
        # 与生产凭据不可用时的终态一致）。
        if not db.query(em.MountCredential).filter(
                em.MountCredential.id == 1).first():
            db.add(em.MountCredential(id=1, scope="user",
                                      owner_user_id=102, status="active"))
            db.flush()
        db.add(em.UserStorageBinding(
            id=71, user_id=102, provider="drive", credential_id=1,
            account_label="s5drive", status="active"))
        db.flush()

        # ---- 条目 ----
        def item(iid, guid, lib, itype, name, **kw):
            return em.MediaItem(id=iid, guid=guid, library_id=lib,
                                item_type=itype, name=name, **kw)

        db.add_all([
            item(501, "s5-501", 1, "movie", "S5本地片",
                 file_path="/media/s5/local.mkv", container="mkv",
                 size=3_600_000_000, duration_ticks=36_000_000_000,
                 video_codec="h264", audio_codec="aac",
                 probe_status="done", last_probed_at=NOW - 30 * DAY),
            item(502, "s5-502", 1, "movie", "S5挂载片",
                 file_path="mount://1/film502.mkv", drive_file_id="FID502",
                 container="mkv", size=7_200_000_000,
                 duration_ticks=72_000_000_000, video_codec="h264",
                 audio_codec="aac", probe_status="done",
                 last_probed_at=NOW - 30 * DAY),
            item(503, "s5-503", 1, "movie", "S5直链片",
                 file_path="/media/s5/f503.mkv", drive_file_id="FID503",
                 container="mkv", size=1_800_000_000,
                 duration_ticks=18_000_000_000, video_codec="h264",
                 audio_codec="aac", probe_status="done",
                 last_probed_at=NOW - 30 * DAY),
            item(504, "s5-504", 2, "series", "S5剧",
                 tmdb_id="5501"),
            item(541, "s5-541", 2, "episode", "S5剧 S1E1",
                 series_id=504, season_number=1, episode_number=1,
                 file_path="/media/s5/e1.mkv", container="mkv",
                 duration_ticks=18_000_000_000, video_codec="h264",
                 probe_status="done", last_probed_at=NOW - 30 * DAY),
            item(542, "s5-542", 2, "episode", "S5剧 S1E2",
                 series_id=504, season_number=1, episode_number=2,
                 file_path="/media/s5/e2.mkv", container="mkv",
                 duration_ticks=18_000_000_000, video_codec="h264",
                 probe_status="done", last_probed_at=NOW - 30 * DAY),
            item(505, "s5-505", 1, "movie", "S5无路径片"),
                 # file_path 留空
            item(506, "s5-506", 1, "movie", "S5副本片",
                 file_path="/media/s5/f506.mkv", drive_file_id="FID506",
                 container="mkv", duration_ticks=18_000_000_000,
                 video_codec="h264", probe_status="done",
                 last_probed_at=NOW - 30 * DAY),
            item(507, "s5-507", 1, "movie", "S5转存中片",
                 file_path="/media/s5/f507.mkv", drive_file_id="FID507",
                 container="mkv", duration_ticks=18_000_000_000,
                 video_codec="h264", probe_status="done",
                 last_probed_at=NOW - 30 * DAY),
            item(508, "s5-508", 1, "movie", "S5自带盘片",
                 file_path="byos://71/owned.mkv", drive_file_id="FID508",
                 container="mkv", duration_ticks=18_000_000_000,
                 video_codec="h264", probe_status="done",
                 last_probed_at=NOW - 30 * DAY),
            item(510, "s5-510", 1, "movie", "S5版本片",
                 tmdb_id="5510", file_path="/media/s5/v1.mkv",
                 container="mkv", size=4_000_000_000,
                 duration_ticks=36_000_000_000, video_codec="hevc",
                 height=2160, width=3840, media_source="BluRay",
                 probe_status="done", last_probed_at=NOW - 30 * DAY),
            item(511, "s5-511", 1, "movie", "S5版本片",
                 tmdb_id="5510", file_path="/media/s5/v2.mkv",
                 container="mkv", size=2_000_000_000,
                 duration_ticks=36_000_000_000, video_codec="h264",
                 height=1080, width=1920, media_source="WEB-DL",
                 probe_status="done", last_probed_at=NOW - 30 * DAY),
            item(513, "s5-513", 1, "movie", "S5一一五片",
                 file_path="mount://3/f513.mkv", drive_file_id="FID513",
                 container="mkv", duration_ticks=18_000_000_000,
                 video_codec="h264", probe_status="done",
                 last_probed_at=NOW - 30 * DAY),
        ])
        db.flush()

        # 501 三轨（视频/音频/外挂字幕）——字幕走 DeliveryUrl 补尾。
        db.add_all([
            em.MediaStream(item_id=501, stream_index=0, stream_type="Video",
                           codec="h264", is_default=True),
            em.MediaStream(item_id=501, stream_index=1, stream_type="Audio",
                           codec="aac", is_default=True),
            em.MediaStream(item_id=501, stream_index=2,
                           stream_type="Subtitle", codec="srt",
                           language="chi", is_external=True,
                           external_path="/media/s5/local.chi.srt"),
        ])
        # 102 已看完 541（剧级落集应落 542）。
        db.add(em.UserMediaData(user_id=102, item_id=541, played=True,
                                playback_position_ticks=0))
        db.flush()

        # ---- 转存变体/任务基线 ----
        db.add(em.TransferVariant(
            item_id=506, source_file_id="FID506",
            variant_file_id="COPYFID506", variant_drive_id="userdrive:102",
            owner_scope="user", owner_ref="102", status="ready", stale_count=0))
        db.add(em.TransferJob(
            item_id=507, trigger="playback", drive_id="maindrive",
            provider="drive", owner_scope="user", owner_ref="102",
            dest_drive_id="userdrive:102", status="pending", attempts=0))
        db.flush()

        # ---- 流量账（112 本周期已用 2000 > 套餐 1000） ----
        db.add(em.TrafficUsageDaily(user_id=112, day=NOW.date(),
                                    relay_bytes=2000, local_bytes=0))
        db.flush()

        # ---- 轮级配置 ----
        _set_config(db, "play_inline_transfer_enabled", "false")
        _set_config(db, "subscription_required",
                    os.environ.get("S5_SUB_REQUIRED") or None)
        _set_config(db, "subscription_gate_message", None)
        _set_config(db, "drive_relay_enabled",
                    os.environ.get("S5_RELAY_ENABLED") or None)
        _set_config(db, "usercopy_quota_relay_fallback_enabled",
                    os.environ.get("S5_FALLBACK") or None)
        _set_config(db, "traffic_enforce_enabled",
                    "false" if os.environ.get("S5_TRAFFIC_OFF") else None)
        mode = os.environ.get("S5_LICENSE_MODE", "none")
        if mode == "none":
            _set_config(db, "license_code", None)
            _set_config(db, "license_domain", None)
            _set_config(db, "license_token", None)
        else:
            _set_config(db, "license_code", LICENSE_CODE)
            _set_config(db, "license_domain", LICENSE_DOMAIN)
            if mode == "code":
                _set_config(db, "license_token", None)
            elif mode == "token":
                _set_config(db, "license_token", _license_token(30))
            elif mode == "expired":
                _set_config(db, "license_token", _license_token(-30))
        db.commit()
        print("s5 seed ok, license_mode =", mode)
    finally:
        db.close()

    # Redis 清场（pi 缓存/探针缓存跨用例不串）。
    try:
        import redis as redis_lib
        redis_lib.Redis.from_url(
            os.environ.get("REDIS_URL", "redis://127.0.0.1:16399/0")
        ).flushdb()
    except Exception as exc:  # noqa: BLE001
        print("s5 seed redis flush skipped:", exc)


if __name__ == "__main__":
    main()
