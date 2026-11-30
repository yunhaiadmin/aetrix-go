"""S3 对拍夹具种子：在 proto_seed + s2_seed 之上叠 S3 所需行。

- 用户 5/6/7：staff + admin_role super/operator/viewer（用户 1 保持
  admin_role NULL → normalize_role 回 viewer，用于「staff 但不可写」
  分支）。令牌 proto-token-super/operator/viewer。
- reset_s3_state()：写面对拍的「重置」函数，每条写用例跑旧/新两边
  之前各调一次，把 S3 会写到的表恢复到 S2 种子态：
  emby_user_media_data（4 行）、emby_media_segments（5 行）、
  tmdb_episode_group_* 配置（只留 3001=g1）、Redis 扫描桥三键。
  不碰 S2 的其它种子态（库/条目/人物/facets 水位/库范围覆盖）。
"""
import hashlib
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from backend.database import Base, engine, SessionLocal
import backend.models as bm  # noqa: F401
from backend.emby_server import models as em


def _add_token(db, plain, user_id, **kw):
    db.add(em.EmbyApiToken(
        token=hashlib.sha256(plain.encode()).hexdigest(),
        user_id=user_id, device_id="proto-parity", app_name="Parity",
        app_version="1.0", **kw))


# S2 种子写下的 UMD / 片段行（重置时原样恢复）。
UMD_ROWS = [
    (2, 102, 5),
    (2, 103, 3),
    (2, 201, 2),
    (3, 104, 7),
]

SEGMENT_ROWS = [
    # id, item_id, segment_type, start, end, source, detail, suppressed
    (1, 101, "intro", 100, 200, "manual", "手动标记", False),
    (2, 101, "intro", 50, 150, "chapter", "章节", False),
    (3, 101, "outro", 9000, None, "fixed", "固定规则", False),
    (4, 101, "recap", 300, 400, "fingerprint", None, True),
    (5, 101, "preview", 500, None, "chapter", None, False),
]


def reset_s3_state(db):
    """把 S3 会写到的表恢复到 S2 种子态（不提交，调用方决定）。"""
    db.query(em.UserMediaData).delete()
    db.query(em.MediaSegment).delete()
    db.query(bm.SystemConfig).filter(
        bm.SystemConfig.key.like("tmdb_episode_group_%")).delete()
    db.flush()
    for user_id, item_id, play_count in UMD_ROWS:
        db.add(em.UserMediaData(user_id=user_id, item_id=item_id,
                                play_count=play_count))
    for (sid, item_id, stype, start, end, source, detail,
         suppressed) in SEGMENT_ROWS:
        db.add(em.MediaSegment(id=sid, item_id=item_id, segment_type=stype,
                               start_ticks=start, end_ticks=end, source=source,
                               source_detail=detail, is_suppressed=suppressed))
    db.add(bm.SystemConfig(key="tmdb_episode_group_3001", value="g1"))
    db.flush()
    # 显式 id 插行不会推 sequence：新片段 INSERT 会撞主键 500（纯夹具
    # artifact，生产无此问题）。把 sequence 推到 MAX(id) 之后。
    db.execute(__import__("sqlalchemy").text(
        "SELECT setval('emby_media_segments_id_seq', "
        "(SELECT MAX(id) FROM emby_media_segments))"))
    db.flush()
    # Redis 扫描桥三键（Library/Refresh 用例）：有配才清。
    redis_url = os.environ.get("REDIS_URL", "")
    if redis_url:
        import redis as redis_lib
        r = redis_lib.Redis.from_url(redis_url)
        r.delete("aetrix:scan:queue", "aetrix:scan:dedup",
                 "aetrix:scan:processing")


def ensure_s3_users(db):
    """用户 5/6/7（staff + super/operator/viewer）与令牌，幂等。"""
    db.query(em.EmbyApiToken).filter(
        em.EmbyApiToken.user_id.in_([5, 6, 7])).delete()
    db.query(bm.WebUser).filter(bm.WebUser.id.in_([5, 6, 7])).delete()
    db.flush()
    db.add_all([
        bm.WebUser(id=5, username="protosuper", password_hash="x",
                   emby_username="protosuper-emby",
                   is_active=True, is_staff=True, admin_role="super"),
        bm.WebUser(id=6, username="protooperator", password_hash="x",
                   emby_username="protooperator-emby",
                   is_active=True, is_staff=True, admin_role="operator"),
        bm.WebUser(id=7, username="protoviewer", password_hash="x",
                   emby_username="protoviewer-emby",
                   is_active=True, is_staff=True, admin_role="viewer"),
    ])
    db.flush()
    _add_token(db, "proto-token-super", 5, is_revoked=False, expires_at=None)
    _add_token(db, "proto-token-operator", 6, is_revoked=False,
               expires_at=None)
    _add_token(db, "proto-token-viewer", 7, is_revoked=False, expires_at=None)


def main():
    Base.metadata.create_all(bind=engine)
    db = SessionLocal()
    try:
        ensure_s3_users(db)
        reset_s3_state(db)
        db.commit()
        print("s3 seed ok")
    finally:
        db.close()


if __name__ == "__main__":
    main()
