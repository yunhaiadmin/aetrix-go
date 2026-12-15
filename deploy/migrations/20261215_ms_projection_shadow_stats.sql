-- C1 影子对拍聚合计数（2026-12-15）：容器日志随发版重建
-- 清空，C2 判据（24h＋≥1000 采样＋0 差异）靠日志攒不住
-- （step98→110 多次重建把 27 小时样本抹到只剩 15 分钟）。
-- 对拍结论按 variant×gate×match 聚合落库，跨发版累计。
-- 代码侧有同口径懒建（readapi recordShadowStats），本文件
-- 是部署存档，两处须一致。
CREATE TABLE IF NOT EXISTS emby_ms_projection_shadow_stats (
	variant text NOT NULL,
	gate text NOT NULL DEFAULT '',
	match boolean NOT NULL DEFAULT false,
	samples bigint NOT NULL DEFAULT 0,
	first_at timestamptz NOT NULL DEFAULT now(),
	last_at timestamptz NOT NULL DEFAULT now(),
	last_live_n bigint NOT NULL DEFAULT 0,
	last_proj_n bigint NOT NULL DEFAULT 0,
	last_first_diff bigint NOT NULL DEFAULT -1,
	last_live_id bigint NOT NULL DEFAULT 0,
	last_proj_id bigint NOT NULL DEFAULT 0,
	PRIMARY KEY (variant, gate, match)
);
