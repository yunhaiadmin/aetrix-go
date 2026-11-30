"""Python 侧驱动：真 change_watcher._check_once 跑两轮。

Env: DATABASE_URL, CEDAR_REF, FIXTURE_DIR, MEDIA_DIR, FAKE_BASE
（假 Drive 基址）, SA_DIR。
打桩：mount_drive.FILES_URL 与 drive_auth.TOKEN_URL 指向假
端点；scan_queue.enqueue_targeted 捕获 (library_id, prefixes,
trigger)——进程内入队点即生产入队效果，与 Go 侧桥载荷对账。
每轮一行 JSON：{round, captures}。
"""
import json
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
FIXTURE = os.environ["FIXTURE_DIR"]
MEDIA = os.environ["MEDIA_DIR"]
FAKE = os.environ["FAKE_BASE"]
os.environ.setdefault("RCLONE_SA_DIR", os.environ["SA_DIR"])
os.environ.setdefault("MOUNT_RCLONE_CONF", os.path.join(FIXTURE, "rclone.conf"))

from backend.emby_server import change_watcher, drive_auth, drive_changes, mount_drive, scan_queue  # noqa: E402
import mutate  # noqa: E402

mount_drive.FILES_URL = FAKE + "/drive/v3/files"
drive_auth.TOKEN_URL = FAKE + "/token"
# SA 换 token 走 drive_changes 自己的常量（aud 与 POST 地址同源）。
drive_changes.TOKEN_URL = FAKE + "/token"

captures = []


def cap_enqueue_targeted(library, prefixes, trigger="chase-new"):
    captures.append({
        "library_id": int(library.id),
        "trigger": trigger,
        "prefixes": sorted(prefixes),
    })
    return {"created": True}


scan_queue.enqueue_targeted = cap_enqueue_targeted

for rnd in (1, 2):
    before = len(captures)
    change_watcher._check_once()
    print(json.dumps({"round": rnd, "captures": captures[before:]},
                     ensure_ascii=False))
    sys.stdout.flush()
    if rnd == 1:
        mutate.mutate(os.environ["DATABASE_URL"], FIXTURE, MEDIA)
