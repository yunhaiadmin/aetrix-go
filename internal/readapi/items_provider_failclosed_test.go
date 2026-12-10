package readapi

// L-086 回归钉：AnyProviderIdEquals 遇本站无列的提供方（Trakt
// 等）不得静默丢弃过滤、退化为全库扫描；本站今日无任何 trakt
// 数据可查，空列表即真实答案。
// TVDB 真查到（2026-12-11）后 Tvdb 已映射到 tvdb_id 列，不再
// 属于本测试的“未映射”情形（Tvdb 查不到号走索引空结果，见
// items_provider_tvdb_test.go 的 TestItemsTvdbUnknownReturnsEmptyWithoutFullScan）。
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip）。

import (
	"context"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// l086QueryCounter 数触发过 emby_items 的查询——修后 Tvdb/Trakt
// 请求应在解析层直接返回空结果，零 SQL。
type l086QueryCounter struct{ items int64 }

func (c *l086QueryCounter) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "emby_items") {
		atomic.AddInt64(&c.items, 1)
	}
	return ctx
}

func (c *l086QueryCounter) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
}

func l086TracedServer(t *testing.T, counter *l086QueryCounter) *Server {
	t.Helper()
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	cfg.ConnConfig.Tracer = counter
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("traced pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return projServer(t, pool, "", "0")
}

func l086Query(t *testing.T, s *Server, raw string) (int, int64) {
	t.Helper()
	req := httptest.NewRequest("GET", "/Items?"+raw, nil)
	res, herr := s.queryItems(context.Background(), req, &User{ID: 1, IsStaff: true})
	if herr != nil {
		t.Fatalf("queryItems(%q): %v", raw, herr)
	}
	items, _ := res["Items"].([]any)
	total, _ := res["TotalRecordCount"].(int64)
	return len(items), total
}

func TestItemsUnmappedProviderReturnsEmpty(t *testing.T) {
	setup := projTestPool(t)
	projFixture(t, setup)
	counter := &l086QueryCounter{}
	s := l086TracedServer(t, counter)

	// 未映射提供方：旧代码红——过滤被静默丢弃，返回全库 live 集
	// （total>0）且触库全表扫描；修后空结果且零 emby_items 查询。
	// Tvdb 已映射（2026-12-11），不在此列。
	for _, raw := range []string{
		"AnyProviderIdEquals=Trakt.999&IncludeItemTypes=Episode&Recursive=true&Limit=50",
		"AnyProviderIdEquals=Trakt.1",
	} {
		atomic.StoreInt64(&counter.items, 0)
		n, total := l086Query(t, s, raw)
		if n != 0 || total != 0 {
			t.Errorf("unmapped provider %q: got %d items total=%d, want 0/0", raw, n, total)
		}
		if got := atomic.LoadInt64(&counter.items); got != 0 {
			t.Errorf("unmapped provider %q: %d emby_items queries, want 0 (fail-closed before SQL)", raw, got)
		}
	}

	// 对照：已映射的 tmdb 仍按过滤返回。
	n, total := l086Query(t, s, "AnyProviderIdEquals=Tmdb.e1&IncludeItemTypes=Episode&Recursive=true&Limit=50")
	if n == 0 || total == 0 {
		t.Errorf("mapped Tmdb.e1: got %d items total=%d, want >=1", n, total)
	}

	// 混合：已映射部分仍过滤（未映射项今日无数据可配，与 OR 语义一致）。
	// 本断言新旧代码均应过——防修法过度拦截，不参与红绿判定。
	n, total = l086Query(t, s, "AnyProviderIdEquals=Tmdb.e1,Tvdb.999&IncludeItemTypes=Episode&Recursive=true&Limit=50")
	if n == 0 || total == 0 {
		t.Errorf("mixed Tmdb.e1,Tvdb.999: got %d items total=%d, want >=1", n, total)
	}
}
