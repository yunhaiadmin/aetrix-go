"""autoscan 对拍终态导出：auto_scan 三键的最终值。

用法：dump.py <db_url> <out.json>
"""
import json
import sys

import psycopg2

conn = psycopg2.connect(sys.argv[1])
cur = conn.cursor()
cur.execute("SELECT key, value FROM system_configs "
            "WHERE key IN ('auto_scan_last_run', 'auto_scan_time') ORDER BY key")
out = {"configs": dict(cur.fetchall())}
cur.execute("SELECT id FROM emby_libraries ORDER BY id")
out["libraries"] = [r[0] for r in cur.fetchall()]
with open(sys.argv[2], "w") as f:
    json.dump(out, f, ensure_ascii=False, sort_keys=True)
print("dumped", sys.argv[2])
