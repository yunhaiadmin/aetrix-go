package bizcfg

import (
	"context"
	"os"
	"strings"
	"time"
)

// wallNow 本地墙钟 naive 值（对齐 datetime.now() 落无时区列）。
func wallNow() time.Time {
	n := time.Now()
	return time.Date(n.Year(), n.Month(), n.Day(), n.Hour(), n.Minute(),
		n.Second(), n.Nanosecond(), time.UTC)
}

// 本文件是 store.switch_env_value 的 Go 单点形态（第 6 步 S4
// 收编）：已摘面板开关的 env 接管表 PANEL_REMOVED_SWITCHES。
// biz 与 seeksvc 包内各有一份同表副本（S2/S3 落地时各自带入），
// 本表与之逐字一致；后续切片应收敛到这里（见 business-spec
// §16 的 DV 登记）。

// PanelRemovedSwitches 对齐 store.PANEL_REMOVED_SWITCHES 全表。
var PanelRemovedSwitches = map[string]string{
	"backup_enabled":                    "BACKUP_ENABLED",
	"bot_cmd_bind":                      "BOT_CMD_BIND",
	"bot_cmd_redeem":                    "BOT_CMD_REDEEM",
	"bot_enabled":                       "BOT_ENABLED",
	"coupon_enabled":                    "COUPON_ENABLED",
	"drive_direct_play_enabled":         "DRIVE_DIRECT_PLAY_ENABLED",
	"enrich_douban_ban_downgrade":       "ENRICH_DOUBAN_BAN_DOWNGRADE",
	"enrich_tmdb_batch":                 "ENRICH_TMDB_BATCH",
	"exchange_enabled":                  "EXCHANGE_ENABLED",
	"expiry_reminder_enabled":           "EXPIRY_REMINDER_ENABLED",
	"hotlink_protection_enabled":        "HOTLINK_PROTECTION_ENABLED",
	"invitation_enabled":                "INVITATION_ENABLED",
	"items_dedup_cache_enabled":         "ITEMS_DEDUP_CACHE_ENABLED",
	"items_list_cache_enabled":          "ITEMS_LIST_CACHE_ENABLED",
	"media_seek_enabled":                "MEDIA_SEEK_ENABLED",
	"media_seek_notify_voters":          "MEDIA_SEEK_NOTIFY_VOTERS",
	"media_seek_vote_enabled":           "MEDIA_SEEK_VOTE_ENABLED",
	"meta_source_enabled_anilist":       "META_SOURCE_ENABLED_ANILIST",
	"meta_source_enabled_bangumi":       "META_SOURCE_ENABLED_BANGUMI",
	"meta_source_enabled_douban":        "META_SOURCE_ENABLED_DOUBAN",
	"meta_source_enabled_omdb":          "META_SOURCE_ENABLED_OMDB",
	"meta_source_enabled_tmdb":          "META_SOURCE_ENABLED_TMDB",
	"meta_source_enabled_tvdb":          "META_SOURCE_ENABLED_TVDB",
	"meta_source_enabled_tvmaze":        "META_SOURCE_ENABLED_TVMAZE",
	"meta_sources_prefer_chinese":       "META_SOURCES_PREFER_CHINESE",
	"new_media_notify_enabled":          "NEW_MEDIA_NOTIFY_ENABLED",
	"register_ratelimit_enabled":        "REGISTER_RATELIMIT_ENABLED",
	"series_merge_enabled":              "SERIES_MERGE_ENABLED",
	"series_merge_loose_enabled":        "SERIES_MERGE_LOOSE_ENABLED",
	"series_merge_require_year":         "SERIES_MERGE_REQUIRE_YEAR",
	"series_merge_season_fold_enabled":  "SERIES_MERGE_SEASON_FOLD_ENABLED",
	"teaser_enabled":                    "TEASER_ENABLED",
	"tg_bind_guide_enabled":             "TG_BIND_GUIDE_ENABLED",
	"cross_provider_transfer_enabled":   "CROSS_PROVIDER_TRANSFER_ENABLED",
	"danmaku_enabled":                   "DANMAKU_ENABLED",
	"danmu_api_external_enabled":        "DANMU_API_EXTERNAL_ENABLED",
	"drive_binding_enabled":             "DRIVE_BINDING_ENABLED",
	"login_lockout_enabled":             "LOGIN_LOCKOUT_ENABLED",
	"media_seek_auto_approve_enabled":   "MEDIA_SEEK_AUTO_APPROVE_ENABLED",
	"mount_serving_enabled":             "MOUNT_SERVING_ENABLED",
	"payment_qqpay_enabled":             "PAYMENT_QQPAY_ENABLED",
	"subscription_purchase_enabled":     "SUBSCRIPTION_PURCHASE_ENABLED",
	"transfer_series_preheat_enabled":   "TRANSFER_SERIES_PREHEAT_ENABLED",
	"wallet_auto_renew_enabled":         "WALLET_AUTO_RENEW_ENABLED",
	"wallet_enabled":                    "WALLET_ENABLED",
	"wallet_refund_to_balance":          "WALLET_REFUND_TO_BALANCE",
	"wallet_topup_rate_manual_override": "WALLET_TOPUP_RATE_MANUAL_OVERRIDE",
	"web_softdecode_enabled":            "WEB_SOFTDECODE_ENABLED",
	"web_remux_enabled":                 "WEB_REMUX_ENABLED",
}

// SwitchEnvValue 对齐 store.switch_env_value：键在表内且 env
// 显式设置（strip 后非空）→ 返回 env 原文；否则 ("", false)。
func SwitchEnvValue(key string) (string, bool) {
	envName, ok := PanelRemovedSwitches[key]
	if !ok {
		return "", false
	}
	v := os.Getenv(envName)
	if strings.TrimSpace(v) == "" {
		return "", false
	}
	return v, true
}

// ReadValues 对齐 store.read_values：一次 IN 查询取回一批键
// （行存在用行值哪怕空串；缺行用 defaults；最后叠加 env 接管）。
func (r *Reader) ReadValues(ctx context.Context, q Querier, keys []string, defaults map[string]string) map[string]string {
	out := make(map[string]string, len(keys))
	if len(keys) == 0 {
		return out
	}
	if q == nil {
		q = r.pool
	}
	found := map[string]string{}
	rows, err := q.Query(ctx,
		`SELECT key, value FROM system_configs WHERE key = ANY($1)`, keys)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var k string
			var v *string
			if err := rows.Scan(&k, &v); err != nil {
				continue
			}
			val := ""
			if v != nil {
				val = *v
			}
			found[k] = val
		}
	}
	for _, k := range keys {
		if v, ok := found[k]; ok {
			out[k] = v
		} else if d, ok := defaults[k]; ok {
			out[k] = d
		} else {
			out[k] = ""
		}
	}
	for _, k := range keys {
		if v, ok := SwitchEnvValue(k); ok {
			out[k] = v
		}
	}
	return out
}

// ReadValueWithEnv 对齐 store.read_value + switch_env 叠加的
// 单键形态（policy.read_bot_config 的批量读走 ReadValues；
// 这里给零散读点用）。
func (r *Reader) ReadValueWithEnv(ctx context.Context, q Querier, key, def string) string {
	if v, ok := SwitchEnvValue(key); ok {
		return v
	}
	v, err := r.ReadValue(ctx, q, key, def)
	if err != nil {
		return def
	}
	return v
}

// WriteValuesDesc 是 store.write_values 的完整口径：新行插入
// 时带 descriptions 里的说明，已有行只改 value（说明不动）。
// WriteValues 是它 descriptions 为空的形态。
func (r *Reader) WriteValuesDesc(ctx context.Context, q Querier, values map[string]string, descriptions map[string]string) (int, error) {
	if len(values) == 0 {
		return 0, nil
	}
	if q == nil {
		q = r.pool
	}
	now := wallNow()
	for k, v := range values {
		var desc any
		if d := descriptions[k]; d != "" {
			desc = d
		}
		if _, err := q.Exec(ctx,
			`INSERT INTO system_configs (key, value, description, updated_at) VALUES ($1, $2, $3, $4)
			 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value,
				updated_at = EXCLUDED.updated_at`,
			k, v, desc, now); err != nil {
			return 0, err
		}
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	r.Invalidate(keys...)
	return len(values), nil
}

// WriteValues 对齐 store.write_values：批量 upsert（只写不提交
// 的语义在 pgx 里由调用方的 Querier 是否为事务决定；写后失效
// 本进程缓存）。返回写入键数。
func (r *Reader) WriteValues(ctx context.Context, q Querier, values map[string]string) (int, error) {
	if len(values) == 0 {
		return 0, nil
	}
	if q == nil {
		q = r.pool
	}
	now := wallNow()
	for k, v := range values {
		if _, err := q.Exec(ctx,
			`INSERT INTO system_configs (key, value, updated_at) VALUES ($1, $2, $3)
			 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value,
				updated_at = EXCLUDED.updated_at`,
			k, v, now); err != nil {
			return 0, err
		}
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	r.Invalidate(keys...)
	return len(values), nil
}
