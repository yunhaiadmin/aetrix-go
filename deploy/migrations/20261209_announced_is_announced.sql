-- 2026-12-09 日历数据落地 W5：未播出集占位行标记列。
-- 与 Go 侧 ensure 逐字一致（internal/biz/useremby.go 的
-- ensureAnnouncedColumn、cmd/readapi/main.go、internal/workers/
-- enrich/announced.go 的 ensureAnnouncedColumn；幂等建回，存档
-- 与代码两处须同步）。
-- ADD COLUMN 带常量默认值在 PG 11+ 是元数据操作，不重写表，
-- 35 万行秒级；失败只记日志不挡启动。
-- 注意：deploy/migrations/ 下的 SQL 文件不由任何程序自动执行，
-- 仅作存档与手动执行口径；列的真实落地靠各二进制启动时的 ensure。
ALTER TABLE emby_items
ADD COLUMN IF NOT EXISTS is_announced boolean NOT NULL DEFAULT false;
