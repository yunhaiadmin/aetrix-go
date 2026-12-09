package janitor

// MB-07 / MB-15 回归（深挖报告 go-port-missed-behaviors-20261202）：
//   - MB-07：last_content_added_at 的 Python flush 钩子在集增删改 /
//     改属时重算所属 series；Go 只有 janitor 的 NULL 回填。#57 回填
//     date_added 后 NULL 存量已能自愈，但「series 值非空但陈旧」
//     （子行 date_added 更新）无任何重算。本文件钉住
//     LastContentBackfill 的陈旧 series 重算相。
//   - MB-15：facets 物化只有 id 水位增量回填 + 孤儿清理；既有条目
//     在水位过后修改分类列（enrich 改 genres/studios/tags/
//     platforms，必 bump date_modified）永不同步——Python 靠
//     before_flush/after_flush 钩子同事务重算。本文件钉住
//     FacetsResyncModified：按 date_modified 水位增量重扫
//     delete+reinsert，与 id 水位回填并行不悖。
//
// 真库自证：MB_TEST_DATABASE_URL 未设时跳过（CI 无库环境）。

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func mbJanitorStore(t *testing.T) (*PgStore, *pgxpool.Pool) {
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
	_, err = pool.Exec(ctx, `
		DROP TABLE IF EXISTS emby_item_facets;
		DROP TABLE IF EXISTS emby_items;
		DROP TABLE IF EXISTS system_configs;
		CREATE TABLE system_configs (
			key text PRIMARY KEY, value text, description text,
			updated_at timestamp DEFAULT now());
		CREATE TABLE emby_items (
			id bigint PRIMARY KEY, item_type text, series_id bigint,
			genres text, studios text, tags text, platforms text, networks text,
			date_added timestamp, last_content_added_at timestamp,
			date_modified timestamp, deleted_at timestamp);
		CREATE TABLE emby_item_facets (
			item_id bigint, kind text, value text);`)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	return NewPgStore(pool, ""), pool
}

func TestMB07LastContentBackfillRecomputesStaleSeries(t *testing.T) {
	store, pool := mbJanitorStore(t)
	ctx := context.Background()
	t0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	t1 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	// series 1：lc 已填但陈旧（子行 11 的 date_added 更新）；
	// series 2：lc 为 NULL（既有回填相）；movie 3：lc 为 NULL。
	_, err := pool.Exec(ctx, `
		INSERT INTO emby_items (id, item_type, date_added, last_content_added_at) VALUES
			(1, 'series', $1, $1),
			(2, 'series', $1, NULL),
			(3, 'movie',  $1, NULL),
			(11, 'episode', $2, $2),
			(12, 'episode', $1, $1)`, t0, t1)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE emby_items SET series_id = 1 WHERE id = 11`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE emby_items SET series_id = 2 WHERE id = 12`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := store.LastContentBackfill(ctx, 2000); err != nil {
		t.Fatalf("LastContentBackfill: %v", err)
	}
	var lc1, lc2, lc3 *time.Time
	err = pool.QueryRow(ctx, `SELECT last_content_added_at FROM emby_items WHERE id=1`).Scan(&lc1)
	if err != nil {
		t.Fatal(err)
	}
	if lc1 == nil || !lc1.Equal(t1) {
		t.Fatalf("陈旧 series 应重算为子行最大 date_added %v，实得 %v（MB-07）", t1, lc1)
	}
	_ = pool.QueryRow(ctx, `SELECT last_content_added_at FROM emby_items WHERE id=2`).Scan(&lc2)
	if lc2 == nil || !lc2.Equal(t0) {
		t.Fatalf("NULL series 应回填为子行最大值 %v，实得 %v", t0, lc2)
	}
	_ = pool.QueryRow(ctx, `SELECT last_content_added_at FROM emby_items WHERE id=3`).Scan(&lc3)
	if lc3 == nil || !lc3.Equal(t0) {
		t.Fatalf("NULL movie 应回填自身 date_added %v，实得 %v", t0, lc3)
	}
	// 幂等：再跑一轮计数应为 0（候选集自退出）。
	n, err := store.LastContentBackfill(ctx, 2000)
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if n != 0 {
		t.Fatalf("第二轮应无候选，实得 %d", n)
	}
}

func TestMB15FacetsResyncModifiedCatchesPostWatermarkEdits(t *testing.T) {
	store, pool := mbJanitorStore(t)
	ctx := context.Background()
	recent := time.Now().Add(-time.Hour)
	// 条目 5：id 水位已过（水位=100），genres 在水位后被改；
	// facets 仍是旧值「旧类」。date_modified 为近时。
	_, err := pool.Exec(ctx, `
		INSERT INTO system_configs (key, value) VALUES ('item_facets_backfill_max_id', '100')`)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO emby_items (id, item_type, genres, networks, date_modified) VALUES
			(5, 'movie', '新类,剧情', 'HBO', $1)`, recent)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO emby_item_facets (item_id, kind, value) VALUES (5, 'genre', '旧类')`)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	// id 水位回填不应处理它（id 5 <= 水位 100）。
	if n, err := store.FacetsBackfill(ctx, 2000); err != nil || n != 0 {
		t.Fatalf("FacetsBackfill 应跳过水位内条目，n=%d err=%v", n, err)
	}
	// date_modified 重扫应同步为新分类。
	n, err := store.FacetsResyncModified(ctx, 2000)
	if err != nil {
		t.Fatalf("FacetsResyncModified: %v", err)
	}
	if n != 1 {
		t.Fatalf("重扫应处理 1 条，实得 %d（MB-15）", n)
	}
	rows, err := pool.Query(ctx, `
		SELECT value FROM emby_item_facets WHERE item_id = 5 AND kind = 'genre' ORDER BY value`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var vals []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		vals = append(vals, v)
	}
	if len(vals) != 2 || vals[0] != "剧情" || vals[1] != "新类" {
		t.Fatalf("facets 应同步为 [剧情 新类]，实得 %v", vals)
	}
	// 2026-12-09 播出平台 PR-2：networks 列同轮同步为
	// kind='network' 的 facet 行（/Studios 分面就绪路径的来源）。
	rows, err = pool.Query(ctx, `
		SELECT value FROM emby_item_facets WHERE item_id = 5 AND kind = 'network' ORDER BY value`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var netVals []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		netVals = append(netVals, v)
	}
	if len(netVals) != 1 || netVals[0] != "HBO" {
		t.Fatalf("network facets 应同步为 [HBO]，实得 %v", netVals)
	}
	// 窗口退出：把该行 date_modified 推到水位回叠窗口之外
	// （水位=recent、回叠 10 分钟），再跑一轮应无候选。
	if _, err := pool.Exec(ctx, `
		UPDATE emby_items SET date_modified = $1 WHERE id = 5`,
		time.Now().Add(-3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	n, err = store.FacetsResyncModified(ctx, 2000)
	if err != nil {
		t.Fatalf("second resync: %v", err)
	}
	if n != 0 {
		t.Fatalf("第二轮重扫应为 0，实得 %d", n)
	}
}
