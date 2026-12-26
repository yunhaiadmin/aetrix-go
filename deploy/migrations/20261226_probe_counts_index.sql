-- 2026-12-26 /api/health 探针计数聚合慢查询修复：collectHealth 原按
-- probe_status 逐状态发 4 条 count(*)（每条对 41.8 万行 emby_items 各扫一遍，
-- 生产实测 250–285ms × 4），叠加 probeStatusSnapshot 的再一次 GROUP BY 后
-- /api/health 缓存失效刷新耗时 1.5–2.0s，把 15 秒一次、2 秒超时的容器健康
-- 探针逼到 context canceled（启动日日志实证）。
-- 代码侧已合并成单条 FILTER 聚合；本部分覆盖索引服务两条读路径：
--   - internal/biz/healthdetail.go 的 probeHealthCounts（item_type IN
--     ('movie','episode') + FILTER 聚合）；
--   - internal/biz/admindash.go 的 probeStatusSnapshot（item_type = ANY($1)
--     的 GROUP BY probe_status）。
-- 谓词与两条 SQL 的 WHERE 条件逐字一致（deleted_at IS NULL AND
-- merged_into_id IS NULL），planner 可证明蕴含并走 Index Only Scan。
-- 仓内无迁移运行器，索引由 internal/biz/healthdetail.go 的
-- ensureProbeCountsIndex 在 biz 启动时幂等建回（dbx.EnsureIndex 预检 +
-- CONCURRENTLY），本文件为存档、两处须同步；建索引失败只记日志、不挡启动。
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_item_probe_counts
  ON emby_items (item_type, probe_status)
  WHERE deleted_at IS NULL AND merged_into_id IS NULL;
