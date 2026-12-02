"""S5b 对拍 Python 基准 harness（第 6 步 S5b：管理端非经济面
后半 + 站点公开面）。

最小 FastAPI app，挂 S5b 范围的全部现行路由（与 main.py 同一批
router + AdminWriteAuditMiddleware），外加进程内假 EA / 假 Emby
端点（种子把节点与托管地址指过来）。Redis 走 run.sh 另起的
fake_redis.py（两侧同连）。

环境：CEDAR_REF、DATABASE_URL、SECRET_KEY、PORT（默认 18121）。
"""
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", os.path.expanduser("~/workspace/tmp/cedar-ref")))

from fastapi import FastAPI, Request  # noqa: E402
from fastapi.responses import JSONResponse  # noqa: E402

import backend.api  # noqa: E402,F401  导入即注册 governance_admin 等
from backend.api import emby_portal  # noqa: E402
from backend.api.admin_core import admin_router  # noqa: E402
from backend.emby_server.audit import AdminWriteAuditMiddleware  # noqa: E402
from backend.api.admin_passkeys import admin_passkeys_router  # noqa: E402
from backend.api.admin_totp import admin_totp_router  # noqa: E402
from backend.api.admin_user_favorites import admin_user_favorites_router  # noqa: E402
from backend.api.admin_people import admin_people_router  # noqa: E402
from backend.api.capabilities_admin import capabilities_router  # noqa: E402
from backend.api.admin_landing import admin_landing_router  # noqa: E402
from backend.api.admin_site_drawer import admin_site_drawer_router  # noqa: E402
from backend.api.admin_privacy import admin_privacy_router  # noqa: E402
from backend.api.admin_softdecode import admin_softdecode_router  # noqa: E402
from backend.api.homepage_sections import router as homepage_sections_router  # noqa: E402
from backend.api.realms import router as realms_router  # noqa: E402
from backend.api.emby_servers import router as emby_servers_router  # noqa: E402
from backend.api.admin_license import admin_license_router  # noqa: E402
from backend.api.admin_ops import admin_ops_router  # noqa: E402
from backend.api.admin_audit import audit_router  # noqa: E402
from backend.api.governance_report import router as governance_report_router  # noqa: E402
from backend.api.governance_report import admin_router as governance_report_admin_router  # noqa: E402
from backend.api.admin_danmaku import admin_danmaku_router  # noqa: E402
from backend.api.danmaku import router as danmaku_router  # noqa: E402
from backend.api.admin_danmu_api import admin_danmu_api_router  # noqa: E402
from backend.api.danmu_api import user_router as danmu_api_user_router  # noqa: E402
from backend.api.danmu_api import public_router as danmu_api_public_router  # noqa: E402
from backend.api.install_app import user_install_app_router  # noqa: E402
from backend.api.install_app import admin_install_app_router  # noqa: E402
from backend.api.setup import router as setup_router  # noqa: E402
from backend.api.admin_alerts import admin_alerts_router  # noqa: E402
from backend.api.site import site_router  # noqa: E402
from backend.api.admin_readonly import router as admin_readonly_router  # noqa: E402
from backend.api.admin_readonly import router as admin_readonly_router  # noqa: E402
from backend.api.guide import user_guide_router  # noqa: E402

app = FastAPI()
app.add_middleware(AdminWriteAuditMiddleware)
app.include_router(emby_portal.auth_router)
app.include_router(admin_router)
app.include_router(admin_passkeys_router)
app.include_router(admin_totp_router)
app.include_router(admin_user_favorites_router)
app.include_router(admin_people_router)
app.include_router(capabilities_router)
app.include_router(admin_landing_router)
app.include_router(admin_site_drawer_router)
app.include_router(admin_privacy_router)
app.include_router(admin_softdecode_router)
app.include_router(homepage_sections_router)
app.include_router(realms_router)
app.include_router(emby_servers_router)
app.include_router(admin_license_router)
app.include_router(admin_ops_router)
app.include_router(audit_router)
app.include_router(governance_report_router)
app.include_router(governance_report_admin_router)
app.include_router(admin_danmaku_router)
app.include_router(danmaku_router)
app.include_router(admin_danmu_api_router)
app.include_router(danmu_api_user_router)
app.include_router(danmu_api_public_router)
app.include_router(user_install_app_router)
app.include_router(admin_install_app_router)
app.include_router(setup_router)
app.include_router(admin_alerts_router)
app.include_router(site_router)
app.include_router(admin_readonly_router)
app.include_router(user_guide_router)

# 对齐生产启动装配（plugins/host.py bootstrap 的登记同步部分）：
# 内置插件清单同步进注册表，站点公开面 /plugins 与快照才同口径。
try:
    from backend.database import SessionLocal as _SL
    from backend.plugins import registry as _preg
    from backend.plugins.builtin import BUILTIN_MANIFESTS as _BM

    _db = _SL()
    try:
        _preg.sync_builtin(_db, _BM)
        _db.commit()
    finally:
        _db.close()
except Exception:  # noqa: BLE001
    pass


@app.get("/__parity/state")
def parity_state():
    return {"ok": True}


# ---------------- 假 EA / 假 Emby ----------------

@app.get("/fake-ea/api/admin/mounts/health")
def fake_ea_health(request: Request):
    return {
        "service": "ea",
        "checked_at": "2026-01-01T00:00:00",
        "mounts": [
            {"id": 1, "name": "主力盘", "ok": True, "status": "ok"},
            {"id": 2, "name": "本地盘", "ok": False, "status": "disabled"},
        ],
    }


@app.get("/fake-emby/System/Info/Public")
def fake_emby_public(request: Request):
    return {"Version": "4.8.11.0", "ServerName": "FakeEmby",
            "Id": "fake-emby-id"}


@app.get("/fake-emby/System/Info")
def fake_emby_info(request: Request):
    return {"Version": "4.8.11.0", "ServerName": "FakeEmby",
            "Id": "fake-emby-id", "OperatingSystem": "Linux"}


@app.get("/fake-emby/Library/Media/Updated")
def fake_emby_updated(request: Request):
    return JSONResponse({"ok": True})


if __name__ == "__main__":
    import uvicorn

    uvicorn.run(app, host="127.0.0.1", port=int(os.environ.get("PORT", "18121")))
