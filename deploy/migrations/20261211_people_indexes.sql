-- 人物读路径覆盖索引（2026-12-11 工程攻坚批 5）：/Persons
-- 分页下推走 name 索引有序扫描；管理端人物列表 tmdb 路与
-- name 路各走覆盖索引。仓内无迁移运行器，索引由 biz
-- ensurePeopleIndexes 幂等建回（CONCURRENTLY），本文件为
-- 存档、两处同步。
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_emby_people_name
  ON emby_people (name, id, image);
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_emby_people_tmdb
  ON emby_people (person_tmdb_id, id, item_id, name, image);
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_emby_people_namekey
  ON emby_people ((replace(lower(trim(name)), ' ', '')), id, item_id, name, image)
  WHERE (person_tmdb_id IS NULL OR person_tmdb_id = '');
