package listprojection

// index_test.go — 列表投影 MIN(date_added) 部分索引（B2）的两层验证：
//  1. 纯函数（无库、CI 可跑）：部分索引 DDL 与迁移存档逐字一致
//     （空白归一后包含），谓词与重建查询共用同一常量。
//  2. 真库（MB_TEST_DATABASE_URL 门控）：ensure 幂等建出
//     idx_item_lib_type_added（已存在时不重建），MIN 查询的 EXPLAIN
//     计划命中该部分索引。

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func normalizeSQL(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func TestLibraryEarliestIndexDDLMatchesMigrationArchive(t *testing.T) {
	raw, err := os.ReadFile("../../../deploy/migrations/20261229_item_lib_type_added_index.sql")
	if err != nil {
		t.Fatalf("read migration archive: %v", err)
	}
	archive := normalizeSQL(string(raw))
	ddl := normalizeSQL(libraryEarliestIndexDDL)
	if !strings.Contains(archive, ddl+";") {
		t.Fatalf("迁移存档与代码侧 DDL 不一致\narchive: %s\nddl:     %s", archive, ddl)
	}
	for _, want := range []string{
		"idx_item_lib_type_added",
		"CREATE INDEX CONCURRENTLY IF NOT EXISTS",
		"ON emby_items (library_id, item_type, date_added)",
		"WHERE " + normalizeSQL(libraryEarliestPredicate),
	} {
		if !strings.Contains(ddl, want) {
			t.Fatalf("libraryEarliestIndexDDL 缺少 %q: %s", want, ddl)
		}
	}
	// 重建查询必须复用同一谓词常量（分开写会漂移、退不回索引）；
	// 最早入库查询（libraryEarliestSQL）为走索引尖峰查找按 item_type
	// 拆成两条 ORDER BY date_added LIMIT 1，字面量须与部分索引 WHERE
	// 的 'movie'/'series' 逐字一致。
	src, err := os.ReadFile("pgstore.go")
	if err != nil {
		t.Fatalf("read pgstore.go: %v", err)
	}
	text := string(src)
	if n := strings.Count(text, "libraryEarliestPredicate"); n < 3 {
		t.Fatalf("libraryEarliestPredicate 引用次数 = %d，want >= 3（常量 + 索引 DDL + 实时计数查询）", n)
	}
	if strings.Contains(text, "WHERE library_id = $1 AND item_type IN ('movie','series')") {
		t.Fatal("重建查询仍内联旧谓词字面量，应改用 libraryEarliestPredicate 常量")
	}
	for _, want := range []string{
		"item_type = 'movie' AND deleted_at IS NULL",
		"item_type = 'series' AND deleted_at IS NULL",
		"ORDER BY date_added ASC LIMIT 1",
	} {
		if !strings.Contains(normalizeSQL(libraryEarliestSQL), want) {
			t.Fatalf("libraryEarliestSQL 缺少 %q: %s", want, normalizeSQL(libraryEarliestSQL))
		}
	}
	if strings.Contains(normalizeSQL(libraryEarliestSQL), "item_type IN (") {
		t.Fatal("libraryEarliestSQL 不应再用 IN 聚合，按 item_type 分支各取 LIMIT 1 才能命中部分索引")
	}
}

func TestEnsureIndexesLibraryEarliestIndex(t *testing.T) {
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
			library_id bigint,
			item_type text,
			date_added timestamptz,
			merged_into_id bigint,
			deleted_at timestamptz);
		-- 15 个库：每库 2000 episode + 200 movie + 50 series（约 6% 为
		-- 已软删或已合并行）；date_added 逐条错开。
		INSERT INTO emby_items (id, library_id, item_type, date_added)
		SELECT g,
		       1 + (g % 15),
		       CASE WHEN g % 10 <= 6 THEN 'episode' WHEN g % 10 <= 8 THEN 'movie' ELSE 'series' END,
		       timestamptz '2026-01-01 00:00:00+00' + (g || ' minutes')::interval
		FROM generate_series(1, 30000) g;
		UPDATE emby_items SET deleted_at = now() WHERE id % 50 = 0 AND item_type <> 'episode';
		ANALYZE emby_items;`)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DROP TABLE IF EXISTS emby_items CASCADE`)
	})

	// 幂等：连建两遍不报错，第二遍预检到已存在直接跳过（oid 不变）。
	if err := EnsureIndexes(ctx, pool); err != nil {
		t.Fatalf("first EnsureIndexes: %v", err)
	}
	var oidBefore uint32
	var valid bool
	if err := pool.QueryRow(ctx, `
		SELECT c.oid, i.indisvalid
		  FROM pg_class c JOIN pg_index i ON i.indexrelid = c.oid
		 WHERE c.relname = 'idx_item_lib_type_added'`).Scan(&oidBefore, &valid); err != nil {
		t.Fatalf("查索引: %v", err)
	}
	if !valid {
		t.Fatal("idx_item_lib_type_added indisvalid = false")
	}
	if err := EnsureIndexes(ctx, pool); err != nil {
		t.Fatalf("second EnsureIndexes: %v", err)
	}
	var oidAfter uint32
	if err := pool.QueryRow(ctx, `SELECT oid FROM pg_class WHERE relname = 'idx_item_lib_type_added'`).Scan(&oidAfter); err != nil {
		t.Fatalf("查索引 oid: %v", err)
	}
	if oidAfter != oidBefore {
		t.Fatalf("索引已存在时不应重建：oid %d -> %d", oidBefore, oidAfter)
	}

	// 最早入库查询（与 Rebuild 同一 SQL）的两条分支都必须命中部分
	// 索引，且不得回落到 idx_item_added 深扫。
	rows, err := pool.Query(ctx, `EXPLAIN (FORMAT TEXT) `+libraryEarliestSQL, int64(7))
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
	if !strings.Contains(joined, "idx_item_lib_type_added") {
		t.Fatalf("最早入库查询 EXPLAIN 未命中 idx_item_lib_type_added:\n%s", joined)
	}
	if strings.Contains(joined, "idx_item_added") {
		t.Fatalf("最早入库查询 EXPLAIN 仍走 idx_item_added 深扫:\n%s", joined)
	}
	if n := strings.Count(joined, "idx_item_lib_type_added"); n < 2 {
		t.Fatalf("最早入库查询两条 item_type 分支应各自命中部分索引（got %d 次）:\n%s", n, joined)
	}

	// 结果等价：与旧 MIN(date_added) 写法逐库对拍（含无 movie/series
	// 的库与软删库）。夹具里 15 个库均有 movie/series，另造 16 号空库。
	for _, libID := range []int64{1, 7, 15, 16} {
		var oldMin, newMin *time.Time
		if err := pool.QueryRow(ctx, `
			SELECT MIN(date_added) FROM emby_items
			WHERE library_id = $1 AND `+libraryEarliestPredicate, libID).Scan(&oldMin); err != nil {
			t.Fatalf("old MIN lib %d: %v", libID, err)
		}
		if err := pool.QueryRow(ctx, libraryEarliestSQL, libID).Scan(&newMin); err != nil {
			t.Fatalf("new earliest lib %d: %v", libID, err)
		}
		if (oldMin == nil) != (newMin == nil) || (oldMin != nil && !oldMin.Equal(*newMin)) {
			t.Fatalf("lib %d 最早入库不等价: old=%v new=%v", libID, oldMin, newMin)
		}
	}
}

func TestPgStoreFingerprintAndTouchFreshness(t *testing.T) {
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

	for _, stmt := range []string{
		`DROP TABLE IF EXISTS emby_library_list_projection;`,
		`DROP TABLE IF EXISTS emby_library_list_projection_staging;`,
		`DROP TABLE IF EXISTS emby_items;`,
		`DROP TABLE IF EXISTS emby_libraries;`,
		`CREATE TABLE emby_libraries (id bigint PRIMARY KEY, is_enabled boolean, is_virtual boolean);`,
		`CREATE TABLE emby_items (id bigint PRIMARY KEY, library_id bigint, item_type text,
			date_added timestamptz, merged_into_id bigint, deleted_at timestamptz);`,
		`CREATE TABLE emby_library_list_projection (
			library_id bigint PRIMARY KEY, child_count bigint NOT NULL DEFAULT 0,
			earliest_added timestamptz, cover_tag text NOT NULL DEFAULT '1',
			computed_at timestamp NOT NULL);`,
		`CREATE TABLE emby_library_list_projection_staging (LIKE emby_library_list_projection);`,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("setup %q: %v", stmt, err)
		}
	}
	t.Cleanup(func() {
		for _, tbl := range []string{
			"emby_library_list_projection", "emby_library_list_projection_staging",
			"emby_items", "emby_libraries",
		} {
			_, _ = pool.Exec(context.Background(), "DROP TABLE IF EXISTS "+tbl+" CASCADE")
		}
	})

	store := NewPgStore(pool, t.TempDir())
	fp1, err := store.ChangeFingerprint(ctx)
	if err != nil {
		t.Fatalf("ChangeFingerprint: %v", err)
	}
	fp2, err := store.ChangeFingerprint(ctx)
	if err != nil {
		t.Fatalf("ChangeFingerprint again: %v", err)
	}
	if fp1 != fp2 {
		t.Fatalf("无写入时指纹不应变化: %q -> %q", fp1, fp2)
	}

	// 写入 emby_items 后指纹变化（统计有极小刷新延迟，轮询至多 3s）。
	if _, err := pool.Exec(ctx, `INSERT INTO emby_items (id, library_id, item_type, date_added)
		VALUES (1, 2, 'movie', now())`); err != nil {
		t.Fatalf("insert item: %v", err)
	}
	fp3 := waitFingerprintChange(t, store, fp2)
	if fp3 == fp2 {
		t.Fatalf("emby_items 写入后指纹未变: %q", fp3)
	}
	// 写入 emby_libraries 后指纹再变化。
	if _, err := pool.Exec(ctx, `INSERT INTO emby_libraries (id, is_enabled, is_virtual)
		VALUES (2, true, false)`); err != nil {
		t.Fatalf("insert library: %v", err)
	}
	waitFingerprintChange(t, store, fp3)

	// TouchFreshness：live 投影行的 computed_at 被推到当前时刻。
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := pool.Exec(ctx, `INSERT INTO emby_library_list_projection
		(library_id, child_count, earliest_added, cover_tag, computed_at)
		VALUES (2, 5, $1, '1', $2)`, old, old); err != nil {
		t.Fatalf("insert projection: %v", err)
	}
	if err := store.TouchFreshness(ctx); err != nil {
		t.Fatalf("TouchFreshness: %v", err)
	}
	var touched time.Time
	if err := pool.QueryRow(ctx, `SELECT computed_at FROM emby_library_list_projection
		WHERE library_id = 2`).Scan(&touched); err != nil {
		t.Fatalf("query projection: %v", err)
	}
	if touched.Before(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("computed_at 未被 touch 推进: %v", touched)
	}
	// 其余列原样不动。
	var childCount int64
	var coverTag string
	if err := pool.QueryRow(ctx, `SELECT child_count, cover_tag FROM emby_library_list_projection
		WHERE library_id = 2`).Scan(&childCount, &coverTag); err != nil {
		t.Fatalf("query projection cols: %v", err)
	}
	if childCount != 5 || coverTag != "1" {
		t.Fatalf("touch 不应改写投影内容: child_count=%d cover_tag=%q", childCount, coverTag)
	}

	// 源表不可见时探针必须报错（调用方回落整库重建），不得静默返回
	// 可用指纹。
	if _, err := pool.Exec(ctx, `DROP TABLE emby_items`); err != nil {
		t.Fatalf("drop emby_items: %v", err)
	}
	if _, err := store.ChangeFingerprint(ctx); err == nil {
		t.Fatal("emby_items 不存在时 ChangeFingerprint 应返回错误")
	}
}

func waitFingerprintChange(t *testing.T, store *PgStore, prev string) string {
	t.Helper()
	deadline := 3 * time.Second
	start := time.Now()
	for {
		fp, err := store.ChangeFingerprint(context.Background())
		if err != nil {
			t.Fatalf("ChangeFingerprint: %v", err)
		}
		if fp != prev || time.Since(start) >= deadline {
			return fp
		}
		time.Sleep(50 * time.Millisecond)
	}
}
