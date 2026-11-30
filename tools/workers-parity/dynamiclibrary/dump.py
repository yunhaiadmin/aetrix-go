"""dynamiclibrary 对拍终态导出。

用法：dump.py <db_url> <out.json>
导出两动态库的刷新终态 + 成员表。next_refresh_at 归一化：
成功的日级规则只比时刻（HH:MM）；失败保留的 claim 租约
（未来 10–50 分钟内）记 "lease"。refresh_stats 解析成 dict 比。
"""
import json
import sys
from datetime import datetime, timedelta

import psycopg2

conn = psycopg2.connect(sys.argv[1])
cur = conn.cursor()
cur.execute("""
    SELECT id, item_count, last_refresh_status, last_refresh_error,
           refresh_stats, next_refresh_at
    FROM emby_libraries WHERE id IN (2, 3) ORDER BY id
""")
libs = {}
now = datetime.now()  # 两侧存的都是本地墙钟 naive 值
for (lid, count, status, error, stats, nxt) in cur.fetchall():
    if nxt is None:
        nxt_norm = None
    elif now + timedelta(minutes=10) < nxt < now + timedelta(minutes=50):
        nxt_norm = "lease"
    else:
        nxt_norm = nxt.strftime("%H:%M")
    libs[str(lid)] = {
        "item_count": count, "status": status, "error": error,
        "stats": json.loads(stats) if stats else None,
        "next": nxt_norm,
    }
cur.execute("""
    SELECT library_id, item_id, rank, source, generation
    FROM emby_dynamic_library_items ORDER BY library_id, rank
""")
members = [list(r) for r in cur.fetchall()]
cur.execute("SELECT key FROM system_configs WHERE key LIKE 'items_dedup_version_lib_%'")
versions = sorted(r[0] for r in cur.fetchall())
with open(sys.argv[2], "w") as f:
    json.dump({"libraries": libs, "members": members,
               "version_keys": versions}, f, ensure_ascii=False, sort_keys=True)
print("dumped", sys.argv[2])
