"""Python 侧驱动：真 drive_changes.poll_once 跑两轮。

用法：run_python.py <captures.json 输出路径>
Env: DATABASE_URL, CEDAR_REF, FIXTURE_DIR, FAKE_BASE（假 Drive 基址）,
     SA_DIR。URL 常量指向假端点；scan_queue.enqueue_targeted 打桩捕获
     （library_id, sorted prefixes, trigger）——捕获点就是 Python 生产
     形态的入队效果（进程内队列），与 Go 侧 Redis 载荷对账。
每轮 stats 以 JSON 行打到 stdout。
"""
import json
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))
FIXTURE = os.environ["FIXTURE_DIR"]
FAKE = os.environ["FAKE_BASE"]
os.environ.setdefault("MOUNT_RCLONE_CONF", os.path.join(FIXTURE, "rclone.conf"))
os.environ.setdefault("RCLONE_SA_DIR", os.environ["SA_DIR"])
os.environ.setdefault("DRIVE_CHANGES_ENABLED", "1")

from backend.emby_server import drive_auth  # noqa: E402
from backend.emby_server import drive_changes  # noqa: E402
from backend.emby_server import scan_queue  # noqa: E402

drive_changes.CHANGES_LIST_URL = FAKE + "/drive/v3/changes"
drive_changes.CHANGES_TOKEN_URL = FAKE + "/drive/v3/changes/startPageToken"
drive_changes.FILES_GET_URL = FAKE + "/drive/v3/files/{file_id}"
drive_auth.TOKEN_URL = FAKE + "/token"
if hasattr(drive_changes, "TOKEN_URL"):
    drive_changes.TOKEN_URL = FAKE + "/token"

captures = []


def cap_enqueue_targeted(library, prefixes, trigger="drive-changes"):
    captures.append({
        "library_id": int(library.id),
        "trigger": trigger,
        "prefixes": sorted(prefixes),
    })
    return {"created": True}


scan_queue.enqueue_targeted = cap_enqueue_targeted

ROUNDS = int(os.environ.get("ROUNDS", "2"))
for rnd in range(ROUNDS):
    before = len(captures)
    stats = drive_changes.poll_once()
    print(json.dumps({"round": rnd + 1, "stats": stats,
                      "captures": captures[before:]}))
    sys.stdout.flush()

with open(sys.argv[1], "w") as f:
    json.dump(captures, f, ensure_ascii=False)
