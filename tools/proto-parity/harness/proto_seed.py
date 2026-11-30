"""S1 对拍夹具种子：用 cedar-stack 自身的 ORM 建表并写入确定性数据。

用户形态：staff / 普通（带 emby_username）/ 普通（无 emby_username）/
禁用；令牌形态：有效 / 过期 / 已吊销 / 属禁用用户。服务器名行由
PROTO_SEED_SERVER_NAME 控制（缺省不写行，测 env/默认回落链）。
"""
import hashlib
import os
import sys
from datetime import datetime, timedelta

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from backend.database import Base, engine, SessionLocal
import backend.models as bm  # noqa: F401  注册 WebUser / SystemConfig 等表
from backend.emby_server import models as em


def add_token(db, plain, user_id, **kw):
    db.add(em.EmbyApiToken(
        token=hashlib.sha256(plain.encode()).hexdigest(),
        user_id=user_id, device_id="proto-parity", app_name="Parity",
        app_version="1.0", **kw))


def main():
    Base.metadata.create_all(bind=engine)
    db = SessionLocal()
    try:
        # 幂等：清掉本夹具自有行再写。
        db.query(em.EmbyApiToken).delete()
        db.query(bm.WebUser).delete()
        db.query(bm.SystemConfig).filter(
            bm.SystemConfig.key == "emby_server_name").delete()
        db.flush()

        db.add_all([
            bm.WebUser(id=1, username="protoadmin", password_hash="x",
                       emby_username="protoadmin-emby",
                       is_active=True, is_staff=True),
            bm.WebUser(id=2, username="protouser", password_hash="x",
                       emby_username="protouser-emby",
                       is_active=True, is_staff=False),
            bm.WebUser(id=3, username="protouser2", password_hash="x",
                       emby_username=None,
                       is_active=True, is_staff=False),
            bm.WebUser(id=4, username="protodisabled", password_hash="x",
                       emby_username="protodisabled-emby",
                       is_active=False, is_staff=False),
        ])
        db.flush()

        add_token(db, "proto-token-admin", 1, is_revoked=False, expires_at=None)
        add_token(db, "proto-token-user", 2, is_revoked=False, expires_at=None)
        add_token(db, "proto-token-user2", 3, is_revoked=False, expires_at=None)
        add_token(db, "proto-token-expired", 2, is_revoked=False,
                  expires_at=datetime.now() - timedelta(hours=1))
        add_token(db, "proto-token-revoked", 2, is_revoked=True, expires_at=None)
        add_token(db, "proto-token-disabled", 4, is_revoked=False, expires_at=None)

        name = os.environ.get("PROTO_SEED_SERVER_NAME", "")
        if name:
            db.add(bm.SystemConfig(key="emby_server_name", value=name))
        db.commit()
        print("proto seed ok, server_name_row =", bool(name))
    finally:
        db.close()


if __name__ == "__main__":
    main()
