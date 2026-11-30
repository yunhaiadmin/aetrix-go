"""Dump one side's final state: watermark + variant inventory.
Usage: dump.py <db_url> <img_dir> <out_json>
Inventory lists (relpath, format, w, h, size_bytes) for every _w*.jpg
file under img_dir; bytes count is informational only.
"""
import json
import os
import sys

from PIL import Image


def main():
    db_url, img_dir, out_path = sys.argv[1], sys.argv[2], sys.argv[3]
    import psycopg2
    conn = psycopg2.connect(db_url)
    cur = conn.cursor()
    cur.execute("SELECT value FROM system_configs WHERE key='thumb_backfill_last_id'")
    row = cur.fetchone()
    watermark = int(row[0]) if row else 0
    conn.close()

    files = []
    for root, _dirs, names in os.walk(img_dir):
        for name in names:
            if "_w" not in name or not name.endswith(".jpg"):
                continue
            path = os.path.join(root, name)
            try:
                with Image.open(path) as im:
                    fmt, w, h = im.format, im.size[0], im.size[1]
            except Exception as e:
                fmt, w, h = "UNREADABLE:%s" % e, 0, 0
            files.append({
                "rel": os.path.relpath(path, img_dir),
                "format": fmt,
                "w": w, "h": h,
                "bytes": os.path.getsize(path),
            })
    files.sort(key=lambda f: f["rel"])
    with open(out_path, "w") as fh:
        json.dump({"watermark": watermark, "files": files}, fh, indent=1)
    print("DUMPED watermark=%d files=%d -> %s" % (watermark, len(files), out_path))


if __name__ == "__main__":
    main()
