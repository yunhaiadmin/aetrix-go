-- 2026-12-31 投影源表相关变更版本号：list_projection 与
-- item_sort_projection 的空转跳过原先认 pg_stat_all_tables 整表写
-- 计数，emby_items / emby_libraries 上任何列的写入（probe_status、
-- 播放进度、scan_progress、动态库 next_refresh_at 等无关高频写）
-- 都打变指纹、逼整轮重建。生产量测：item_sort_projection 119 轮
-- 只跳过 45 轮，其余每轮拉约 31.9 万 episode 候选＋30 万现存
-- 投影行做 diff（轮时长约 5 秒），绝大多数轮次 updated=0。
-- 改为语句级触发器只盯投影相关列（UPDATE OF 列清单），相关写入
-- 时对序列 proj_source_version_seq nextval；工人指纹 = 序列值。
-- 无关列写入零触发；INSERT/DELETE/TRUNCATE 一律推进。
-- 仓内无迁移运行器，对象由 internal/workers/projchange 的 Ensure
-- 在 worker 启动时幂等建回（advisory lock 串行＋DDL 哈希门），
-- 本文件为存档、两处须同步；ensure 失败只记日志，工人指纹回落
-- pg_stat 整表写计数口径。
CREATE SEQUENCE IF NOT EXISTS proj_source_version_seq;
CREATE OR REPLACE FUNCTION proj_source_bump() RETURNS trigger AS $fn$
BEGIN
	PERFORM nextval('proj_source_version_seq');
	RETURN NULL;
END;
$fn$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_proj_source_items_ins ON emby_items;
DROP TRIGGER IF EXISTS trg_proj_source_items_upd ON emby_items;
DROP TRIGGER IF EXISTS trg_proj_source_items_del ON emby_items;
DROP TRIGGER IF EXISTS trg_proj_source_items_trunc ON emby_items;
DROP TRIGGER IF EXISTS trg_proj_source_libs_ins ON emby_libraries;
DROP TRIGGER IF EXISTS trg_proj_source_libs_upd ON emby_libraries;
DROP TRIGGER IF EXISTS trg_proj_source_libs_del ON emby_libraries;
DROP TRIGGER IF EXISTS trg_proj_source_libs_trunc ON emby_libraries;
CREATE TRIGGER trg_proj_source_items_ins
	AFTER INSERT ON emby_items
	FOR EACH STATEMENT EXECUTE FUNCTION proj_source_bump();
CREATE TRIGGER trg_proj_source_items_upd
	AFTER UPDATE OF library_id, item_type, name, production_year, merged_into_id, is_hidden, deleted_at, is_announced, series_id, season_number, episode_number, sort_name, poster_path, primary_image_url, tmdb_id, imdb_id, tvdb_id, overview, has_identity, date_added ON emby_items
	FOR EACH STATEMENT EXECUTE FUNCTION proj_source_bump();
CREATE TRIGGER trg_proj_source_items_del
	AFTER DELETE ON emby_items
	FOR EACH STATEMENT EXECUTE FUNCTION proj_source_bump();
CREATE TRIGGER trg_proj_source_items_trunc
	AFTER TRUNCATE ON emby_items
	FOR EACH STATEMENT EXECUTE FUNCTION proj_source_bump();
CREATE TRIGGER trg_proj_source_libs_ins
	AFTER INSERT ON emby_libraries
	FOR EACH STATEMENT EXECUTE FUNCTION proj_source_bump();
CREATE TRIGGER trg_proj_source_libs_upd
	AFTER UPDATE OF is_enabled, is_virtual, merge_same, item_count, cover_path ON emby_libraries
	FOR EACH STATEMENT EXECUTE FUNCTION proj_source_bump();
CREATE TRIGGER trg_proj_source_libs_del
	AFTER DELETE ON emby_libraries
	FOR EACH STATEMENT EXECUTE FUNCTION proj_source_bump();
CREATE TRIGGER trg_proj_source_libs_trunc
	AFTER TRUNCATE ON emby_libraries
	FOR EACH STATEMENT EXECUTE FUNCTION proj_source_bump();
