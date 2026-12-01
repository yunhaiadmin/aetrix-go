"""S6 对拍夹具种子：登录面用户与既有令牌（叠在 proto_seed 的表结构上）。

用户形态：普通（带 emby_username）/ 普通（无 emby_username）/
staff / 禁用 / 子账号形态（普通行，登录口径无差别，单列一例）；
密码用 cedar 自身 security.hash_password 生成（$bcrypt-sha256$）。
既有令牌：有效 / 过期 / 已吊销，供令牌校验矩阵用例使用。

夹具口径与 proto_seed 一致：只清本夹具关心的表后重写，幂等。
配置行（player_login_blacklist / device_limit_* / login_lockout_*）
不在种子里，由各轮次的用例 setup 写入（s6_parity.py）。
"""
import hashlib
import os
import sys
from datetime import datetime, timedelta

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from backend.database import Base, engine, SessionLocal
import backend.models as bm  # noqa: F401  注册 WebUser / SystemConfig 等表
from backend.emby_server import models as em
from backend.security import hash_password

PASSWORDS = {
    "s6alice": "alice-pw-1",
    "s6bob": "bob-pw-2",
    "s6carol": "carol-pw-3",
    "s6dave": "dave-pw-4",
    "s6erin": "erin-pw-5",
    "s6sub": "sub-pw-6",
}


def add_token(db, plain, user_id, **kw):
    digest = hashlib.sha256(plain.encode("utf-8")).hexdigest()
    db.add(em.EmbyApiToken(
        token=digest,
        user_id=user_id, device_id="proto-parity", app_name="Parity",
        app_version="1.0", **kw))


def main():
    Base.metadata.create_all(bind=engine)
    db = SessionLocal()
    try:
        db.query(em.EmbyApiToken).delete()
        db.query(bm.UserDevice).delete()
        db.query(bm.LoginLog).delete()
        db.query(bm.WebUser).delete()
        db.query(bm.SystemConfig).delete()
        db.flush()

        db.add_all([
            bm.WebUser(id=11, username="s6alice",
                       password_hash=hash_password(PASSWORDS["s6alice"]),
                       emby_username="s6alice-emby",
                       is_active=True, is_staff=False),
            bm.WebUser(id=12, username="s6bob",
                       password_hash=hash_password(PASSWORDS["s6bob"]),
                       emby_username="s6bob-emby",
                       is_active=True, is_staff=False),
            bm.WebUser(id=13, username="s6carol",
                       password_hash=hash_password(PASSWORDS["s6carol"]),
                       emby_username="s6carol-emby",
                       is_active=True, is_staff=True),
            bm.WebUser(id=14, username="s6dave",
                       password_hash=hash_password(PASSWORDS["s6dave"]),
                       emby_username="s6dave-emby",
                       is_active=False, is_staff=False),
            bm.WebUser(id=15, username="s6erin",
                       password_hash=hash_password(PASSWORDS["s6erin"]),
                       emby_username=None,
                       is_active=True, is_staff=False),
            bm.WebUser(id=16, username="s6sub",
                       password_hash=hash_password(PASSWORDS["s6sub"]),
                       emby_username="s6sub-emby",
                       is_active=True, is_staff=False),
        ])
        db.flush()

        add_token(db, "s6-token-valid", 11, is_revoked=False, expires_at=None)
        add_token(db, "s6-token-expired", 11, is_revoked=False,
                  expires_at=datetime.now() - timedelta(hours=1))
        add_token(db, "s6-token-revoked", 11, is_revoked=True, expires_at=None)
        add_token(db, "s6-token-bob", 12, is_revoked=False, expires_at=None)
        db.commit()
        print("s6 seed ok")
    finally:
        db.close()


if __name__ == "__main__":
    main()
