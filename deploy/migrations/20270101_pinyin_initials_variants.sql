-- 2027-01-01 多音字异读首字母变体列：pinyin_initials 只取每字
-- 第一读音，《长津湖》存 "zjh"、用户按 chang 打 "cjh" 搜不到；
-- 《重庆森林》存 "zqsl"、应 "cqsl"。新列存空格分隔的异读首字母
-- 组合（有界封顶 32，pinyin.InitialsVariants 现算），无多音字
-- 存空串，NULL 只表示存量未回填。搜索 ILIKE 与打分逐串命中；
-- 现有 pinyin 列与投影口径不动，字元预筛 vec 不加变体（1–2 字
-- 变体首字母短词仍可能被预筛滤掉，≥3 字走 trigram 全覆盖）。
-- 仓内无迁移运行器：列由 biz Bootstrap 同步段 + readapi/enrich
-- 启动 ensure 幂等建回，trigram 索引与存量回填（分批 1000、
-- advisory lock 单跑、清 NULL）由 biz deferred DDL 后台执行
-- （internal/biz/pinyin_variants.go），本文件为存档、两处须同步。
ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS pinyin_initials_variants text;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_item_pinyin_initials_variants_trgm
  ON emby_items USING gin (pinyin_initials_variants gin_trgm_ops);
