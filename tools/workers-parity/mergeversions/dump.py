"""mergeversions 对拍终态导出。

用法：dump.py <db_url> <out.json>
导出 emby_items 全部行：以 guid 为键（新建季行两侧 id 不同、guid
同为 md5 确定值），merged_into/parent/series 一律解析成目标 guid；
另导出 dedup 版本号键是否存在。时间戳列不导（repair 打戳只导
布尔）。
"""
import json
import sys

import psycopg2

conn = psycopg2.connect(sys.argv[1])
cur = conn.cursor()
cur.execute("SELECT id, guid FROM emby_items")
guid_of = dict(cur.fetchall())
cur.execute("""
    SELECT guid, item_type, name, tmdb_id, production_year, enrich_status,
           merged_into_id, parent_id, series_id, season_number,
           episode_number, tmdb_loose_repair_at IS NOT NULL
    FROM emby_items ORDER BY guid
""")
items = []
for (g, t, name, tmdb, year, status, merged, parent, series,
     season, episode, repaired) in cur.fetchall():
    items.append({
        "guid": g, "item_type": t, "name": name, "tmdb_id": tmdb,
        "year": year, "enrich_status": status,
        "merged_into": guid_of.get(merged), "parent": guid_of.get(parent),
        "series": guid_of.get(series), "season": season,
        "episode": episode, "repaired": repaired,
    })
cur.execute("SELECT key FROM system_configs WHERE key LIKE 'items_dedup_version_lib_%'")
versions = sorted(r[0] for r in cur.fetchall())
with open(sys.argv[2], "w") as f:
    json.dump({"items": items, "version_keys": versions}, f,
              ensure_ascii=False, sort_keys=True)
print("dumped", sys.argv[2])
