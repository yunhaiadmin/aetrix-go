-- 2026-12-29 投影工人去空转与补索引（B2）：list_projection 每轮对
-- 15 个库整库重建，逐库执行
--   SELECT MIN(date_added) FROM emby_items
--    WHERE library_id = $1 AND item_type IN ('movie','series')
--      AND deleted_at IS NULL
-- 现 idx_item_added 是 (date_added, item_type)，撑不住按库取 MIN；
-- 该查询累计耗时全库第一（全期 247,492 次、均值 368ms，11h 内 41 次 >1s）。
-- 部分索引按 (library_id, item_type, date_added) 排序并只收
-- movie/series 未软删行（线上 41.8 万行里约 2.6 万行），每库 MIN 变
-- 索引扫描。谓词与查询 WHERE 条件逐字一致（两处共用
-- internal/workers/listprojection/pgstore.go 的 libraryEarliestPredicate），
-- planner 才能证明蕴含并选中该部分索引。
-- 仓内无迁移运行器，索引由 internal/workers/listprojection/pgstore.go 的
-- EnsureIndexes 在 worker 启动（GO_WORKER_LIST_PROJECTION_ENABLED 点亮时）
-- 幂等建回（dbx.EnsureIndex 预检 + CONCURRENTLY），本文件为存档、两处
-- 须同步；建索引失败只记日志、不挡启动。
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_item_lib_type_added
  ON emby_items (library_id, item_type, date_added)
  WHERE item_type IN ('movie','series') AND deleted_at IS NULL;
