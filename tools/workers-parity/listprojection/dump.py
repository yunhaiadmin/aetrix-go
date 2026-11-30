"""Dump one side's final list-projection state.
Usage: dump.py <db_url> <out_json>
Dumps live + staging rows (library_id, child_count, earliest_added,
cover_tag, computed_at). earliest_added is ISO seconds (or null);
computed_at is reduced to {present, date} -- only emptiness and date
are asserted, never exact seconds.
"""
import json
import sys

import psycopg2


def _iso(dt):
    if dt is None:
        return None
    return dt.replace(microsecond=0).isoformat()


def _computed(dt):
    if dt is None:
        return {"present": False, "date": None}
    return {"present": True, "date": dt.date().isoformat()}


def _rows(cur, table):
    cur.execute(
        "SELECT library_id, child_count, earliest_added, cover_tag,"
        " computed_at FROM %s ORDER BY library_id" % table)
    out = []
    for lid, count, earliest, tag, computed in cur.fetchall():
        out.append({
            "library_id": lid,
            "child_count": count,
            "earliest_added": _iso(earliest),
            "cover_tag": tag,
            "computed_at": _computed(computed),
        })
    return out


def main():
    db_url, out_path = sys.argv[1], sys.argv[2]
    conn = psycopg2.connect(db_url)
    try:
        cur = conn.cursor()
        live = _rows(cur, "emby_library_list_projection")
        staging = _rows(cur, "emby_library_list_projection_staging")
    finally:
        conn.close()
    with open(out_path, "w") as fh:
        json.dump({"live": live, "staging": staging}, fh, indent=1)
    print("DUMPED live=%d staging=%d -> %s" % (len(live), len(staging), out_path))


if __name__ == "__main__":
    main()
