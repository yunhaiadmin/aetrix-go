package itemproj

// P2-5 工人侧：emby_episode_projection_state.merge_same 幂等补列回归。
//
// 老库状态表没有 merge_same 列（2026-12-30 之前建的表），
// ensureEpisodeTables 在幂等建表后按 pg_attribute 探测缺列才执行
// ALTER TABLE ... ADD COLUMN IF NOT EXISTS merge_same boolean：
//   - 老表补列后旧行 merge_same 为 NULL（readapi 门据此安全回落 live）；
//   - 重复调用不再 ALTER（列已存在直接跳过），不报错；
//   - 全新库直接建出的表自带 merge_same 列。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip）。

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestEnsureEpisodeTablesMergeSameMigration(t *testing.T) {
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
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(),
			`DROP TABLE IF EXISTS emby_episode_sort_projection, emby_episode_projection_state CASCADE`)
	})

	columnCount := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM pg_attribute
			  WHERE attrelid = to_regclass('emby_episode_projection_state')
			    AND attname = 'merge_same' AND NOT attisdropped`).Scan(&n); err != nil {
			t.Fatalf("pg_attribute: %v", err)
		}
		return n
	}
	runEnsure := func() {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		if err := ensureEpisodeTables(ctx, tx); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("ensureEpisodeTables: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit: %v", err)
		}
	}

	// 1. 旧版状态表（无 merge_same 列）＋旧状态行。
	if _, err := pool.Exec(ctx, `
		DROP TABLE IF EXISTS emby_episode_sort_projection, emby_episode_projection_state;
		CREATE TABLE emby_episode_projection_state (
			library_id bigint PRIMARY KEY,
			computed_at timestamp NOT NULL,
			row_count bigint NOT NULL DEFAULT 0,
			shelf_gate boolean NOT NULL DEFAULT true
		);
		INSERT INTO emby_episode_projection_state (library_id, computed_at, row_count, shelf_gate)
		VALUES (2, now(), 1, true);`); err != nil {
		t.Fatalf("legacy setup: %v", err)
	}
	if n := columnCount(); n != 0 {
		t.Fatalf("legacy table should not have merge_same, count=%d", n)
	}
	runEnsure()
	if n := columnCount(); n != 1 {
		t.Fatalf("merge_same column not added: count=%d", n)
	}
	// 旧行保留且 merge_same 为 NULL（安全回落，不臆造构建模式）。
	var oldRows int
	var v *bool
	if err := pool.QueryRow(ctx,
		`SELECT count(*) OVER (), merge_same FROM emby_episode_projection_state WHERE library_id = 2`).
		Scan(&oldRows, &v); err != nil {
		t.Fatalf("read old row: %v", err)
	}
	if oldRows != 1 || v != nil {
		t.Fatalf("old row after migration: rows=%d merge_same=%v, want 1/NULL", oldRows, v)
	}

	// 2. 幂等：再跑一次不报错、列仍唯一。
	runEnsure()
	if n := columnCount(); n != 1 {
		t.Fatalf("merge_same column duplicated after re-run: count=%d", n)
	}
	// 补列后可正常写入构建模式（worker upsert 语句同形）。
	if _, err := pool.Exec(ctx, `
		INSERT INTO emby_episode_projection_state
		  (library_id, computed_at, row_count, shelf_gate, merge_same)
		VALUES (3, now(), 2, true, false)
		ON CONFLICT (library_id) DO UPDATE
		SET computed_at = EXCLUDED.computed_at, row_count = EXCLUDED.row_count,
		    shelf_gate = EXCLUDED.shelf_gate, merge_same = EXCLUDED.merge_same`); err != nil {
		t.Fatalf("upsert with merge_same: %v", err)
	}
	var stored *bool
	if err := pool.QueryRow(ctx,
		`SELECT merge_same FROM emby_episode_projection_state WHERE library_id = 3`).Scan(&stored); err != nil {
		t.Fatalf("read lib3 merge_same: %v", err)
	}
	if stored == nil || *stored {
		t.Fatalf("lib3 merge_same = %v, want false", stored)
	}

	// 3. 全新库：建表即带 merge_same 列。
	if _, err := pool.Exec(ctx,
		`DROP TABLE IF EXISTS emby_episode_sort_projection, emby_episode_projection_state`); err != nil {
		t.Fatalf("drop fresh: %v", err)
	}
	runEnsure()
	if n := columnCount(); n != 1 {
		t.Fatalf("fresh table missing merge_same: count=%d", n)
	}
}
