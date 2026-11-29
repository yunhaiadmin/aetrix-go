"""最小 Python 对拍 harness：只挂 Emby 协议面 + 媒体/图片路由。"""
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/worktrees/cedar-ref"))

from fastapi import FastAPI

from backend.emby_server.api import emby_router
from backend.emby_server import media_routes  # noqa: F401  导入即注册
from backend.emby_server.image_routes import install_image_routes

install_image_routes(emby_router)

app = FastAPI()
app.include_router(emby_router)
