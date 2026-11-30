"""Dump one side's final state: mirror rows + mirrored files.
Usage: dump.py <db_url> <image_dir> <out_json>
Rows: every field except created_at/updated_at (exact times are not
compared); next_attempt_at is reduced to set/unset. Files: every file
under <image_dir>/cover-mirrors as (rel, sha256, bytes).
"""
import hashlib
import json
import os
import sys

import psycopg2


def main():
    db_url, image_dir, out_path = sys.argv[1], sys.argv[2], sys.argv[3]
    conn = psycopg2.connect(db_url)
    cur = conn.cursor()
    cur.execute("""SELECT source_hash, source_url, source, backend, status,
        mirror_rel, content_type, local_path_hint, attempts, last_error_kind,
        next_attempt_at IS NOT NULL
        FROM emby_cover_mirrors ORDER BY source_hash""")
    cols = ["source_hash", "source_url", "source", "backend", "status",
            "mirror_rel", "content_type", "local_path_hint", "attempts",
            "last_error_kind", "next_attempt_at_set"]
    rows = [dict(zip(cols, r)) for r in cur.fetchall()]
    conn.close()

    mirror_dir = os.path.join(image_dir, "cover-mirrors")
    files = []
    if os.path.isdir(mirror_dir):
        for root, _dirs, names in os.walk(mirror_dir):
            for name in names:
                path = os.path.join(root, name)
                with open(path, "rb") as fh:
                    data = fh.read()
                files.append({
                    "rel": os.path.relpath(path, mirror_dir),
                    "sha256": hashlib.sha256(data).hexdigest(),
                    "bytes": len(data),
                })
    files.sort(key=lambda f: f["rel"])
    with open(out_path, "w") as fh:
        json.dump({"rows": rows, "files": files}, fh, indent=1)
    print("DUMPED rows=%d files=%d -> %s" % (len(rows), len(files), out_path))


if __name__ == "__main__":
    main()
