package drivechanges

// mark_deleted_bump_test.go —— Drive 软删同事务 bump 列表
// 去重缓存版本键（FYMS 代际键借鉴①）：软删条目立即从缓存
// 列表失效，不等定向扫描/TTL。
//
// 真库门控：MB_TEST_DATABASE_URL。

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestMarkItemsDeletedBumpsDedupVersion(t *testing.T) {
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("连接测试库失败: %v", err)
	}
	defer pool.Close()
	stmts := []string{
		`DROP TABLE IF EXISTS emby_items, system_configs`,
		`CREATE TABLE emby_items (id bigint PRIMARY KEY, library_id bigint, deleted_at timestamptz)`,
		`CREATE TABLE system_configs (key text PRIMARY KEY, value text, description text)`,
		`INSERT INTO emby_items (id, library_id) VALUES (1, 10), (2, 10), (3, 20)`,
	}
	for _, sql := range stmts {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatalf("建表/种子失败 (%s): %v", sql, err)
		}
	}
	store := NewPgStore(pool, nil)
	marked, err := store.MarkItemsDeleted(ctx, []int64{1, 2}, time.Now())
	if err != nil || marked != 2 {
		t.Fatalf("marked=%d err=%v，want 2/nil", marked, err)
	}
	var n int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM system_configs WHERE key = 'items_dedup_version_lib_10'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("库 10 版本键 count=%d err=%v，want 1/nil", n, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM system_configs WHERE key = 'items_dedup_version_lib_20'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("未受影响库 20 不应 bump，count=%d err=%v", n, err)
	}
}
