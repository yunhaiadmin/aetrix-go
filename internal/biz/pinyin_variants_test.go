package biz

import (
	"context"
	"log/slog"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestBackfillPinyinVariants 存量回填真库回归（MB_TEST_DATABASE_URL
// 门控）：NULL 行按 name 现算变体、无多音字落空串、NULL 清零、
// 重跑幂等、已落值行不被覆盖。
func TestBackfillPinyinVariants(t *testing.T) {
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
	if _, err := pool.Exec(ctx, `
		DROP TABLE IF EXISTS emby_items CASCADE;
		CREATE TABLE emby_items (
			id bigint PRIMARY KEY, name text,
			pinyin_initials_variants text);
		INSERT INTO emby_items (id, name, pinyin_initials_variants) VALUES
			(1, '长津湖', NULL),
			(2, '重庆森林', NULL),
			(3, '肖申克的救赎', NULL),
			(4, '长津湖之水门桥', 'preset');`); err != nil {
		t.Fatalf("setup: %v", err)
	}
	s := &Server{pool: pool, log: slog.Default()}
	if err := s.backfillPinyinVariants(ctx); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	want := map[int64]string{1: "cjh", 2: "cqsl tqsl", 3: "", 4: "preset"}
	rows, err := pool.Query(ctx,
		`SELECT id, pinyin_initials_variants FROM emby_items ORDER BY id`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var v *string
		if err := rows.Scan(&id, &v); err != nil {
			t.Fatalf("scan: %v", err)
		}
		if v == nil {
			t.Errorf("id=%d variants still NULL", id)
			continue
		}
		if *v != want[id] {
			t.Errorf("id=%d variants=%q, want %q", id, *v, want[id])
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	// 幂等重跑：无 NULL 时空转不报错。
	if err := s.backfillPinyinVariants(ctx); err != nil {
		t.Fatalf("backfill rerun: %v", err)
	}
}

// TestBackfillPinyinVariantsKeysetBatches keyset 游标跨批回归：
// 行数超过单批（1000）、id 稀疏且含 0/负数、中间夹已落值行，
// 一趟游标扫描须全部填完且不覆盖已落值行、NULL 清零。
func TestBackfillPinyinVariantsKeysetBatches(t *testing.T) {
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
	if _, err := pool.Exec(ctx, `
		DROP TABLE IF EXISTS emby_items CASCADE;
		CREATE TABLE emby_items (
			id bigint PRIMARY KEY, name text,
			pinyin_initials_variants text);
		INSERT INTO emby_items (id, name, pinyin_initials_variants)
		SELECT g * 7 - 100, '长津湖', NULL FROM generate_series(0, 2499) AS g;
		UPDATE emby_items SET pinyin_initials_variants = 'preset'
		WHERE id IN (SELECT id FROM emby_items ORDER BY id LIMIT 5 OFFSET 1000)`); err != nil {
		t.Fatalf("setup: %v", err)
	}
	s := &Server{pool: pool, log: slog.Default()}
	if err := s.backfillPinyinVariants(ctx); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	var nulls, filled, preset int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE pinyin_initials_variants IS NULL),
		       count(*) FILTER (WHERE pinyin_initials_variants = 'cjh'),
		       count(*) FILTER (WHERE pinyin_initials_variants = 'preset')
		FROM emby_items`).Scan(&nulls, &filled, &preset); err != nil {
		t.Fatalf("count: %v", err)
	}
	if nulls != 0 || filled != 2495 || preset != 5 {
		t.Fatalf("nulls=%d filled=%d preset=%d, want 0/2495/5", nulls, filled, preset)
	}
}
