-- 充值手续费分渠道 + 小数费率（2026-12-27）：订单手续费增加精确基点
-- 快照列 fee_bp_snapshot（1bp = 0.01%，如 5.5% = 550）。新订单写精确
-- 基点；历史订单该列保持 NULL，读侧回退 fee_pct_snapshot * 100（旧整数
-- 百分比语义不变，不回写历史行）。旧列 fee_pct_snapshot 保留并由新订单
-- 写入四舍五入整数百分比近似（整数费率精确），旧读方仍可读。
-- 仓内无迁移运行器，列由 biz ensureTopupBonusColumns 幂等建回，
-- 本文件为存档、两处同步（ensure 失败只记日志、不挡启动）。
ALTER TABLE wallet_topup_orders
  ADD COLUMN IF NOT EXISTS fee_bp_snapshot bigint;
