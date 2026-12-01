"""最小 Python 对拍 harness：只挂 Emby 协议面路由（emby_router）。

S1 端点全部落在 emby_router 上（api.py / compat_routes.py 的处理
函数），且 main.py 的三个 installer（session/image/mount）替换的
都不在 S1 范围内，故最小挂载与生产有效表在 S1 集合上等价（有效
路由全清单见 ../effective-routes-em.json，运行期导出）。

S2 追加 media_routes（多版本 / 剧集组 / ThumbnailSet 与 Persons 图
同在 emby_router 上注册，导入即生效）。

S4：会话面（Playing/Progress/Stopped 上报、Sessions 列表/停播）
在生产由 session_routes.install_session_routes 包装替换（键归一
化 HMAC 派生、列表/停播鉴权收口）；harness 自 S4 起同样先调
install_session_routes 再 include_router，使对拍基线 = 生产有效
行为（规格 §2E）。S1–S3 的用例集不含会话路径，基线不受影响
（S3 全量重跑验证）。

S7：流面（stream_routes 的 stream/File/字幕路由 + mount_routes
的 mounted_item_file 替换 item_file）进范围；生产 main.py 的
installer 调用序为 mount → session → image，harness 同序补上
mount installer（image installer 只替换图路由、S2 已按无
installer 基线对拍，不在本片引入）。stream_routes 的通配路由
注册在最后，只兜未匹配路径，不影响 S1–S6 既有路由。
"""
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from fastapi import FastAPI

from backend.emby_server.api import emby_router
from backend.emby_server import compat_routes  # noqa: F401  导入即注册 compat 路由
from backend.emby_server import media_routes  # noqa: F401  S2：多版本/剧集组/缩略图集同在 emby_router
from backend.emby_server import stream_routes  # noqa: F401  S7：流/字幕路由导入即注册
from backend.emby_server.mount_routes import install_mount_routes
from backend.emby_server.session_routes import install_session_routes

app = FastAPI()
install_mount_routes(emby_router)
install_session_routes(emby_router)
app.include_router(emby_router)
