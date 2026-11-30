"""Dump one side's final state for cover rotation parity.

Usage: dump.py <db_url> <img_dir> <out_json>
Captures: every library's cover-relevant columns (cover_path with the
versioned 8-hex segment normalized), the daily-rotation date marker,
and the image-dir file inventory (relpath normalized the same way,
with PIL format/size per file).
"""
import json
import os
import re
import sys

from PIL import Image

VER_RE = re.compile(r"\.[0-9a-f]{8}\.webp$")


def norm(path):
    if not path:
        return path
    return VER_RE.sub(".<VER>.webp", path)


def main():
    db_url, img_dir, out_path = sys.argv[1], sys.argv[2], sys.argv[3]
    import psycopg2
    conn = psycopg2.connect(db_url)
    cur = conn.cursor()
    cur.execute(
        "SELECT id, name, kind, collection_type, cover_path, cover_source,"
        " cover_template, cover_title, cover_subtitle, cover_refresh_mode,"
        " cover_auto_regen FROM emby_libraries ORDER BY id")
    libs = []
    for row in cur.fetchall():
        libs.append({
            "id": row[0], "name": row[1], "kind": row[2],
            "collection_type": row[3], "cover_path": norm(row[4]),
            "cover_source": row[5], "cover_template": row[6],
            "cover_title": row[7], "cover_subtitle": row[8],
            "cover_refresh_mode": row[9], "cover_auto_regen": row[10],
        })
    cur.execute("SELECT value FROM system_configs WHERE key="
                "'library_cover_daily_rotation_last_date'")
    row = cur.fetchone()
    marker = row[0] if row else None
    conn.close()

    files = []
    for root, _dirs, names in os.walk(img_dir):
        for name in names:
            path = os.path.join(root, name)
            try:
                with Image.open(path) as im:
                    fmt, w, h = im.format, im.size[0], im.size[1]
            except Exception as e:
                fmt, w, h = "UNREADABLE:%s" % e, 0, 0
            files.append({
                "rel": norm(os.path.relpath(path, img_dir)),
                "format": fmt, "w": w, "h": h,
                "bytes": os.path.getsize(path),
            })
    files.sort(key=lambda f: f["rel"])
    with open(out_path, "w") as fh:
        json.dump({"marker": marker, "libraries": libs, "files": files},
                  fh, indent=1)
    print("DUMPED libs=%d files=%d marker=%s -> %s"
          % (len(libs), len(files), marker, out_path))


if __name__ == "__main__":
    main()
