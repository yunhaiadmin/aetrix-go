"""Dump emby_people end state to JSON. Usage: dump.py <DATABASE_URL> <outjson>.
Rows: {id, item_id, name, role, image, person_tmdb_id} ordered by id.
NULLs stay null (both sides must agree on null vs value).
"""
import json
import sys

import psycopg2

url, out_path = sys.argv[1], sys.argv[2]
conn = psycopg2.connect(url)
try:
    cur = conn.cursor()
    cur.execute("SELECT id, item_id, name, role, image, person_tmdb_id "
                "FROM emby_people ORDER BY id")
    cols = [d[0] for d in cur.description]
    rows = [dict(zip(cols, r)) for r in cur.fetchall()]
finally:
    conn.close()
with open(out_path, "w") as fh:
    json.dump({"people": rows}, fh)
print("DUMPED people=%d -> %s" % (len(rows), out_path))
