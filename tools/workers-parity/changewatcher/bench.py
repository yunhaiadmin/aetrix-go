"""changewatcher 基准（Python 侧）：基线轮 _check_once 计时。

Env 同 run_python.py（另需 MOUNT_LIST_CACHE_SECONDS=0 由
bench.sh 导出）。基线轮 = 全量列举 + 快照落库，无入队。
"""
import os
import sys
import time

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))
FIXTURE = os.environ["FIXTURE_DIR"]
FAKE = os.environ["FAKE_BASE"]
os.environ.setdefault("RCLONE_SA_DIR", os.environ["SA_DIR"])
os.environ.setdefault("MOUNT_RCLONE_CONF", os.path.join(FIXTURE, "rclone.conf"))

from backend.emby_server import change_watcher, drive_auth, drive_changes, mount_drive  # noqa: E402

mount_drive.FILES_URL = FAKE + "/drive/v3/files"
drive_auth.TOKEN_URL = FAKE + "/token"
drive_changes.TOKEN_URL = FAKE + "/token"

t0 = time.perf_counter()
change_watcher._check_once()
print("python _check_once baseline: %.1f ms" % ((time.perf_counter() - t0) * 1000))
