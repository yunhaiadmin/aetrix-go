-- 封面每日轮换 hero 指纹（2026-12-29）：emby_libraries 增加可空列
-- cover_hero_fingerprint，记录上次轮换成功出图时的 hero 输入指纹
-- （条目 id＋图片路径/URL＋本地文件大小/mtime＋展开后的标题/副标题＋
-- 模板/几何与字体版本，序列化后 sha256 十六进制）。
-- 每日换组下一轮若本轮候选指纹与库上记录一致、且 cover_path 指向的
-- 封面文件仍在 imageDir 下 → 直接 skipped：不写新随机文件名、不更新
-- cover_path、不动文件 mtime，Views ETag 不变，Emby 客户端零重拉。
-- 历史行该列为 NULL → 下一轮照常重绘一次并写回指纹；管理端手动强制
-- 重新生成（hCoverRegenerate / hCoverRender）不经过轮换跳过逻辑。
-- 仓内无迁移运行器，列由 internal/workers/coverrotation/pgstore.go 的
-- EnsureSchema 在 cover_daily_rotation worker 启动时幂等建回
-- （dbx.EnsureColumns 预检 + ADD COLUMN IF NOT EXISTS），本文件为存档、
-- 两处须同步；ensure 失败只记日志、不挡启动。
ALTER TABLE emby_libraries
  ADD COLUMN IF NOT EXISTS cover_hero_fingerprint text;
