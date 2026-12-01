"""S2 对拍 Python 基准 harness：最小 FastAPI app，挂第 6 步 S2
范围的全部现行路由（门户鉴权 / 找回密码 / 账号安全 / 管理端
登录与免登录链接 / admins / 登录锁定 / 子账号 / TG 绑定 /
用户自助小面 / 起播状态 / 播放器偏好 / WS 与通知）。

外加对拍内省端点（与 Go 侧 BIZ_PARITY 同形）：
- GET /__parity/sub-forbid?user_id=N：直调 sub_accounts
  .forbid_sub_account，回服务层裁决（S2 范围内无 HTTP 端点
  触发它，经济动作端点归 S7；此处只对拍服务层口径本身）。
- GET /__parity/tg-login-token?user_id=N：调 tg_bot
  .login_token.create_login_token + build_login_url，
  回 token（门户 tg-login 的消费面在两边 HTTP 对拍）。

环境：CEDAR_REF、DATABASE_URL、SECRET_KEY、PORT（默认 18101）。
"""
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", os.path.expanduser("~/workspace/tmp/cedar-ref")))

from fastapi import FastAPI, HTTPException  # noqa: E402

from backend.api import (  # noqa: E402
    account_security as acctsec_api,
    admin_auth,
    admin_login_lockout,
    admin_magic,
    admin_user_grants,
    admins_admin,
    emby_portal,
    play_status,
    player_prefs,
    sub_accounts as sub_accounts_api,
    tg_bind as tg_bind_api,
    user as user_api,
)
from backend import websocket as websocket_api  # noqa: E402
from backend.database import SessionLocal  # noqa: E402

app = FastAPI()
app.include_router(emby_portal.auth_router)
app.include_router(emby_portal.password_reset_router)
app.include_router(acctsec_api.security_router)
app.include_router(acctsec_api.platform_router)
app.include_router(admin_auth.admin_router)
app.include_router(admin_magic.admin_router)
app.include_router(admins_admin.router)
app.include_router(admin_login_lockout.admin_login_lockout_router)
app.include_router(admin_user_grants.admin_router)
app.include_router(sub_accounts_api.sub_accounts_router)
app.include_router(tg_bind_api.router)
app.include_router(user_api.user_router)
app.include_router(play_status.router)
app.include_router(player_prefs.router)
app.include_router(websocket_api.websocket_router)
app.include_router(websocket_api.notification_router)


@app.get("/__parity/sub-forbid")
def parity_sub_forbid(user_id: int):
    from backend import models, sub_accounts

    db = SessionLocal()
    try:
        user = db.query(models.WebUser).filter(
            models.WebUser.id == user_id).first()
        if user is None:
            raise HTTPException(status_code=404, detail="user not found")
        try:
            sub_accounts.forbid_sub_account(user)
        except HTTPException as exc:
            return {"status": exc.status_code, "detail": exc.detail}
        return {"status": 200, "detail": ""}
    finally:
        db.close()


@app.get("/__parity/tg-login-token")
def parity_tg_login_token(user_id: int):
    from backend import models
    from backend.tg_bot import login_token

    db = SessionLocal()
    try:
        user = db.query(models.WebUser).filter(
            models.WebUser.id == user_id).first()
        if user is None:
            raise HTTPException(status_code=404, detail="user not found")
        token = login_token.create_login_token(
            user.id, user.telegram_id or 0)
        return {"token": token}
    finally:
        db.close()


@app.get("/__parity/state")
def parity_state():
    return {"ok": True}


if __name__ == "__main__":
    import uvicorn

    uvicorn.run(app, host="127.0.0.1",
                port=int(os.environ.get("PORT", "18101")),
                log_level="warning")
