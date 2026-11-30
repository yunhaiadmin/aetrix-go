"""两轮之间的变异（run_python.py 用；godriver 内有等价实现）。

- 本地：MEDIA_DIR/libA/new1.mkv（mtime=现在）；
- RC 树：/剧集 下加「新剧集」目录及其 E01.mkv；
- Drive 树：/电影 下加「新片.mkv」；
- 回拨 chase_source_state.last_snapshot_at 2 小时（绕过远程
  1 小时快照节流，否则次轮远程源被节流跳过）。
"""
import json
import os

import psycopg2

FOLDER = "application/vnd.google-apps.folder"


def mutate(db_url, fixture, media):
    with open(os.path.join(media, "libA", "new1.mkv"), "wb") as f:
        f.write(b"x" * 128)
    with open(os.path.join(fixture, "rc_tree.json")) as f:
        rc = json.load(f)
    rc["dirs"]["剧集"].append(
        {"name": "新剧集", "dir": True, "size": 0,
         "modtime": "2024-06-01T00:00:00.000Z", "id": ""})
    rc["dirs"]["剧集/新剧集"] = [
        {"name": "E01.mkv", "dir": False, "size": 200,
         "modtime": "2024-06-01T00:00:00.000Z", "id": "rc-f2"}]
    with open(os.path.join(fixture, "rc_tree.json"), "w") as f:
        json.dump(rc, f, ensure_ascii=False)
    with open(os.path.join(fixture, "drive_tree.json")) as f:
        dv = json.load(f)
    dv["files"].append(
        {"id": "f_new", "name": "新片.mkv", "parent": "fld_movie",
         "mime": "video/x-matroska", "size": "400",
         "modified": "2024-06-01T00:00:00.000Z"})
    with open(os.path.join(fixture, "drive_tree.json"), "w") as f:
        json.dump(dv, f, ensure_ascii=False)
    conn = psycopg2.connect(db_url)
    cur = conn.cursor()
    cur.execute("UPDATE chase_source_state "
                "SET last_snapshot_at = last_snapshot_at - interval '2 hours' "
                "WHERE last_snapshot_at IS NOT NULL")
    conn.commit()
    conn.close()
