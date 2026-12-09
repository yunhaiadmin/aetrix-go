-- 浏览投影（列表投影读模型，PR-1）：四张表＋算法版本键。
--
-- 代码侧有同口径的幂等建表（internal/workers/browseproj 的
-- BrowseProjectionDDL；算法版本键见 EnsureAlgoVersion），本文件
-- 是部署存档，两处须一致。
--
-- 影子投影，只写不对读：读路径不接本表（PR-3 才接），生产建表
-- 随合并部署走。
CREATE TABLE IF NOT EXISTS emby_browse_projection (
	library_id bigint NOT NULL,
	dedup_key text NOT NULL,
	item_id bigint NOT NULL,
	item_type text NOT NULL,
	title_key text NOT NULL DEFAULT '',
	year_key bigint,
	is_bound boolean NOT NULL DEFAULT false,
	is_representative boolean NOT NULL DEFAULT true,
	computed_at timestamp NOT NULL,
	gen bigint NOT NULL DEFAULT 0,
	PRIMARY KEY (library_id, dedup_key)
);
CREATE INDEX IF NOT EXISTS idx_browse_projection_lib_title
	ON emby_browse_projection (library_id, title_key, item_id);
CREATE INDEX IF NOT EXISTS idx_browse_projection_lib_year
	ON emby_browse_projection (library_id, year_key DESC NULLS LAST, item_id);
CREATE TABLE IF NOT EXISTS emby_browse_projection_dirty (
	item_id bigint PRIMARY KEY,
	library_id bigint NOT NULL,
	reason text NOT NULL DEFAULT '',
	enqueued_at timestamp NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_browse_projection_dirty_lib
	ON emby_browse_projection_dirty (library_id, enqueued_at);
CREATE TABLE IF NOT EXISTS emby_browse_projection_state (
	library_id bigint PRIMARY KEY,
	computed_at timestamp NOT NULL,
	row_count bigint NOT NULL DEFAULT 0,
	shelf_gate boolean NOT NULL DEFAULT true,
	algo_version bigint NOT NULL DEFAULT 1,
	gen bigint NOT NULL DEFAULT 0,
	dirty_depth bigint NOT NULL DEFAULT 0,
	oldest_dirty_at timestamp
);
CREATE TABLE IF NOT EXISTS emby_browse_projection_staging (
	library_id bigint NOT NULL,
	dedup_key text NOT NULL,
	item_id bigint NOT NULL,
	item_type text NOT NULL,
	title_key text NOT NULL DEFAULT '',
	year_key bigint,
	is_bound boolean NOT NULL DEFAULT false,
	is_representative boolean NOT NULL DEFAULT true,
	computed_at timestamp NOT NULL,
	gen bigint NOT NULL DEFAULT 0,
	PRIMARY KEY (library_id, dedup_key)
);
CREATE INDEX IF NOT EXISTS idx_browse_projection_staging_lib_title
	ON emby_browse_projection_staging (library_id, title_key, item_id);
CREATE INDEX IF NOT EXISTS idx_browse_projection_staging_lib_year
	ON emby_browse_projection_staging (library_id, year_key DESC NULLS LAST, item_id);

-- 算法版本键（只补缺失行、永不改写存量；升版时 PR-2 工人把全量打脏重算）。
INSERT INTO system_configs (key, value) VALUES ('browse_projection_algo_version', '1')
ON CONFLICT (key) DO NOTHING;
