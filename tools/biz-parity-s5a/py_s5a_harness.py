"""S5a 对拍 Python 基准 harness（第 6 步 S5a：管理端非经济面）。

最小 FastAPI app，挂 S5a 范围的全部现行路由（与 main.py 同一批
router + AdminWriteAuditMiddleware），外加进程内假 TMDB
（/fake-tmdb/3，种子把 tmdb_api_base 指过来）与假图片端点。
Redis 走 run.sh 另起的 fake_redis.py（两侧同连）。

环境：CEDAR_REF、DATABASE_URL、SECRET_KEY、PORT（默认 18111）。
"""
import json
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", os.path.expanduser("~/workspace/tmp/cedar-ref")))

from fastapi import FastAPI, Request  # noqa: E402
from fastapi.responses import JSONResponse, Response  # noqa: E402

from backend.database import engine  # noqa: E402
from sqlalchemy import text  # noqa: E402

import backend.api  # noqa: E402,F401  导入即注册 admin_emby_router 的刮削/治理/认亲路由
from backend.api import emby_portal  # noqa: E402
from backend.api import admin_dashboard  # noqa: E402,F401  注册 dashboard/overview
from backend.api.admin_core import admin_router  # noqa: E402
from backend.emby_server.portal import admin_emby_router  # noqa: E402
from backend.emby_server.audit import AdminWriteAuditMiddleware  # noqa: E402
from backend.api import library_cover  # noqa: E402
from backend.api import library_order  # noqa: E402
from backend.api import admin_artwork  # noqa: E402
from backend.api import admin_segments  # noqa: E402
from backend.api import panel as panel_api  # noqa: E402
from backend.api.admin_services import services_router  # noqa: E402
from backend.api.admin_tasks import tasks_router  # noqa: E402
from backend.api.admin_player_blacklist import admin_player_blacklist_router  # noqa: E402
from backend.api.admin_watch_together import admin_watch_together_router  # noqa: E402
from backend.api.admin_probe_4k import admin_probe_4k_router  # noqa: E402
from backend.api.admin_search import admin_search_router  # noqa: E402
from backend.api.admin_subtitles import admin_subtitles_router  # noqa: E402
from backend.api.playback_admin import router as playback_admin_router  # noqa: E402

app = FastAPI()
app.add_middleware(AdminWriteAuditMiddleware)
app.include_router(emby_portal.auth_router)
app.include_router(admin_router)
app.include_router(library_order.router)
app.include_router(admin_emby_router)
app.include_router(library_cover.router)
app.include_router(admin_artwork.router)
app.include_router(admin_segments.router)
app.include_router(panel_api.router)
app.include_router(services_router)
app.include_router(tasks_router)
app.include_router(admin_player_blacklist_router)
app.include_router(admin_watch_together_router)
app.include_router(admin_probe_4k_router)
app.include_router(admin_search_router)
app.include_router(admin_subtitles_router)
app.include_router(playback_admin_router)


@app.get("/__parity/state")
def parity_state():
    return {"ok": True}


# ---------------- 假 TMDB ----------------

def _log(kind: str, request: Request, payload) -> None:
    with engine.begin() as conn:
        conn.execute(text(
            "INSERT INTO fake_http_log (kind, method, path, headers, payload)"
            " VALUES (:k, :m, :p, :h, :pl)"),
            {"k": kind, "m": request.method, "p": str(request.url.path),
             "h": "{}", "pl": json.dumps(payload, ensure_ascii=False, default=str)})


TV_5001 = {
    "id": 5001, "name": "测试剧", "original_name": "Test Series",
    "first_air_date": "2024-03-01", "overview": "测试剧简介",
    "poster_path": "/p5001.jpg", "backdrop_path": "/b5001.jpg",
    "genres": [{"id": 18, "name": "剧情"}],
    "vote_average": 8.5, "number_of_episodes": 12,
    "external_ids": {"imdb_id": "tt9001"},
    "credits": {"cast": [{"id": 101, "name": "演员甲", "character": "主角",
                          "profile_path": "/a101.jpg", "order": 0}]},
    "images": {"posters": [{"file_path": "/p5001.jpg", "iso_639_1": "zh"}],
               "backdrops": [{"file_path": "/b5001.jpg", "iso_639_1": None}]},
}
MOVIE_6001 = {
    "id": 6001, "title": "测试电影", "original_title": "Test Movie",
    "release_date": "2023-05-06", "overview": "测试电影简介",
    "poster_path": "/p6001.jpg", "backdrop_path": "/b6001.jpg",
    "genres": [{"id": 28, "name": "动作"}],
    "vote_average": 7.2, "runtime": 110, "imdb_id": "tt9002",
    "external_ids": {"imdb_id": "tt9002"},
    "credits": {"cast": [{"id": 102, "name": "演员乙", "character": "主演",
                          "profile_path": "/a102.jpg", "order": 0}]},
    "images": {"posters": [{"file_path": "/p6001.jpg", "iso_639_1": "zh"}],
               "backdrops": [{"file_path": "/b6001.jpg", "iso_639_1": None}]},
}


@app.get("/fake-tmdb/3/configuration")
def fake_tmdb_configuration(request: Request):
    _log("tmdb", request, dict(request.query_params))
    if request.query_params.get("api_key") == "bad-key-0000":
        return JSONResponse({"status_message": "Invalid API key"}, status_code=401)
    return {"images": {"secure_base_url": "https://image.tmdb.org/t/p/",
                       "base_url": "http://image.tmdb.org/t/p/"}}


@app.get("/fake-tmdb/3/search/tv")
def fake_tmdb_search_tv(request: Request):
    _log("tmdb", request, dict(request.query_params))
    q = request.query_params.get("query", "")
    if "测试剧" in q:
        return {"results": [{"id": 5001, "name": "测试剧",
                             "first_air_date": "2024-03-01",
                             "overview": "测试剧简介",
                             "poster_path": "/p5001.jpg",
                             "media_type": "tv"}]}
    return {"results": []}


@app.get("/fake-tmdb/3/search/movie")
def fake_tmdb_search_movie(request: Request):
    _log("tmdb", request, dict(request.query_params))
    q = request.query_params.get("query", "")
    if "测试电影" in q:
        return {"results": [{"id": 6001, "title": "测试电影",
                             "release_date": "2023-05-06",
                             "overview": "测试电影简介",
                             "poster_path": "/p6001.jpg",
                             "media_type": "movie"}]}
    return {"results": []}


@app.get("/fake-tmdb/3/tv/{tmdb_id}")
def fake_tmdb_tv(tmdb_id: int, request: Request):
    _log("tmdb", request, dict(request.query_params))
    if tmdb_id == 5001:
        return TV_5001
    return JSONResponse({"status_message": "not found"}, status_code=404)


@app.get("/fake-tmdb/3/movie/{tmdb_id}")
def fake_tmdb_movie(tmdb_id: int, request: Request):
    _log("tmdb", request, dict(request.query_params))
    if tmdb_id == 6001:
        return MOVIE_6001
    return JSONResponse({"status_message": "not found"}, status_code=404)


@app.get("/fake-tmdb/3/find/{imdb_id}")
def fake_tmdb_find(imdb_id: str, request: Request):
    _log("tmdb", request, dict(request.query_params))
    if imdb_id == "tt9001":
        return {"tv_results": [{"id": 5001, "name": "测试剧"}], "movie_results": []}
    if imdb_id == "tt9002":
        return {"tv_results": [], "movie_results": [{"id": 6001, "title": "测试电影"}]}
    return {"tv_results": [], "movie_results": []}


# 1x1 JPEG（封面/海报来源占位）
_JPEG = bytes.fromhex(
    "ffd8ffe000104a46494600010100000100010000ffdb004300" + "08" * 64 +
    "ffc00011080001000103011100021101031101ffc4001f000001050101010101010000000000000000"
    "0102030405060708090a0bffc400b5100002010303020403050504040000017d010203000411051221"
    "31410613516107227114328191a1082342b1c11552d1f02433627282090a161718191a25262728292a"
    "3435363738393a434445464748494a535455565758595a636465666768696a737475767778797a8384"
    "85868788898a92939495969798999aa2a3a4a5a6a7a8a9aab2b3b4b5b6b7b8b9bac2c3c4c5c6c7c8c9"
    "cad2d3d4d5d6d7d8d9dae1e2e3e4e5e6e7e8e9eaf1f2f3f4f5f6f7f8f9faffc4001f01000301010105"
    "0101010101010000000000000102030405060708090a0bffc400b51100020102040403040705040400"
    "010277000102031104052131061241510761711322328108144291a1b1c109233352f0156272d10a16"
    "2434e125f11718191a262728292a35363738393a434445464748494a535455565758595a6364656667"
    "68696a737475767778797a82838485868788898a92939495969798999aa2a3a4a5a6a7a8a9aab2b3b4"
    "b5b6b7b8b9bac2c3c4c5c6c7c8c9cad2d3d4d5d6d7d8d9dae2e3e4e5e6e7e8e9eaf2f3f4f5f6f7f8f9"
    "faffda000c03010002110311003f00fbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfb"
    "fbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfb"
    "fbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfb"
    "fbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfb"
    "fbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfb"
    "fbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfb"
    "fbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfb"
    "fbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfb"
    "fbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfb"
    "fbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfb"
    "fbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfb"
    "fbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfb"
    "fbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfb"
    "fbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfbfb"
    "ffd9")


@app.get("/fake-img/{name}")
def fake_img(name: str):
    return Response(content=_JPEG, media_type="image/jpeg")


if __name__ == "__main__":
    import uvicorn

    uvicorn.run(app, host="127.0.0.1", port=int(os.environ.get("PORT", "18111")))
