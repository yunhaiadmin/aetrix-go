"""Python 侧驱动：真 dynamic_library._tick 跑一轮。

Env: DATABASE_URL, CEDAR_REF。种子已把两动态库的
next_refresh_at 设为过去时刻，tick 会逐库刷新；结果全在库里，
由 dump.py 导出比对。本脚本只确认 tick 无异常返回。
"""
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from backend.emby_server import dynamic_library  # noqa: E402

dynamic_library._tick()
print("tick done")
