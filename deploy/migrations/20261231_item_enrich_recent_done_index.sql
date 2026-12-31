-- 2026-12-31 enrich 近窗口完成计数部分索引：health 聚合每轮必跑
--   SELECT count(*) FROM emby_items
--   WHERE enrich_status = 'done' AND last_scraped_at >= $1
--     AND deleted_at IS NULL AND merged_into_id IS NULL
-- 原先沿 idx_item_enrich_counts 扫全部 35.8 万 'done' 行再逐行
-- 过滤 last_scraped_at（生产 EXPLAIN：66,755 buffer、208–251ms；
-- pg_stat_statements 累计 41,158 次均值 226.8ms），是 health 刷新
-- 0.5–1.7 秒里最大的一段。本索引只带 last_scraped_at 一列、部分
-- 谓词与查询 WHERE 逐字一致，近窗口计数走 Index Only 范围扫。
-- 仓内无迁移运行器，索引由 internal/biz/adminpanel.go 的
-- ensureEnrichRecentDoneIndex 在 biz 启动 deferred DDL 幂等建回
-- （dbx.EnsureIndex 预检 + CONCURRENTLY），本文件为存档、两处须
-- 同步；建索引失败只记日志、不挡启动。
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_item_enrich_recent_done
  ON emby_items (last_scraped_at)
  WHERE enrich_status = 'done' AND deleted_at IS NULL AND merged_into_id IS NULL;
