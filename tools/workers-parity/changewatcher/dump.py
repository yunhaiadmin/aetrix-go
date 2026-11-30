"""changewatcher 对拍终态导出。

用法：dump.py <db_url> <out.json>
导出：快照行（library_id/source_key/rel_path/size；mod_ts 是
浮点时刻、两侧运行时刻不同不比）、源状态（只比失败计数/错误
与两个时刻是否已置）、chase_run 两行（去时间列）、
chase_new_last_found。
"""
import json
import sys

import psycopg2

conn = psycopg2.connect(sys.argv[1])
cur = conn.cursor()
cur.execute("""
    SELECT library_id, source_key, rel_path, size
    FROM chase_file_snapshot ORDER BY library_id, source_key, rel_path
""")
snapshots = [list(r) for r in cur.fetchall()]
cur.execute("""
    SELECT source_key, consec_failures, last_error,
           last_ok_at IS NOT NULL, last_snapshot_at IS NOT NULL
    FROM chase_source_state ORDER BY source_key
""")
states = [list(r) for r in cur.fetchall()]
cur.execute("""
    SELECT libs_checked, files_listed, new_found, scans_triggered,
           status, error
    FROM chase_run ORDER BY id
""")
runs = [list(r) for r in cur.fetchall()]
cur.execute("SELECT value FROM system_configs WHERE key='chase_new_last_found'")
row = cur.fetchone()
with open(sys.argv[2], "w") as f:
    json.dump({"snapshots": snapshots, "states": states, "runs": runs,
               "last_found": row[0] if row else None}, f,
              ensure_ascii=False, sort_keys=True)
print("dumped", sys.argv[2])
