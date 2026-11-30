#!/usr/bin/env python3
"""基准：100 个 SA 的 premint 全程耗时（Python 侧）。
环境: CEDAR_REF、SA_DIR（100 个 SA）、TOKEN_URL（假端点）。
口径与生产启动钩子一致：max_workers=2；错峰 0（只测铸币吞吐，
不测人为等待）。"""
import os
import sys
import time

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))
os.environ["RCLONE_SA_DIR"] = os.environ["SA_DIR"]

from backend.emby_server import drive_auth, drive_changes  # noqa: E402

drive_changes.TOKEN_URL = os.environ["TOKEN_URL"]


def main() -> None:
    started = time.perf_counter()
    result = drive_auth.premint_tokens(max_workers=2, stagger_seconds=0.0)
    elapsed = time.perf_counter() - started
    print(f"python premint: total={result.get('total')} ok={result.get('ok')} "
          f"failed={result.get('failed')} wall={elapsed:.3f}s")


if __name__ == "__main__":
    main()
