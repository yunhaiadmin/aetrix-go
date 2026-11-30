"""最小 Python 对拍 harness：只挂 Emby 协议面路由（emby_router）。

S1 端点全部落在 emby_router 上（api.py / compat_routes.py 的处理
函数），且 main.py 的三个 installer（session/image/mount）替换的
都不在 S1 范围内，故最小挂载与生产有效表在 S1 集合上等价（有效
路由全清单见 ../effective-routes-em.json，运行期导出）。

S2 追加 media_routes（多版本 / 剧集组 / ThumbnailSet 与 Persons 图
同在 emby_router 上注册，导入即生效）。
"""
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from fastapi import FastAPI

from backend.emby_server.api import emby_router
from backend.emby_server import compat_routes  # noqa: F401  导入即注册 compat 路由
from backend.emby_server import media_routes  # noqa: F401  S2：多版本/剧集组/缩略图集同在 emby_router

app = FastAPI()
app.include_router(emby_router)
