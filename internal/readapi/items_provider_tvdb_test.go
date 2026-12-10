package readapi

// TVDB 真查到回归钉：AnyProviderIdEquals=Tvdb.<id> 走 tvdb_id 列
// （单集经 series 子查询匹配所属剧）；不存在的号返回空结果、
// 不退化全库扫描；HasAnyProviderId 并入 tvdb（纯 tvdb 剧不漏）。
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip）。

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// tvdbSQLTracer 记触发过 emby_items 的 SQL 文本（断言过滤条件
// 真的进了 SQL，而不是被静默丢弃）。
type tvdbSQLTracer struct {
	mu   sync.Mutex
	sqls []string
}

func (tr *tvdbSQLTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "emby_items") {
		tr.mu.Lock()
		tr.sqls = append(tr.sqls, data.SQL)
		tr.mu.Unlock()
	}
	return ctx
}

func (tr *tvdbSQLTracer) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
}

func (tr *tvdbSQLTracer) reset() {
	tr.mu.Lock()
	tr.sqls = nil
	tr.mu.Unlock()
}

func (tr *tvdbSQLTracer) hasTVDBCond() bool {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	for _, s := range tr.sqls {
		if strings.Contains(s, "tvdb_id") {
			return true
		}
	}
	return false
}

func (tr *tvdbSQLTracer) count() int {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return len(tr.sqls)
}

func tvdbTestServer(t *testing.T, tr *tvdbSQLTracer) *Server {
	t.Helper()
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	cfg.ConnConfig.Tracer = tr
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("traced pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return projServer(t, pool, "", "0")
}

// tvdbFixture 在 projFixture 之上补 tvdb 数据：fixture 表无
// tvdb_id 列（生产侧由 ensureTvdbIDColumn 建回），测试内补列＋
// 索引；三体（1001）挂 tvdb 12345；另加纯 tvdb 剧 1005（无
// tmdb_id）及其一集 2013。
func tvdbFixture(t *testing.T) (*Server, *tvdbSQLTracer) {
	t.Helper()
	pool := projTestPool(t)
	projFixture(t, pool)
	ctx := context.Background()
	for _, stmt := range []string{
		`ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS tvdb_id text`,
		`CREATE INDEX IF NOT EXISTS ix_emby_items_tvdb_id ON emby_items (tvdb_id)`,
		`UPDATE emby_items SET tvdb_id = '12345' WHERE id = 1001`,
		`INSERT INTO emby_items (id, guid, library_id, item_type, name, sort_name, series_id, tvdb_id, is_hidden, has_identity) VALUES (1005, 'g1005', 2, 'series', '纯TVDB剧', 'chun', NULL, '777', false, true)`,
		`INSERT INTO emby_items (id, guid, library_id, item_type, name, sort_name, series_id, parent_id, season_number, episode_number, is_hidden, has_identity) VALUES (5006, 'g5006', 2, 'season', '第 1 季', NULL, 1005, NULL, 1, NULL, false, true)`,
		`INSERT INTO emby_items (id, guid, library_id, item_type, name, sort_name, series_id, parent_id, season_number, episode_number, is_hidden, has_identity) VALUES (2013, 'g2013', 2, 'episode', '第1集', 'd01', 1005, 5006, 1, 1, false, true)`,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("tvdb setup %q: %v", stmt, err)
		}
	}
	tr := &tvdbSQLTracer{}
	s := tvdbTestServer(t, tr)
	return s, tr
}

func tvdbQueryGuids(t *testing.T, s *Server, raw string) ([]string, int64) {
	t.Helper()
	req := httptest.NewRequest("GET", "/Items?"+raw, nil)
	res, herr := s.queryItems(context.Background(), req, &User{ID: 1, IsStaff: true})
	if herr != nil {
		t.Fatalf("queryItems(%q): %v", raw, herr)
	}
	items, _ := res["Items"].([]any)
	guids := make([]string, 0, len(items))
	for _, it := range items {
		dto, _ := it.(M)
		g, _ := dto["Id"].(string)
		guids = append(guids, g)
	}
	total, _ := res["TotalRecordCount"].(int64)
	return guids, total
}

func sortedCopy(in []string) []string {
	out := append([]string{}, in...)
	sort.Strings(out)
	return out
}

func TestItemsTvdbProviderReturnsSeriesEpisodes(t *testing.T) {
	s, _ := tvdbFixture(t)
	// TVDB 查剧集：返回三体（1001）的集；修前红——tvdb 未映射，
	// L-086 fail-closed 直接返回空结果。
	got, total := tvdbQueryGuids(t, s, "AnyProviderIdEquals=Tvdb.12345&IncludeItemTypes=Episode&Recursive=true&Limit=50")
	if total == 0 || len(got) == 0 {
		t.Fatalf("Tvdb.12345: got 0 items, want 三体剧集")
	}
	// 与 Tmdb 同款结果集逐项对得上（同一剧、同一去重胜者）。
	want, wantTotal := tvdbQueryGuids(t, s, "AnyProviderIdEquals=Tmdb.s1tmdb&IncludeItemTypes=Episode&Recursive=true&Limit=50")
	if total != wantTotal || fmt.Sprint(sortedCopy(got)) != fmt.Sprint(sortedCopy(want)) {
		t.Errorf("Tvdb.12345 = %v total=%d, want Tmdb.s1tmdb 同款 %v total=%d", sortedCopy(got), total, sortedCopy(want), wantTotal)
	}
	// 别家剧的集一条不混入。
	for _, g := range got {
		if g == "g2009" || g == "g2010" || g == "g3001" || g == "g2013" {
			t.Errorf("Tvdb.12345 混入别家剧集 %s", g)
		}
	}
}

func TestItemsTvdbUnknownReturnsEmptyWithoutFullScan(t *testing.T) {
	s, tr := tvdbFixture(t)
	tr.reset()
	got, total := tvdbQueryGuids(t, s, "AnyProviderIdEquals=Tvdb.999999&IncludeItemTypes=Episode&Recursive=true&Limit=50")
	if len(got) != 0 || total != 0 {
		t.Fatalf("Tvdb.999999: got %d items total=%d, want 0/0", len(got), total)
	}
	// 过滤条件真的进了 SQL（不是被静默丢弃后碰巧为空）。
	if !tr.hasTVDBCond() {
		t.Errorf("Tvdb.999999: SQL 里没有 tvdb_id 条件（过滤被丢弃）")
	}
	// 映射后走索引等值查询，不再是 L-086 式的 fail-closed 零 SQL，
	// 但也不许全库扫描：计数＋取页两次查询即够。
	if n := tr.count(); n > 4 {
		t.Errorf("Tvdb.999999: %d 次 emby_items 查询，want ≤4（索引等值）", n)
	}
}

func TestItemsTvdbIndexUsable(t *testing.T) {
	pool := projTestPool(t)
	projFixture(t, pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS tvdb_id text`); err != nil {
		t.Fatalf("add column: %v", err)
	}
	if _, err := pool.Exec(ctx, `CREATE INDEX IF NOT EXISTS ix_emby_items_tvdb_id ON emby_items (tvdb_id)`); err != nil {
		t.Fatalf("create index: %v", err)
	}
	// 小表上 planner 未必选索引：关掉 seqscan 后必须走索引，
	// 证明等值条件可用索引（不是 LIKE 全表扫描形态）。
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatalf("set: %v", err)
	}
	var plan string
	if err := tx.QueryRow(ctx, `EXPLAIN (COSTS OFF) SELECT id FROM emby_items WHERE tvdb_id = '999999'`).Scan(&plan); err != nil {
		t.Fatalf("explain: %v", err)
	}
	if !strings.Contains(plan, "Index Scan") {
		t.Errorf("tvdb_id 等值查询计划 = %q, want Index Scan", plan)
	}
}

func TestItemsHasAnyProviderIdIncludesPureTvdbSeries(t *testing.T) {
	s, _ := tvdbFixture(t)
	// 纯 tvdb 剧（1005，无 tmdb/imdb）：修前红——HasAnyProviderId
	// 只认 tmdb/imdb 列，1005 被漏掉。
	got, _ := tvdbQueryGuids(t, s, "HasAnyProviderId=true&IncludeItemTypes=Series&Recursive=true&Limit=50")
	set := map[string]bool{}
	for _, g := range got {
		set[g] = true
	}
	if !set["g1005"] {
		t.Errorf("HasAnyProviderId=true 缺纯 tvdb 剧 g1005，got %v", sortedCopy(got))
	}
	if set["g1002"] {
		t.Errorf("HasAnyProviderId=true 不应含无身份剧 g1002，got %v", sortedCopy(got))
	}
}

func TestItemsTvdbMixedWithTmdb(t *testing.T) {
	s, _ := tvdbFixture(t)
	// 混合：Tmdb.s1tmdb（三体）＋ Tvdb.777（纯TVDB剧），两剧的集都回。
	got, total := tvdbQueryGuids(t, s, "AnyProviderIdEquals=Tmdb.s1tmdb,Tvdb.777&IncludeItemTypes=Episode&Recursive=true&Limit=50")
	if total == 0 || len(got) == 0 {
		t.Fatalf("mixed: got 0 items, want 三体＋纯TVDB剧的集")
	}
	set := map[string]bool{}
	for _, g := range got {
		set[g] = true
	}
	if !set["g2013"] {
		t.Errorf("mixed 缺纯TVDB剧的集 g2013，got %v", sortedCopy(got))
	}
	if !set["g2001"] && !set["g2004"] && !set["g2005"] && !set["g2012"] {
		t.Errorf("mixed 缺三体的集，got %v", sortedCopy(got))
	}
}
