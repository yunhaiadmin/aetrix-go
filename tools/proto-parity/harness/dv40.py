"""DV-40 失败路对拍（第 6 步 S2 补跑）：drive_oauth
_apply_refresh_failure 的落态 + 两钩子（revoke_user_copy_sharing
/ mark_share_revoke_pending）在夹具上的终态比对。

场景：绑定名下存的是已过期令牌（刷新失败的典型现场）——
allow_refresh=False 的收回无可用令牌、整批跳过（不置
share_revoked_at），待收回登记把未收回且未登记的行落
share_revoke_pending_at；binding/凭据行按 kind 落态；
throttled 则全无动作。

用法（DATABASE_URL / SECRET_KEY 走环境）：
  dv40.py seed           建表 + 种子（幂等：先删四表重建）
  dv40.py run <kind>     调 _apply_refresh_failure 后提交
  dv40.py dump           输出终态 JSON（与 Go 侧同形）
"""
import json
import os
import sys
from datetime import datetime

sys.path.insert(0, os.environ["CEDAR_REF"])

from backend.database import SessionLocal, engine  # noqa: E402
from backend import models as wm  # noqa: E402
from backend.emby_server import models as em  # noqa: E402

TABLES = [wm.WebUser.__table__, em.MountCredential.__table__,
          em.UserStorageBinding.__table__, em.TransferVariant.__table__]

REVOKED_TS = datetime(2025, 1, 1, 10, 0, 0)
PENDING_TS = datetime(2025, 2, 2, 10, 0, 0)
TOKEN = {"access_token": "ya29.dead-token", "refresh_token": "rt-dead",
         "expires_at": 1700000000,
         "scope": "https://www.googleapis.com/auth/drive"}


def seed():
    from backend.emby_server.secret_sealing import seal_secret
    for t in reversed(TABLES):
        t.drop(engine, checkfirst=True)
    for t in TABLES:
        t.create(engine, checkfirst=True)
    db = SessionLocal()
    try:
        db.add(wm.WebUser(id=2, username="alice",
                          password_hash="x", public_id="pubalice02"))
        db.add(em.MountCredential(
            id=1, mount_id=None, scope="user", owner_user_id=2,
            sealed_credential=seal_secret(json.dumps(TOKEN)),
            key_id="fernet-v1", status="active"))
        # backend.models 与 emby_server.models 是两套 Base，
        # UOW 排不出跨注册表的 FK 依赖序，手动先 flush 锚点行。
        db.flush()
        db.add(em.UserStorageBinding(
            id=1, user_id=2, provider="drive", account_label="dv40",
            credential_id=1, status="active", oauth_client="primary"))
        rows = [
            # (id, owner_ref, drive, fid, revoked, pending)
            (1, "2", "userdrive:drv1", "fid001", None, None),
            (2, "2", "userdrive:drv1", "fid002", REVOKED_TS, None),
            (3, "2", "userdrive:drv1", "fid003", None, PENDING_TS),
            (4, "7", "userdrive:drv1", "fid004", None, None),
            (5, "2", "shareddrive:drv9", "fid005", None, None),
            (6, "2", "userdrive:drv1", "", None, None),
        ]
        for rid, ref, drv, fid, rev, pen in rows:
            db.add(em.TransferVariant(
                id=rid, item_id=100, source_file_id=f"src{rid}",
                variant_file_id=fid, variant_drive_id=drv,
                owner_scope="user", owner_ref=ref, status="ready",
                share_revoked_at=rev, share_revoke_pending_at=pen))
        db.commit()
    finally:
        db.close()
    print("dv40 seed done")


def run(kind):
    from backend.emby_server import drive_oauth
    db = SessionLocal()
    try:
        binding = db.query(em.UserStorageBinding).filter(
            em.UserStorageBinding.id == 1).first()
        drive_oauth._apply_refresh_failure(db, binding, kind)
        db.commit()
    finally:
        db.close()
    print("dv40 run done kind=", kind)


def dump():
    db = SessionLocal()
    try:
        b = db.query(em.UserStorageBinding).filter(
            em.UserStorageBinding.id == 1).first()
        c = db.query(em.MountCredential).filter(
            em.MountCredential.id == 1).first()
        out = {
            "binding": {"status": b.status,
                        "last_error_kind": b.last_error_kind},
            "cred": {"status": c.status,
                     "last_error_kind": c.last_error_kind},
            "variants": [
                {"id": v.id,
                 "revoked": v.share_revoked_at is not None,
                 "revoked_ts": (v.share_revoked_at.isoformat()
                                if v.share_revoked_at else None),
                 "pending": v.share_revoke_pending_at is not None,
                 "pending_ts": (v.share_revoke_pending_at.isoformat()
                                if v.share_revoke_pending_at else None)}
                for v in db.query(em.TransferVariant).order_by(
                    em.TransferVariant.id).all()],
        }
        print(json.dumps(out, ensure_ascii=False, sort_keys=True))
    finally:
        db.close()


if __name__ == "__main__":
    cmd = sys.argv[1]
    if cmd == "seed":
        seed()
    elif cmd == "run":
        run(sys.argv[2])
    elif cmd == "dump":
        dump()
