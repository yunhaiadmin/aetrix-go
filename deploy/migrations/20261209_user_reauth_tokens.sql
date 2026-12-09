-- 2026-12-09 账号安全收尾：Passkey 重验证 token 表（服务端验签
-- 替代前端布尔断言；短期 5 分钟单次，绑定用户＋会话，哈希存储）。
-- 与 internal/biz/acctsec.go 的 ensureUserReauthTokens 逐字一致
-- （幂等建回，存档与代码两处须同步）。
CREATE TABLE IF NOT EXISTS user_reauth_tokens (
	id bigserial PRIMARY KEY, user_id bigint NOT NULL,
	token_hash text NOT NULL, session_fid text NOT NULL DEFAULT '',
	created_at timestamp, expires_at timestamp, used_at timestamp);
CREATE INDEX IF NOT EXISTS idx_user_reauth_tokens_hash ON user_reauth_tokens (user_id, token_hash);
