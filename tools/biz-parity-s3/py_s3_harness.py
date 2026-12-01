"""S3 对拍 Python 基准 harness：最小 FastAPI app，挂第 6 步 S3
范围的全部现行路由（用户端求片 / 管理端求片 / 想看商店面 /
外部服务管理 / 缺集管理面）+ 门户登录（取 token 用）。

同进程内挂四个假外部服务（前缀 /fake-mp、/fake-qb、/fake-ea、
/fake-emby、/fake-tmdb），种子把 remote_servers 与 TMDB 配置
指向它们；假服务把每次请求（方法/路径/关键头/载荷）写进
fake_http_log 表（py 侧库），driver 按运行区间取段做派生断言
（验 X-API-Key 头与订阅创建载荷，不连真 MP）。

环境：CEDAR_REF、DATABASE_URL、SECRET_KEY、PORT（默认 18111）。
"""
import json
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", os.path.expanduser("~/workspace/tmp/cedar-ref")))

from fastapi import FastAPI, Request  # noqa: E402
from fastapi.responses import JSONResponse, PlainTextResponse  # noqa: E402

from backend.api import admin_missing_episodes as missing_api  # noqa: E402
from backend.api import servers as servers_api  # noqa: E402
from backend.api import store_requests as store_api  # noqa: E402
from backend.api import user as user_api  # noqa: E402
from backend.api import emby_portal  # noqa: E402

try:
    from backend.api import admin as admin_api

    _admin_router = admin_api.admin_router
except Exception:  # pragma: no cover
    from backend.api.admin_shared import admin_router as _admin_router  # type: ignore

from backend.database import engine  # noqa: E402
from sqlalchemy import text  # noqa: E402

app = FastAPI()
app.include_router(emby_portal.auth_router)
app.include_router(user_api.user_router)
app.include_router(_admin_router)
app.include_router(store_api.router)
app.include_router(store_api.admin_router)
app.include_router(servers_api.router)
app.include_router(missing_api.missing_router)


@app.get("/__parity/state")
def parity_state():
    return {"ok": True}


# ---------------- 假外部服务 ----------------

def _log(kind: str, request: Request, payload) -> None:
    headers = {
        k.lower(): v for k, v in request.headers.items()
        if k.lower() in ("x-api-key", "x-emby-token", "referer", "content-type")
    }
    with engine.begin() as conn:
        conn.execute(text(
            "INSERT INTO fake_http_log (kind, method, path, headers, payload)"
            " VALUES (:k, :m, :p, :h, :pl)"),
            {"k": kind, "m": request.method, "p": str(request.url.path),
             "h": json.dumps(headers), "pl": json.dumps(payload, ensure_ascii=False, default=str)})


# ---- MoviePilot ----
@app.get("/fake-mp/api/v1/user/current")
async def fake_mp_current(request: Request):
    _log("mp", request, None)
    if request.headers.get("x-api-key") != "good-token":
        return JSONResponse({"detail": "bad key"}, status_code=401)
    return {"id": 1, "username": "admin"}


@app.post("/fake-mp/api/v1/subscribe/")
async def fake_mp_subscribe(request: Request):
    payload = await request.json()
    _log("mp", request, payload)
    name = str(payload.get("name") or "")
    if "MPFAIL" in name:
        return {"success": False, "message": "假 MP 订阅失败原因"}
    if "MPBADJSON" in name:
        return PlainTextResponse("not a json body")
    return {"success": True, "data": {"id": 777}, "message": "ok"}


@app.get("/fake-mp/api/v1/media/{tmdb_id}")
async def fake_mp_media(tmdb_id: int, request: Request):
    _log("mp", request, None)
    return {"success": True, "data": {"id": tmdb_id, "title": "假媒体"}}


@app.get("/fake-mp/api/v1/search/title")
async def fake_mp_search(request: Request):
    _log("mp", request, dict(request.query_params))
    return {"success": True, "data": []}


@app.post("/fake-mp/api/v1/download/")
async def fake_mp_download(request: Request):
    payload = await request.json()
    _log("mp", request, payload)
    return {"success": True, "data": {"download_id": "dl-1"}}


# ---- qBittorrent ----
@app.post("/fake-qb/api/v2/auth/login")
async def fake_qb_login(request: Request):
    form = await request.form()
    payload = {k: form.get(k) for k in form}
    _log("qb", request, payload)
    if form.get("username") == "qbuser" and form.get("password") == "qbpass":
        resp = PlainTextResponse("Ok.")
        resp.set_cookie("SID", "fake-sid-123", path="/")
        return resp
    return PlainTextResponse("Fails.")


@app.get("/fake-qb/api/v2/app/version")
async def fake_qb_version(request: Request):
    _log("qb", request, None)
    if request.cookies.get("SID") != "fake-sid-123":
        return PlainTextResponse("Forbidden", status_code=403)
    return PlainTextResponse("v4.6.5")


@app.get("/fake-qb/api/v2/torrents/info")
async def fake_qb_info(request: Request):
    _log("qb", request, None)
    return [{"name": "t1"}, {"name": "t2"}]


@app.post("/fake-qb/api/v2/torrents/add")
async def fake_qb_add(request: Request):
    form = await request.form()
    payload = {k: form.get(k) for k in form}
    _log("qb", request, payload)
    if "QBFAIL" in str(payload.get("urls") or ""):
        return PlainTextResponse("some error")
    return PlainTextResponse("Ok.")


# ---- EA 节点 ----
@app.get("/fake-ea/api/admin/nodes/me")
async def fake_ea_me(request: Request):
    _log("ea", request, None)
    return {
        "service": "ea",
        "status": "healthy",
        "paired_with_em": True,
        "emby_server_name": "FakeEA",
        "version": "1.2.3",
        "claimed": True,
        "node_key": "ea-node-key-1",
        "realm_slug": "main",
        "libraries": [1, 2],
        "node": {"node_key": "ea-node-key-1", "node_name": "FakeEA",
                 "realm_slug": "main", "filtering": False},
    }


@app.get("/fake-ea/api/admin/mounts/health")
async def fake_ea_health(request: Request):
    _log("ea", request, None)
    return {
        "ok": True,
        "checked_at": "2026-01-01T10:00:00",
        "playback_node": "fake-node",
        "mounts": [
            {"id": 1, "name": "MP挂载", "ok": True},
            {"id": 2, "name": "paul挂载", "ok": False},
        ],
    }


@app.post("/fake-ea/api/admin/nodes/libraries/{library_id}/scan")
async def fake_ea_scan(library_id: int, request: Request):
    _log("ea", request, dict(request.query_params))
    return {"ok": True, "queued": True}


# ---- 外部 Emby ----
@app.get("/fake-emby/System/Info/Public")
async def fake_emby_info(request: Request):
    _log("emby", request, None)
    return {"ServerName": "FakeEmby", "Version": "4.8.0.80", "Product": "Emby Server"}


# ---- TMDB ----
_TMDB_MOVIES = [
    {"id": 111, "title": "库内电影", "original_title": "Library Movie",
     "release_date": "2020-05-01", "overview": "库内片简介",
     "poster_path": "/p111.jpg", "vote_average": 8.25},
    {"id": 555, "title": "新片五五五", "original_title": "New Five",
     "release_date": "2025-03-02", "overview": "新片简介",
     "poster_path": "/p555.jpg", "vote_average": 7.0},
]
_TMDB_SHOWS = [
    {"id": 222, "name": "库内剧集", "original_name": "Library Series",
     "first_air_date": "2023-01-01", "overview": "剧集简介",
     "poster_path": "/p222.jpg", "vote_average": 9.0},
    {"id": 333, "name": "缺集剧", "original_name": "Missing Series",
     "first_air_date": "2024-06-01", "overview": "缺集剧简介",
     "poster_path": "/p333.jpg", "vote_average": 6.5},
]


@app.get("/fake-tmdb/search/movie")
async def fake_tmdb_search_movie(request: Request):
    _log("tmdb", request, dict(request.query_params))
    return {"results": _TMDB_MOVIES}


@app.get("/fake-tmdb/search/tv")
async def fake_tmdb_search_tv(request: Request):
    _log("tmdb", request, dict(request.query_params))
    return {"results": _TMDB_SHOWS}


@app.get("/fake-tmdb/movie/{tmdb_id}")
async def fake_tmdb_movie(tmdb_id: int, request: Request):
    _log("tmdb", request, None)
    for m in _TMDB_MOVIES:
        if m["id"] == tmdb_id:
            return dict(m)
    return {"id": tmdb_id, "title": f"片 {tmdb_id}", "release_date": "2020-01-01"}


@app.get("/fake-tmdb/tv/{tmdb_id}")
async def fake_tmdb_tv(tmdb_id: int, request: Request):
    _log("tmdb", request, None)
    for s_ in _TMDB_SHOWS:
        if s_["id"] == tmdb_id:
            out = dict(s_)
            out["seasons"] = [
                {"season_number": 0, "name": "特别篇", "episode_count": 2,
                 "air_date": "2023-02-01"},
                {"season_number": 1, "name": "第 1 季", "episode_count": 10,
                 "air_date": "2023-01-01"},
                {"season_number": 2, "name": "第 2 季", "episode_count": 8,
                 "air_date": "2024-01-01"},
            ]
            return out
    return {"id": tmdb_id, "name": f"剧 {tmdb_id}", "seasons": []}


if __name__ == "__main__":
    import uvicorn

    uvicorn.run(app, host="127.0.0.1", port=int(os.environ.get("PORT", "18111")))
