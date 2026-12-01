"""S7 对拍夹具种子（第 5 步流面收口）。

在 proto/s2/s5/s6 种子之上补 S7 可变态：本地文件条目、rclone
挂载条目（假 rcd 在 127.0.0.1:18099）、Drive 条目、字幕轨
（外挂 srt/ass/vtt + ffmpeg 内封 subrip + PGS 行）、转存变体、
路径策略行。媒体文件由本脚本写进 S7_MEDIA_DIR（缺省
~/workspace/.parity-s7/media），两边服务读同一份文件。

用户矩阵（id 201+，令牌 s7-token-<name>）：
  201 alice 有效订阅 / 202 bob 无订阅 / 203 carol staff 无订阅
  204 dave 有效订阅 + drive 绑定 + 本人副本变体
  205 erin 有效订阅 + 流量用尽
挂载：61 rclone(rc→假上游) / 62 drive / 63 local / 64 rclone 禁用
条目：701 本地 / 702 挂载带 fid / 703 挂载无 fid / 704 挂载本地
  705 drive / 706 strm / 707 外挂字幕 / 708 内封字幕 / 709 无路径
  711 本人副本 / 712 转存中 / 713 byos / 714 受限目录
  715 无 container（扩展名推导） / 716 未知扩展名 / 717 源隐藏
"""
import hashlib
import os
import subprocess
import sys
from datetime import datetime, timedelta

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

from backend.database import Base, engine, SessionLocal
import backend.models as bm
from backend.emby_server import models as em

from s7_media import write_media_file

NOW = datetime.now()
DAY = timedelta(days=1)
MEDIA_DIR = os.environ.get(
    "S7_MEDIA_DIR",
    os.path.expanduser("~/workspace/.parity-s7/media"))
FAKE_RCD = os.environ.get("S7_FAKE_RCD", "http://127.0.0.1:18099")

USER_IDS = [201, 202, 203, 204, 205]
ITEM_IDS = [701, 702, 703, 704, 705, 706, 707, 708, 709, 711, 712,
            713, 714, 715, 716, 717]
TOKENS = {201: "s7-token-alice", 202: "s7-token-bob",
          203: "s7-token-carol", 204: "s7-token-dave",
          205: "s7-token-erin"}

LOCAL_SIZE = 1500000
MNT_SIZE = 800000


def _set_config(db, key, value):
    db.query(bm.SystemConfig).filter(bm.SystemConfig.key == key).delete()
    if value is not None:
        db.add(bm.SystemConfig(key=key, value=value))


def _write_media():
    os.makedirs(os.path.join(MEDIA_DIR, "mntroot", "movies"),
                exist_ok=True)
    os.makedirs(os.path.join(MEDIA_DIR, "subs"), exist_ok=True)
    # 媒体文件只写一次：FileResponse/serve_file 的 ETag 与
    # Last-Modified 都由 mtime 派生，每轮重写会让两边快照时刻的
    # mtime 不同、头比对假阳性（A 轮实测教训）。
    for path, size in (
            (os.path.join(MEDIA_DIR, "local1.mkv"), LOCAL_SIZE),
            (os.path.join(MEDIA_DIR, "mntroot", "movies",
                          "loc1.mkv"), MNT_SIZE)):
        if not (os.path.exists(path) and
                os.path.getsize(path) == size):
            write_media_file(path, size)
    # 外挂字幕：srt（GBK 编码 + CRLF）/ ass / vtt。
    srt_text = (
        "1\r\n00:00:01,000 --> 00:00:02,500\r\n你好，世界\r\n\r\n"
        "2\r\n00:00:03,000 --> 00:00:04,000\r\n第二行字幕\r\n\r\n")
    with open(os.path.join(MEDIA_DIR, "subs", "sub1.srt"), "wb") as fh:
        fh.write(srt_text.encode("gbk"))
    ass_text = (
        "[Script Info]\r\nTitle: s7\r\n\r\n"
        "[Events]\r\n"
        "Format: Layer, Start, End, Style, Name, MarginL, MarginR, "
        "MarginV, Effect, Text\r\n"
        "Dialogue: 0,0:00:01.00,0:00:02.50,Default,,0,0,0,,"
        "{\\i1}斜体{\\i0}第一行\\N次行\r\n"
        "Dialogue: 0,0:00:05.00,0:00:06.00,Default,,0,0,0,,第二句\r\n")
    with open(os.path.join(MEDIA_DIR, "subs", "sub1.ass"), "wb") as fh:
        fh.write(ass_text.encode("utf-8"))
    vtt_text = (
        "WEBVTT\n\nNOTE 这是注释块\n\n"
        "1\n00:00:01.000 --> 00:00:02.500\n第一句\n\n"
        "00:00:03.000 --> 00:00:04.000\n第二句\n")
    with open(os.path.join(MEDIA_DIR, "subs", "sub1.vtt"), "wb") as fh:
        fh.write(vtt_text.encode("utf-8"))
    # 内封字幕小 mkv（ffmpeg 造：黑视频 + subrip 轨）。
    emb_srt = os.path.join(MEDIA_DIR, "subs", "emb.srt")
    with open(emb_srt, "w", encoding="utf-8") as fh:
        fh.write("1\n00:00:00,500 --> 00:00:01,500\n内封第一句\n\n"
                 "2\n00:00:02,000 --> 00:00:03,000\n内封第二句\n")
    emb_path = os.path.join(MEDIA_DIR, "emb1.mkv")
    if not os.path.exists(emb_path):
        subprocess.run(
            ["ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
             "-f", "lavfi", "-i", "color=black:s=64x64:d=4:r=5",
             "-i", emb_srt, "-c:v", "libx264", "-c:s", "srt",
             "-shortest", emb_path],
            check=True)


def main():
    _write_media()
    Base.metadata.create_all(bind=engine)
    db = SessionLocal()
    try:
        from sqlalchemy import text as _text
        db.query(em.EmbyApiToken).filter(
            em.EmbyApiToken.user_id.in_(USER_IDS)).delete(
            synchronize_session=False)
        for tbl in ("drive_play_access_events",):
            db.execute(_text(f"DELETE FROM {tbl}"))
        db.query(em.PlaybackDeliveryPlan).delete(synchronize_session=False)
        db.query(em.TransferJob).delete(synchronize_session=False)
        db.query(em.TransferVariant).delete(synchronize_session=False)
        db.query(em.UserStorageBinding).filter(
            em.UserStorageBinding.user_id.in_(USER_IDS)).delete(
            synchronize_session=False)
        db.query(em.TrafficUsageDaily).filter(
            em.TrafficUsageDaily.user_id.in_(USER_IDS)).delete(
            synchronize_session=False)
        db.query(em.MediaStream).filter(
            em.MediaStream.item_id.in_(ITEM_IDS)).delete(
            synchronize_session=False)
        db.query(em.MediaItem).filter(
            em.MediaItem.id.in_(ITEM_IDS)).delete(synchronize_session=False)
        db.query(bm.UserSubscription).filter(
            bm.UserSubscription.user_id.in_(USER_IDS)).delete(
            synchronize_session=False)
        db.query(bm.SubscriptionPlan).filter(
            bm.SubscriptionPlan.id.in_([961, 962])).delete(
            synchronize_session=False)
        db.query(bm.WebUser).filter(bm.WebUser.id.in_(USER_IDS)).delete(
            synchronize_session=False)
        db.query(em.StorageMount).filter(
            em.StorageMount.id.in_([61, 62, 63, 64])).delete(
            synchronize_session=False)
        db.execute(_text("DELETE FROM source_path_policies"))
        db.execute(_text("DELETE FROM library_sources"))
        db.execute(_text("DELETE FROM library_source_health"))
        db.flush()

        if not db.query(bm.ServerRealm).filter(
                bm.ServerRealm.id == 1).first():
            db.add(bm.ServerRealm(id=1, slug="main", name="主服",
                                  is_active=True))
        for lib_id, lib_name in ((1, "S7主库"), (7, "S7源隐藏库")):
            if not db.query(em.Library).filter(
                    em.Library.id == lib_id).first():
                db.add(em.Library(id=lib_id, guid=f"s7-lib-{lib_id}",
                                  name=lib_name, realm_id=1))
        db.flush()

        def user(uid, **kw):
            base = dict(id=uid, username=f"s7user{uid}",
                        password_hash="x",
                        emby_username=f"s7user{uid}-emby",
                        is_active=True, is_staff=False)
            base.update(kw)
            return bm.WebUser(**base)

        db.add_all([user(201), user(202), user(203, is_staff=True),
                    user(204), user(205)])
        db.flush()
        for uid, plain in TOKENS.items():
            db.add(em.EmbyApiToken(
                token=hashlib.sha256(plain.encode()).hexdigest(),
                user_id=uid, device_id="proto-parity", app_name="Parity",
                app_version="1.0", is_revoked=False, expires_at=None))

        db.add_all([
            bm.SubscriptionPlan(
                id=961, name="S7套餐", price=3, duration_days=30,
                is_active=True,
                entitlements={"monthly_traffic_bytes": 10 ** 15}),
            bm.SubscriptionPlan(
                id=962, name="S7小额套餐", price=3, duration_days=30,
                is_active=True,
                entitlements={"monthly_traffic_bytes": 1000}),
        ])
        db.flush()
        for uid, plan in ((201, 961), (204, 961), (205, 962)):
            db.add(bm.UserSubscription(
                user_id=uid, plan_id=plan, realm_id=1, status="active",
                start_date=NOW - 10 * DAY, end_date=NOW + 20 * DAY))
        db.flush()
        # erin 流量用尽（本周期已用 > 套餐 1000）。
        db.add(em.TrafficUsageDaily(user_id=205, day=NOW.date(),
                                    relay_bytes=5000, local_bytes=0))
        db.flush()

        import json as _json
        db.add_all([
            em.StorageMount(
                id=61, name="s7rcd", mount_type="rclone",
                path="rclone:fake:",
                config=_json.dumps({"mode": "rc", "rc_url": FAKE_RCD}),
                is_enabled=True),
            em.StorageMount(
                id=62, name="s7drive", mount_type="drive",
                path="drive:s7drive", config="{}", is_enabled=True),
            em.StorageMount(
                id=63, name="s7local", mount_type="local",
                path=os.path.join(MEDIA_DIR, "mntroot"),
                config="{}", is_enabled=True),
            em.StorageMount(
                id=64, name="s7rcd-off", mount_type="rclone",
                path="rclone:fake:",
                config=_json.dumps({"mode": "rc", "rc_url": FAKE_RCD}),
                is_enabled=False),
        ])
        db.flush()

        if not db.query(em.MountCredential).filter(
                em.MountCredential.id == 1).first():
            db.add(em.MountCredential(id=1, scope="user",
                                      owner_user_id=204, status="active"))
            db.flush()
        db.add(em.UserStorageBinding(
            id=771, user_id=204, provider="drive", credential_id=1,
            account_label="s7drive", status="active"))
        db.flush()

        def item(iid, guid, lib, name, **kw):
            return em.MediaItem(id=iid, guid=guid, library_id=lib,
                                item_type="movie", name=name, **kw)

        local1 = os.path.join(MEDIA_DIR, "local1.mkv")
        emb1 = os.path.join(MEDIA_DIR, "emb1.mkv")
        db.add_all([
            item(701, "s7-701", 1, "S7本地片", file_path=local1,
                 container="mkv", size=LOCAL_SIZE,
                 duration_ticks=36_000_000_000, video_codec="h264",
                 audio_codec="aac", probe_status="done",
                 last_probed_at=NOW - 30 * DAY),
            item(702, "s7-702", 1, "S7挂载片", container="mkv",
                 file_path="mount://61/movies/m1.mkv",
                 drive_file_id="MFID702", size=LOCAL_SIZE,
                 duration_ticks=36_000_000_000, video_codec="h264",
                 probe_status="done", last_probed_at=NOW - 30 * DAY),
            item(703, "s7-703", 1, "S7挂载无fid片", container="mkv",
                 file_path="mount://61/movies/m2.mkv", size=LOCAL_SIZE,
                 duration_ticks=36_000_000_000, video_codec="h264",
                 probe_status="done", last_probed_at=NOW - 30 * DAY),
            item(704, "s7-704", 1, "S7挂载本地片", container="mkv",
                 file_path="mount://63/movies/loc1.mkv", size=MNT_SIZE,
                 duration_ticks=36_000_000_000, video_codec="h264",
                 probe_status="done", last_probed_at=NOW - 30 * DAY),
            item(705, "s7-705", 1, "S7Drive片", container="mkv",
                 file_path="mount://62/drive/d1.mkv",
                 drive_file_id="DFID705", size=LOCAL_SIZE,
                 duration_ticks=36_000_000_000, video_codec="h264",
                 probe_status="done", last_probed_at=NOW - 30 * DAY),
            item(706, "s7-706", 1, "S7strm片", container="strm",
                 file_path="mount://61/movies/s1.strm",
                 duration_ticks=36_000_000_000, video_codec="h264",
                 probe_status="done", last_probed_at=NOW - 30 * DAY),
            item(707, "s7-707", 1, "S7外挂字幕片", file_path=local1,
                 container="mkv", size=LOCAL_SIZE,
                 duration_ticks=36_000_000_000, video_codec="h264",
                 probe_status="done", last_probed_at=NOW - 30 * DAY),
            item(708, "s7-708", 1, "S7内封字幕片", file_path=emb1,
                 container="mkv",
                 duration_ticks=40_000_000, video_codec="h264",
                 probe_status="done", last_probed_at=NOW - 30 * DAY),
            item(709, "s7-709", 1, "S7无路径片"),
            item(711, "s7-711", 1, "S7本人副本片", container="mkv",
                 file_path="/media/s7/uc.mkv", drive_file_id="FID711",
                 duration_ticks=18_000_000_000, video_codec="h264",
                 probe_status="done", last_probed_at=NOW - 30 * DAY),
            item(712, "s7-712", 1, "S7转存中片", container="mkv",
                 file_path="/media/s7/pend.mkv", drive_file_id="FID712",
                 duration_ticks=18_000_000_000, video_codec="h264",
                 probe_status="done", last_probed_at=NOW - 30 * DAY),
            item(713, "s7-713", 1, "S7自带盘片", container="mkv",
                 file_path="byos://771/owned.mkv",
                 drive_file_id="FID713",
                 duration_ticks=18_000_000_000, video_codec="h264",
                 probe_status="done", last_probed_at=NOW - 30 * DAY),
            item(714, "s7-714", 1, "S7受限目录片", container="mkv",
                 file_path="mount://61/limited/lim1.mkv",
                 size=LOCAL_SIZE,
                 duration_ticks=36_000_000_000, video_codec="h264",
                 probe_status="done", last_probed_at=NOW - 30 * DAY),
            item(715, "s7-715", 1, "S7无容器片", file_path=local1,
                 size=LOCAL_SIZE,
                 duration_ticks=36_000_000_000, video_codec="h264",
                 probe_status="done", last_probed_at=NOW - 30 * DAY),
            item(716, "s7-716", 1, "S7未知扩展片",
                 file_path=os.path.join(MEDIA_DIR, "weird.xyz"),
                 size=10, duration_ticks=36_000_000_000,
                 video_codec="h264", probe_status="done",
                 last_probed_at=NOW - 30 * DAY),
            item(717, "s7-717", 7, "S7源隐藏片", container="mkv",
                 file_path="mount://61/movies/m1.mkv",
                 drive_file_id="MFID717", size=LOCAL_SIZE,
                 duration_ticks=36_000_000_000, video_codec="h264",
                 probe_status="done", last_probed_at=NOW - 30 * DAY),
        ])
        db.flush()

        subs = os.path.join(MEDIA_DIR, "subs")
        db.add_all([
            em.MediaStream(item_id=707, stream_index=0,
                           stream_type="Video", codec="h264",
                           is_default=True),
            em.MediaStream(item_id=707, stream_index=1,
                           stream_type="Audio", codec="aac",
                           is_default=True),
            em.MediaStream(item_id=707, stream_index=2,
                           stream_type="Subtitle", codec="srt",
                           language="chi", is_external=True,
                           external_path=os.path.join(subs, "sub1.srt")),
            em.MediaStream(item_id=707, stream_index=3,
                           stream_type="Subtitle", codec="ass",
                           language="chi", is_external=True,
                           external_path=os.path.join(subs, "sub1.ass")),
            em.MediaStream(item_id=707, stream_index=4,
                           stream_type="Subtitle", codec="vtt",
                           language="eng", is_external=True,
                           external_path=os.path.join(subs, "sub1.vtt")),
            em.MediaStream(item_id=707, stream_index=6,
                           stream_type="Subtitle",
                           codec="hdmv_pgs_subtitle", language="chi",
                           is_external=False),
            em.MediaStream(item_id=708, stream_index=0,
                           stream_type="Video", codec="h264",
                           is_default=True),
            em.MediaStream(item_id=708, stream_index=1,
                           stream_type="Audio", codec="aac",
                           is_default=True),
            em.MediaStream(item_id=708, stream_index=2,
                           stream_type="Subtitle", codec="subrip",
                           language="chi", is_external=False),
        ])
        db.flush()

        db.add(em.TransferVariant(
            item_id=711, source_file_id="FID711",
            variant_file_id="COPYFID711",
            variant_drive_id="userdrive:204",
            owner_scope="user", owner_ref="204", status="ready",
            stale_count=0))
        db.add(em.TransferJob(
            item_id=712, trigger="playback", drive_id="s7drive",
            provider="drive", owner_scope="user", owner_ref="204",
            dest_drive_id="userdrive:204", status="pending",
            attempts=0))
        db.flush()

        # 源隐藏（717）：library_sources 行 + health 行（隐藏）。
        db.execute(_text(
            "INSERT INTO library_sources (library_id, mount_id,"
            " sub_path, created_at) VALUES (7, 61, '/', now())"))
        src_id = db.execute(_text(
            "SELECT id FROM library_sources WHERE library_id=7"
            " AND mount_id=61")).scalar()
        db.execute(_text(
            "INSERT INTO library_source_health (library_source_id,"
            " availability_state, hidden_at) VALUES (:sid,"
            " 'Unavailable', now())"), {"sid": src_id})
        db.flush()

        _set_config(db, "play_inline_transfer_enabled", "false")
        _set_config(db, "drive_direct_play_enabled", "false")
        _set_config(db, "drive_relay_enabled", "true")
        db.commit()
        print("s7 seed ok, media_dir =", MEDIA_DIR)
    finally:
        db.close()

    try:
        import redis as redis_lib
        redis_lib.Redis.from_url(
            os.environ.get("REDIS_URL", "redis://127.0.0.1:16399/0")
        ).flushdb()
    except Exception as exc:  # noqa: BLE001
        print("s7 seed redis flush skipped:", exc)


if __name__ == "__main__":
    main()
