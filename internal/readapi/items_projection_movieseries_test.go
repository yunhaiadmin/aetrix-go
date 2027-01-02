package readapi

// C1 写侧影子＋影子对拍回归钉（投影程序 C 形态＋近 C 变体）：
//   - 形态判定：纯 C / 带 provider 过滤 / 带用户态过滤三类命中，
//     其余维度任一偏离不命中（对拍只观测、不切读路径）；
//   - 真库等价：投影对拍序列与 live 普通分支逐字相等，含
//     先过滤后去重的关键夹具（收藏/已播在非赢家副本上、
//     provider 只命中非赢家副本、货架门外行被 provider 命中）、
//     merge_same 关库、跨库同片、NULL/空 sort_name；
//   - 变异探针：投影行序被改坏对拍必须报差异；状态过期/计数
//     对不齐/库外活行必须报门控原因而不是差异。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），与
// items_projection_test 同口径。

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/itemproj"
)

func TestMovieSeriesShadowVariant(t *testing.T) {
	base := msShadowShape{
		explicitTypes: true,
		mappedTypes:   []string{"movie", "series"},
		recursive:     true,
		sortBy:        []string{"SortName"},
	}
	cases := []struct {
		name string
		mut  func(*msShadowShape)
		want string
		ok   bool
	}{
		{"pure explicit", func(s *msShadowShape) {}, "pure", true},
		{"pure default spelling", func(s *msShadowShape) {
			s.explicitTypes, s.mappedTypes, s.recursive = false, nil, false
		}, "pure", true},
		{"pure reversed types", func(s *msShadowShape) {
			s.mappedTypes = []string{"series", "movie", "movie"}
		}, "pure", true},
		{"provider", func(s *msShadowShape) { s.provider = true }, "provider", true},
		{"userfilter", func(s *msShadowShape) { s.userFilter = true }, "userfilter", true},
		{"provider+userfilter", func(s *msShadowShape) {
			s.provider, s.userFilter = true, true
		}, "provider+userfilter", true},
		{"parent", func(s *msShadowShape) { s.hasParent = true }, "", false},
		{"single type", func(s *msShadowShape) { s.mappedTypes = []string{"movie"} }, "", false},
		{"recursive no types", func(s *msShadowShape) {
			s.explicitTypes, s.mappedTypes = false, nil
		}, "", false},
		{"desc", func(s *msShadowShape) { s.desc = true }, "", false},
		{"multi sort", func(s *msShadowShape) {
			s.sortBy = []string{"SortName", "DateCreated"}
		}, "", false},
		{"other sort", func(s *msShadowShape) { s.sortBy = []string{"DateCreated"} }, "", false},
		{"search", func(s *msShadowShape) { s.search = "x" }, "", false},
		{"ids", func(s *msShadowShape) { s.hasIDs = true }, "", false},
		{"facet", func(s *msShadowShape) { s.facet = true }, "", false},
		{"exclude", func(s *msShadowShape) { s.exclude = true }, "", false},
		{"scoped", func(s *msShadowShape) { s.scoped = true }, "", false},
		{"dynamic", func(s *msShadowShape) { s.dynamic = true }, "", false},
	}
	for _, c := range cases {
		in := base
		c.mut(&in)
		got, ok := msShadowVariant(in)
		if ok != c.ok || got != c.want {
			t.Errorf("%s: msShadowVariant = (%q,%v), want (%q,%v)", c.name, got, ok, c.want, c.ok)
		}
	}
}

// msFixture 灌 C 家族等价夹具：库 2（merge_same 开）＋库 3（关）。
func msFixture(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	for _, stmt := range []string{
		"DROP TABLE IF EXISTS emby_movie_series_sort_projection",
		"DROP TABLE IF EXISTS emby_movie_series_projection_state",
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("drop %q: %v", stmt, err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO emby_libraries
		(id, guid, name, is_enabled, is_virtual, kind, sort_order, merge_same, enable_merge)
		VALUES (2, 'lib2-guid', '国产剧', true, false, '', 1, true, false),
		       (3, 'lib3-guid', '电影', true, false, '', 2, false, false)`); err != nil {
		t.Fatalf("libs: %v", err)
	}
	tr, fl := true, false
	type row struct {
		id, lib    int64
		typ, name  string
		sortName   *string
		year       *int64
		overview   *string
		poster     *string
		tmdb, imdb *string
		tvdb       *string
		hidden     bool
		identity   *bool
		merged     *int64
		deleted    bool
		announced  bool
	}
	rows := []row{
		// 组 A（tmdb t1）：赢家 101 带海报；副本 102 无海报、被收藏。
		{id: 101, lib: 2, typ: "movie", name: "甲片", sortName: sp("b"), year: ip(2020), tmdb: sp("t1"), poster: sp("/p.jpg"), identity: &tr},
		{id: 102, lib: 2, typ: "movie", name: "甲片", sortName: sp("a"), year: ip(2020), tmdb: sp("t1"), identity: &tr},
		// 组 B（tmdb t2）：赢家 103 带海报无 imdb；副本 104 只有 imdb。
		{id: 103, lib: 2, typ: "series", name: "乙剧", sortName: sp("c"), year: ip(2021), tmdb: sp("t2"), poster: sp("/p.jpg"), identity: &tr},
		{id: 104, lib: 2, typ: "series", name: "乙剧", sortName: sp("c"), year: ip(2021), tmdb: sp("t2"), imdb: sp("tt9"), identity: &tr},
		// 未绑定行：纯 C 不见，provider 等值命中（货架门关）可见，
		// HasAnyProviderId（货架门开）不见。
		{id: 105, lib: 2, typ: "movie", name: "丙片", sortName: sp("d"), tmdb: sp("t3"), identity: &fl},
		// 已绑定但无任何 provider id：纯 C 可见，HasAnyProviderId 不见。
		{id: 106, lib: 2, typ: "movie", name: "丁片", sortName: sp("e"), identity: &tr},
		// 组 C（名+年键）：赢家 107 已播；副本 108 未播可续播。
		{id: 107, lib: 2, typ: "movie", name: "戊片", sortName: sp("f"), year: ip(2019), poster: sp("/p.jpg"), identity: &tr},
		{id: 108, lib: 2, typ: "movie", name: "戊片", sortName: sp("f"), year: ip(2019), identity: &tr},
		// NULL / 空 sort_name 排序尾巴。
		{id: 109, lib: 2, typ: "movie", name: "己片", sortName: nil, tmdb: sp("t9"), identity: &tr},
		{id: 110, lib: 2, typ: "movie", name: "庚片", sortName: sp(""), tmdb: sp("t10"), identity: &tr},
		// 首字母序与全拼序错位夹具（sort_name 是首字母缩写）：
		// 新精武门 xjwm 应排在 陆小凤传奇 lxfcq 之后。
		{id: 111, lib: 2, typ: "movie", name: "新精武门", sortName: sp("xjwm"), tmdb: sp("t11"), identity: &tr},
		{id: 112, lib: 2, typ: "movie", name: "陆小凤传奇", sortName: sp("lxfcq"), tmdb: sp("t12"), identity: &tr},
		// 合并/隐藏/软删/占位行：任何形态都不见（合并行带收藏与
		// 独有 provider 也不许漏出）。
		{id: 113, lib: 2, typ: "movie", name: "辛片", sortName: sp("g"), tmdb: sp("t13"), imdb: sp("tt13"), merged: ip(101), identity: &tr},
		{id: 114, lib: 2, typ: "movie", name: "壬片", sortName: sp("h"), tmdb: sp("t14"), hidden: true, identity: &tr},
		{id: 115, lib: 2, typ: "movie", name: "癸片", sortName: sp("i"), tmdb: sp("t15"), identity: &tr, deleted: true},
		{id: 116, lib: 2, typ: "series", name: "子剧", sortName: sp("j"), tmdb: sp("t16"), identity: &tr, announced: true},
		// 库 3（merge_same 关）：同 tmdb 双副本全保留；与库 2 同片
		// 跨库不去重（t1 在库 3 另成一组）。
		{id: 201, lib: 3, typ: "movie", name: "甲片", sortName: sp("b"), year: ip(2020), tmdb: sp("t1"), identity: &tr},
		{id: 202, lib: 3, typ: "movie", name: "丑片", sortName: sp("k"), tmdb: sp("t20"), identity: &tr},
		{id: 203, lib: 3, typ: "movie", name: "丑片", sortName: sp("k"), tmdb: sp("t20"), identity: &tr},
		{id: 204, lib: 3, typ: "movie", name: "寅片", sortName: sp("l"), tmdb: sp("t21"), tvdb: sp("tv21"), identity: &fl},
	}
	for _, r := range rows {
		deletedAt := "NULL"
		if r.deleted {
			deletedAt = "now()"
		}
		_, err := pool.Exec(ctx, fmt.Sprintf(`
			INSERT INTO emby_items
			(id, guid, library_id, item_type, name, sort_name, production_year,
			 overview, poster_path, tmdb_id, imdb_id, tvdb_id, is_hidden,
			 has_identity, merged_into_id, deleted_at, is_announced)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13,
			 $14, $15, %s, $16)`, deletedAt),
			r.id, fmt.Sprintf("g%d", r.id), r.lib, r.typ, r.name, r.sortName,
			r.year, r.overview, r.poster, r.tmdb, r.imdb, r.tvdb, r.hidden,
			r.identity, r.merged, r.announced)
		if err != nil {
			t.Fatalf("insert %d: %v", r.id, err)
		}
	}
	// UMD：102 收藏；107 已播；108 可续播；113（合并行）收藏。
	if _, err := pool.Exec(ctx, `INSERT INTO emby_user_media_data
		(id, user_id, item_id, playback_position_ticks, played, is_favorite)
		VALUES (1, 1, 102, 0, false, true),
		       (2, 1, 107, 0, true, false),
		       (3, 1, 108, 500, false, false),
		       (4, 1, 113, 0, false, true)`); err != nil {
		t.Fatalf("umd: %v", err)
	}
}

// msLiveSequence 跑 live 普通分支全序列（Limit=2 分页拼合）＋总数。
func msLiveSequence(t *testing.T, s *Server, query string) ([]int64, int64) {
	t.Helper()
	var all []int64
	var total int64 = -1
	for start := 0; ; start += 2 {
		url := "/Items?" + query + "&Limit=2&StartIndex=" + strconv.Itoa(start)
		req := httptest.NewRequest("GET", url, nil)
		res, herr := s.queryItems(context.Background(), req, &User{ID: 1, IsStaff: true})
		if herr != nil {
			t.Fatalf("queryItems %s: %v", url, herr)
		}
		if total < 0 {
			total, _ = res["TotalRecordCount"].(int64)
		}
		items, _ := res["Items"].([]any)
		if len(items) == 0 {
			break
		}
		for _, it := range items {
			dto, _ := it.(M)
			g, _ := dto["Id"].(string)
			id, err := strconv.ParseInt(strings.TrimPrefix(g, "g"), 10, 64)
			if err != nil {
				t.Fatalf("guid %q: %v", g, err)
			}
			all = append(all, id)
		}
		if int64(len(all)) >= total {
			break
		}
	}
	if int64(len(all)) != total {
		t.Fatalf("live sequence len %d != total %d (%s)", len(all), total, query)
	}
	return all, total
}

func TestMovieSeriesShadowEquivalence(t *testing.T) {
	pool := projTestPool(t)
	msFixture(t, pool)
	ctx := context.Background()
	if _, err := itemproj.NewPgStore(pool).Rebuild(ctx, true); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	s := projServer(t, pool, "2,3", "1")
	// C2 翻闸后纯 C 请求走投影分支；live 参照须用白名单空
	// 的服务器强制普通分支，否则变异探针的参照会被投影污染。
	liveSrv := projServer(t, pool, "", "1")

	cases := []struct {
		name   string
		query  string
		params msShadowParams
	}{
		{"pure explicit", "Recursive=true&IncludeItemTypes=Movie,Series&SortBy=SortName",
			msShadowParams{variant: "pure", userID: 1, shelfEffective: true}},
		{"pure default", "SortBy=SortName",
			msShadowParams{variant: "pure", userID: 1, shelfEffective: true}},
		{"provider tmdb winner group", "Recursive=true&IncludeItemTypes=Movie,Series&SortBy=SortName&AnyProviderIdEquals=tmdb.t1",
			msShadowParams{variant: "provider", userID: 1, shelfEffective: false,
				prov: []providerCond{{col: "tmdb_id", val: "t1"}}}},
		{"provider imdb non-winner copy", "Recursive=true&IncludeItemTypes=Movie,Series&SortBy=SortName&AnyProviderIdEquals=imdb.tt9",
			msShadowParams{variant: "provider", userID: 1, shelfEffective: false,
				prov: []providerCond{{col: "imdb_id", val: "tt9"}}}},
		{"provider unbound row", "Recursive=true&IncludeItemTypes=Movie,Series&SortBy=SortName&AnyProviderIdEquals=tmdb.t3",
			msShadowParams{variant: "provider", userID: 1, shelfEffective: false,
				prov: []providerCond{{col: "tmdb_id", val: "t3"}}}},
		{"provider tvdb merge-off unbound", "Recursive=true&IncludeItemTypes=Movie,Series&SortBy=SortName&AnyProviderIdEquals=tvdb.tv21",
			msShadowParams{variant: "provider", userID: 1, shelfEffective: false,
				prov: []providerCond{{col: "tvdb_id", val: "tv21"}}}},
		{"provider merged row only", "Recursive=true&IncludeItemTypes=Movie,Series&SortBy=SortName&AnyProviderIdEquals=imdb.tt13",
			msShadowParams{variant: "provider", userID: 1, shelfEffective: false,
				prov: []providerCond{{col: "imdb_id", val: "tt13"}}}},
		{"has any provider", "Recursive=true&IncludeItemTypes=Movie,Series&SortBy=SortName&HasAnyProviderId=true",
			msShadowParams{variant: "provider", userID: 1, shelfEffective: true, hasAnyProvider: true}},
		{"favorite on copy", "Recursive=true&IncludeItemTypes=Movie,Series&SortBy=SortName&Filters=IsFavorite",
			msShadowParams{variant: "userfilter", userID: 1, shelfEffective: true,
				filters: map[string]bool{"isfavorite": true}}},
		{"played", "Recursive=true&IncludeItemTypes=Movie,Series&SortBy=SortName&Filters=IsPlayed",
			msShadowParams{variant: "userfilter", userID: 1, shelfEffective: true,
				filters: map[string]bool{"isplayed": true}}},
		{"unplayed winner played copy not", "Recursive=true&IncludeItemTypes=Movie,Series&SortBy=SortName&Filters=IsUnplayed",
			msShadowParams{variant: "userfilter", userID: 1, shelfEffective: true,
				filters: map[string]bool{"isunplayed": true}}},
		{"resumable on copy", "Recursive=true&IncludeItemTypes=Movie,Series&SortBy=SortName&Filters=IsResumable",
			msShadowParams{variant: "userfilter", userID: 1, shelfEffective: true,
				filters: map[string]bool{"isresumable": true}}},
	}
	for _, c := range cases {
		live, _ := msLiveSequence(t, liveSrv, c.query)
		p := c.params
		p.liveIDs = live
		res := s.shadowMovieSeries(ctx, p)
		if res.Gate != "" {
			t.Errorf("%s: gate = %q, want compare (live %v)", c.name, res.Gate, live)
			continue
		}
		if !res.Match {
			t.Errorf("%s: shadow mismatch live=%v proj_n=%d first_diff=%d live_id=%d proj_id=%d",
				c.name, live, res.ProjN, res.FirstDiff, res.LiveID, res.ProjID)
		}
		if res.ProjN != len(live) {
			t.Errorf("%s: proj_n=%d live_n=%d", c.name, res.ProjN, len(live))
		}
	}

	// 变异探针 1：改坏赢家 sort_name → 序差异必须被对拍抓住。
	if _, err := pool.Exec(ctx, `UPDATE emby_movie_series_sort_projection
		SET sort_name = 'zzzz' WHERE item_id = 110`); err != nil {
		t.Fatalf("mutate sort_name: %v", err)
	}
	live, _ := msLiveSequence(t, liveSrv, "Recursive=true&IncludeItemTypes=Movie,Series&SortBy=SortName")
	res := s.shadowMovieSeries(ctx, msShadowParams{
		variant: "pure", userID: 1, shelfEffective: true, liveIDs: live})
	if res.Gate != "" || res.Match {
		t.Fatalf("mutated order must diff, got %+v", res)
	}
	if _, err := itemproj.NewPgStore(pool).Rebuild(ctx, true); err != nil {
		t.Fatalf("rebuild after mutation: %v", err)
	}
	res = s.shadowMovieSeries(ctx, msShadowParams{
		variant: "pure", userID: 1, shelfEffective: true, liveIDs: live})
	if res.Gate != "" || !res.Match {
		t.Fatalf("after rebuild must match again, got %+v", res)
	}

	// 变异探针 2：删投影行 → 计数门（不是差异）。
	if _, err := pool.Exec(ctx, `DELETE FROM emby_movie_series_sort_projection
		WHERE item_id = 110`); err != nil {
		t.Fatalf("delete row: %v", err)
	}
	res = s.shadowMovieSeries(ctx, msShadowParams{
		variant: "pure", userID: 1, shelfEffective: true, liveIDs: live})
	if res.Gate != "count_mismatch" {
		t.Fatalf("deleted row gate = %q, want count_mismatch (%+v)", res.Gate, res)
	}
	if _, err := itemproj.NewPgStore(pool).Rebuild(ctx, true); err != nil {
		t.Fatalf("rebuild after delete: %v", err)
	}

	// 变异探针 3：状态过期 → stale 门。
	if _, err := pool.Exec(ctx, `UPDATE emby_movie_series_projection_state
		SET computed_at = computed_at - interval '2 hours'`); err != nil {
		t.Fatalf("age state: %v", err)
	}
	res = s.shadowMovieSeries(ctx, msShadowParams{
		variant: "pure", userID: 1, shelfEffective: true, liveIDs: live})
	if res.Gate != "stale" {
		t.Fatalf("stale gate = %q, want stale (%+v)", res.Gate, res)
	}
	if _, err := itemproj.NewPgStore(pool).Rebuild(ctx, true); err != nil {
		t.Fatalf("rebuild after stale: %v", err)
	}

	// 变异探针 4：merge_same 开关拨动未重建 → merge_same_changed 门。
	if _, err := pool.Exec(ctx, `UPDATE emby_libraries SET merge_same = true WHERE id = 3`); err != nil {
		t.Fatalf("toggle merge_same: %v", err)
	}
	res = s.shadowMovieSeries(ctx, msShadowParams{
		variant: "pure", userID: 1, shelfEffective: true, liveIDs: live})
	if res.Gate != "merge_same_changed" {
		t.Fatalf("merge_same gate = %q, want merge_same_changed (%+v)", res.Gate, res)
	}
	if _, err := pool.Exec(ctx, `UPDATE emby_libraries SET merge_same = false WHERE id = 3`); err != nil {
		t.Fatalf("restore merge_same: %v", err)
	}

	// 库外活行（禁用库）：live 全库含它，投影不含 → outside 门。
	if _, err := pool.Exec(ctx, `INSERT INTO emby_libraries
		(id, guid, name, is_enabled, is_virtual, kind, sort_order, merge_same, enable_merge)
		VALUES (4, 'lib4-guid', '禁用库', false, false, '', 3, true, false)`); err != nil {
		t.Fatalf("lib4: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO emby_items
		(id, guid, library_id, item_type, name, sort_name, tmdb_id, has_identity)
		VALUES (401, 'g401', 4, 'movie', '卯片', 'm', 't40', true)`); err != nil {
		t.Fatalf("outside item: %v", err)
	}
	res = s.shadowMovieSeries(ctx, msShadowParams{
		variant: "pure", userID: 1, shelfEffective: true, liveIDs: live})
	if res.Gate != "outside" {
		t.Fatalf("outside gate = %q, want outside (%+v)", res.Gate, res)
	}
}

// TestSyntheticPureShadowClaim 钉合成 pure 采样的限频认领：
// 真实流量无 pure 形态（2026-12-19 生产实证：账本 440 条
// pure=0、普通分支形态日志 pure=0），靠搭 C 家族流量便车
// 定向合成；认领必须限频，绝不给主链路添堵。
func TestSyntheticPureShadowClaim(t *testing.T) {
	s := &Server{}
	t0 := time.Unix(1700000000, 0)
	if !s.claimSyntheticPure(t0) {
		t.Fatal("first claim must succeed")
	}
	if s.claimSyntheticPure(t0.Add(time.Second)) {
		t.Fatal("second claim inside interval must fail")
	}
	if s.claimSyntheticPure(t0.Add(msShadowPureInterval - time.Second)) {
		t.Fatal("claim just before interval must fail")
	}
	if !s.claimSyntheticPure(t0.Add(msShadowPureInterval)) {
		t.Fatal("claim at interval boundary must succeed")
	}
}

// TestSyntheticPureShadowEquivalence 真库：合成 pure 的 live
// 序列必须与普通分支 pure 请求全序列逐字相等，且对拍结论
// 为 match（合成口径漂移即红）。
func TestSyntheticPureShadowEquivalence(t *testing.T) {
	pool := projTestPool(t)
	msFixture(t, pool)
	ctx := context.Background()
	if _, err := itemproj.NewPgStore(pool).Rebuild(ctx, true); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	s := projServer(t, pool, "2,3", "1")
	liveSrv := projServer(t, pool, "", "1")

	live, _ := msLiveSequence(t, liveSrv, "Recursive=true&IncludeItemTypes=Movie,Series&SortBy=SortName")
	synth, err := s.livePureMovieSeriesIDs(ctx)
	if err != nil {
		t.Fatalf("livePureMovieSeriesIDs: %v", err)
	}
	if len(synth) != len(live) {
		t.Fatalf("synthetic live len %d != live len %d (%v vs %v)", len(synth), len(live), synth, live)
	}
	for i := range live {
		if synth[i] != live[i] {
			t.Fatalf("synthetic live[%d]=%d != live %d (%v vs %v)", i, synth[i], live[i], synth, live)
		}
	}
	res, err := s.syntheticPureShadow(ctx)
	if err != nil {
		t.Fatalf("syntheticPureShadow: %v", err)
	}
	if res.Gate != "" || !res.Match || res.LiveN != len(live) || res.ProjN != len(live) {
		t.Fatalf("synthetic shadow = %+v, want match live_n=%d", res, len(live))
	}
}

// TestMovieSeriesC2CutoverEquivalence 真库钉 C2 翻闸（计划
// §7）：纯 C 两种拼写的投影页序/总数/hasMore 与普通分支
// （白名单空强制 live）逐字相等；分支条件反例不命中 C
// （投影序被改坏时反例结果不变、纯 C 结果随之变化，证明
// 命中与否）；门不过（过期/计数/货架门模式/merge_same/
// 库外活行）与清白名单（回滚演练）一律回落 live、结果
// 不变。
func TestMovieSeriesC2CutoverEquivalence(t *testing.T) {
	pool := projTestPool(t)
	msFixture(t, pool)
	ctx := context.Background()
	if _, err := itemproj.NewPgStore(pool).Rebuild(ctx, true); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	s := projServer(t, pool, "2,3", "1")
	liveSrv := projServer(t, pool, "", "1")

	pureQueries := []string{
		"Recursive=true&IncludeItemTypes=Movie,Series&SortBy=SortName",
		"Recursive=true&IncludeItemTypes=Series,Movie&SortBy=SortName&SortOrder=Ascending",
		"SortBy=SortName", // 缺省拼写：无 Recursive 无显式类型
		"",                // SortBy 缺省即 SortName
	}
	var liveSeq []int64
	var liveTotal int64
	for i, q := range pureQueries {
		seq, total := msLiveSequence(t, s, q)
		ref, refTotal := msLiveSequence(t, liveSrv, q)
		if total != refTotal || len(seq) != len(ref) {
			t.Fatalf("pure[%d] %q: proj total=%d len=%d, live total=%d len=%d",
				i, q, total, len(seq), refTotal, len(ref))
		}
		for j := range ref {
			if seq[j] != ref[j] {
				t.Fatalf("pure[%d] %q: seq[%d]=%d live=%d (%v vs %v)",
					i, q, j, seq[j], ref[j], seq, ref)
			}
		}
		if i == 0 {
			liveSeq, liveTotal = ref, refTotal
		}
	}

	// 总数与 hasMore 边界（直查取页函数）：start=0/总数/超
	// 总数、limit=1/超总数、wantTotal 真/假两档。
	n := int(liveTotal)
	bounds := []struct{ start, limit int }{
		{0, 1}, {0, n}, {0, n + 10}, {n - 1, 2}, {n, 2}, {n + 5, 2}, {1, 2},
	}
	for _, bd := range bounds {
		for _, wantTotal := range []bool{true, false} {
			page, total, hasMore, ok := s.projectionMovieSeriesPage(ctx, bd.start, bd.limit, wantTotal)
			if !ok {
				t.Fatalf("page start=%d limit=%d wantTotal=%v: gate closed", bd.start, bd.limit, wantTotal)
			}
			want := pageSlice(liveSeq, bd.start, bd.limit)
			if len(page) != len(want) {
				t.Fatalf("page start=%d limit=%d wantTotal=%v: len=%d want %d",
					bd.start, bd.limit, wantTotal, len(page), len(want))
			}
			for j := range want {
				if page[j] != want[j] {
					t.Fatalf("page start=%d limit=%d: page[%d]=%d want %d",
						bd.start, bd.limit, j, page[j], want[j])
				}
			}
			if wantTotal {
				if total != liveTotal || hasMore != nil {
					t.Fatalf("wantTotal page: total=%d hasMore=%v, want %d/nil", total, hasMore, liveTotal)
				}
			} else {
				wantHM := bd.start+bd.limit < n
				if total != int64(len(want)) || hasMore == nil || *hasMore != wantHM {
					t.Fatalf("!wantTotal page start=%d limit=%d: total=%d hasMore=%v, want %d/%v",
						bd.start, bd.limit, total, hasMore, len(want), wantHM)
				}
			}
		}
	}

	// 分支条件反例：先改坏投影赢家序（110 空 sort_name 改
	// zzzz，纯 C 页序必变），反例形态结果须与 live 参照
	// 逐字相等（证明没命中 C 分支）。
	if _, err := pool.Exec(ctx, `UPDATE emby_movie_series_sort_projection
		SET sort_name = 'zzzz' WHERE item_id = 110`); err != nil {
		t.Fatalf("mutate sort_name: %v", err)
	}
	mutSeq, _ := msLiveSequence(t, s, pureQueries[0])
	same := len(mutSeq) == len(liveSeq)
	if same {
		for j := range liveSeq {
			if mutSeq[j] != liveSeq[j] {
				same = false
				break
			}
		}
	}
	if same {
		t.Fatalf("mutated projection must change pure C sequence (branch not taken?)")
	}
	counterexamples := []string{
		"Recursive=true&IncludeItemTypes=Movie,Series&SortBy=SortName&SortOrder=Descending",
		"Recursive=true&IncludeItemTypes=Movie&SortBy=SortName",
		"Recursive=true&SortBy=SortName",
		"Recursive=true&IncludeItemTypes=Movie,Series&SortBy=DateCreated",
		"Recursive=true&IncludeItemTypes=Movie,Series&SortBy=SortName&ExcludeItemTypes=Series",
		"Recursive=true&IncludeItemTypes=Movie,Series&SortBy=SortName&Filters=IsFavorite",
		"Recursive=true&IncludeItemTypes=Movie,Series&SortBy=SortName&HasAnyProviderId=true",
		"Recursive=true&IncludeItemTypes=Movie,Series&SortBy=SortName&AnyProviderIdEquals=tmdb.t1",
		"ParentId=lib2-guid&Recursive=true&IncludeItemTypes=Movie,Series&SortBy=SortName",
	}
	for _, q := range counterexamples {
		got, gotTotal := msLiveSequence(t, s, q)
		ref, refTotal := msLiveSequence(t, liveSrv, q)
		if gotTotal != refTotal || len(got) != len(ref) {
			t.Fatalf("counterexample %q: total=%d len=%d, live %d/%d", q, gotTotal, len(got), refTotal, len(ref))
		}
		for j := range ref {
			if got[j] != ref[j] {
				t.Fatalf("counterexample %q hit C branch: seq[%d]=%d live=%d", q, j, got[j], ref[j])
			}
		}
	}
	if _, err := itemproj.NewPgStore(pool).Rebuild(ctx, true); err != nil {
		t.Fatalf("rebuild after mutation: %v", err)
	}

	// 门不过一律回落 live 且结果不变（逐项变异后恢复）。
	assertFallback := func(name string) {
		t.Helper()
		if _, _, _, ok := s.projectionMovieSeriesPage(ctx, 0, 2, true); ok {
			t.Fatalf("%s: gate must close", name)
		}
		seq, total := msLiveSequence(t, s, pureQueries[0])
		if total != liveTotal || len(seq) != len(liveSeq) {
			t.Fatalf("%s: fallback total=%d len=%d, want %d/%d", name, total, len(seq), liveTotal, len(liveSeq))
		}
		for j := range liveSeq {
			if seq[j] != liveSeq[j] {
				t.Fatalf("%s: fallback seq[%d]=%d want %d", name, j, seq[j], liveSeq[j])
			}
		}
	}
	rebuild := func(name string) {
		t.Helper()
		if _, err := itemproj.NewPgStore(pool).Rebuild(ctx, true); err != nil {
			t.Fatalf("rebuild after %s: %v", name, err)
		}
	}
	// 状态过期。
	if _, err := pool.Exec(ctx, `UPDATE emby_movie_series_projection_state
		SET computed_at = computed_at - interval '2 hours'`); err != nil {
		t.Fatalf("age state: %v", err)
	}
	assertFallback("stale")
	rebuild("stale")
	// 删投影行 → 计数对不齐。
	if _, err := pool.Exec(ctx, `DELETE FROM emby_movie_series_sort_projection
		WHERE item_id = 110`); err != nil {
		t.Fatalf("delete row: %v", err)
	}
	assertFallback("count_mismatch")
	rebuild("count_mismatch")
	// 货架门构建模式不一致（is_winner 是另一模式选的）。
	if _, err := pool.Exec(ctx, `UPDATE emby_movie_series_projection_state
		SET shelf_gate = false`); err != nil {
		t.Fatalf("flip shelf_gate: %v", err)
	}
	assertFallback("shelf_gate_changed")
	rebuild("shelf_gate_changed")
	// merge_same 开关拨动未重建。
	if _, err := pool.Exec(ctx, `UPDATE emby_libraries SET merge_same = true WHERE id = 3`); err != nil {
		t.Fatalf("toggle merge_same: %v", err)
	}
	assertFallback("merge_same_changed")
	if _, err := pool.Exec(ctx, `UPDATE emby_libraries SET merge_same = false WHERE id = 3`); err != nil {
		t.Fatalf("restore merge_same: %v", err)
	}
	// 库外活行（禁用库）：回落且 live 结果含该行（总数 +1）。
	if _, err := pool.Exec(ctx, `INSERT INTO emby_libraries
		(id, guid, name, is_enabled, is_virtual, kind, sort_order, merge_same, enable_merge)
		VALUES (4, 'lib4-guid', '禁用库', false, false, '', 3, true, false)`); err != nil {
		t.Fatalf("lib4: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO emby_items
		(id, guid, library_id, item_type, name, sort_name, tmdb_id, has_identity)
		VALUES (401, 'g401', 4, 'movie', '卯片', 'm', 't40', true)`); err != nil {
		t.Fatalf("outside item: %v", err)
	}
	if _, _, _, ok := s.projectionMovieSeriesPage(ctx, 0, 2, true); ok {
		t.Fatalf("outside: gate must close")
	}
	// 新服务器避开去重缓存（旧服务器缓存的是库外行插入前
	// 的序列，TTL 内回落结果本就滞后，与 C 分支无关）。
	seq, total := msLiveSequence(t, projServer(t, pool, "2,3", "1"), pureQueries[0])
	if total != liveTotal+1 || len(seq) != len(liveSeq)+1 {
		t.Fatalf("outside fallback must include outside row: total=%d len=%d", total, len(seq))
	}
	if _, err := pool.Exec(ctx, `DELETE FROM emby_items WHERE id = 401`); err != nil {
		t.Fatalf("delete outside item: %v", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM emby_libraries WHERE id = 4`); err != nil {
		t.Fatalf("delete lib4: %v", err)
	}

	// 回滚演练：清白名单即全关、回落 live、结果不变。
	rollbackSrv := projServer(t, pool, "", "1")
	if _, _, _, ok := rollbackSrv.projectionMovieSeriesPage(ctx, 0, 2, true); ok {
		t.Fatalf("cleared whitelist must close C branch")
	}
	seq, total = msLiveSequence(t, rollbackSrv, pureQueries[0])
	if total != liveTotal || len(seq) != len(liveSeq) {
		t.Fatalf("rollback sequence mismatch: total=%d len=%d", total, len(seq))
	}
	for j := range liveSeq {
		if seq[j] != liveSeq[j] {
			t.Fatalf("rollback seq[%d]=%d want %d", j, seq[j], liveSeq[j])
		}
	}
	// 白名单只覆盖部分库同样回落。
	partialSrv := projServer(t, pool, "2", "1")
	if _, _, _, ok := partialSrv.projectionMovieSeriesPage(ctx, 0, 2, true); ok {
		t.Fatalf("partial whitelist must close C branch")
	}
}
