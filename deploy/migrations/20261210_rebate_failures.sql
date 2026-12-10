-- 2026-12-10 工程攻坚批 9a（§4 H8）：返利失败持久化表。
-- 返利计提失败时落 pending 行（source/source_ref 幂等唯一），
-- 重试成功改 resolved、超 10 次改 dead。
-- 与 internal/biz/econ_pay_wallet.go 的 rebateFailuresDDL 逐字一致
-- （幂等建回，存档与代码两处须同步）。
CREATE TABLE IF NOT EXISTS rebate_failures (
	id bigserial PRIMARY KEY,
	source text NOT NULL,
	source_ref text NOT NULL,
	payer_id bigint NOT NULL,
	inviter_id bigint,
	paid_amount numeric,
	error text NOT NULL DEFAULT '',
	status text NOT NULL DEFAULT 'pending',
	attempts int NOT NULL DEFAULT 0,
	created_at timestamp,
	updated_at timestamp,
	resolved_at timestamp);
CREATE UNIQUE INDEX IF NOT EXISTS idx_rebate_failures_pending_unique
	ON rebate_failures (source, source_ref) WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS idx_rebate_failures_status
	ON rebate_failures (status, id);
