-- 2026-12-25 封面补全巡检慢查询修复：worker 的 enrich.ImageBacklogPatrol
-- 每分钟一次按 id DESC 找「有图片 URL、本地路径为空」的条目（LIMIT 240）。
-- 线上 emby_items 41.8 万行里匹配行只剩几十条，无索引时只能沿主键倒序
-- 逐行过滤（实测 964ms、40 万 shared hit；线上日志 1.1–1.4s 慢查询 WARN）。
-- 部分索引只收匹配行（几十条），巡检变为 Index Only Scan 毫秒级。
-- 谓词与巡检 SQL 的 WHERE 条件逐字一致（planner 才能证明蕴含并用上索引，
-- 两处共用 internal/workers/enrich/janitor.go 的 imageBackfillPredicate）。
-- 仓内无迁移运行器，索引由 internal/workers/enrich/janitor.go 的
-- ensureImageBackfillIndex 在 worker 启动时幂等建回（dbx.EnsureIndex
-- 预检 + CONCURRENTLY），本文件为存档、两处须同步；建索引失败只记日志、
-- 不挡启动。
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_item_image_backfill
  ON emby_items (id DESC)
  WHERE deleted_at IS NULL AND merged_into_id IS NULL
    AND ((COALESCE(primary_image_url,'') <> '' AND COALESCE(poster_path,'') = '')
      OR (COALESCE(backdrop_image_url,'') <> '' AND COALESCE(backdrop_path,'') = ''));
