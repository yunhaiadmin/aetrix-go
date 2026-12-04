-- 剧集排序投影（2026-12-05 后端长期优化第二步）：普通库递归剧集
-- 列表（ParentId=库、Recursive、IncludeItemTypes=Episode、
-- SortBy=SortName）的物化主记录序。工人 internal/workers/itemproj
-- 增量维护：候选 = 未合并/未隐藏/未软删的 episode（货架门开时再加
-- has_identity），按 live 去重口径（所属剧去重键＋季号＋集号分组、
-- 海报>tmdb>简介>id 选主；merge_same 关的库不去重）只留主记录，
-- 行序键 = episode 自身 sort_name（与 live 的 ORDER BY 逐字一致）。
--
-- 与 emby_item_sort_projection 分表是刻意的兼容隔离：biz 的
-- projectionPage 用「投影行数 = 活 movie/series 行数」做覆盖门
-- （internal/biz/usermedialib.go 的 count 查询不带类型过滤），
-- episode 行若进同表会令该门恒失败、biz 投影路径被静默关掉。
-- 本表 biz 不引用，结果集与行为逐字不变。
--
-- 代码侧有同口径的幂等建表（itemproj PgStore 的
-- ensureEpisodeTables），本文件是部署存档，两处须一致。
CREATE TABLE IF NOT EXISTS emby_episode_sort_projection (
	item_id bigint PRIMARY KEY,
	library_id bigint NOT NULL,
	series_id bigint,
	series_key text NOT NULL DEFAULT '',
	series_title_key text NOT NULL DEFAULT '',
	season_number bigint,
	episode_number bigint,
	sort_name text,
	computed_at timestamp NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_episode_sort_projection_lib_order
	ON emby_episode_sort_projection (library_id, sort_name, item_id);

-- 每库一行的投影状态：readapi 投影读法的新鲜度/覆盖/货架门模式门。
-- computed_at 是最近一轮重建的整轮时刻（与行级 computed_at 只记
-- 变更时刻不同），row_count 是该轮主记录总数，shelf_gate 是该轮
-- 构建时用的货架门模式（须与 readapi 自身模式一致才可用）。
CREATE TABLE IF NOT EXISTS emby_episode_projection_state (
	library_id bigint PRIMARY KEY,
	computed_at timestamp NOT NULL,
	row_count bigint NOT NULL DEFAULT 0,
	shelf_gate boolean NOT NULL DEFAULT true
);
