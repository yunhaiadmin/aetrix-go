-- 2026-12-11 TVDB 真查到：tvdb_id 列＋btree 索引。
-- 与 Go 侧 ensure 逐字一致（internal/biz/useremby.go 的
-- ensureTvdbIDColumn；幂等建回，存档与代码两处须同步）。
-- ADD COLUMN 不带默认值是元数据操作，不重写表，35 万行秒级；
-- CREATE INDEX CONCURRENTLY 不锁表。索引与现有
-- ix_emby_items_tmdb_id 同形。
-- 注意：deploy/migrations/ 下的 SQL 文件不由任何程序自动执行，
-- 仅作存档与手动执行口径；列与索引的真实落地靠各二进制启动时
-- 的 ensure（biz 建列＋索引；readapi 与 worker 只建列）。
ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS tvdb_id text;
CREATE INDEX CONCURRENTLY IF NOT EXISTS ix_emby_items_tvdb_id ON emby_items (tvdb_id);
