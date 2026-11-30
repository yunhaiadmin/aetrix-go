"""Python 侧驱动：真 merge_versions_worker._merge_once 跑一轮。

Env: DATABASE_URL, CEDAR_REF。输出一行 JSON {groups, merged}
（_merge_once 返回值：组数只数严格通道）。
"""
import json
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from backend.emby_server import merge_versions_worker  # noqa: E402

groups, merged = merge_versions_worker._merge_once()
print(json.dumps({"groups": groups, "merged": merged}))
