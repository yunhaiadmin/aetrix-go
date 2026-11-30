"""Python 侧驱动：真 fs_watcher 端到端（真 inotify 事件）。

Env: DATABASE_URL, CEDAR_REF, MEDIA_DIR。
FS_WATCH_MAX_SUBDIRS=100 由 rerun.sh 在启动前导出（模块级常量）。
防抖/最小间隔在本进程内 patch 成 0.2s / 0.3s（生产缺省 1s/60s
太慢不适合对拍；Go 侧用 Config 字段给同值）。
流程：start → 等 sync 完成（watched 含 1、2）→ 往 libA/sub1 与
libB 各写一个文件 → 等两次入队捕获 → 输出 status + captures。
scan_queue.enqueue 打桩捕获（进程内入队点即生产入队效果）。
"""
import json
import os
import sys
import time

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))
MEDIA = os.environ["MEDIA_DIR"]

from backend.emby_server import fs_watcher, scan_queue  # noqa: E402

fs_watcher.FS_EVENT_DEBOUNCE_SEC = 0.2
fs_watcher.FS_EVENT_MIN_INTERVAL_SEC = 0.3

captures = []


def cap_enqueue(library, trigger="scan", **kw):
    captures.append([int(library.id), trigger])
    return {"created": True}


scan_queue.enqueue = cap_enqueue


def wait_for(pred, timeout=15.0):
    deadline = time.time() + timeout
    while time.time() < deadline:
        if pred():
            return True
        time.sleep(0.1)
    return False


if not fs_watcher.start_fs_watcher():
    print(json.dumps({"error": "start failed"}))
    sys.exit(1)
try:
    ok = wait_for(lambda: set(fs_watcher.watcher_status()["watched_libraries"]) >= {1, 2})
    if not ok:
        print(json.dumps({"error": "sync timeout",
                          "status": fs_watcher.watcher_status()}))
        sys.exit(1)
    with open(os.path.join(MEDIA, "libA", "sub1", "new-a.mkv"), "wb") as f:
        f.write(b"x" * 64)
    if not wait_for(lambda: [1, "fs-event"] in captures):
        print(json.dumps({"error": "libA capture timeout", "captures": captures}))
        sys.exit(1)
    with open(os.path.join(MEDIA, "libB", "new-b.mkv"), "wb") as f:
        f.write(b"x" * 64)
    if not wait_for(lambda: [2, "fs-event"] in captures):
        print(json.dumps({"error": "libB capture timeout", "captures": captures}))
        sys.exit(1)
    time.sleep(0.5)
    status = fs_watcher.watcher_status()
    print(json.dumps({
        "captures": captures,
        "watched": status["watched_libraries"],
        "degraded": status["degraded"],
        "triggers": status["stats"]["triggers"],
        "errors": status["stats"]["errors"],
        "events_positive": status["stats"]["events"] > 0,
    }, ensure_ascii=False))
finally:
    fs_watcher.stop_fs_watcher()
