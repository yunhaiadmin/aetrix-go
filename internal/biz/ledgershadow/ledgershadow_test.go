package ledgershadow

import (
	"strings"
	"testing"
)

// system_configs 排除清单的完整性：WHERE 必须由同一份清单构造，
// 清洗键（§4.4）与实时自走键一个不许漏，漏一个长跑 diff 就恒红。
func TestSystemConfigsWhereCoversExcludedKeys(t *testing.T) {
	want := []string{
		"wallet_topup_rate_fetched_at", "wallet_topup_rate_auto",
		// §4.4 清洗键
		"telegram_bot_token", "bot_group_ids", "bot_update_digest_chat_id",
		"seekli_api_key", "seekli_mailbox_id",
		"email_smtp_host", "email_smtp_user", "email_smtp_password",
		"webhook_alert_url", "webhook_alert_secret", "email_enabled",
		// 实时自走键
		"chase_new_last_check", "tg_bot_poller_heartbeat",
		"webp_backfill_last_id", "drive_changes_heartbeat",
		"thumb_backfill_last_id",
	}
	if len(systemConfigsExcludedKeys) != len(want) {
		t.Fatalf("排除清单长度 = %d, want %d (%v)",
			len(systemConfigsExcludedKeys), len(want),
			systemConfigsExcludedKeys)
	}
	where := systemConfigsWhere()
	if !strings.HasPrefix(where, ` WHERE "key" NOT IN (`) {
		t.Fatalf("WHERE 形态不对: %q", where)
	}
	for _, k := range want {
		if !strings.Contains(where, "'"+k+"'") {
			t.Errorf("WHERE 缺排除键 %q: %q", k, where)
		}
	}
	// 模式族（page token 前缀＋心跳/水位后缀）也必须进 WHERE。
	for _, frag := range []string{
		`NOT LIKE 'drive\_changes\_page\_token\_%'`,
		`NOT LIKE 'bot\_update\_digest\_%'`,
		`NOT LIKE '%\_heartbeat'`,
		`NOT LIKE '%\_last\_id'`,
		`NOT LIKE '%\_last\_check'`,
		`NOT LIKE '%\_last\_run'`,
		`NOT LIKE '%\_watermark'`,
		`NOT LIKE '%\_max\_id'`,
		`NOT LIKE '%\_wm'`,
		`NOT LIKE '%\_offset'`,
		`NOT LIKE '%\_last\_error'`,
		`NOT LIKE '%\_last\_daily'`,
	} {
		if !strings.Contains(where, frag) {
			t.Errorf("WHERE 缺模式族 %q: %q", frag, where)
		}
	}
	// Go 侧判定与清单/模式族同口径抽查。
	for _, k := range []string{
		"telegram_bot_token", "drive_changes_page_token_AbC123",
		"some_new_heartbeat", "xxx_last_id", "yyy_last_check",
		"thumb_backfill_last_id", "bot_update_digest_last_run",
		"bot_update_digest_watermark", "job_x_last_run", "job_y_watermark",
		"item_facets_backfill_max_id", "item_facets_resync_modified_wm",
		"tg_bot_update_offset", "tg_bot_poller_last_error",
		"bot_rankpush_last_daily", "wallet_topup_rate_auto",
	} {
		if !systemConfigsKeyExcluded(k) {
			t.Errorf("systemConfigsKeyExcluded(%q) = false, want true", k)
		}
	}
	for _, k := range []string{"site_name", "go_ledger_shadow", "payment_partner_key"} {
		if systemConfigsKeyExcluded(k) {
			t.Errorf("systemConfigsKeyExcluded(%q) = true, want false", k)
		}
	}
}

// filterSystemConfigsRows 按 SQL WHERE 的同一口径（生产排除清单）
// 过滤行集，供下面的组合断言模拟 dumpLedgerTable 的导出结果。
func filterSystemConfigsRows(rows []string) []string {
	out := []string{}
	for _, row := range rows {
		parts := strings.Split(row, " | ")
		if len(parts) > 1 && systemConfigsKeyExcluded(parts[1]) {
			continue
		}
		out = append(out, row)
	}
	return out
}

// 清洗键/自走键两侧分叉（真实库有值、影子库按设计置空或时刻不同）
// 经排除后不产生 diff——这是长跑判据能成立的前提。
func TestDiffRowSetsExcludedConfigKeysNoDiff(t *testing.T) {
	rowsA := []string{
		"16 | telegram_bot_token | real-token-value | TG 令牌 | 2026-01-01 00:00",
		"100 | tg_bot_poller_heartbeat | 2026-12-02 11:46 | <NULL> | 2026-12-02 11:46",
		"105 | drive_changes_page_token_XYZ | token-a | Changes page token | 2026-01-01 00:00",
		"126 | thumb_backfill_last_id | 19901 | 缩略图水位 | 2026-01-01 00:00",
		"1 | site_name | Aetrix | 站点名 | 2026-01-01 00:00",
	}
	rowsB := []string{
		"16 | telegram_bot_token |  | TG 令牌 | 2026-01-01 00:00",
		"100 | tg_bot_poller_heartbeat | 2026-12-02 11:41 | <NULL> | 2026-12-02 11:41",
		"105 | drive_changes_page_token_XYZ | token-b | Changes page token | 2026-01-01 00:00",
		"126 | thumb_backfill_last_id | 20500 | 缩略图水位 | 2026-01-01 00:00",
		"1 | site_name | Aetrix | 站点名 | 2026-01-01 00:00",
	}
	diffs := diffRowSets("system_configs",
		filterSystemConfigsRows(rowsA), filterSystemConfigsRows(rowsB))
	if len(diffs) != 0 {
		t.Fatalf("排除后仍有 diff: %v", diffs)
	}
}

// 普通配置键的值分歧必须仍能检出，且明细里 value 必须脱敏
// （diff 日志会落盘/上报，配置值含凭据，不许原文出现）。
func TestDiffRowSetsConfigValueDiffDetectedAndRedacted(t *testing.T) {
	rowsA := []string{
		"42 | site_name | SECRET-VALUE-A | 站点名 | 2026-01-01 00:00",
	}
	rowsB := []string{
		"42 | site_name | SECRET-VALUE-B | 站点名 | 2026-01-01 00:00",
	}
	diffs := diffRowSets("system_configs", rowsA, rowsB)
	if len(diffs) != 2 {
		t.Fatalf("diff 条数 = %d, want 2: %v", len(diffs), diffs)
	}
	for _, d := range diffs {
		if !strings.Contains(d, "<redacted>") {
			t.Errorf("明细未脱敏: %q", d)
		}
		if strings.Contains(d, "SECRET-VALUE-A") ||
			strings.Contains(d, "SECRET-VALUE-B") {
			t.Errorf("明细泄露配置值原文: %q", d)
		}
		if !strings.Contains(d, "site_name") {
			t.Errorf("明细应保留键名便于定位: %q", d)
		}
	}
}

// 非 system_configs 表不脱敏：账本表明细要保留完整行供定位。
func TestDiffRowSetsOtherTablesNotRedacted(t *testing.T) {
	rowsA := []string{"7 | 100 | memo-a"}
	rowsB := []string{"7 | 100 | memo-b"}
	diffs := diffRowSets("wallet_ledger", rowsA, rowsB)
	if len(diffs) != 2 {
		t.Fatalf("diff 条数 = %d, want 2: %v", len(diffs), diffs)
	}
	for _, d := range diffs {
		if strings.Contains(d, "<redacted>") {
			t.Errorf("账本表明细不应脱敏: %q", d)
		}
	}
	if !strings.Contains(diffs[0], "memo-a") ||
		!strings.Contains(diffs[1], "memo-b") {
		t.Fatalf("明细内容不对: %v", diffs)
	}
}

// L-070：代理分销已全删（#137），其五张表不许再留在影子比对
// 登记里——表已不存在，留着只会走 Missing 跳过、将来影子侧
// 若重建出非 0 行还会对账面产假差异。
func TestLedgerShadowTablesExcludeDeletedAgentTables(t *testing.T) {
	deleted := []string{
		"agents", "agent_levels", "agent_balance_logs",
		"agent_purchases", "agent_sales",
	}
	for _, tbl := range LedgerShadowTables {
		for _, d := range deleted {
			if tbl.Name == d {
				t.Errorf("LedgerShadowTables 仍登记已删表 %q", d)
			}
		}
	}
}
