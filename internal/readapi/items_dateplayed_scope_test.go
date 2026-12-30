package readapi

// P1-1：DatePlayed 快路径的库可见范围（allowed）门控回归钉。
//
// 背景：多键 DatePlayed,SortName 投影页/总数（datePlayedSortNameProjPage）
// 与单键 EnableTotalRecordCount=true 的投影总数（datePlayedHeadTotal）都只按
// 全库投影表/投影状态表取数、不含库范围过滤。限范围用户（allowed != nil）
// 走这两条路径时：多键页会漏出范围外库的条目（潜在越权）、总数会误报全库数。
// 修复为两条路径都要求 allowed == nil（限范围用户回落 live 原分支，原分支
// where 已带 scopeFilterSQL，页与 total 只算允许库）；单键
// EnableTotalRecordCount=false 单键仍可接管（页走 headBaseWhere，范围安全）。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），fixture 复用
// projFixture/dpPlayedFixture/dpAllTypesExtraFixture。
//
// fixture（库 2 merge_same 开：剧集 5 主记录 2001/2004/2009/2011/2012 ＋
// 电影 2 主记录 4001/4003；库 3 merge_same 关：剧集 3 行 3001/3002/3003）：
// 全库主记录 10 条，限范围 {2} 的用户 1 只应看到库 2 的 7 条。
// 用户 1 的 UMD（见 dpPlayedFixture/dpAllTypesExtraFixture）：
//   - 已播赢家（自身 last_played_at 非空）：2011(12-03 09:00)、
//     4001(12-03 08:00)、2009(12-02)、2004(12-01)；
//   - 非赢家播放行 2003/4002/4004 不提升其组（4003 组无赢家已播、4004 播过）。

import (
	"context"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/itemproj"
)

// dpAsQuery 跑一页全库、显式类型集的 DatePlayed 单键查询（可指定 staff）。
func dpAsQuery(t *testing.T, s *Server, userID int64, staff bool, types, order string, start, limit int, wantTotal bool) ([]string, int64, bool) {
	t.Helper()
	url := fmt.Sprintf("/Items?Recursive=true&IncludeItemTypes=%s&SortBy=DatePlayed&SortOrder=%s&Limit=%d&StartIndex=%d",
		types, order, limit, start)
	if !wantTotal {
		url += "&EnableTotalRecordCount=false"
	}
	req := httptest.NewRequest("GET", url, nil)
	res, herr := s.queryItems(context.Background(), req, &User{ID: userID, IsStaff: staff})
	if herr != nil {
		t.Fatalf("queryItems %s: %v", url, herr)
	}
	items, _ := res["Items"].([]any)
	guids := make([]string, 0, len(items))
	for _, it := range items {
		dto, _ := it.(M)
		g, _ := dto["Id"].(string)
		guids = append(guids, g)
	}
	total, _ := res["TotalRecordCount"].(int64)
	hasMore, _ := res["HasMore"].(bool)
	return guids, total, hasMore
}

// dpAsMultiQuery 跑一页 SortBy=DatePlayed,SortName 降序多键查询（可指定 staff）。
func dpAsMultiQuery(t *testing.T, s *Server, userID int64, staff bool, types string, start, limit int, wantTotal bool) ([]string, int64, bool) {
	t.Helper()
	url := fmt.Sprintf("/Items?Recursive=true&SortBy=DatePlayed,SortName&SortOrder=Descending&IncludeItemTypes=%s&Limit=%d&StartIndex=%d",
		types, limit, start)
	if !wantTotal {
		url += "&EnableTotalRecordCount=false"
	}
	req := httptest.NewRequest("GET", url, nil)
	res, herr := s.queryItems(context.Background(), req, &User{ID: userID, IsStaff: staff})
	if herr != nil {
		t.Fatalf("queryItems %s: %v", url, herr)
	}
	items, _ := res["Items"].([]any)
	guids := make([]string, 0, len(items))
	for _, it := range items {
		dto, _ := it.(M)
		g, _ := dto["Id"].(string)
		guids = append(guids, g)
	}
	total, _ := res["TotalRecordCount"].(int64)
	hasMore, _ := res["HasMore"].(bool)
	return guids, total, hasMore
}

// dpPagedSequence 以 limit 逐页取序列（wantTotal 与否由参数定）。
func dpPagedSequence(t *testing.T, s *Server, userID int64, staff bool, types string, multi bool, limit int, wantTotal bool) ([]string, int64) {
	t.Helper()
	var all []string
	var total int64
	for start := 0; ; start += limit {
		var page []string
		var tot int64
		if multi {
			page, tot, _ = dpAsMultiQuery(t, s, userID, staff, types, start, limit, wantTotal)
		} else {
			page, tot, _ = dpAsQuery(t, s, userID, staff, types, "Descending", start, limit, wantTotal)
		}
		if start == 0 {
			total = tot
		}
		all = append(all, page...)
		if len(page) < limit {
			break
		}
	}
	return all, total
}

// dpScopeFixture 给 proj fixture 灌限范围配置（默认范围只含库 2），返回
// 投影服务（白名单 2,3）与 live 服务（白名单空）。
func dpScopeFixture(t *testing.T) (*Server, *Server) {
	t.Helper()
	pool := projTestPool(t)
	projFixture(t, pool)
	dpPlayedFixture(t, pool)
	dpAllTypesExtraFixture(t, pool)
	ctx := context.Background()
	if _, err := itemproj.NewPgStore(pool).Rebuild(ctx, true); err != nil {
		t.Fatalf("rebuild gate-on: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO system_configs (key, value) VALUES
		 ('library_scope_default_enabled', '1'),
		 ('library_scope_default_libraries', '[2]')`); err != nil {
		t.Fatalf("scope config: %v", err)
	}
	// 新建 server（不复用旧 dedup 缓存）：范围配置在请求时现读。
	return projServer(t, pool, "2,3", ""), projServer(t, pool, "", "")
}

func TestDatePlayedSortNameMultiKeyScopedGate(t *testing.T) {
	proj, live := dpScopeFixture(t)
	wantScoped := []string{"g2011", "g4001", "g2009", "g2004", "g2012", "g4003", "g2001"}
	if len(wantScoped) != 7 {
		t.Fatalf("bad fixture expectation")
	}

	// live 参照（非 staff、范围 {2}，白名单空恒原分支）。
	liveSeq, liveTotal := dpPagedSequence(t, live, 1, false, "Movie,Episode", true, 4, true)
	if liveTotal != int64(len(wantScoped)) || !equalStrs(liveSeq, wantScoped) {
		t.Fatalf("live scoped: %v total %d want %v total %d", liveSeq, liveTotal, wantScoped, len(wantScoped))
	}

	// 投影服务：限范围用户绝不能接管多键投影页（页无范围过滤、总数全库）。
	resetPlayedHeadHitsForTests()
	gotSeq, gotTotal := dpPagedSequence(t, proj, 1, false, "Movie,Episode", true, 4, true)
	if hits, misses := playedHeadHitsForTests(), playedHeadMissesForTests(); hits != 0 || misses != 0 {
		t.Fatalf("scoped multi-key must not enter fast path: hits=%d misses=%d", hits, misses)
	}
	if gotTotal != int64(len(wantScoped)) {
		t.Fatalf("scoped multi-key total = %d, want %d（不得误报全库数）", gotTotal, len(wantScoped))
	}
	if !equalStrs(gotSeq, wantScoped) {
		t.Fatalf("scoped multi-key seq = %v, want %v（不得漏出范围外库）", gotSeq, wantScoped)
	}
	for _, g := range gotSeq {
		if g == "g3001" || g == "g3002" || g == "g3003" {
			t.Fatalf("scoped multi-key leaked out-of-scope item %s", g)
		}
	}

	// wantTotal=false 同样不接管：多键分支无 wantTotal 豁免，整支回落原分支。
	resetPlayedHeadHitsForTests()
	seqNoTotal, _ := dpPagedSequence(t, proj, 1, false, "Movie,Episode", true, 3, false)
	if hits := playedHeadHitsForTests(); hits != 0 {
		t.Fatalf("scoped multi-key (wantTotal=false) entered fast path: hits=%d", hits)
	}
	if !equalStrs(seqNoTotal, wantScoped) {
		t.Fatalf("scoped multi-key wantTotal=false seq = %v, want %v", seqNoTotal, wantScoped)
	}

	// 逐页边界（limit 1/2/3）与 live 完全一致。
	for _, lim := range []int{1, 2, 3} {
		pSeq, pTot := dpPagedSequence(t, proj, 1, false, "Movie,Episode", true, lim, true)
		lSeq, lTot := dpPagedSequence(t, live, 1, false, "Movie,Episode", true, lim, true)
		if !equalStrs(pSeq, lSeq) || pTot != lTot {
			t.Fatalf("limit %d: proj %v tot %d live %v tot %d", lim, pSeq, pTot, lSeq, lTot)
		}
	}

	// staff（allowed == nil）不受影响：全库 10 条且接管快路径。
	resetPlayedHeadHitsForTests()
	staffSeq, staffTotal := dpPagedSequence(t, proj, 1, true, "Movie,Episode", true, 5, true)
	if staffTotal != 10 || len(staffSeq) != 10 {
		t.Fatalf("staff multi-key total %d len %d want 10", staffTotal, len(staffSeq))
	}
	if hits := playedHeadHitsForTests(); hits == 0 {
		t.Fatalf("staff multi-key should take fast path")
	}
}

// TestDatePlayedSortNameProjPageAllowsGate 是函数内兜底门的纯单测：
// allowed 非 nil 直接 ok=false（不触达 DB）。
func TestDatePlayedSortNameProjPageAllowsGate(t *testing.T) {
	s := &Server{}
	if _, _, _, ok := s.datePlayedSortNameProjPage(context.Background(), 1, idSet{2: true}, 0, 10, true, true, true); ok {
		t.Fatal("allowed != nil must return ok=false")
	}
	if _, _, _, ok := s.datePlayedSortNameProjPage(context.Background(), 1, idSet{}, 0, 10, true, true, true); ok {
		t.Fatal("empty allowed set (fail-closed) must return ok=false")
	}
}

func TestDatePlayedSingleKeyScopedTotalGate(t *testing.T) {
	proj, live := dpScopeFixture(t)
	// 单键 DatePlayed 降序：已播 [2011(09:00), 4001(08:00), 2009, 2004]，
	// 未播按 i.id 升序 [2001, 2012, 4003]。
	wantScoped := []string{"g2011", "g4001", "g2009", "g2004", "g2001", "g2012", "g4003"}

	// live 参照。
	liveSeq, liveTotal := dpPagedSequence(t, live, 1, false, "Movie,Episode", false, 4, true)
	if liveTotal != 7 || !equalStrs(liveSeq, wantScoped) {
		t.Fatalf("live scoped: %v total %d want %v total 7", liveSeq, liveTotal, wantScoped)
	}

	// wantTotal=true：限范围用户不得取投影总数（全库 10），回落原分支。
	resetPlayedHeadHitsForTests()
	gotSeq, gotTotal := dpPagedSequence(t, proj, 1, false, "Movie,Episode", false, 4, true)
	if hits, misses := playedHeadHitsForTests(), playedHeadMissesForTests(); hits != 0 || misses != 0 {
		t.Fatalf("scoped single-key wantTotal must not enter fast path: hits=%d misses=%d", hits, misses)
	}
	if gotTotal != 7 {
		t.Fatalf("scoped single-key wantTotal total = %d, want 7（不得误报全库总数 10）", gotTotal)
	}
	if !equalStrs(gotSeq, wantScoped) {
		t.Fatalf("scoped single-key wantTotal seq = %v, want %v", gotSeq, wantScoped)
	}

	// 逐页（limit 1/2/3）与 live 一致。
	for _, lim := range []int{1, 2, 3} {
		pSeq, pTot := dpPagedSequence(t, proj, 1, false, "Movie,Episode", false, lim, true)
		lSeq, lTot := dpPagedSequence(t, live, 1, false, "Movie,Episode", false, lim, true)
		if !equalStrs(pSeq, lSeq) || pTot != lTot {
			t.Fatalf("limit %d: proj %v tot %d live %v tot %d", lim, pSeq, pTot, lSeq, lTot)
		}
	}

	// wantTotal=false：单键快路径仍接管（baseWhere 带范围过滤，页安全），
	// 逐页与 live scoped 一致、无范围外条目。
	resetPlayedHeadHitsForTests()
	noTotSeq, noTotTotal := dpPagedSequence(t, proj, 1, false, "Movie,Episode", false, 2, false)
	if hits := playedHeadHitsForTests(); hits == 0 {
		t.Fatalf("scoped single-key wantTotal=false should still take fast path")
	}
	if !equalStrs(noTotSeq, wantScoped) {
		t.Fatalf("scoped single-key wantTotal=false seq = %v, want %v", noTotSeq, wantScoped)
	}
	if noTotTotal != int64(len(wantScoped)) {
		// wantTotal=false 时 TotalRecordCount 是最后一页条数；上面循环以首页为准，这里不强制。
		_ = noTotTotal
	}
	// HasMore 与 live 同口径（limit 2：共 7 条 → 首页 hasMore=true，末页 false）。
	for _, lim := range []int{2, 3} {
		for start := 0; start < len(wantScoped)+1; start += lim {
			pPage, _, pHM := dpAsQuery(t, proj, 1, false, "Movie,Episode", "Descending", start, lim, false)
			lPage, _, lHM := dpAsQuery(t, live, 1, false, "Movie,Episode", "Descending", start, lim, false)
			if !equalStrs(pPage, lPage) || pHM != lHM {
				t.Fatalf("wantTotal=false start=%d lim=%d: proj %v/%v live %v/%v",
					start, lim, pPage, pHM, lPage, lHM)
			}
		}
	}

	// staff（allowed == nil）单键 wantTotal=true 照常接管，总数全库 10。
	resetPlayedHeadHitsForTests()
	_, staffTotal := dpPagedSequence(t, proj, 1, true, "Movie,Episode", false, 5, true)
	if staffTotal != 10 {
		t.Fatalf("staff single-key wantTotal total = %d, want 10", staffTotal)
	}
	if hits := playedHeadHitsForTests(); hits == 0 {
		t.Fatalf("staff single-key wantTotal should take fast path")
	}
}
