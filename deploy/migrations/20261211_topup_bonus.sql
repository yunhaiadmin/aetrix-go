-- 充值赠金快照列（2026-12-11 双十二）：下单时定死赠金百分比
-- 与赠金美分，付款时按快照发；赠金不进 credit_usd_fen（福利
-- 门槛/邀请返利只认实际支付本金）。仓内无迁移运行器，列由
-- biz ensureTopupBonusColumns 幂等建回，本文件为存档、两处同步。
ALTER TABLE wallet_topup_orders
  ADD COLUMN IF NOT EXISTS bonus_pct_snapshot bigint NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS bonus_usd_fen bigint NOT NULL DEFAULT 0;
