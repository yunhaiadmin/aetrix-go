"""导出一侧夹具库的终态（对拍比对用）。

用法：dump.py <DATABASE_URL> <out.json>
导出：page token 终态、心跳（去掉 last_poll_at）、chase_run 行
（去掉时间列）、已软删条目 id 集。
"""
import json
import sys

import psycopg2

conn = psycopg2.connect(sys.argv[1])
cur = conn.cursor()

cur.execute("SELECT key, value FROM system_configs WHERE key LIKE 'drive_changes_page_token_%'")
tokens = {k[len("drive_changes_page_token_"):]: v for k, v in cur.fetchall()}

cur.execute("SELECT value FROM system_configs WHERE key = 'drive_changes_heartbeat'")
row = cur.fetchone()
heartbeat = None
if row:
    heartbeat = json.loads(row[0])
    heartbeat.pop("last_poll_at", None)

cur.execute("""SELECT source, libs_checked, files_listed, new_found,
                      scans_triggered, status, error
               FROM chase_run ORDER BY id""")
chase = [list(r) for r in cur.fetchall()]

cur.execute("SELECT id FROM emby_items WHERE deleted_at IS NOT NULL ORDER BY id")
deleted = [r[0] for r in cur.fetchall()]

with open(sys.argv[2], "w") as f:
    json.dump({"page_tokens": tokens, "heartbeat": heartbeat,
               "chase_run": chase, "deleted_item_ids": deleted},
              f, ensure_ascii=False, indent=1)
print("dumped", sys.argv[2])
