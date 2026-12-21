package bizcfg

// S5a 配置自愈补种表（config_self_heal.collect_system_config_defaults
// 中 S5a 消费面涉及的段：定时扫描 / 追新 / TMDB / 多源 / 播放策略）。
// 只补缺失行、永不改写存量（SeedMissing 口径）。其余段（能力中心、
// 经济面等）随各自消费片补入本表。
//
// R-6 硬约束：chat_points_enabled 是退役死键（Python 自愈不收录、
// 永不补种）；altmeta_enabled / system_alerts_enabled 的 Python
// 缺省语义为关且不在自愈清单内——本表不收录这三键，任何情况下
// 不许以「开」补种。

func s5aSeeds() []SeedItem {
	items := []SeedItem{
		{"auto_scan_enabled", "1", "定时扫描开关（元数据与刮削）"},
		{"auto_scan_time", "03:00", "定时扫描每天执行时间（HH:MM）"},
		{"chase_new_enabled", "1", "追新开关（老剧出新集自动入库）"},
		{"chase_new_interval", "10", "追新轮询间隔（分钟）"},
		{"chase_new_libraries", "", "追新库过滤（留空=全部库）"},
		{"tmdb_api_keys", "", "TMDB API Key（多个换行分隔，后台填写）"},
		{"tmdb_api_base", "", "TMDB API 镜像/反代地址（留空 = 官方地址）"},
		{"tmdb_image_base", "", "TMDB 图片 CDN 镜像地址（留空 = 官方地址）"},
		{"tmdb_key_cooldown_sec", "900", "单把 TMDB Key 被限流后的冷却秒数"},
		{"tmdb_key_invalid_cooldown_sec", "21600", "单把 TMDB Key 返回 401 后的冷却秒数"},
		{"meta_sources_enabled", "1", "多源元数据补全总开关（关闭 = 只用原来的 NFO/TMDB/豆瓣链路）"},
		{"meta_sources_prefer_chinese", "1", "中文信息优先（标题与简介）"},
		{"meta_sources_order", `["bangumi", "douban", "anilist", "tvmaze", "omdb", "tvdb", "tmdb"]`, "元数据源采集顺序（靠前的源先取，字段按序填充）"},
		{"drive_direct_play_enabled", "true", "播放策略：drive_direct_play_enabled"},
		{"mount_direct_play_enabled", "true", "播放策略：mount_direct_play_enabled"},
		{"paid_bot_enabled", "true", "付费服务台总开关（关则新命令组回维护中）"},
		{"paid_bot_card_enabled", "true", "付费服务台状态卡开关（关则 /vip 走纯文字卡）"},
		{"paid_bot_card_rate_per_min", "10", "付费服务台 /vip 每人每分钟上限"},
		{"paid_bot_card_cache_ttl_seconds", "900", "付费服务台状态卡缓存硬 TTL（秒）"},
		{"paid_bot_traffic_warn_pct", "80", "付费服务台流量「将尽」阈值（百分比）"},
	}
	// 逐源开关/限速/密钥池不在补种表里：Python 只在管理员保存
	// meta-sources 时才落行（write_config），平时靠代码默认
	// （enabled=1、rate 按 SPECS、keys 空）。补种会让 Go 库里
	// 多出 Python 没有的行（对拍 zz_snapshot 实证），故不种；
	// 读面 msReadConfig 已按代码默认兜底。
	return items
}

// S5aSeedDefaults 返回 S5a 段的补种表（供启动接线与测试断言）。
func S5aSeedDefaults() []SeedItem { return s5aSeeds() }
