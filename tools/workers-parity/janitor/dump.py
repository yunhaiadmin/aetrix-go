#!/usr/bin/env python3
"""Dump the post-run state (DB tables + file trees) as JSON.

Normalization: session timestamps that are written from "now"
during the run (settled markers, NULL-heartbeat end times) are
reported as "SET" instead of the raw timestamp; every other value
is compared verbatim.
"""
import json
import os
import sys

sys.path.insert(0, "/data/home/gate-shell-repo")

from sqlalchemy import text  # noqa: E402

from backend.database import SessionLocal  # noqa: E402


def _tree(root):
    out = {}
    for dirpath, _dirs, files in os.walk(root):
        for name in files:
            p = os.path.join(dirpath, name)
            out[os.path.relpath(p, root)] = os.path.getsize(p)
    return out


def main():
    out_path = sys.argv[1]
    img = os.environ["JANITOR_IMG_DIR"]
    sub = os.environ["JANITOR_SUB_DIR"]
    tmdb = os.environ["JANITOR_TMDB_DIR"]
    db = SessionLocal()
    try:
        q = lambda sql: db.execute(text(sql)).fetchall()  # noqa: E731
        sessions = []
        for sid, ended, settled, pos in q(
                "SELECT id, ended_at, rewards_settled_at, position_ticks"
                " FROM emby_playback_sessions ORDER BY id"):
            sessions.append([
                sid,
                None if ended is None else (
                    "SET" if sid == 4 else str(ended)),
                None if settled is None else (
                    "SET" if sid in (1, 4) else str(settled)),
                pos,
            ])
        dump = {
            "sessions": sessions,
            "token_ids": [r[0] for r in q(
                "SELECT id FROM emby_api_tokens ORDER BY id")],
            "facets": [list(r) for r in q(
                "SELECT item_id, kind, value FROM emby_item_facets"
                " ORDER BY item_id, kind, value")],
            "facets_watermark": q(
                "SELECT value FROM system_configs"
                " WHERE key='item_facets_backfill_max_id'")[0][0],
            "last_content": {
                str(r[0]): (None if r[1] is None else str(r[1]))
                for r in q(
                    "SELECT id, last_content_added_at FROM emby_items"
                    " ORDER BY id")
            },
            "scan_dir_libs": [r[0] for r in q(
                "SELECT library_id FROM emby_scan_dirs"
                " ORDER BY library_id")],
            "scan_run_ids": [r[0] for r in q(
                "SELECT id FROM emby_scan_runs ORDER BY id")],
            "decision_round_ids": [r[0] for r in q(
                "SELECT id FROM transfer_decision_rounds ORDER BY id")],
            "drive_error_ids": [r[0] for r in q(
                "SELECT id FROM drive_api_error_events ORDER BY id")],
            "play_access_ids": [r[0] for r in q(
                "SELECT id FROM drive_play_access_events ORDER BY id")],
            "ai_usage": [list(r) for r in q(
                "SELECT day, count FROM ai_usage ORDER BY day")],
            "files_img": _tree(img),
            "files_sub": _tree(sub),
            "files_tmdb": _tree(tmdb),
        }
    finally:
        db.close()
    with open(out_path, "w") as fh:
        json.dump(dump, fh, sort_keys=True, indent=1)
    print("dumped", out_path)


if __name__ == "__main__":
    main()
