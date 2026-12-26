package biz

// /api/health 探针计数聚合回归（真库，MB_TEST_DATABASE_URL 门控）：
//   - probeHealthCounts 用单条 FILTER 聚合一次读出 done/degraded/
//     probed_no_duration/failed 四类计数，过滤口径与原先 4 条 count(*)
//     逐条 SQL 一致（item_type IN movie/episode、未删除、未合并）；
//   - ensureProbeCountsIndex 幂等建回 idx_item_probe_counts 部分索引，
//     重复调用不报错。

import (
	"context"
	"log/slog"
	"testing"
)

func TestProbeHealthCounts(t *testing.T) {
	pool := userEmbyPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `ALTER TABLE emby_items ADD COLUMN probe_status text`); err != nil {
		t.Fatalf("alter probe_status: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO emby_items
		(id, guid, library_id, item_type, name, is_hidden, merged_into_id, deleted_at, probe_status)
		VALUES
		(1, 'g1', 2, 'movie',   'm-done',    false, NULL, NULL, 'done'),
		(2, 'g2', 2, 'episode', 'e-done',    false, NULL, NULL, 'done'),
		(3, 'g3', 2, 'movie',   'm-failed',  false, NULL, NULL, 'failed'),
		(4, 'g4', 2, 'movie',   'm-degrad',  false, NULL, NULL, 'degraded'),
		(5, 'g5', 2, 'episode', 'e-nodur',   false, NULL, NULL, 'probed_no_duration'),
		(6, 'g6', 2, 'movie',   'm-merged',  false, 1,    NULL, 'failed'),
		(7, 'g7', 2, 'movie',   'm-deleted', false, NULL, now(), 'failed'),
		(8, 'g8', 2, 'series',  's-failed',  false, NULL, NULL, 'failed'),
		(9, 'g9', 2, 'movie',   'm-null',    false, NULL, NULL, NULL),
		(10,'g10',2, 'movie',   'm-skip',    false, NULL, NULL, 'skipped')`); err != nil {
		t.Fatalf("seed emby_items: %v", err)
	}
	s := &Server{pool: pool, log: slog.Default()}
	done, degraded, noDur, failed := s.probeHealthCounts(ctx)
	if done != 2 || degraded != 1 || noDur != 1 || failed != 1 {
		t.Fatalf("probeHealthCounts = (done=%d degraded=%d noDur=%d failed=%d), want (2,1,1,1)",
			done, degraded, noDur, failed)
	}

	// nil pool 按四类全 0（与原 count() 的 nil 池口径一致）。
	var nilSrv Server
	nilSrv.log = slog.Default()
	if d, g, n, f := nilSrv.probeHealthCounts(ctx); d != 0 || g != 0 || n != 0 || f != 0 {
		t.Fatalf("nil pool counts = (%d,%d,%d,%d), want zeros", d, g, n, f)
	}
}

func TestEnsureProbeCountsIndex(t *testing.T) {
	pool := userEmbyPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `ALTER TABLE emby_items ADD COLUMN probe_status text`); err != nil {
		t.Fatalf("alter probe_status: %v", err)
	}
	s := &Server{pool: pool, log: slog.Default()}
	if err := s.ensureProbeCountsIndex(ctx); err != nil {
		t.Fatalf("ensureProbeCountsIndex first: %v", err)
	}
	var ok bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('idx_item_probe_counts') IS NOT NULL`).Scan(&ok); err != nil {
		t.Fatalf("to_regclass: %v", err)
	}
	if !ok {
		t.Fatal("idx_item_probe_counts 未建立")
	}
	// 幂等：第二次调用经 dbx.EnsureIndex 预检跳过 DDL，不报错。
	if err := s.ensureProbeCountsIndex(ctx); err != nil {
		t.Fatalf("ensureProbeCountsIndex second: %v", err)
	}
}
