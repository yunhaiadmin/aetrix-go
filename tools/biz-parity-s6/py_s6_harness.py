"""S6 对拍 Python 基准 harness（第 6 步 S6：经济读面＋配置写）。

最小 FastAPI app，挂 S6 范围的全部现行路由（admin_router 经
backend.api 包导入即注册 admin.py/admin_economy/admin_wallet/
admin_teams/welfare_admin；另挂 wallet/economy/invitation/
agent_center/agents_admin/teams/traffic 与 orders/coupons/
reminders/series_follows/admin_invitation 各独立 router）。
Redis 走 run.sh 另起的 fake_redis.py（两侧同连）。

环境：CEDAR_REF、DATABASE_URL、SECRET_KEY、PORT（默认 18121）、
RCLONE_SA_DIR、QUOTA_DASHBOARD_ENABLED（run.sh 注入）。
"""
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", os.path.expanduser("~/workspace/tmp/cedar-ref")))

from fastapi import FastAPI  # noqa: E402

import backend.api  # noqa: E402,F401  导入即注册 admin_router 各分片
from backend.api import emby_portal  # noqa: E402
from backend.api.admin_core import admin_router  # noqa: E402
from backend.emby_server.audit import AdminWriteAuditMiddleware  # noqa: E402
from backend.config_schema import ConfigValueError  # noqa: E402
from fastapi.responses import JSONResponse  # noqa: E402
from backend.api.wallet import wallet_router  # noqa: E402
from backend.api.economy import router as economy_router  # noqa: E402
from backend.api.invitation import router as invitation_router  # noqa: E402
from backend.api.agent_center import agent_center_router  # noqa: E402
from backend.api.agents_admin import agents_admin_router  # noqa: E402
from backend.api.teams import teams_router  # noqa: E402
from backend.api.traffic import traffic_router  # noqa: E402
from backend.api.orders_admin import admin_orders_router  # noqa: E402
from backend.api.coupons_admin import admin_coupons_router  # noqa: E402
from backend.api.reminders_admin import admin_reminders_router  # noqa: E402
from backend.api.admin_series_follows import admin_series_follows_router  # noqa: E402
from backend.api.admin_invitation import router as admin_invitation_router  # noqa: E402

app = FastAPI()


@app.exception_handler(ConfigValueError)
async def _config_value_error_handler(request, exc):  # noqa: ANN001, ANN202
    # 对齐生产 main.py 的统一 handler：配置校验失败 → 400 {"detail"}。
    return JSONResponse(status_code=400, content={"detail": str(exc)})
app.add_middleware(AdminWriteAuditMiddleware)
app.include_router(emby_portal.auth_router)
app.include_router(admin_router)
app.include_router(wallet_router)
app.include_router(economy_router)
app.include_router(invitation_router)
app.include_router(agent_center_router)
app.include_router(agents_admin_router)
app.include_router(teams_router)
app.include_router(traffic_router)
app.include_router(admin_orders_router)
app.include_router(admin_coupons_router)
app.include_router(admin_reminders_router)
app.include_router(admin_series_follows_router)
app.include_router(admin_invitation_router)


@app.get("/__parity/state")
def parity_state():
    return {"ok": True}


if __name__ == "__main__":
    import uvicorn

    uvicorn.run(app, host="127.0.0.1", port=int(os.environ.get("PORT", "18121")))
