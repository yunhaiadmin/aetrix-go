-- movie/series 全库 SortName 序投影（2026-12-14 投影程序 C1
-- 写侧影子）：覆盖纯 C 形态（全库 movie/series、SortName 升序、
-- 无 ParentId、无过滤、不限范围）与近 C 变体（同形态带
-- provider 过滤 / 带用户态过滤，C0 实测三类合计约 11.8%）。
-- 工人 internal/workers/itemproj 与剧集投影同一轮增量维护；
-- C1 只写影子＋readapi 影子对拍，不切读路径（切换是 C2）。
--
-- 存全部成员行而非只存赢家：近 C 变体在 live 里先过滤后去重
-- （收藏/provider 只命中非赢家副本时该副本成为代表；provider
-- 等值过滤还关掉货架门、未绑定行进候选集），只存赢家无法
-- 逐字复现。候选口径与 live 普通分支一致：movie/series、
-- 未隐藏/未软删/非占位/未合并；货架门不在构建时过滤，
-- has_identity 随行落库、读侧按模式过滤。is_winner 标纯 C
-- 形态在本轮货架门模式下的赢家。sort_name 存原值（拼音首
-- 字母缩写，与 title_key 全拼排序不等价，不许拿全拼顶替）。
--
-- 代码侧有同口径的幂等建表（itemproj PgStore 的
-- ensureMovieSeriesTables），本文件是部署存档，两处须一致。
CREATE TABLE IF NOT EXISTS emby_movie_series_sort_projection (
	item_id bigint PRIMARY KEY,
	library_id bigint NOT NULL,
	dedup_key text NOT NULL DEFAULT '',
	item_type text NOT NULL,
	sort_name text,
	tmdb_id text,
	imdb_id text,
	tvdb_id text,
	has_poster boolean NOT NULL DEFAULT false,
	has_tmdb boolean NOT NULL DEFAULT false,
	has_overview boolean NOT NULL DEFAULT false,
	has_identity boolean NOT NULL DEFAULT false,
	is_winner boolean NOT NULL DEFAULT false,
	computed_at timestamp NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_ms_sort_projection_order
	ON emby_movie_series_sort_projection (sort_name, item_id);
CREATE INDEX IF NOT EXISTS idx_ms_sort_projection_lib
	ON emby_movie_series_sort_projection (library_id, sort_name, item_id);
CREATE INDEX IF NOT EXISTS idx_ms_sort_projection_dedup
	ON emby_movie_series_sort_projection (dedup_key);
CREATE INDEX IF NOT EXISTS idx_ms_sort_projection_tmdb
	ON emby_movie_series_sort_projection (tmdb_id) WHERE tmdb_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_ms_sort_projection_imdb
	ON emby_movie_series_sort_projection (imdb_id) WHERE imdb_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_ms_sort_projection_tvdb
	ON emby_movie_series_sort_projection (tvdb_id) WHERE tvdb_id IS NOT NULL;

-- 每库一行的投影状态：对拍/读法的白名单覆盖、新鲜度、计数
-- 对齐门。computed_at 是最近一轮重建的整轮时刻，row_count
-- 是成员行数，winner_count 是纯 C 赢家数（本轮货架门模式
-- 口径），shelf_gate 是本轮 is_winner 的构建模式，
-- merge_same 是本轮去重键的构建模式（开关被拨动后、下一轮
-- 重建前，读侧门控据此回落，避免用旧键序出结果）。
CREATE TABLE IF NOT EXISTS emby_movie_series_projection_state (
	library_id bigint PRIMARY KEY,
	computed_at timestamp NOT NULL,
	row_count bigint NOT NULL DEFAULT 0,
	winner_count bigint NOT NULL DEFAULT 0,
	shelf_gate boolean NOT NULL DEFAULT true,
	merge_same boolean NOT NULL DEFAULT true
);
