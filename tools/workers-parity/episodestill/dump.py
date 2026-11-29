"""状态导出（两侧共用）：把 episode_still 相关终态导成归一化 JSON。

用法：dump.py <out.json>
Env: DATABASE_URL, CEDAR_REF, EMBY_IMAGE_DIR（当侧图床目录）。
归一化：
- poster_path 去掉当侧图床前缀，只留分片相对路径；
- last_attempt_at 只记是否落在今天（与当日 0 点比）；
- 落图文件附 sha256（两侧同 ffmpeg 同参，字节须逐字一致）。
"""
import hashlib
import json
import os
import sys
from datetime import datetime

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/worktrees/cedar-tip"))

from backend.database import SessionLocal  # noqa: E402
from backend.emby_server import models as em  # noqa: E402

IMAGE_DIR = os.environ.get("EMBY_IMAGE_DIR", "")


def rel(path):
    if not path:
        return None
    if IMAGE_DIR and path.startswith(IMAGE_DIR):
        return path[len(IMAGE_DIR):].lstrip("/")
    return path


def sha256_file(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def main():
    day_start = datetime.now().replace(hour=0, minute=0, second=0, microsecond=0)
    db = SessionLocal()
    out = {"items": {}, "attempts": {}, "files": {}}
    for it in db.query(em.MediaItem).order_by(em.MediaItem.id).all():
        out["items"][str(it.id)] = {
            "item_type": it.item_type,
            "poster_path": rel(it.poster_path),
            "primary_image_source": it.primary_image_source,
            "poster_blur_hash": it.poster_blur_hash,
            "has_poster_file": bool(it.poster_path) and os.path.exists(it.poster_path),
        }
        if it.poster_path and os.path.exists(it.poster_path):
            out["files"][rel(it.poster_path)] = sha256_file(it.poster_path)
    for a in db.query(em.EpisodeStillAttempt).order_by(
            em.EpisodeStillAttempt.item_id).all():
        out["attempts"][str(a.item_id)] = {
            "attempts": a.attempts,
            "status": a.status,
            "last_error": a.last_error,
            "tried_today": bool(a.last_attempt_at) and a.last_attempt_at >= day_start,
        }
    db.close()
    with open(sys.argv[1], "w", encoding="utf-8") as f:
        json.dump(out, f, ensure_ascii=False, indent=1, sort_keys=True)
    print("dumped", sys.argv[1])


if __name__ == "__main__":
    main()
