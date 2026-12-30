-- 2026-12-30 enrich_status 分布计数窄部分索引：线上 pg_stat_statements
-- 排行第二（累计 19.2 万次、均值 192ms、合计 36,826s）的查询
--   SELECT COALESCE(enrich_status,'unknown'), count(*) FROM emby_items
--   WHERE deleted_at IS NULL AND merged_into_id IS NULL GROUP BY 1
-- 原 planner 只能选 idx_item_enrich_claim_cover（带 15 个 INCLUDE 列
-- 的大覆盖索引，单次 3.1 万 buffer）。本索引只带 enrich_status 一列、
-- 部分谓词与 query 的 WHERE 逐字一致（deleted_at IS NULL AND
-- merged_into_id IS NULL），Index Only Scan 的索引体积大幅缩小；
-- 代码侧同时加了 60s 进程内短缓存（ADMIN_STATUS_COUNTS_TTL_SEC）把
-- 轮询放大的重复查询合并。
-- 仓内无迁移运行器，索引由 internal/biz/adminenrich.go 的
-- ensureEnrichCountsIndex 在 biz 启动时幂等建回（dbx.EnsureIndex 预检 +
-- CONCURRENTLY），本文件为存档、两处须同步；建索引失败只记日志、
-- 不挡启动。
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_item_enrich_counts
  ON emby_items (enrich_status)
  WHERE deleted_at IS NULL AND merged_into_id IS NULL;
