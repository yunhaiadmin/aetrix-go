package biz

// 状态分布计数（probe_status / enrich_status）短 TTL 缓存与 SQL 等价性
// 回归（真库，MB_TEST_DATABASE_URL 门控）：
//   - 新查询（不包 COALESCE、NULL 在 Go 归 "unknown"）与旧写法
//     `COALESCE(col,'unknown'), count(id) ... GROUP BY 1` 结果逐键一致；
//   - 缓存窗口内不重复查库（改库后仍返回缓存快照），清缓存/关缓存
//     （ADMIN_STATUS_COUNTS_TTL_SEC=0）后读到最新值；
//   - enrich 计数窄部分索引 DDL 与迁移存档逐字一致，ensure 幂等。

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
)

func normalizeStatusCountsSQL(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func TestStatusCountsEquivalenceAndCache(t *testing.T) {
	pool := userEmbyPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		ALTER TABLE emby_items ADD COLUMN probe_status varchar;
		ALTER TABLE emby_items ADD COLUMN enrich_status varchar;
		INSERT INTO emby_items
			(id, guid, library_id, item_type, name, is_hidden, merged_into_id, deleted_at, probe_status, enrich_status)
		VALUES
			(101, 's1', 1, 'movie',   'm1', false, NULL, NULL, 'done',   'done'),
			(102, 's2', 1, 'episode', 'e1', false, NULL, NULL, 'done',   'pending'),
			(103, 's3', 1, 'movie',   'm2', false, NULL, NULL, NULL,     NULL),
			(104, 's4', 1, 'movie',   'm3', false, 1,    NULL, 'failed', 'failed'),
			(105, 's5', 1, 'movie',   'm4', false, NULL, now(), 'failed','failed'),
			(106, 's6', 1, 'series',  's1', false, NULL, NULL, 'failed', 'done');`); err != nil {
		t.Fatalf("seed emby_items: %v", err)
	}
	s := &Server{pool: pool, log: slog.Default()}
	s.resetStatusCountsCache()
	t.Cleanup(s.resetStatusCountsCache)
	t.Setenv("ADMIN_STATUS_COUNTS_TTL_SEC", "30")

	// 旧写法对照（COALESCE + GROUP BY）。
	oldEnrich := map[string]int64{}
	rows, err := pool.Query(ctx, `SELECT COALESCE(enrich_status,'unknown'), count(id) FROM emby_items WHERE `+visibleItems+` GROUP BY 1`)
	if err != nil {
		t.Fatalf("old enrich query: %v", err)
	}
	for rows.Next() {
		var k string
		var n int64
		if err := rows.Scan(&k, &n); err != nil {
			t.Fatalf("scan old enrich: %v", err)
		}
		oldEnrich[k] = n
	}
	rows.Close()

	gotEnrich, err := s.statusColumnCounts(ctx, "enrich_status")
	if err != nil {
		t.Fatalf("statusColumnCounts: %v", err)
	}
	if len(gotEnrich) != len(oldEnrich) {
		t.Fatalf("enrich counts %v != old %v", gotEnrich, oldEnrich)
	}
	for k, v := range oldEnrich {
		if gotEnrich[k] != v {
			t.Errorf("enrich[%s] = %d, want %d (all=%v)", k, gotEnrich[k], v, gotEnrich)
		}
	}
	// 期望：done=2（101,106）、pending=1（102）、unknown=1（103）；104/105 不可见。
	if gotEnrich["done"] != 2 || gotEnrich["pending"] != 1 || gotEnrich["unknown"] != 1 {
		t.Fatalf("enrich counts = %v, want done=2 pending=1 unknown=1", gotEnrich)
	}

	// probe 分布（movie/episode 且可见）：done=2（101,102）、unknown=1（103）。
	gotProbe, err := s.probeStatusCounts(ctx, []string{"movie", "episode"})
	if err != nil {
		t.Fatalf("probeStatusCounts: %v", err)
	}
	if gotProbe["done"] != 2 || gotProbe["unknown"] != 1 || gotProbe["failed"] != 0 {
		t.Fatalf("probe counts = %v, want done=2 unknown=1 failed=0", gotProbe)
	}
	// probeHealthCounts 与分布同口径（FILTER 旧口径同值）。
	if done, degraded, noDur, failed := s.probeHealthCounts(ctx); done != 2 || degraded != 0 || noDur != 0 || failed != 0 {
		t.Fatalf("probeHealthCounts = (%d,%d,%d,%d), want (2,0,0,0)", done, degraded, noDur, failed)
	}

	// 缓存命中：TTL 内改库仍返回缓存值。
	if _, err := pool.Exec(ctx, `UPDATE emby_items SET enrich_status='failed' WHERE id=102`); err != nil {
		t.Fatalf("update: %v", err)
	}
	cached, err := s.statusColumnCounts(ctx, "enrich_status")
	if err != nil {
		t.Fatalf("cached read: %v", err)
	}
	if cached["pending"] != 1 || cached["failed"] != 0 {
		t.Fatalf("TTL 内应返回缓存快照（pending=1 failed=0）: %v", cached)
	}
	// 清缓存后读到最新值：102 已改为 failed → pending=0、failed=1、done=2。
	s.resetStatusCountsCache()
	fresh, err := s.statusColumnCounts(ctx, "enrich_status")
	if err != nil {
		t.Fatalf("fresh read: %v", err)
	}
	if fresh["pending"] != 0 || fresh["failed"] != 1 || fresh["done"] != 2 {
		t.Fatalf("清缓存后应为 done=2 failed=1 pending=0: %v", fresh)
	}
	// 关闭缓存（TTL=0）：立即反映库内变化。
	t.Setenv("ADMIN_STATUS_COUNTS_TTL_SEC", "0")
	s.resetStatusCountsCache()
	if _, err := pool.Exec(ctx, `UPDATE emby_items SET enrich_status='pending' WHERE id=102`); err != nil {
		t.Fatalf("update2: %v", err)
	}
	uncached, err := s.statusColumnCounts(ctx, "enrich_status")
	if err != nil {
		t.Fatalf("uncached read: %v", err)
	}
	if uncached["pending"] != 1 || uncached["failed"] != 0 {
		t.Fatalf("TTL=0 应实时读库: %v", uncached)
	}
}

func TestEnrichCountsIndexDDLMatchesMigrationArchive(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/migrations/20261230_item_enrich_counts_index.sql")
	if err != nil {
		t.Fatalf("read migration archive: %v", err)
	}
	archive := normalizeStatusCountsSQL(string(raw))
	ddl := normalizeStatusCountsSQL(enrichCountsIndexDDL)
	if !strings.Contains(archive, ddl+";") {
		t.Fatalf("迁移存档与代码侧 DDL 不一致\narchive: %s\nddl:     %s", archive, ddl)
	}
	for _, want := range []string{
		"idx_item_enrich_counts",
		"CREATE INDEX CONCURRENTLY IF NOT EXISTS",
		"ON emby_items (enrich_status)",
		"WHERE " + normalizeStatusCountsSQL(visibleItems),
	} {
		if !strings.Contains(ddl, want) {
			t.Fatalf("enrichCountsIndexDDL 缺少 %q: %s", want, ddl)
		}
	}
}

func TestEnsureEnrichCountsIndexIdempotent(t *testing.T) {
	pool := userEmbyPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `ALTER TABLE emby_items ADD COLUMN enrich_status varchar`); err != nil {
		t.Fatalf("alter enrich_status: %v", err)
	}
	s := &Server{pool: pool, log: slog.Default()}
	if err := s.ensureEnrichCountsIndex(ctx); err != nil {
		t.Fatalf("ensureEnrichCountsIndex first: %v", err)
	}
	var oid1, oid2 uint32
	var valid bool
	if err := pool.QueryRow(ctx, `
		SELECT c.oid, i.indisvalid FROM pg_class c JOIN pg_index i ON i.indexrelid = c.oid
		WHERE c.relname = 'idx_item_enrich_counts'`).Scan(&oid1, &valid); err != nil {
		t.Fatalf("查索引: %v", err)
	}
	if !valid {
		t.Fatal("idx_item_enrich_counts indisvalid = false")
	}
	if err := s.ensureEnrichCountsIndex(ctx); err != nil {
		t.Fatalf("ensureEnrichCountsIndex second: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT oid FROM pg_class WHERE relname = 'idx_item_enrich_counts'`).Scan(&oid2); err != nil {
		t.Fatalf("查索引 oid: %v", err)
	}
	if oid2 != oid1 {
		t.Fatalf("索引已存在时不应重建：oid %d -> %d", oid1, oid2)
	}
}
