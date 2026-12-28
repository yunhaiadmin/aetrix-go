-- 2026-12-29 投影工人去空转与补索引（B2）：item_sort_projection 每轮
-- 逐库扫 episode 候选（rebuildEpisodes 的候选 SELECT，按 library_id 等值
-- + ORDER BY id），线上 41.8 万行 emby_items 里 episode 占绝大多数、且
-- 大量是已合并副本/未播出占位行，逐库候选扫描 11h 内出现 113 次 >1s
-- （1.05–2.37s）。
-- 部分索引只收「未合并、未隐藏、未软删、非未播出占位」的 episode，按
-- (library_id, id) 顺序覆盖候选扫描。谓词与候选 SELECT 的 WHERE 条件
-- 逐字一致（两处共用 internal/workers/itemproj/pgstore.go 的
-- episodeCandidatePredicate），planner 才能证明蕴含并选中该部分索引。
-- 仓内无迁移运行器，索引由 internal/workers/itemproj/pgstore.go 的
-- EnsureIndexes 在 worker 启动（GO_WORKER_ITEM_SORT_PROJECTION_ENABLED
-- 点亮时）幂等建回（dbx.EnsureIndex 预检 + CONCURRENTLY），本文件为
-- 存档、两处须同步；建索引失败只记日志、不挡启动。
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_item_episode_proj_cand
  ON emby_items (library_id, id)
  WHERE item_type = 'episode'
    AND merged_into_id IS NULL AND is_hidden = FALSE
    AND deleted_at IS NULL AND is_announced IS NOT TRUE;
