-- 跨年年卡季（2026-12-24）：订单活动赠送标记列＋邀请发放记录表。
-- 代码侧 ensurePromoColumns 启动时幂等建回，本文件为存档，两处同步。
ALTER TABLE subscription_orders
  ADD COLUMN IF NOT EXISTS promo_bonus_days bigint NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS promo_source text;

CREATE TABLE IF NOT EXISTS promo_grants (
  id bigserial PRIMARY KEY,
  kind text NOT NULL,
  invitee_id bigint NOT NULL,
  inviter_id bigint,
  days bigint NOT NULL DEFAULT 0,
  code_id bigint,
  order_id text,
  created_at timestamp
);

CREATE UNIQUE INDEX IF NOT EXISTS promo_grants_invite_once
  ON promo_grants (kind, invitee_id) WHERE kind = 'invite';
