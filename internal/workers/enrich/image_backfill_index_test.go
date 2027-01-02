package enrich

// image_backfill_index_test.go — 封面补全巡检慢查询修复（2026-12-25）。
//
// 两层验证：
//  1. 纯函数（无库、CI 可跑）：部分索引 DDL 与迁移存档文件逐字一致
//     （空白归一后包含），且谓词与巡检 SELECT 共用同一个常量。
//  2. 真库（MB_TEST_DATABASE_URL 门控，未设自动 skip）：ensure 幂等
//     建出 idx_item_image_backfill，且巡检 SQL 的 EXPLAIN 计划命中
//     该部分索引（不再沿主键倒序全表过滤）。

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func normalizeSQL(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func TestImageBackfillIndexDDLMatchesMigrationArchive(t *testing.T) {
	raw, err := os.ReadFile("../../../deploy/migrations/20261225_image_backfill_index.sql")
	if err != nil {
		t.Fatalf("read migration archive: %v", err)
	}
	archive := normalizeSQL(string(raw))
	ddl := normalizeSQL(imageBackfillIndexDDL)
	if !strings.Contains(archive, ddl+";") {
		t.Fatalf("迁移存档与代码侧 DDL 不一致\narchive: %s\nddl:     %s", archive, ddl)
	}
	for _, want := range []string{
		"idx_item_image_backfill",
		"CREATE INDEX CONCURRENTLY IF NOT EXISTS",
		"ON emby_items (id DESC)",
		"WHERE " + normalizeSQL(imageBackfillPredicate),
	} {
		if !strings.Contains(ddl, want) {
			t.Fatalf("imageBackfillIndexDDL 缺少 %q: %s", want, ddl)
		}
	}
	// 巡检 SELECT 必须复用同一谓词常量（两处分开写会漂移、退不回索引）。
	src, err := os.ReadFile("janitor.go")
	if err != nil {
		t.Fatalf("read janitor.go: %v", err)
	}
	text := string(src)
	if n := strings.Count(text, "imageBackfillPredicate"); n < 3 {
		t.Fatalf("imageBackfillPredicate 引用次数 = %d，want >= 3（常量 + 索引 DDL + 巡检 SELECT）", n)
	}
	if strings.Contains(text, "WHERE deleted_at IS NULL AND merged_into_id IS NULL AND ((COALESCE(primary_image_url") {
		t.Fatal("巡检 SELECT 仍内联旧谓词字面量，应改用 imageBackfillPredicate 常量")
	}
}

func TestEnsureImageBackfillIndex(t *testing.T) {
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

	_, err = pool.Exec(ctx, `
		DROP TABLE IF EXISTS emby_items CASCADE;
		CREATE TABLE emby_items (
			id bigint PRIMARY KEY,
			deleted_at timestamp,
			merged_into_id bigint,
			primary_image_url text,
			poster_path text,
			backdrop_image_url text,
			backdrop_path text);
		INSERT INTO emby_items (id, deleted_at, merged_into_id,
			primary_image_url, poster_path, backdrop_image_url, backdrop_path)
		SELECT g, NULL, NULL,
			CASE WHEN g <= 5 THEN 'https://img.example/' || g || '.jpg' ELSE '' END,
			'', '', ''
		FROM generate_series(1, 20000) g;
		ANALYZE emby_items;`)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DROP TABLE IF EXISTS emby_items CASCADE`)
	})

	if err := EnsureImageBackfillIndex(ctx, pool); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if err := EnsureImageBackfillIndex(ctx, pool); err != nil {
		t.Fatalf("ensure again: %v", err)
	}

	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_indexes
		WHERE schemaname = 'public' AND tablename = 'emby_items'
		  AND indexname = 'idx_item_image_backfill'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("idx_item_image_backfill count = %d, want 1（幂等）", n)
	}
	// 巡检 SQL 的 EXPLAIN 计划必须用上部分索引（Index Only Scan）。
	rows, err := pool.Query(ctx, `EXPLAIN (FORMAT TEXT)
		SELECT id FROM emby_items
		WHERE `+imageBackfillPredicate+`
		  AND ($1 < 0 OR id < $1)
		ORDER BY id DESC LIMIT $2`, int64(-1), 240)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	var plan []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err == nil {
			plan = append(plan, line)
		}
	}
	rows.Close()
	joined := strings.Join(plan, "\n")
	if !strings.Contains(joined, "idx_item_image_backfill") {
		t.Fatalf("巡检 EXPLAIN 未命中 idx_item_image_backfill:\n%s", joined)
	}
	if !strings.Contains(joined, "Index Only Scan") {
		t.Fatalf("巡检 EXPLAIN 应为 Index Only Scan:\n%s", joined)
	}
}
