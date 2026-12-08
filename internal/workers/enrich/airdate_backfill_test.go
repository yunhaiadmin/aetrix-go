package enrich

// 播出日期存量回填通道回归（2026-12-09 日历数据落地 W2）：
// AirdateBackfillRecovery 把「缺 premiere_date」的 done 条目
// 按 id 水位分批翻回 pending，走常规 enrich 一轮把日期写回。
// 钉住：
//   - 开关 enrich_airdate_backfill 关（缺省）时纹丝不动；
//   - 开后只翻候选（done、未删未合并、未锁定未解绑、premiere_date
//     空）：剧/电影须有 tmdb_id；单集须 episode_number 非空、
//     season_number 非 0、父级剧有 tmdb_id、不在双倍编号组；
//   - 重复组（剧，季，集）同组全部行一起翻：水位之下的组内行
//     也一并翻，不会被水位甩下；
//   - 跳过四类并计数：缺集号、S00、父级无 tmdb_id、双倍编号组；
//   - 水位只前进，水位之后新出现的候选下一轮能接上。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），与
// studios_backfill_test.go 同口径。

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

const airdateBackfillDDL = `
DROP TABLE IF EXISTS emby_items;
DROP TABLE IF EXISTS system_configs;
CREATE TABLE system_configs (key text PRIMARY KEY, value text, description text);
CREATE TABLE emby_items (
	id bigint PRIMARY KEY, name text, production_year bigint,
	item_type text, enrich_status text, enrich_attempts bigint DEFAULT 0,
	enrich_next_retry_at timestamptz, enrich_priority bigint DEFAULT 0,
	deleted_at timestamptz, merged_into_id bigint,
	metadata_locked boolean, manual_unbound boolean,
	tmdb_id text, studios text, premiere_date timestamptz,
	series_id bigint, season_number bigint, episode_number bigint);
INSERT INTO emby_items
	(id, name, production_year, item_type, enrich_status, tmdb_id, premiere_date,
	 series_id, season_number, episode_number, metadata_locked, manual_unbound, deleted_at)
VALUES
	(301, '候选剧集', 2020, 'series', 'done', 's1', NULL, NULL, NULL, NULL, false, false, NULL),
	(302, '候选电影', 2020, 'movie', 'done', 'm1', NULL, NULL, NULL, NULL, false, false, NULL),
	(303, 'S1E1 之一', 2020, 'episode', 'done', NULL, NULL, 301, 1, 1, false, false, NULL),
	(304, 'S1E1 之二', 2020, 'episode', 'done', NULL, NULL, 301, 1, 1, false, false, NULL),
	(305, 'S1E2 之一', 2020, 'episode', 'done', NULL, NULL, 301, 1, 2, false, false, NULL),
	(306, 'S1E2 之二', 2020, 'episode', 'done', NULL, NULL, 301, 1, 2, false, false, NULL),
	(307, '已有日期', 2020, 'episode', 'done', NULL, now(), 301, 1, 3, false, false, NULL),
	(308, '双倍组 E2', 2020, 'episode', 'done', NULL, NULL, 301, 2, 2, false, false, NULL),
	(309, '双倍组 E4', 2020, 'episode', 'done', NULL, NULL, 301, 2, 4, false, false, NULL),
	(310, 'S00 特别篇', 2020, 'episode', 'done', NULL, NULL, 301, 0, 1, false, false, NULL),
	(311, '缺集号', 2020, 'episode', 'done', NULL, NULL, 301, 1, NULL, false, false, NULL),
	(312, '父级无 tmdb', 2020, 'episode', 'done', NULL, NULL, 313, 1, 1, false, false, NULL),
	(313, '无 tmdb 的剧', 2020, 'series', 'done', NULL, NULL, NULL, NULL, NULL, false, false, NULL),
	(314, '锁定电影', 2020, 'movie', 'done', 'm2', NULL, NULL, NULL, NULL, true, false, NULL),
	(315, '解绑电影', 2020, 'movie', 'done', 'm3', NULL, NULL, NULL, NULL, false, true, NULL),
	(316, '已软删', 2020, 'movie', 'done', 'm4', NULL, NULL, NULL, NULL, false, false, now()),
	(317, '已合并副本', 2020, 'movie', 'done', 'm5', NULL, NULL, NULL, NULL, false, false, NULL);
UPDATE emby_items SET merged_into_id = 301 WHERE id = 317;`

func airdateWatermark(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var v string
	err := pool.QueryRow(context.Background(),
		`SELECT value FROM system_configs WHERE key = 'airdate_backfill_max_id'`).Scan(&v)
	if err != nil {
		t.Fatalf("read watermark: %v", err)
	}
	return v
}

func TestAirdateBackfillRecovery(t *testing.T) {
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, airdateBackfillDDL); err != nil {
		t.Fatalf("setup: %v", err)
	}

	// 开关关（缺省）：纹丝不动，水位不建。
	env := studiosBackfillEnv(t, pool)
	if n := env.AirdateBackfillRecovery(ctx); n != 0 {
		t.Fatalf("开关关时翻了 %d 条, want 0", n)
	}
	if st, _ := itemStatus(t, pool, 301); st != "done" {
		t.Fatalf("开关关时 301 状态 = %s, want done", st)
	}

	// 跳过计数（翻之前）：四类各 1/1/1/2。
	sk := env.airdateSkippedCounts(ctx)
	if sk.noEpisodeNumber != 1 || sk.seasonZero != 1 || sk.noParentTMDB != 1 || sk.doubled != 2 {
		t.Fatalf("跳过计数 = %+v, want {1 1 1 2}", sk)
	}

	// 开关开：只翻 301/302/303/304/305/306，水位推到 306。
	if _, err := pool.Exec(ctx, `
		INSERT INTO system_configs (key, value) VALUES ('enrich_airdate_backfill', '1')`); err != nil {
		t.Fatalf("open flag: %v", err)
	}
	env = studiosBackfillEnv(t, pool)
	if n := env.AirdateBackfillRecovery(ctx); n != 6 {
		t.Fatalf("首轮翻 %d 条, want 6（301/302/303/304/305/306）", n)
	}
	for _, id := range []int64{301, 302, 303, 304, 305, 306} {
		st, prio := itemStatus(t, pool, id)
		if st != "pending" || prio != -10 {
			t.Errorf("条目 %d = %s/%d, want pending/-10", id, st, prio)
		}
	}
	for _, id := range []int64{307, 308, 309, 310, 311, 312, 313, 314, 315, 316, 317} {
		if st, _ := itemStatus(t, pool, id); st != "done" {
			t.Errorf("条目 %d = %s, want done（应跳过）", id, st)
		}
	}
	if got := airdateWatermark(t, pool); got != "306" {
		t.Errorf("水位 = %s, want 306", got)
	}

	// 第二轮无新候选：0，水位不动。
	if n := env.AirdateBackfillRecovery(ctx); n != 0 {
		t.Fatalf("第二轮翻 %d 条, want 0", n)
	}
	if got := airdateWatermark(t, pool); got != "306" {
		t.Errorf("第二轮水位 = %s, want 306", got)
	}

	// 组展开：401/402 同组（剧 301 季 3 集 1），水位先置 401，
	// 候选只剩 402，401 也须一并翻（否则被水位甩下永不再入队）。
	if _, err := pool.Exec(ctx, `
		INSERT INTO emby_items (id, name, production_year, item_type, enrich_status,
			series_id, season_number, episode_number, metadata_locked, manual_unbound)
		VALUES
			(401, 'S3E1 之一', 2020, 'episode', 'done', 301, 3, 1, false, false),
			(402, 'S3E1 之二', 2020, 'episode', 'done', 301, 3, 1, false, false);
		INSERT INTO system_configs (key, value) VALUES ('airdate_backfill_max_id', '401')
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`); err != nil {
		t.Fatalf("seed group: %v", err)
	}
	if n := env.AirdateBackfillRecovery(ctx); n != 2 {
		t.Fatalf("组展开轮翻 %d 条, want 2（401/402）", n)
	}
	for _, id := range []int64{401, 402} {
		if st, _ := itemStatus(t, pool, id); st != "pending" {
			t.Errorf("条目 %d = %s, want pending（组展开应一并翻）", id, st)
		}
	}
	if got := airdateWatermark(t, pool); got != "402" {
		t.Errorf("组展开轮水位 = %s, want 402", got)
	}

	// 水位之后新出现的候选下一轮能接上。
	if _, err := pool.Exec(ctx, `
		INSERT INTO emby_items (id, name, production_year, item_type, enrich_status,
			tmdb_id, metadata_locked, manual_unbound)
		VALUES (500, '新候选电影', 2020, 'movie', 'done', 'm9', false, false)`); err != nil {
		t.Fatalf("seed new: %v", err)
	}
	if n := env.AirdateBackfillRecovery(ctx); n != 1 {
		t.Fatalf("新候选轮翻 %d 条, want 1（500）", n)
	}
	if st, _ := itemStatus(t, pool, 500); st != "pending" {
		t.Errorf("条目 500 = %s, want pending", st)
	}
	if got := airdateWatermark(t, pool); got != "500" {
		t.Errorf("新候选轮水位 = %s, want 500", got)
	}
}
