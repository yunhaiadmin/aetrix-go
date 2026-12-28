package itemproj

// index_test.go — 剧集候选部分索引（B2）的两层验证：
//  1. 纯函数（无库、CI 可跑）：部分索引 DDL 与迁移存档逐字一致
//     （空白归一后包含），谓词与候选 SELECT 共用同一常量。
//  2. 真库（MB_TEST_DATABASE_URL 门控）：ensure 幂等建出
//     idx_item_episode_proj_cand（已存在时不重建），候选 SELECT 的
//     EXPLAIN 计划命中该部分索引。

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

func TestEpisodeCandidateIndexDDLMatchesMigrationArchive(t *testing.T) {
	raw, err := os.ReadFile("../../../deploy/migrations/20261229_item_episode_proj_cand_index.sql")
	if err != nil {
		t.Fatalf("read migration archive: %v", err)
	}
	archive := normalizeSQL(string(raw))
	ddl := normalizeSQL(episodeCandidateIndexDDL)
	if !strings.Contains(archive, ddl+";") {
		t.Fatalf("迁移存档与代码侧 DDL 不一致\narchive: %s\nddl:     %s", archive, ddl)
	}
	for _, want := range []string{
		"idx_item_episode_proj_cand",
		"CREATE INDEX CONCURRENTLY IF NOT EXISTS",
		"ON emby_items (library_id, id)",
		"WHERE " + normalizeSQL(episodeCandidatePredicate),
	} {
		if !strings.Contains(ddl, want) {
			t.Fatalf("episodeCandidateIndexDDL 缺少 %q: %s", want, ddl)
		}
	}
	// 候选 SELECT 必须复用同一谓词常量（分开写会漂移、退不回索引）。
	src, err := os.ReadFile("pgstore.go")
	if err != nil {
		t.Fatalf("read pgstore.go: %v", err)
	}
	text := string(src)
	if n := strings.Count(text, "episodeCandidatePredicate"); n < 3 {
		t.Fatalf("episodeCandidatePredicate 引用次数 = %d，want >= 3（常量 + 索引 DDL + 候选 SELECT）", n)
	}
	if strings.Contains(text, "WHERE library_id = $1 AND item_type = 'episode'") {
		t.Fatal("候选 SELECT 仍内联旧过滤字面量，应改用 episodeCandidatePredicate 常量")
	}
}

func TestEnsureIndexesEpisodeCandidateIndex(t *testing.T) {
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
			series_id bigint,
			season_number bigint,
			episode_number bigint,
			sort_name text,
			poster_path text,
			primary_image_url text,
			tmdb_id text,
			overview text,
			has_identity boolean,
			merged_into_id bigint,
			is_hidden boolean NOT NULL DEFAULT false,
			deleted_at timestamptz,
			is_announced boolean NOT NULL DEFAULT false);
		-- 15 个库 × 2000 条 episode：约 60% 正常候选，其余分别为
		-- 已合并/隐藏/软删/未播出占位（部分索引应只收正常候选）。
		INSERT INTO emby_items (id, library_id, item_type, series_id,
			season_number, episode_number, sort_name, overview,
			has_identity, merged_into_id, is_hidden, deleted_at, is_announced)
		SELECT g,
		       1 + (g % 15),
		       'episode',
		       1000 + (g % 15) * 10 + (g % 5),
		       1 + (g % 3),
		       g % 500,
		       'ep-' || g,
		       'ov-' || g,
		       true,
		       CASE WHEN g % 10 = 1 THEN 9999999 ELSE NULL END,
		       (g % 10 = 2),
		       CASE WHEN g % 10 = 3 THEN now() ELSE NULL END,
		       (g % 10 = 4)
		FROM generate_series(1, 30000) g;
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
		 WHERE c.relname = 'idx_item_episode_proj_cand'`).Scan(&oidBefore, &valid); err != nil {
		t.Fatalf("查索引: %v", err)
	}
	if !valid {
		t.Fatal("idx_item_episode_proj_cand indisvalid = false")
	}
	if err := EnsureIndexes(ctx, pool); err != nil {
		t.Fatalf("second EnsureIndexes: %v", err)
	}
	var oidAfter uint32
	if err := pool.QueryRow(ctx, `SELECT oid FROM pg_class WHERE relname = 'idx_item_episode_proj_cand'`).Scan(&oidAfter); err != nil {
		t.Fatalf("查索引 oid: %v", err)
	}
	if oidAfter != oidBefore {
		t.Fatalf("索引已存在时不应重建：oid %d -> %d", oidBefore, oidAfter)
	}

	// 候选 SELECT（与 rebuildEpisodes 同一 SQL 与谓词常量）必须命中
	// 该部分索引。
	rows, err := pool.Query(ctx, `EXPLAIN (FORMAT TEXT)
		SELECT id, series_id, season_number, episode_number, sort_name,
		       poster_path, primary_image_url, tmdb_id,
		       (overview IS NOT NULL AND overview ~ '\S') AS has_overview,
		       COALESCE(has_identity, FALSE)
		FROM emby_items
		WHERE library_id = $1 AND `+episodeCandidatePredicate+`
		ORDER BY id ASC`, int64(7))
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
	if !strings.Contains(joined, "idx_item_episode_proj_cand") {
		t.Fatalf("候选 EXPLAIN 未命中 idx_item_episode_proj_cand:\n%s", joined)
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
		`DROP TABLE IF EXISTS emby_episode_sort_projection;`,
		`DROP TABLE IF EXISTS emby_episode_projection_state;`,
		`DROP TABLE IF EXISTS emby_movie_series_sort_projection;`,
		`DROP TABLE IF EXISTS emby_movie_series_projection_state;`,
		`DROP TABLE IF EXISTS emby_items;`,
		`DROP TABLE IF EXISTS emby_libraries;`,
		`CREATE TABLE emby_libraries (id bigint PRIMARY KEY, is_enabled boolean, is_virtual boolean, merge_same boolean);`,
		`CREATE TABLE emby_items (id bigint PRIMARY KEY, library_id bigint, item_type text,
			name text, production_year bigint, merged_into_id bigint,
			is_hidden boolean NOT NULL DEFAULT false, deleted_at timestamptz,
			is_announced boolean NOT NULL DEFAULT false);`,
		episodeTablesDDL,
		movieSeriesTablesDDL,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("setup %q: %v", stmt, err)
		}
	}
	t.Cleanup(func() {
		for _, tbl := range []string{
			"emby_episode_sort_projection", "emby_episode_projection_state",
			"emby_movie_series_sort_projection", "emby_movie_series_projection_state",
			"emby_items", "emby_libraries",
		} {
			_, _ = pool.Exec(context.Background(), "DROP TABLE IF EXISTS "+tbl+" CASCADE")
		}
	})

	store := NewPgStore(pool)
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
	if _, err := pool.Exec(ctx, `INSERT INTO emby_items (id, library_id, item_type, name)
		VALUES (1, 2, 'movie', 'x')`); err != nil {
		t.Fatalf("insert item: %v", err)
	}
	fp3 := waitFingerprintChange(t, store, fp2)
	if fp3 == fp2 {
		t.Fatalf("emby_items 写入后指纹未变: %q", fp3)
	}
	// 写入 emby_libraries 后指纹再变化。
	if _, err := pool.Exec(ctx, `INSERT INTO emby_libraries (id, is_enabled, is_virtual, merge_same)
		VALUES (2, true, false, true)`); err != nil {
		t.Fatalf("insert library: %v", err)
	}
	waitFingerprintChange(t, store, fp3)

	// TouchFreshness：两套状态行的 computed_at 被推到当前时刻。
	old := "2020-01-01 00:00:00"
	if _, err := pool.Exec(ctx, `INSERT INTO emby_episode_projection_state
		(library_id, computed_at, row_count, shelf_gate) VALUES (2, $1, 1, true)`, old); err != nil {
		t.Fatalf("insert episode state: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO emby_movie_series_projection_state
		(library_id, computed_at, row_count, winner_count, shelf_gate, merge_same)
		VALUES (2, $1, 1, 1, true, true)`, old); err != nil {
		t.Fatalf("insert ms state: %v", err)
	}
	if err := store.TouchFreshness(ctx); err != nil {
		t.Fatalf("TouchFreshness: %v", err)
	}
	for _, tbl := range []string{"emby_episode_projection_state", "emby_movie_series_projection_state"} {
		var touched time.Time
		if err := pool.QueryRow(ctx, `SELECT computed_at FROM `+tbl+
			` WHERE library_id = 2`).Scan(&touched); err != nil {
			t.Fatalf("query %s: %v", tbl, err)
		}
		if touched.Before(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)) {
			t.Fatalf("%s.computed_at 未被 touch 推进: %v", tbl, touched)
		}
	}

	// 源表不可见时探针必须报错（调用方回落整轮重建），不得静默返回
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
