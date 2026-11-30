"""Step-4 S4 scanner parity: Python side driver.

Usage: run_python.py <lib_id> [<lib_id> ...]
Env: DATABASE_URL, CEDAR_REF. Prints one JSON line per library:
{"library_id": N, "stats": {...}}（stats 为 scan_library_sync 返回的
原始 dict，compare.py 只取白名单计数键比对）。
"""
import json
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/worktrees/cedar-step4-read"))

from backend.database import SessionLocal  # noqa: E402
from backend.emby_server import models as em  # noqa: E402
from backend.emby_server import scanner  # noqa: E402


def main():
    db = SessionLocal()
    try:
        for raw in sys.argv[1:]:
            lib_id = int(raw)
            lib = db.query(em.Library).filter(em.Library.id == lib_id).first()
            if lib is None:
                print(json.dumps({"library_id": lib_id, "error": "missing"}))
                continue
            stats = scanner.scan_library_sync(db, lib, trigger="manual")
            print(json.dumps({"library_id": lib_id, "stats": stats},
                             ensure_ascii=False, default=str))
            db.expire_all()
    finally:
        db.close()


if __name__ == "__main__":
    main()
