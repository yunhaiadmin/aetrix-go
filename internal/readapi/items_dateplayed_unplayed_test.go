package readapi

// B3 扩展：DatePlayed 头部快路径的未播段步行（零已播 / Filters=IsUnplayed）
// 与 live 原分支逐页等价（真库，MB_TEST_DATABASE_URL 门控，复用
// projFixture/dpPlayedFixture/dpAllTypesExtraFixture）。
//
// 覆盖：
//   - 零已播（无 UMD 行）用户 99 及 E 形态全量/类型子集/升降序；
//   - Filters=IsUnplayed 与 IsUnplayed=true：已播段 P（played=false 且
//     last_played_at 非空）与未播段 U 混合（含 played=true 被排除的行、
//     played=false 但 last_played_at 空的行、非主副本在 P 而组主在 U、
//     merge_same 关库的逐行保留）；
//   - 有已播混合用户 1/2/4 的未播段翻页与跨段页；
//   - Limit=1 轮询（CapyPlayer/yumilo 形态）、跨段页、翻到尾部；
//   - 不支持的组合（Filters=IsUnplayed,IsFavorite / IncludeItemTypes=Series）
//     走原分支且结果一致；
//   - 接管计数：触发形态 +1，门控外不计数。

import (
	"context"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// dpUnplayedExtraFixture 补 IsUnplayed/零已播专测的 UMD 行（ids 20–28）。
func dpUnplayedExtraFixture(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	rows := []struct {
		id, user, item int64
		played         bool
		playedAt       *string
	}{
		// 用户 3：IsUnplayed 混合形态。
		{20, 3, 2001, false, sp("2026-12-05 10:00:00+00")}, // P；组 2001/2002/2003 主记录 2001
		{21, 3, 2004, false, sp("2026-12-05 09:00:00+00")}, // P；组 2004（2005 门控外、2006 merged）
		{22, 3, 1002, true, sp("2026-12-05 11:00:00+00")},  // played=true：IsUnplayed 排除
		{23, 3, 2012, true, nil},                           // played=true 且 last_played 空：IsUnplayed 排除
		{24, 3, 3001, false, sp("2026-12-05 08:00:00+00")}, // 库 3 merge_same 关：P，逐行保留
		{25, 3, 4002, false, sp("2026-12-05 07:00:00+00")}, // P 为非主副本，组主 4001 在 U
		// 用户 4：played=false 且 last_played 空（未播但曾开看）仍属 U；
		// played=true 写进 UMD 的是已播（非 P 的判据仍是 last_played 非空）。
		{26, 4, 2001, false, nil},
		{27, 4, 1002, true, sp("2026-12-06 10:00:00+00")},
		{28, 4, 2009, true, nil},
	}
	for _, r := range rows {
		playedAt := "NULL"
		if r.playedAt != nil {
			playedAt = "'" + *r.playedAt + "'"
		}
		if _, err := pool.Exec(ctx, fmt.Sprintf(`
			INSERT INTO emby_user_media_data
			(id, user_id, item_id, playback_position_ticks, max_position_ticks,
			 play_count, played, is_favorite, hide_from_resume, last_played_at, updated_at)
			VALUES ($1, $2, $3, 0, NULL, 1, $4, false, false, %s, now())`, playedAt),
			r.id, r.user, r.item, r.played); err != nil {
			t.Fatalf("umd extra %d: %v", r.id, err)
		}
	}
}

// dpMatrixQuery 跑任意 DatePlayed 形态的一页。
func dpMatrixQuery(t *testing.T, s *Server, userID int64, staff bool,
	sortOrder, includeTypes, filterParam string, start, limit int, wantTotal bool) ([]string, int64, bool) {
	t.Helper()
	url := fmt.Sprintf("/Items?Recursive=true&SortBy=DatePlayed&SortOrder=%s&Limit=%d&StartIndex=%d",
		sortOrder, limit, start)
	if includeTypes != "" {
		url += "&IncludeItemTypes=" + includeTypes
	}
	if filterParam != "" {
		url += "&" + filterParam
	}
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

// dpMatrixLive 用 wantTotal=true（恒走原分支）逐页取 live 全序列与总数。
func dpMatrixLive(t *testing.T, s *Server, userID int64, staff bool,
	sortOrder, includeTypes, filterParam string) ([]string, int64) {
	t.Helper()
	var all []string
	var total int64
	const lim = 4
	for start := 0; ; start += lim {
		page, tot, _ := dpMatrixQuery(t, s, userID, staff, sortOrder, includeTypes, filterParam, start, lim, true)
		if start == 0 {
			total = tot
		}
		all = append(all, page...)
		if len(page) < lim {
			break
		}
		if start > 500 {
			t.Fatalf("live sequence runaway for %s/%s/%s user %d", sortOrder, includeTypes, filterParam, userID)
		}
	}
	return all, total
}

// dpAssertMatrix 对一种形态逐页对比快路径（wantTotal=false）与 live 切片
// （顺序、TotalRecordCount=本页条数、HasMore=len(live)>start+limit）。
func dpAssertMatrix(t *testing.T, s *Server, userID int64, staff bool,
	sortOrder, includeTypes, filterParam string) {
	t.Helper()
	live, liveTotal := dpMatrixLive(t, s, userID, staff, sortOrder, includeTypes, filterParam)
	if liveTotal != int64(len(live)) {
		t.Fatalf("live total %d != len %d (%s/%s/%s u%d)", liveTotal, len(live), sortOrder, includeTypes, filterParam, userID)
	}
	for _, lim := range []int{1, 2, 3, 5} {
		for start := 0; start <= len(live)+2; start += lim {
			if start > 12 && lim != 1 {
				break // 深页由 Limit=1 的步进覆盖到尾部，控制用例量
			}
			page, tot, hm := dpMatrixQuery(t, s, userID, staff, sortOrder, includeTypes, filterParam, start, lim, false)
			var want []string
			if start < len(live) {
				end := start + lim
				if end > len(live) {
					end = len(live)
				}
				want = live[start:end]
			}
			wantHM := len(live) > start+lim
			if !equalStrs(page, want) || tot != int64(len(want)) || hm != wantHM {
				t.Fatalf("%s/%s/%s u%d start=%d lim=%d: got %v tot=%d hm=%v want %v tot=%d hm=%v",
					sortOrder, includeTypes, filterParam, userID, start, lim,
					page, tot, hm, want, len(want), wantHM)
			}
		}
	}
}

func TestDatePlayedFastPageUnplayedEquivalence(t *testing.T) {
	pool := projTestPool(t)
	projFixture(t, pool)
	dpPlayedFixture(t, pool)
	dpAllTypesExtraFixture(t, pool)
	dpUnplayedExtraFixture(t, pool)
	s := projServer(t, pool, "", "")
	resetPlayedHeadHitsForTests()

	type shape struct {
		userID int64
		types  string
		filter string
	}
	shapes := []shape{
		// 零已播用户 99：全类型 / 常见类型子集。
		{99, "", ""},
		{99, "Movie,Episode", ""},
		{99, "Movie", ""},
		// 有已播混合用户 1/2/4：全类型 / Movie,Episode。
		{1, "", ""},
		{1, "Movie,Episode", ""},
		{2, "", ""},
		{4, "", ""},
		{4, "Movie,Episode", ""},
		// IsUnplayed（Filters 与布尔旗标两种写法）。
		{1, "", "Filters=IsUnplayed"},
		{2, "", "Filters=IsUnplayed"},
		{99, "", "Filters=IsUnplayed"},
		{99, "Movie,Episode", "Filters=IsUnplayed"},
		{3, "", "Filters=IsUnplayed"},
		{3, "Movie,Episode", "Filters=IsUnplayed"},
		{3, "Movie", "Filters=IsUnplayed"},
		{3, "", "IsUnplayed=true"},
		{4, "", "Filters=IsUnplayed"},
		{4, "Movie,Episode", "Filters=IsUnplayed"},
	}
	for _, sh := range shapes {
		for _, order := range []string{"Descending", "Ascending"} {
			dpAssertMatrix(t, s, sh.userID, true, order, sh.types, sh.filter)
		}
	}

	// 深页 Limit=1 步进到尾部（覆盖跨段/尾部空页/HasMore 收尾）。
	live, _ := dpMatrixLive(t, s, 3, true, "Descending", "", "Filters=IsUnplayed")
	for start := 0; start <= len(live)+1; start++ {
		page, tot, hm := dpMatrixQuery(t, s, 3, true, "Descending", "", "Filters=IsUnplayed", start, 1, false)
		var want []string
		if start < len(live) {
			want = live[start : start+1]
		}
		if !equalStrs(page, want) || tot != int64(len(want)) || hm != (len(live) > start+1) {
			t.Fatalf("deep Limit=1 start=%d: got %v tot=%d hm=%v want %v", start, page, tot, hm, want)
		}
	}
}

// TestDatePlayedFastPageTakeoverUnplayed 钉新形态确实由快路径接管
// （计数器 +1），非支持形态不进入门控（misses 不增），不支持组合回落
// 原分支（misses +1）且结果不变。
func TestDatePlayedFastPageTakeoverUnplayed(t *testing.T) {
	pool := projTestPool(t)
	projFixture(t, pool)
	dpPlayedFixture(t, pool)
	dpAllTypesExtraFixture(t, pool)
	dpUnplayedExtraFixture(t, pool)
	s := projServer(t, pool, "", "")
	resetPlayedHeadHitsForTests()

	// 1) 零已播 Limit=1 轮询（CapyPlayer 形态，Movie,Episode）：接管，头为 2001。
	page, tot, hm := dpMatrixQuery(t, s, 99, true, "Descending", "Movie,Episode", "", 0, 1, false)
	if !equalStrs(page, []string{"g2001"}) || tot != 1 || !hm {
		t.Fatalf("zero-played head: %v tot=%d hm=%v", page, tot, hm)
	}
	if hits, misses := playedHeadHitsForTests(), playedHeadMissesForTests(); hits != 1 || misses != 0 {
		t.Fatalf("zero-played Limit=1: hits=%d misses=%d", hits, misses)
	}

	// 2) IsUnplayed 已播段头（P 内）：接管。
	page, tot, hm = dpMatrixQuery(t, s, 3, true, "Descending", "", "Filters=IsUnplayed", 0, 1, false)
	if !equalStrs(page, []string{"g2001"}) || tot != 1 || !hm {
		t.Fatalf("isunplayed P head: %v tot=%d hm=%v", page, tot, hm)
	}
	if hits, misses := playedHeadHitsForTests(), playedHeadMissesForTests(); hits != 2 || misses != 0 {
		t.Fatalf("isunplayed P head: hits=%d misses=%d", hits, misses)
	}

	// 3) IsUnplayed 已播段恰贴满（start+limit==Lp，段外有候选）：接管。
	page, tot, hm = dpMatrixQuery(t, s, 3, true, "Descending", "", "Filters=IsUnplayed", 0, 3, false)
	if !equalStrs(page, []string{"g2001", "g2004", "g3001"}) || tot != 3 || !hm {
		t.Fatalf("isunplayed exact P fill: %v tot=%d hm=%v", page, tot, hm)
	}
	if hits := playedHeadHitsForTests(); hits != 3 {
		t.Fatalf("isunplayed exact P fill: hits=%d", hits)
	}

	// 4) IsUnplayed 未播段页（含 U 段内组主 4001 由 P 非主 4002 所在组
	//    产生）与跨段页：接管。
	live, _ := dpMatrixLive(t, s, 3, true, "Descending", "", "Filters=IsUnplayed")
	for _, tc := range []struct{ start, lim int }{{3, 2}, {2, 4}, {len(live) - 2, 5}} {
		page, _, hm = dpMatrixQuery(t, s, 3, true, "Descending", "", "Filters=IsUnplayed", tc.start, tc.lim, false)
		end := tc.start + tc.lim
		if end > len(live) {
			end = len(live)
		}
		if !equalStrs(page, live[tc.start:end]) || hm != (len(live) > tc.start+tc.lim) {
			t.Fatalf("isunplayed start=%d lim=%d: got %v hm=%v want %v", tc.start, tc.lim, page, hm, live[tc.start:end])
		}
	}
	if hits, misses := playedHeadHitsForTests(), playedHeadMissesForTests(); hits != 6 || misses != 0 {
		t.Fatalf("isunplayed U/cross pages: hits=%d misses=%d", hits, misses)
	}

	// 5) 不支持的用户态过滤组合：门控外，不计数、结果与 live 一致。
	page, _, hm = dpMatrixQuery(t, s, 3, true, "Descending", "", "Filters=IsUnplayed,IsFavorite", 0, 2, false)
	liveFavUnplayed, _ := dpMatrixLive(t, s, 3, true, "Descending", "", "Filters=IsUnplayed,IsFavorite")
	if !equalStrs(page, liveFavUnplayed[:minInt(2, len(liveFavUnplayed))]) || hm != (len(liveFavUnplayed) > 2) {
		t.Fatalf("unsupported filter combo: %v hm=%v live=%v", page, hm, liveFavUnplayed)
	}
	if hits, misses := playedHeadHitsForTests(), playedHeadMissesForTests(); hits != 6 || misses != 0 {
		t.Fatalf("unsupported combo should stay outside gate: hits=%d misses=%d", hits, misses)
	}

	// 6) 白名单外类型（Series）：门控外，不计数。
	page, _, _ = dpMatrixQuery(t, s, 1, true, "Descending", "Series", "", 0, 1, false)
	liveSeries, _ := dpMatrixLive(t, s, 1, true, "Descending", "Series", "")
	if len(liveSeries) == 0 || !equalStrs(page, liveSeries[:1]) {
		t.Fatalf("Series head %v live %v", page, liveSeries)
	}
	if hits, misses := playedHeadHitsForTests(), playedHeadMissesForTests(); hits != 6 || misses != 0 {
		t.Fatalf("Series should stay outside gate: hits=%d misses=%d", hits, misses)
	}

	// 7) 门控内但快路径回落（用户 1 全类型 Movie 恰贴满 on the boundary
	//    无段外候选）：misses +1，结果仍与 live 一致。
	liveMovie, _ := dpMatrixLive(t, s, 1, true, "Descending", "Movie", "")
	page, _, hm = dpMatrixQuery(t, s, 1, true, "Descending", "Movie", "", 0, 1, false)
	if !equalStrs(page, liveMovie[:1]) || hm != (len(liveMovie) > 1) {
		t.Fatalf("Movie head: %v hm=%v live=%v", page, hm, liveMovie)
	}
	if hits := playedHeadHitsForTests(); hits != 6 {
		t.Fatalf("Movie exact-fill fallback should not count hit: hits=%d", hits)
	}
	if misses := playedHeadMissesForTests(); misses == 0 {
		t.Fatalf("Movie exact-fill fallback should count miss")
	}

	// 8) 大 Limit 预判回落：Limit=500 零已播按 start+limit 预判必然
	// 超未播段组预算，直接回落原分支（misses +1、hits 不增），结果
	// 与 live 全序列逐字一致；修复前小 fixture 下快路径会接管。
	hitsBefore, missesBefore := playedHeadHitsForTests(), playedHeadMissesForTests()
	liveAll, _ := dpMatrixLive(t, s, 99, true, "Descending", "Movie,Episode", "")
	page, tot, hm = dpMatrixQuery(t, s, 99, true, "Descending", "Movie,Episode", "", 0, 500, false)
	if !equalStrs(page, liveAll) || tot != int64(len(liveAll)) || hm {
		t.Fatalf("Limit=500 prejudge fallback: got %v tot=%d hm=%v want %v", page, tot, hm, liveAll)
	}
	if hits, misses := playedHeadHitsForTests(), playedHeadMissesForTests(); hits != hitsBefore || misses != missesBefore+1 {
		t.Fatalf("Limit=500 should prejudge-fallback: hits %d->%d misses %d->%d",
			hitsBefore, hits, missesBefore, misses)
	}
}

// TestDatePlayedHeadOverGroupBudget 钉大页预判边界：须枚举
// start+limit+1 条主记录（含 HasMore 探针），已播段至多贡献
// playedRows 条，未播段组解析预算 256——start+limit-playedRows
// 达到 256 即必然超预算、直接回落，不先解析满 256 组再回落。
func TestDatePlayedHeadOverGroupBudget(t *testing.T) {
	cases := []struct {
		start, limit, played int
		want                 bool
	}{
		{0, 1, 0, false},    // Limit=1 轮询形态
		{0, 255, 0, false},  // 枚举 256 条，恰在预算内
		{0, 256, 0, true},   // 枚举 257 条，超预算 1
		{0, 500, 0, true},   // 大 Limit 零已播
		{0, 500, 72, true},  // 大 Limit＋生产单用户已播上限量级
		{0, 327, 72, false}, // 未播段恰需 256 组
		{0, 328, 72, true},  // 未播段需 257 组
		{0, 72, 72, false},  // 页可全落已播段
		{1000, 1, 72, true}, // 深页同样预判
		{182, 1, 72, false}, // 深页未播段需 112 组
		{327, 1, 72, true},  // 深页未播段 257 组
	}
	for _, c := range cases {
		if got := datePlayedHeadOverGroupBudget(c.start, c.limit, c.played); got != c.want {
			t.Errorf("overGroupBudget(start=%d limit=%d played=%d) = %v, want %v",
				c.start, c.limit, c.played, got, c.want)
		}
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
