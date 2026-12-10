package biz

// TVDB 真查到：ensureTvdbIDColumn 幂等建 tvdb_id 列＋btree 索引
// （与 ensureCalendarPremiereIndex / ensureAnnouncedColumn 同口径：
// 失败只记日志不挡启动；存档见 deploy/migrations/20261211_tvdb_id.sql）。

import (
	"context"
	"log/slog"
	"testing"
)

func TestEnsureTvdbIDColumn(t *testing.T) {
	pool := userEmbyPool(t)
	srv := &Server{pool: pool, log: slog.Default()}
	ctx := context.Background()
	if err := srv.ensureTvdbIDColumn(ctx); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if err := srv.ensureTvdbIDColumn(ctx); err != nil {
		t.Fatalf("ensure again: %v", err)
	}
	var colType string
	if err := pool.QueryRow(ctx, `SELECT data_type FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'emby_items' AND column_name = 'tvdb_id'`).Scan(&colType); err != nil {
		t.Fatalf("tvdb_id 列不存在: %v", err)
	}
	if colType != "text" {
		t.Fatalf("tvdb_id 类型 = %q, want text", colType)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_indexes
		WHERE schemaname = 'public' AND tablename = 'emby_items'
		  AND indexname = 'ix_emby_items_tvdb_id'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("ix_emby_items_tvdb_id count = %d, want 1", n)
	}
}
