-- 2026-12-09 日历数据落地 W4：日历改按 premiere_date 分组，区间扫描需索引。
-- 与旧 idx_item_added (date_added, item_type) 同形。
-- 与 internal/biz/useremby.go 的 ensureCalendarPremiereIndex 逐字一致
-- （幂等建回，存档与代码两处须同步）；CONCURRENTLY 不锁表，表 35 万行秒级。
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_item_premiere ON emby_items (premiere_date, item_type);
