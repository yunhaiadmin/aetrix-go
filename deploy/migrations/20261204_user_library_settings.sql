-- 媒体库设置（2026-12-04 新功能）：每用户一行的默认主题与
-- 分区显隐/排序。sections 形状：{"<theme>": [{"key","visible","sort"}]}。
-- 代码侧有同口径的幂等建表（internal/biz/userlibrarysettings.go
-- 的 ensureLibrarySettingsTable），本文件是部署存档，两处须一致。
-- 每个 NOT NULL 列都有 DB 默认值兜底，写入方同时显式写全部列。
CREATE TABLE IF NOT EXISTS user_library_settings (
	user_id bigint PRIMARY KEY,
	default_theme text NOT NULL DEFAULT 'film',
	sections jsonb NOT NULL DEFAULT '{}'::jsonb,
	created_at timestamp NOT NULL DEFAULT now(),
	updated_at timestamp NOT NULL DEFAULT now()
);
