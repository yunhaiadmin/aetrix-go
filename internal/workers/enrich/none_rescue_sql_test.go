package enrich

// B1 回归（2026-12-28 step157 线上证据）：NoneRescue 的 enrich none
// 定时回捞扫描 SQL 段尾少一个右括号，PG 每 ~10 分钟报一次 syntax
// error（11h 63 次），回捞功能上线后从未跑成。
//
// 本用例走 MB_TEST_DATABASE_URL 真库门控（未设自动 skip），真实
// 执行 NoneRescue 的候选扫描 + 回捞 UPDATE，不只做字符串断言：
// 缺括号时 scanRescueCands 吞错返回空集，回捞数恒为 0，这里会红。
// 同时覆盖常规轮 / 长尾指数退避 / 硬上限与各类排除条件。

import (
	"context"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

const noneRescueSchema = `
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
	last_scraped_at timestamp,
	enrich_attempts integer DEFAULT 3,
	enrich_priority integer DEFAULT 0
);`

func noneRescuePool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, noneRescueSchema); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	return pool
}

func TestNoneRescueScanRealPostgres(t *testing.T) {
	pool := noneRescuePool(t)
	ctx := context.Background()
	base := time.Now()
	daysAgo := func(d int) time.Time { return base.AddDate(0, 0, -d) }

	// 种子行：列默认值见 noneRescueSchema（movie / done / none / fp）。
	seed := []struct {
		sql  string
		args []any
	}{
		// 101 常规轮到期的 movie。
		{`INSERT INTO emby_items (id, name, production_year, enrich_none_reschedules, last_scraped_at)
		  VALUES (101, '常规到期', 2020, 0, $1)`, []any{daysAgo(20)}},
		// 102 未过 14 天周期。
		{`INSERT INTO emby_items (id, enrich_none_reschedules, last_scraped_at)
		  VALUES (102, 0, $1)`, []any{daysAgo(2)}},
		// 103 长尾第 0 轮：退避 30d，31d 前已到期。
		{`INSERT INTO emby_items (id, enrich_none_reschedules, enrich_next_retry_at, last_scraped_at)
		  VALUES (103, 6, $1, $2)`, []any{daysAgo(31), daysAgo(365)}},
		// 104 长尾第 1 轮：退避 30d×2=60d，61d 前已到期。
		{`INSERT INTO emby_items (id, enrich_none_reschedules, enrich_next_retry_at, last_scraped_at)
		  VALUES (104, 7, $1, $2)`, []any{daysAgo(61), daysAgo(365)}},
		// 105 长尾第 2 轮：退避 120d，61d 前未到期。
		{`INSERT INTO emby_items (id, enrich_none_reschedules, enrich_next_retry_at, last_scraped_at)
		  VALUES (105, 8, $1, $2)`, []any{daysAgo(61), daysAgo(365)}},
		// 106 达硬上限（上限+6）永久终态。
		{`INSERT INTO emby_items (id, enrich_none_reschedules, enrich_next_retry_at, last_scraped_at)
		  VALUES (106, 12, $1, $2)`, []any{daysAgo(1000), daysAgo(1000)}},
		// 107 锁定 / 108 有海报 / 118 有主图 / 119 有 tmdb_id / 120 手动解绑
		// / 121 已合并 / 112 非 none 源 / 116 已软删 / 117 episode：
		// 全部排除。
		{`INSERT INTO emby_items (id, metadata_locked, last_scraped_at) VALUES (107, true, $1)`, []any{daysAgo(20)}},
		{`INSERT INTO emby_items (id, poster_path, last_scraped_at) VALUES (108, '/p.jpg', $1)`, []any{daysAgo(20)}},
		{`INSERT INTO emby_items (id, primary_image_url, last_scraped_at) VALUES (118, '/i.jpg', $1)`, []any{daysAgo(20)}},
		{`INSERT INTO emby_items (id, tmdb_id, last_scraped_at) VALUES (119, '123', $1)`, []any{daysAgo(20)}},
		{`INSERT INTO emby_items (id, manual_unbound, last_scraped_at) VALUES (120, true, $1)`, []any{daysAgo(20)}},
		{`INSERT INTO emby_items (id, merged_into_id, last_scraped_at) VALUES (121, 101, $1)`, []any{daysAgo(20)}},
		{`INSERT INTO emby_items (id, metadata_source, last_scraped_at) VALUES (112, 'tmdb', $1)`, []any{daysAgo(20)}},
		{`INSERT INTO emby_items (id, deleted_at, last_scraped_at) VALUES (116, $1, $2)`, []any{daysAgo(20), daysAgo(20)}},
		{`INSERT INTO emby_items (id, item_type, last_scraped_at) VALUES (117, 'episode', $1)`, []any{daysAgo(20)}},
		// 109 无指纹的 series 且无带指纹子集：排除。
		{`INSERT INTO emby_items (id, item_type, file_fingerprint, last_scraped_at)
		  VALUES (109, 'series', NULL, $1)`, []any{daysAgo(20)}},
		// 110 无指纹 series，但有带指纹的 episode 子行：计入。
		{`INSERT INTO emby_items (id, item_type, file_fingerprint, last_scraped_at)
		  VALUES (110, 'series', NULL, $1)`, []any{daysAgo(20)}},
		{`INSERT INTO emby_items (id, item_type, file_fingerprint, series_id)
		  VALUES (1101, 'episode', 'ep-fp', 110)`, nil},
		// 111 metadata_source 为 NULL 也按 none 口径计入。
		{`INSERT INTO emby_items (id, metadata_source, last_scraped_at) VALUES (111, NULL, $1)`, []any{daysAgo(20)}},
		// 113 next_retry 优先于 last_scraped（15d 前，已过 14d 周期）：计入。
		{`INSERT INTO emby_items (id, enrich_none_reschedules, enrich_next_retry_at, last_scraped_at)
		  VALUES (113, 0, $1, $2)`, []any{daysAgo(15), daysAgo(60)}},
		// 114 next_retry 优先于 last_scraped（1d 前，未到期）：排除。
		{`INSERT INTO emby_items (id, enrich_none_reschedules, enrich_next_retry_at, last_scraped_at)
		  VALUES (114, 0, $1, $2)`, []any{daysAgo(1), daysAgo(60)}},
		// 115 常规轮锚点双双为 NULL：排除。
		{`INSERT INTO emby_items (id, enrich_none_reschedules, enrich_next_retry_at, last_scraped_at)
		  VALUES (115, 0, NULL, NULL)`, nil},
		// 122 带 name / production_year 的常规到期行。
		{`INSERT INTO emby_items (id, name, production_year, enrich_none_reschedules, last_scraped_at)
		  VALUES (122, '带片名', 2021, 0, $1)`, []any{daysAgo(20)}},
		// 指纹空串口径（与 biz enrich-none-stats 统一，空串=无指纹）：
		// 123 空串指纹 movie：排除（旧 IS NOT NULL 口径会误捞）。
		{`INSERT INTO emby_items (id, file_fingerprint, last_scraped_at)
		  VALUES (123, '', $1)`, []any{daysAgo(20)}},
		// 124 空串指纹 series 且子集指纹亦空串：排除。
		{`INSERT INTO emby_items (id, item_type, file_fingerprint, last_scraped_at)
		  VALUES (124, 'series', '', $1)`, []any{daysAgo(20)}},
		{`INSERT INTO emby_items (id, item_type, file_fingerprint, series_id)
		  VALUES (1241, 'episode', '', 124)`, nil},
		// 125 空串指纹 series 但有真指纹 episode 子行：计入。
		{`INSERT INTO emby_items (id, item_type, file_fingerprint, last_scraped_at)
		  VALUES (125, 'series', '', $1)`, []any{daysAgo(20)}},
		{`INSERT INTO emby_items (id, item_type, file_fingerprint, series_id)
		  VALUES (1251, 'episode', 'ep-fp', 125)`, nil},
	}
	for _, s := range seed {
		if _, err := pool.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed %q: %v", s.sql, err)
		}
	}

	// 清掉包级空结果缓存（上一次用例可能留下 600s 窗口）。
	noneEmptyMu.Lock()
	noneEmptyUntil = time.Time{}
	noneEmptyMu.Unlock()
	t.Cleanup(func() {
		noneEmptyMu.Lock()
		noneEmptyUntil = time.Time{}
		noneEmptyMu.Unlock()
	})

	// TMDB 零值客户端的 cache 为 nil，invalidateSearchCache 直接返回。
	env := NewEnv(pool, &tmdb.Client{}, nil, nil, nil,
		slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})))
	before := time.Now()
	n := env.NoneRescue(ctx)
	after := time.Now()
	want := map[int64]int{101: 1, 103: 7, 104: 8, 110: 1, 111: 1, 113: 1, 122: 1, 125: 1}
	if n != len(want) {
		t.Fatalf("NoneRescue = %d, want %d（>=0 说明扫描 SQL 已通过真实 PG 解析与绑定）", n, len(want))
	}
	// pgx 读回 timestamp without time zone 时以 UTC 标签承载原始墙上时间，
	// 与本地墙上时间直接比较前先剥掉时区标签。
	naive := func(t time.Time) time.Time {
		return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, time.UTC)
	}
	lo, hi := naive(before).Add(-time.Minute), naive(after).Add(time.Minute)
	for id, wantResched := range want {
		var status string
		var attempts, resched, priority int
		var nextRetry time.Time
		var nextRetryNull bool
		err := pool.QueryRow(ctx, `SELECT enrich_status, COALESCE(enrich_attempts,-1),
			COALESCE(enrich_none_reschedules,-1), COALESCE(enrich_priority,-1),
			enrich_next_retry_at IS NULL, COALESCE(enrich_next_retry_at, 'epoch'::timestamp)
			FROM emby_items WHERE id = $1`, id).
			Scan(&status, &attempts, &resched, &priority, &nextRetryNull, &nextRetry)
		if err != nil {
			t.Fatalf("read id=%d: %v", id, err)
		}
		if status != "pending" || attempts != 0 || priority != 50 || nextRetryNull {
			t.Errorf("id=%d status=%q attempts=%d priority=%d next_retry_null=%v, want pending/0/50/false",
				id, status, attempts, priority, nextRetryNull)
		}
		if resched != wantResched {
			t.Errorf("id=%d reschedules=%d, want %d", id, resched, wantResched)
		}
		if nextRetry.Before(lo) || nextRetry.After(hi) {
			t.Errorf("id=%d next_retry=%v, want within [%v, %v]", id, nextRetry, lo, hi)
		}
	}
	for _, id := range []int64{102, 105, 106, 107, 108, 109, 112, 114, 115, 116, 117, 118, 119, 120, 121, 1101, 123, 124, 1241, 1251} {
		var status string
		var priority int
		if err := pool.QueryRow(ctx, `SELECT enrich_status,
			COALESCE(enrich_priority, 0) FROM emby_items WHERE id = $1`, id).
			Scan(&status, &priority); err != nil {
			t.Fatalf("read excluded id=%d: %v", id, err)
		}
		if status != "done" || priority != 0 {
			t.Errorf("excluded id=%d status=%q priority=%d, want done/0（不应被回捞）",
				id, status, priority)
		}
	}

	// 紧接着再跑一轮：刚落回 pending 的行 next_retry=now，不应再次命中。
	if n2 := env.NoneRescue(ctx); n2 != 0 {
		t.Errorf("second NoneRescue = %d, want 0", n2)
	}
}
