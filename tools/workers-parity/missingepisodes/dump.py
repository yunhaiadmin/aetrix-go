"""Dump one side's final state.
Usage: dump.py <db_url> <out_json>
Timestamps are ISO strings; compare.py asserts only null-ness + date.
"""
import json
import sys
from datetime import datetime


def ts(v):
    if v is None:
        return None
    if isinstance(v, datetime):
        return v.isoformat(timespec="seconds")
    return str(v)


def main():
    db_url, out_path = sys.argv[1], sys.argv[2]
    import psycopg2
    conn = psycopg2.connect(db_url)
    cur = conn.cursor()
    cur.execute("""SELECT series_item_id, tmdb_id, series_name, library_id,
        missing_detail, missing_count, status,
        first_detected_at, last_checked_at, resolved_at
        FROM emby_missing_episode_records ORDER BY series_item_id""")
    records = []
    for row in cur.fetchall():
        records.append({
            "series_item_id": row[0], "tmdb_id": row[1],
            "series_name": row[2], "library_id": row[3],
            "missing_detail": row[4], "missing_count": row[5],
            "status": row[6], "first_detected_at": ts(row[7]),
            "last_checked_at": ts(row[8]), "resolved_at": ts(row[9]),
        })
    cur.execute("SELECT id, status, request_detail FROM movie_requests ORDER BY id")
    requests = [{"id": r[0], "status": r[1], "request_detail": r[2]}
                for r in cur.fetchall()]
    cur.execute("""SELECT kind, subject_id, user_id, title, status
        FROM tg_proactive_notices ORDER BY kind, subject_id, user_id""")
    notices = [{"kind": r[0], "subject_id": r[1], "user_id": r[2],
                "title": r[3], "status": r[4]} for r in cur.fetchall()]
    conn.close()
    with open(out_path, "w") as fh:
        json.dump({"records": records, "requests": requests,
                   "notices": notices}, fh, indent=1, ensure_ascii=False)
    print("DUMPED records=%d requests=%d notices=%d -> %s" % (
        len(records), len(requests), len(notices), out_path))


if __name__ == "__main__":
    main()
