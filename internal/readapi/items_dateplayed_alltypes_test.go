package readapi

// L-078：全库 DatePlayed 降序、无 ParentId、无 IncludeItemTypes
// （MediaTypes=Video 后端未解析，候选集为全部类型）形态的
// “已播段头”快路径与 live 原分支逐字等价。
//
// 触发形态（WWPlayer 最近播放轮询）：
//   /Items?Recursive=true&SortBy=DatePlayed&SortOrder=Descending
//   &EnableTotalRecordCount=false&Limit=1
// 原分支对 35 万行候选全量排序＋全取再 Go 侧去重（生产指纹
// 130 次调用均值 3.8s、最大 7.7s）；快路径只接管“请求页严格
// 落在已播段内”的情形（已播段由 UMD 小表驱动），其余回落原分支。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），与
// items_projection_dateplayed_test 同口径；fixture 复用
// projFixture/dpPlayedFixture，并补电影同组多副本行。

import (
	"context"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// dpAllTypesQuery 跑一页全库无类型形态（触发形态）查询，返回 guid
// 序、TotalRecordCount 与 HasMore（无 HasMore 字段时为 false）。
func dpAllTypesQuery(t *testing.T, s *Server, userID int64, staff bool, start, limit int, wantTotal bool) ([]string, int64, bool) {
	t.Helper()
	url := fmt.Sprintf("/Items?Recursive=true&SortBy=DatePlayed&SortOrder=Descending&Limit=%d&StartIndex=%d",
		limit, start)
	if !wantTotal {
		url += "&EnableTotalRecordCount=false"
	}
	req := httptest.NewRequest("GET", url, nil)
	res, herr := s.queryItems(context.Background(), req, &User{ID: userID, IsStaff: staff})
	if herr != nil {
		t.Fatalf("queryItems: %v", herr)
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

// dpAllTypesSequence 用 wantTotal=true（恒走原分支）逐页取 live
// 全序列，供快路径对照。
func dpAllTypesSequence(t *testing.T, s *Server, userID int64, staff bool, limit int) ([]string, int64) {
	t.Helper()
	var all []string
	var total int64
	for start := 0; ; start += limit {
		page, tot, _ := dpAllTypesQuery(t, s, userID, staff, start, limit, true)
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

// dpAllTypesExtraFixture 补电影同组多副本行与额外播放行：
//   - 4001/4002（库 2、同 tmdb m1tmdb）：4001 有海报为主记录，
//     4002 无海报为非主副本；4002 播得最新（12-03 10:30），
//     4001 播于 12-03 08:00——4002 播过不得提升该组，已播段头
//     仍是 2011，4001 落在其 last_played_at 位置；
//   - 4003/4004（库 2、同名同年、无 tmdb）：4003 有海报为主，
//     4004 无海报播于 12-03 07:00——4003 未播，该组整体落未播段。
func dpAllTypesExtraFixture(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	tr := true
	for _, r := range []struct {
		id     int64
		typ    string
		name   string
		year   *int64
		poster *string
		tmdb   *string
	}{
		{4001, "movie", "流浪地球", ip(2023), sp("/m1.jpg"), sp("m1tmdb")},
		{4002, "movie", "流浪地球", ip(2023), nil, sp("m1tmdb")},
		{4003, "movie", "独行月球", ip(2022), sp("/m3.jpg"), nil},
		{4004, "movie", "独行月球", ip(2022), nil, nil},
	} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO emby_items
			(id, guid, library_id, item_type, name, sort_name, production_year,
			 overview, poster_path, series_id, parent_id, season_number,
			 episode_number, tmdb_id, is_hidden, has_identity, merged_into_id,
			 deleted_at)
			VALUES ($1, $2, 2, $3, $4, $5, $6, NULL, $7, NULL, NULL, NULL,
			 NULL, $8, false, $9, NULL, NULL)`,
			r.id, fmt.Sprintf("g%d", r.id), r.typ, r.name, r.name,
			r.year, r.poster, r.tmdb, &tr); err != nil {
			t.Fatalf("insert movie %d: %v", r.id, err)
		}
	}
	for _, r := range []struct {
		id, item int64
		playedAt string
	}{
		{7, 4002, "2026-12-03 10:30:00+00"},
		{8, 4001, "2026-12-03 08:00:00+00"},
		{9, 4004, "2026-12-03 07:00:00+00"},
	} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO emby_user_media_data
			(id, user_id, item_id, playback_position_ticks, max_position_ticks,
			 play_count, played, is_favorite, hide_from_resume, last_played_at, updated_at)
			VALUES ($1, 1, $2, 0, NULL, 1, true, false, false, $3, now())`,
			r.id, r.item, r.playedAt); err != nil {
			t.Fatalf("umd %d: %v", r.id, err)
		}
	}
}

func TestPlayedDatePlayedHeadEquivalence(t *testing.T) {
	pool := projTestPool(t)
	projFixture(t, pool)
	dpPlayedFixture(t, pool)
	dpAllTypesExtraFixture(t, pool)
	s := projServer(t, pool, "", "")

	// 用户 1 live 全序列：已播 [2011, 4001, 2009, 2004]
	// （4002/4004 播过不提升其组），未播按 item_id 升序
	// [1001, 1002, 1004, 2001, 2012, 3001, 3002, 3003,
	//  4003, 5001, 5002, 5003, 5005]。
	wantU1 := []string{"g2011", "g4001", "g2009", "g2004",
		"g1001", "g1002", "g1004", "g2001", "g2012",
		"g3001", "g3002", "g3003", "g4003",
		"g5001", "g5002", "g5003", "g5005"}
	gotLive, totLive := dpAllTypesSequence(t, s, 1, true, 5)
	if !equalStrs(gotLive, wantU1) || totLive != int64(len(wantU1)) {
		t.Fatalf("u1 live %v total %d want %v", gotLive, totLive, wantU1)
	}

	// 触发形态 Limit=1：快路径头必须是 g2011（不是播得最新的
	// 非主副本 4002/2003），总数 = 本页条数、HasMore=true。
	page, tot, hm := dpAllTypesQuery(t, s, 1, true, 0, 1, false)
	if !equalStrs(page, []string{"g2011"}) || tot != 1 || !hm {
		t.Fatalf("head: page %v total %d hasMore %v", page, tot, hm)
	}

	// 已播段内页：start=1 limit=2 取 [4001, 2009]。
	page, tot, hm = dpAllTypesQuery(t, s, 1, true, 1, 2, false)
	if !equalStrs(page, []string{"g4001", "g2009"}) || tot != 2 || !hm {
		t.Fatalf("played page: %v total %d hasMore %v", page, tot, hm)
	}

	// 页恰贴满已播段（start+limit == 已播长度）：段外确有主
	// 记录时快路径接管，结果与 live 切片一致、HasMore 为 true。
	page, tot, hm = dpAllTypesQuery(t, s, 1, true, 3, 1, false)
	if !equalStrs(page, []string{"g2004"}) || tot != 1 || !hm {
		t.Fatalf("boundary page: %v total %d hasMore %v", page, tot, hm)
	}

	// 页落未播段：回落原分支，与 live 切片一致。
	page, tot, hm = dpAllTypesQuery(t, s, 1, true, 4, 3, false)
	if !equalStrs(page, wantU1[4:7]) || tot != 3 || !hm {
		t.Fatalf("unplayed page: %v total %d hasMore %v", page, tot, hm)
	}
	page, tot, hm = dpAllTypesQuery(t, s, 1, true, 15, 5, false)
	if !equalStrs(page, wantU1[15:]) || tot != 2 || hm {
		t.Fatalf("tail page: %v total %d hasMore %v", page, tot, hm)
	}

	// 用户 2：已播只有 2012，头为 g2012。
	page, tot, hm = dpAllTypesQuery(t, s, 2, true, 0, 1, false)
	if !equalStrs(page, []string{"g2012"}) || tot != 1 || !hm {
		t.Fatalf("u2 head: %v total %d hasMore %v", page, tot, hm)
	}
	wantU2 := []string{"g2012",
		"g1001", "g1002", "g1004", "g2001", "g2004", "g2009", "g2011",
		"g3001", "g3002", "g3003", "g4001", "g4003",
		"g5001", "g5002", "g5003", "g5005"}
	gotU2, _ := dpAllTypesSequence(t, s, 2, true, 5)
	if !equalStrs(gotU2, wantU2) {
		t.Fatalf("u2 live %v want %v", gotU2, wantU2)
	}

	// 无已播用户：回落原分支，头为最小 id 的去重主记录 g1001。
	page, tot, hm = dpAllTypesQuery(t, s, 99, true, 0, 1, false)
	if !equalStrs(page, []string{"g1001"}) || tot != 1 || !hm {
		t.Fatalf("no-played head: %v total %d hasMore %v", page, tot, hm)
	}

	// 限范围非 staff 用户（范围只含库 2）：快路径复用 where，
	// 范围内已播头仍为 g2011，序列只含库 2。
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO system_configs (key, value) VALUES
		 ('library_scope_default_enabled', '1'),
		 ('library_scope_default_libraries', '[2]')`); err != nil {
		t.Fatalf("scope config: %v", err)
	}
	wantScoped := []string{"g2011", "g4001", "g2009", "g2004",
		"g1001", "g1002", "g2001", "g2012", "g4003",
		"g5001", "g5002", "g5003"}
	page, tot, hm = dpAllTypesQuery(t, s, 1, false, 0, 2, false)
	if !equalStrs(page, wantScoped[:2]) || tot != 2 || !hm {
		t.Fatalf("scoped head: %v total %d hasMore %v", page, tot, hm)
	}
	gotScoped, totScoped := dpAllTypesSequence(t, s, 1, false, 5)
	if !equalStrs(gotScoped, wantScoped) || totScoped != int64(len(wantScoped)) {
		t.Fatalf("scoped live %v total %d want %v", gotScoped, totScoped, wantScoped)
	}
}

// TestPlayedGroupKey 钉 playedGroupKey 与 dedupKeepIDs 的组键口径逐字
// 一致：movie/series 按 dedupKeyFor（tmdb 键优先、否则归一化名＋年），
// episode 按系列键＋季＋集（无系列 id 时为 __raw__|0，系列行缺失时
// 为 __raw__|<series_id>），season 及其余类型不参与分组。
func TestPlayedGroupKey(t *testing.T) {
	skm := map[int64]string{1001: "lib2|series|tmdb|s1tmdb"}
	cases := []struct {
		name string
		row  *candRow
		key  string
		ok   bool
	}{
		{"movie tmdb", &candRow{ID: 1, LibraryID: ip(2), ItemType: "movie", Name: sp("流浪地球"), ProductionYear: ip(2023), TmdbID: sp("m1tmdb")}, "lib2|movie|tmdb|m1tmdb", true},
		{"movie name", &candRow{ID: 2, LibraryID: ip(2), ItemType: "movie", Name: sp("独行月球"), ProductionYear: ip(2022)}, "lib2|movie|name|独行月球|2022", true},
		{"movie empty name no tmdb", &candRow{ID: 3, LibraryID: ip(2), ItemType: "movie", Name: sp("   "), ProductionYear: ip(2022)}, "", false},
		{"episode with series", &candRow{ID: 4, ItemType: "episode", SeriesID: ip(1001), SeasonNumber: ip(1), EpisodeNumber: ip(1)}, "episode|lib2|series|tmdb|s1tmdb|1|1", true},
		{"episode no series", &candRow{ID: 5, ItemType: "episode"}, "episode|__raw__|0|0|0", true},
		{"season not grouped", &candRow{ID: 6, ItemType: "season", SeriesID: ip(1001), SeasonNumber: ip(1)}, "", false},
	}
	for _, c := range cases {
		key, ok := playedGroupKey(c.row, skm)
		if key != c.key || ok != c.ok {
			t.Errorf("%s: playedGroupKey = (%q,%v), want (%q,%v)", c.name, key, ok, c.key, c.ok)
		}
	}
	// episode 的系列行不在 skm 里：与 live dedupGroups 同口径回落
	// __raw__|<series_id> 组键（不再 fail-closed）。
	if key, ok := playedGroupKey(&candRow{ID: 7, ItemType: "episode", SeriesID: ip(9999), SeasonNumber: ip(1), EpisodeNumber: ip(1)}, skm); !ok || key != "episode|__raw__|9999|1|1" {
		t.Errorf("missing series: playedGroupKey = (%q,%v), want (\"episode|__raw__|9999|1|1\",true)", key, ok)
	}
}

// TestPlayedDatePlayedHeadTakeover 钉接管本身：触发形态必须走快路径
// （计数 +1），跨段页、wantTotal=true、无已播用户必须回落原分支
// （计数不动）。只凭等价测试无法区分“快路径接管”与“静默回落”
// （两者结果相同），故单立此测试。
func TestPlayedDatePlayedHeadTakeover(t *testing.T) {
	pool := projTestPool(t)
	projFixture(t, pool)
	dpPlayedFixture(t, pool)
	dpAllTypesExtraFixture(t, pool)
	s := projServer(t, pool, "", "")
	resetPlayedHeadHitsForTests()

	if _, _, _ = dpAllTypesQuery(t, s, 1, true, 0, 1, false); playedHeadHitsForTests() != 1 {
		t.Fatalf("trigger query did not take fast path: hits=%d", playedHeadHitsForTests())
	}
	if _, _, _ = dpAllTypesQuery(t, s, 1, true, 1, 2, false); playedHeadHitsForTests() != 2 {
		t.Fatalf("played page did not take fast path: hits=%d", playedHeadHitsForTests())
	}
	// 页恰贴满已播段（start+limit == 已播长度）且段外有主
	// 记录：接管（单已播用户 Limit=1 生产慢形态同格）。
	if _, _, _ = dpAllTypesQuery(t, s, 1, true, 3, 1, false); playedHeadHitsForTests() != 3 {
		t.Fatalf("boundary page did not take fast path: hits=%d", playedHeadHitsForTests())
	}
	// 单已播用户 Limit=1（恰贴满）：接管。
	if _, _, _ = dpAllTypesQuery(t, s, 2, true, 0, 1, false); playedHeadHitsForTests() != 4 {
		t.Fatalf("single-played Limit=1 did not take fast path: hits=%d", playedHeadHitsForTests())
	}
	// wantTotal=true 回落（总数须全量现算）。
	if _, _, _ = dpAllTypesQuery(t, s, 1, true, 0, 1, true); playedHeadHitsForTests() != 4 {
		t.Fatalf("wantTotal query took fast path: hits=%d", playedHeadHitsForTests())
	}
	// 无已播用户（零已播）：未播段快路径接管（按 item_id 升序），计数 +1。
	if _, _, _ = dpAllTypesQuery(t, s, 99, true, 0, 1, false); playedHeadHitsForTests() != 5 {
		t.Fatalf("no-played query should take unplayed-segment fast path: hits=%d", playedHeadHitsForTests())
	}
	if playedHeadMissesForTests() != 0 {
		t.Fatalf("unexpected misses: %d", playedHeadMissesForTests())
	}
}

// dpTypedQuery 跑带 IncludeItemTypes 的 DatePlayed 降序单键查询。
func dpTypedQuery(t *testing.T, s *Server, userID int64, staff bool, includeTypes string, start, limit int, wantTotal bool) ([]string, int64, bool) {
	t.Helper()
	url := fmt.Sprintf("/Items?Recursive=true&SortBy=DatePlayed&SortOrder=Descending&IncludeItemTypes=%s&Limit=%d&StartIndex=%d",
		includeTypes, limit, start)
	if !wantTotal {
		url += "&EnableTotalRecordCount=false"
	}
	req := httptest.NewRequest("GET", url, nil)
	res, herr := s.queryItems(context.Background(), req, &User{ID: userID, IsStaff: staff})
	if herr != nil {
		t.Fatalf("queryItems: %v", herr)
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

// TestPlayedDatePlayedHeadExplicitTypes 钉 IncludeItemTypes 只含 movie/episode
// 时已播段头快路径同样接管（生产 CapyPlayer 接着看轮询形态：
// Limit=1&IncludeItemTypes=Movie,Episode 原先每次全量排序 32.7 万行
// 2.5–2.9s）；结果与 live 原分支逐页一致，白名单外类型不接管。
func TestPlayedDatePlayedHeadExplicitTypes(t *testing.T) {
	pool := projTestPool(t)
	projFixture(t, pool)
	dpPlayedFixture(t, pool)
	dpAllTypesExtraFixture(t, pool)
	s := projServer(t, pool, "", "")
	resetPlayedHeadHitsForTests()

	// Movie,Episode live 全序列（wantTotal=true 恒走原分支）：
	// 已播 [2011, 4001, 2009, 2004]，未播按 item_id 升序 [2001, 2012, 3001, 3002, 3003, 4003]。
	wantME := []string{"g2011", "g4001", "g2009", "g2004", "g2001", "g2012", "g3001", "g3002", "g3003", "g4003"}
	var liveME []string
	for start := 0; ; start += 5 {
		page, _, _ := dpTypedQuery(t, s, 1, true, "Movie,Episode", start, 5, true)
		liveME = append(liveME, page...)
		if len(page) < 5 {
			break
		}
	}
	if !equalStrs(liveME, wantME) {
		t.Fatalf("Movie,Episode live %v want %v", liveME, wantME)
	}
	if hits := playedHeadHitsForTests(); hits != 0 {
		t.Fatalf("wantTotal=true 不应接管快路径: hits=%d", hits)
	}

	// 触发形态 Limit=1：已播头 g2011，快路径接管计数 +1。
	page, tot, hm := dpTypedQuery(t, s, 1, true, "Movie,Episode", 0, 1, false)
	if !equalStrs(page, []string{"g2011"}) || tot != 1 || !hm {
		t.Fatalf("Movie,Episode head: page %v total %d hasMore %v", page, tot, hm)
	}
	if hits := playedHeadHitsForTests(); hits != 1 {
		t.Fatalf("Movie,Episode 触发形态未接管快路径: hits=%d", hits)
	}

	// 已播段内页：start=1 limit=2 取 [4001, 2009]。
	page, tot, hm = dpTypedQuery(t, s, 1, true, "Movie,Episode", 1, 2, false)
	if !equalStrs(page, []string{"g4001", "g2009"}) || tot != 2 || !hm {
		t.Fatalf("Movie,Episode played page: page %v total %d hasMore %v", page, tot, hm)
	}
	if hits := playedHeadHitsForTests(); hits != 2 {
		t.Fatalf("Movie,Episode 已播段内页未接管快路径: hits=%d", hits)
	}

	// 未播段页：未播段快路径接管（按 item_id 升序），结果与 live 切片逐字一致。
	page, tot, hm = dpTypedQuery(t, s, 1, true, "Movie,Episode", 8, 2, false)
	if !equalStrs(page, wantME[8:]) || tot != 2 || hm {
		t.Fatalf("Movie,Episode unplayed page: page %v total %d hasMore %v", page, tot, hm)
	}
	if hits := playedHeadHitsForTests(); hits != 3 {
		t.Fatalf("未播段页未接管快路径: hits=%d", hits)
	}

	// 只要电影：已播主记录 g4001（同组播过的非主副本 4002 不提升），未播 g4003。
	// 已播组 2022 的同组主记录 4003 未播、却已并在 union 里，EXISTS 保守判假
	// 回落原分支（结果仍正确）；不强求此形态接管快路径。
	liveMovie, _, _ := dpTypedQuery(t, s, 1, true, "Movie", 0, 5, true)
	if !equalStrs(liveMovie, []string{"g4001", "g4003"}) {
		t.Fatalf("Movie live %v want [g4001 g4003]", liveMovie)
	}
	page, tot, hm = dpTypedQuery(t, s, 1, true, "Movie", 0, 1, false)
	if !equalStrs(page, []string{"g4001"}) || tot != 1 || !hm {
		t.Fatalf("Movie head: page %v total %d hasMore %v", page, tot, hm)
	}
	if hits := playedHeadHitsForTests(); hits != 3 {
		t.Fatalf("Movie 贴满回退形态不应增加接管计数: hits=%d", hits)
	}

	// 白名单外类型（Series）不接管快路径，结果仍与 live 一致。
	page, _, _ = dpTypedQuery(t, s, 1, true, "Series", 0, 1, false)
	liveSeries, _, _ := dpTypedQuery(t, s, 1, true, "Series", 0, 5, true)
	if len(page) != 1 || len(liveSeries) == 0 || page[0] != liveSeries[0] {
		t.Fatalf("Series head %v live %v", page, liveSeries)
	}
	if hits := playedHeadHitsForTests(); hits != 3 {
		t.Fatalf("Series 不应接管快路径: hits=%d", hits)
	}
}

func equalInt64s(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestPlayedDatePlayedHeadDirect 直接钉 helper 的页切分与回落条件
// （where 用字面条件、与调用方传入的占位符版等价）。
func TestPlayedDatePlayedHeadDirect(t *testing.T) {
	pool := projTestPool(t)
	projFixture(t, pool)
	dpPlayedFixture(t, pool)
	dpAllTypesExtraFixture(t, pool)
	s := projServer(t, pool, "", "")
	ctx := context.Background()
	where := `i.is_hidden = false AND i.deleted_at IS NULL AND i.merged_into_id IS NULL AND ((i.item_type IN ('movie','series','season','episode') AND i.has_identity IS TRUE) OR i.item_type NOT IN ('movie','series','season','episode'))`
	u1 := &User{ID: 1, IsStaff: true}
	ids, ok := s.playedDatePlayedHead(ctx, u1, where, nil, 0, 1)
	if !ok || !equalInt64s(ids, []int64{2011}) {
		t.Fatalf("head: ids %v ok %v", ids, ok)
	}
	ids, ok = s.playedDatePlayedHead(ctx, u1, where, nil, 1, 2)
	if !ok || !equalInt64s(ids, []int64{4001, 2009}) {
		t.Fatalf("played page: ids %v ok %v", ids, ok)
	}
	ids, ok = s.playedDatePlayedHead(ctx, u1, where, nil, 3, 1)
	if !ok || !equalInt64s(ids, []int64{2004}) {
		t.Fatalf("boundary page: ids %v ok %v", ids, ok)
	}
	// 恰贴满但段外无主记录（where 只剩已播头一行）：回落，
	// HasMore 不能凭空报 true。
	if _, ok := s.playedDatePlayedHead(ctx, u1, where+` AND i.id = 2011`, nil, 0, 1); ok {
		t.Fatalf("exact-fill with nothing beyond should fall back")
	}
	// 零已播用户：未播段快路径接管，头为最小 id 的组主记录 1001。
	if ids, ok := s.playedDatePlayedHead(ctx, &User{ID: 99, IsStaff: true}, where, nil, 0, 1); !ok || !equalInt64s(ids, []int64{1001}) {
		t.Fatalf("no-played user unplayed head: ids %v ok %v", ids, ok)
	}
}

// TestMaxWherePlaceholder 钉占位符扫描：只计 where 引用过的最大序号，
// 调用方 argBuilder 里 where 之外的参数不得带入查询（否则 PG 报 42P18）。
func TestMaxWherePlaceholder(t *testing.T) {
	cases := []struct {
		where string
		want  int
	}{
		{"i.is_hidden = false", 0},
		{"i.id = $1 AND i.library_id = $2", 2},
		{"i.guid = ANY($3) AND i.id = $1", 3},
		{"x = $12 AND y = $2", 12},
	}
	for _, c := range cases {
		if got := maxWherePlaceholder(c.where); got != c.want {
			t.Errorf("maxWherePlaceholder(%q) = %d, want %d", c.where, got, c.want)
		}
	}
}
