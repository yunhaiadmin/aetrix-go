-- 2026-12-12 杜比参数全链：emby_media_streams 杜比/色彩元数据列。
-- 与 Go 侧 ensure 逐字一致（internal/workers/probe/pgstore.go 的
-- StreamMetaColumnsDDL；cmd/readapi/main.go 与 internal/biz 的
-- ensureStreamDolbyColumns 各一份；幂等建回，三处须同步）。
-- ADD COLUMN 不带默认值是元数据操作，不重写表。
-- 注意：deploy/migrations/ 下的 SQL 文件不由任何程序自动执行，
-- 仅作存档与手动执行口径；列的真实落地靠各二进制启动时的
-- ensure（worker/readapi/biz 各自建回）。
ALTER TABLE emby_media_streams
	ADD COLUMN IF NOT EXISTS codec_tag text,
	ADD COLUMN IF NOT EXISTS color_primaries text,
	ADD COLUMN IF NOT EXISTS color_space text,
	ADD COLUMN IF NOT EXISTS color_transfer text,
	ADD COLUMN IF NOT EXISTS dv_version_major integer,
	ADD COLUMN IF NOT EXISTS dv_version_minor integer,
	ADD COLUMN IF NOT EXISTS dv_profile integer,
	ADD COLUMN IF NOT EXISTS dv_level integer,
	ADD COLUMN IF NOT EXISTS dv_rpu_present integer,
	ADD COLUMN IF NOT EXISTS dv_el_present integer,
	ADD COLUMN IF NOT EXISTS dv_bl_present integer,
	ADD COLUMN IF NOT EXISTS dv_bl_compat_id integer,
	ADD COLUMN IF NOT EXISTS hdr10plus boolean;
