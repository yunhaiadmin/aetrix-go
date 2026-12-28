package biz

// B1 回归（2026-12-28 step157 线上证据）：管理端 enrich-none-stats 的
// reschedulable_now 统计 SQL 与 enrich 工人 NoneRescue 候选扫描同谓词，
// 段尾同样少一个右括号，PG 直接报 syntax error（接口走 acctSecDetail
// 500）。本用例走 MB_TEST_DATABASE_URL 真库门控（未设自动 skip），
// 用与 handler 相同的绑定参数（int64 ×3 + time.Time）真实执行该常量
// SQL，验证语法、绑定与统计口径。

import (
	"context"
	"testing"
	"time"
)

const enrichNoneStatsSchema = `
DROP TABLE IF EXISTS emby_items;
CREATE TABLE emby_items (
	id bigint PRIMARY KEY,
	name text DEFAULT '',
	production_year integer,
	item_type text DEFAULT 'movie',
	enrich_status text DEFAULT 'done',
	deleted_at timestamp,
	metadata_source text DEFAULT 'none',
	poster_path text,
	primary_image_url text,
	tmdb_id text,
	file_fingerprint text DEFAULT 'fp',
	series_id bigint,
	merged_into_id bigint,
	metadata_locked boolean,
	manual_unbound boolean,
	enrich_none_reschedules integer,
	enrich_next_retry_at timestamp,
	last_scraped_at timestamp
);`

func TestEnrichNoneReschedulableNowSQLRealPostgres(t *testing.T) {
	pool := auditNullScanPool(t, enrichNoneStatsSchema)
	ctx := context.Background()
	now := nowNaive()
	daysAgo := func(d int) time.Time { return now.AddDate(0, 0, -d) }

	seed := []struct {
		sql  string
		args []any
	}{
		// 201 常规轮到期（14d 前 < 20d 前）：计入。
		{`INSERT INTO emby_items (id, enrich_none_reschedules, last_scraped_at)
		  VALUES (201, 0, $1)`, []any{daysAgo(20)}},
		// 202 未到 14d 周期：不计。
		{`INSERT INTO emby_items (id, enrich_none_reschedules, last_scraped_at)
		  VALUES (202, 0, $1)`, []any{daysAgo(2)}},
		// 203 长尾第 0 轮（30d 退避，31d 前）：计入。
		{`INSERT INTO emby_items (id, enrich_none_reschedules, enrich_next_retry_at, last_scraped_at)
		  VALUES (203, 6, $1, $2)`, []any{daysAgo(31), daysAgo(365)}},
		// 204 长尾第 1 轮（60d 退避，61d 前）：计入。
		{`INSERT INTO emby_items (id, enrich_none_reschedules, enrich_next_retry_at, last_scraped_at)
		  VALUES (204, 7, $1, $2)`, []any{daysAgo(61), daysAgo(365)}},
		// 205 长尾第 2 轮（120d 退避，61d 前）：不计。
		{`INSERT INTO emby_items (id, enrich_none_reschedules, enrich_next_retry_at, last_scraped_at)
		  VALUES (205, 8, $1, $2)`, []any{daysAgo(61), daysAgo(365)}},
		// 206 有海报：不计。
		{`INSERT INTO emby_items (id, poster_path, last_scraped_at)
		  VALUES (206, '/p.jpg', $1)`, []any{daysAgo(20)}},
		// 207 无指纹 series 但有带指纹 episode 子行：计入。
		{`INSERT INTO emby_items (id, item_type, file_fingerprint, last_scraped_at)
		  VALUES (207, 'series', NULL, $1)`, []any{daysAgo(20)}},
		{`INSERT INTO emby_items (id, item_type, file_fingerprint, series_id)
		  VALUES (2071, 'episode', 'ep-fp', 207)`, nil},
		// 208 无指纹 series 且无子行：不计。
		{`INSERT INTO emby_items (id, item_type, file_fingerprint, last_scraped_at)
		  VALUES (208, 'series', NULL, $1)`, []any{daysAgo(20)}},
		// 209 超硬上限（6+6）：不计。
		{`INSERT INTO emby_items (id, enrich_none_reschedules, enrich_next_retry_at, last_scraped_at)
		  VALUES (209, 12, $1, $2)`, []any{daysAgo(1000), daysAgo(1000)}},
		// 210 非 none 源：不计。
		{`INSERT INTO emby_items (id, metadata_source, last_scraped_at)
		  VALUES (210, 'tmdb', $1)`, []any{daysAgo(20)}},
		// 指纹空串口径（与 janitor NoneRescue 统一，空串=无指纹）：
		// 211 空串指纹 movie：不计。
		{`INSERT INTO emby_items (id, file_fingerprint, last_scraped_at)
		  VALUES (211, '', $1)`, []any{daysAgo(20)}},
		// 212 空串指纹 series 且子集指纹亦空串：不计。
		{`INSERT INTO emby_items (id, item_type, file_fingerprint, last_scraped_at)
		  VALUES (212, 'series', '', $1)`, []any{daysAgo(20)}},
		{`INSERT INTO emby_items (id, item_type, file_fingerprint, series_id)
		  VALUES (2121, 'episode', '', 212)`, nil},
		// 213 空串指纹 series 但有真指纹 episode 子行：计入。
		{`INSERT INTO emby_items (id, item_type, file_fingerprint, last_scraped_at)
		  VALUES (213, 'series', '', $1)`, []any{daysAgo(20)}},
		{`INSERT INTO emby_items (id, item_type, file_fingerprint, series_id)
		  VALUES (2131, 'episode', 'ep-fp', 213)`, nil},
	}
	for _, s := range seed {
		if _, err := pool.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed %q: %v", s.sql, err)
		}
	}

	// 与 hEnrichNoneStats 的绑定参数同型：tuningValue 返回 int64，
	// cutoff/now 为 nowNaive()。
	maxRounds := int64(6)
	days := int64(14)
	longtailDays := int64(30)
	cutoff := now.AddDate(0, 0, -int(days))

	var got int64
	if err := pool.QueryRow(ctx, enrichNoneReschedulableNowSQL,
		maxRounds, cutoff, now, longtailDays).Scan(&got); err != nil {
		t.Fatalf("reschedulable_now SQL 真库执行失败: %v（缺右括号时在此复现 syntax error）", err)
	}
	if got != 5 {
		t.Errorf("reschedulable_now = %d, want 5（201/203/204/207/213）", got)
	}
}
