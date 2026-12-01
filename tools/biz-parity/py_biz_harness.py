"""S1 对拍 Python 基准 harness：最小 FastAPI app，只挂插件分发
路由（api.plugin_dispatch 的 user/admin 两组）与插件管理端
（api.admin_plugins），启动时 host.bootstrap(start_tasks=False)
（API 角色口径，与生产 main.py 一致）。

外加对拍内省端点（/__parity/*，与 Go 侧 cmd/biz 的 BIZ_PARITY=1
同名同形）：事件发布、proactive 冲刷、元数据探针、宿主状态快照。

TG 出口重定向：sender 用模块级 httpx.post 打 api.telegram.org，
harness 把 httpx.post 包一层改写到 TG_STUB_BASE（本地桩）。

环境：CEDAR_REF、DATABASE_URL、SECRET_KEY、
AETRIX_PLUGIN_OFFICIAL_PUBKEY、AETRIX_PLUGIN_DIR、TG_STUB_BASE、
PORT（默认 18091）。
"""
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", os.path.expanduser("~/workspace/tmp/cedar-ref")))

import httpx  # noqa: E402

_stub = os.environ.get("TG_STUB_BASE", "")
if _stub:
    _orig_post = httpx.post

    def _rewriting_post(url, **kw):
        if isinstance(url, str) and url.startswith("https://api.telegram.org"):
            url = _stub + url[len("https://api.telegram.org"):]
        return _orig_post(url, **kw)

    httpx.post = _rewriting_post

from fastapi import Body, FastAPI  # noqa: E402

from backend.api import admin_plugins, plugin_dispatch  # noqa: E402
from backend.database import SessionLocal  # noqa: E402
from backend.plugins import events as events_mod  # noqa: E402
from backend.plugins.host import host  # noqa: E402

app = FastAPI()
app.include_router(plugin_dispatch.user_router)
app.include_router(plugin_dispatch.admin_router)
app.include_router(admin_plugins.router)


@app.on_event("startup")
def _boot():
    host.bootstrap(start_tasks=False)


@app.post("/__parity/publish")
def parity_publish(payload: dict = Body(...)):
    n = events_mod.publish(payload.get("event_type") or "",
                           payload.get("payload") or {})
    return {"delivered": n}


@app.post("/__parity/flush-proactive")
def parity_flush():
    from backend.tg_bot import proactive
    db = SessionLocal()
    try:
        return {"sent": proactive.flush_due(db)}
    finally:
        db.close()


@app.post("/__parity/metadata")
def parity_metadata(payload: dict = Body(...)):
    op = payload.get("op")
    source_id = payload.get("source_id") or ""
    if op == "search":
        res = host.metadata_search(source_id, payload.get("title") or "",
                                   payload.get("year"),
                                   payload.get("kind") or "")
        return {"found": res is not None, "result": res}
    if op == "fetch":
        res = host.metadata_fetch(source_id, payload.get("external_id") or "")
        return {"found": res is not None, "result": res}
    return {"found": False, "result": None}


@app.get("/__parity/state")
def parity_state():
    from backend.plugins.scheduler import scheduler as plugin_scheduler
    tasks = sorted([list(k) for k in plugin_scheduler._tasks.keys()])
    return {
        "subscriptions": events_mod.bus.subscriptions(),
        "tasks": tasks,
        "metadata_sources": host.metadata_sources(),
        "registered": sorted(host._registered),
    }


if __name__ == "__main__":
    import uvicorn

    uvicorn.run(app, host="127.0.0.1",
                port=int(os.environ.get("PORT", "18091")), log_level="warning")
