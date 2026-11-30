"""Dump one side's final item-sort-projection state.
Usage: dump.py <db_url> <out_json>
Dumps emby_item_sort_projection rows (item_id, library_id, title_key,
year_key, computed_at). computed_at is reduced to {present, date} --
only emptiness and date are asserted, never exact seconds.
"""
import json
import sys

import psycopg2


def main():
    db_url, out_path = sys.argv[1], sys.argv[2]
    conn = psycopg2.connect(db_url)
    try:
        cur = conn.cursor()
        cur.execute(
            "SELECT item_id, library_id, title_key, year_key, computed_at"
            " FROM emby_item_sort_projection ORDER BY item_id")
        rows = []
        for item_id, lib, title_key, year_key, computed in cur.fetchall():
            rows.append({
                "item_id": item_id,
                "library_id": lib,
                "title_key": title_key,
                "year_key": year_key,
                "computed_at": (
                    {"present": False, "date": None} if computed is None
                    else {"present": True, "date": computed.date().isoformat()}),
            })
    finally:
        conn.close()
    with open(out_path, "w") as fh:
        json.dump({"rows": rows}, fh, indent=1)
    print("DUMPED rows=%d -> %s" % (len(rows), out_path))


if __name__ == "__main__":
    main()
