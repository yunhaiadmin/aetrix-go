"""Dump one side's final state: cursor + subtitle tracks + items.
Usage: dump.py <db_url> <out_json>
Tracks come from emby_media_streams (the real table; the task brief's
"emby_subtitles" name does not exist in cedar-stack).
"""
import json
import sys

import psycopg2


def main():
    db_url, out_path = sys.argv[1], sys.argv[2]
    conn = psycopg2.connect(db_url)
    cur = conn.cursor()
    cur.execute("SELECT value FROM system_configs WHERE key='subtitle_scan_cursor'")
    row = cur.fetchone()
    cursor = row[0] if row else None
    cur.execute("""SELECT item_id, stream_index, stream_type, codec, language,
        is_external, is_default, display_title, title, external_path
        FROM emby_media_streams ORDER BY item_id, stream_index""")
    cols = ["item_id", "stream_index", "stream_type", "codec", "language",
            "is_external", "is_default", "display_title", "title", "external_path"]
    streams = [dict(zip(cols, r)) for r in cur.fetchall()]
    cur.execute("SELECT id, subtitle_languages FROM emby_items ORDER BY id")
    items = [{"id": r[0], "subtitle_languages": r[1]} for r in cur.fetchall()]
    conn.close()
    with open(out_path, "w") as fh:
        json.dump({"cursor": cursor, "streams": streams, "items": items},
                  fh, indent=1, ensure_ascii=False)
    print("DUMPED cursor=%s streams=%d items=%d -> %s" % (
        cursor, len(streams), len(items), out_path))


if __name__ == "__main__":
    main()
