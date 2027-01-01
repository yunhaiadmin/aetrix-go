-- 2027-01-01 起播预热量测：web_player_attempts 追加 prewarm_hit 列
-- （前端详情打开预热 accepted 且 attempt 目标集一致、未过 TTL 时
-- 上报 true，明确未命中 false，旧前端不带为 NULL=未知不进对照）。
-- 汇总面按命中/未命中拆 success 首帧 p50/p95，样本不足明说不可比。
-- 与 internal/biz/player_gate.go 的 webPlayerAttemptsDDL 同步；
-- 真实落地靠写入/汇总前的 ensureWebPlayerAttemptsTable 幂等补列，
-- 本文件不由任何程序自动执行。
ALTER TABLE web_player_attempts
	ADD COLUMN IF NOT EXISTS prewarm_hit boolean;
