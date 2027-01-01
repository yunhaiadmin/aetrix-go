-- 2026-12-31 网页播放量测落库（包 A）：web_player_attempts 表，
-- 一行 = 一次网页播放 attempt（attempt_id 串联 attempt_started
-- 与唯一终态 success/failure/abandoned/gate_blocked），供
-- 7 天门槛汇总（eligible≥100、成功率≥97%、首帧 p50≤4s/p95≤10s）。
-- 与 internal/biz/player_gate.go 的 webPlayerAttemptsDDL 逐字一致
-- （幂等建回，存档与代码两处须同步）；真实落地靠写入/汇总前的
-- ensureWebPlayerAttemptsTable，本文件不由任何程序自动执行。
CREATE TABLE IF NOT EXISTS web_player_attempts (
	user_id bigint NOT NULL,
	attempt_id text NOT NULL,
	item_id text NOT NULL DEFAULT '',
	media_source_id text NOT NULL DEFAULT '',
	pipeline text NOT NULL DEFAULT '',
	status text NOT NULL DEFAULT 'started',
	reason text NOT NULL DEFAULT '',
	last_reason text NOT NULL DEFAULT '',
	first_frame_ms bigint,
	elapsed_ms bigint NOT NULL DEFAULT 0,
	audio_ok boolean,
	frame_source text NOT NULL DEFAULT '',
	app_version text NOT NULL DEFAULT '',
	ua text NOT NULL DEFAULT '',
	started_at timestamp NOT NULL DEFAULT now(),
	terminal_at timestamp,
	updated_at timestamp NOT NULL DEFAULT now(),
	prewarm_hit boolean,
	PRIMARY KEY (user_id, attempt_id));
ALTER TABLE web_player_attempts
	ADD COLUMN IF NOT EXISTS prewarm_hit boolean;
CREATE INDEX IF NOT EXISTS idx_web_player_attempts_status_started
	ON web_player_attempts (status, started_at);
