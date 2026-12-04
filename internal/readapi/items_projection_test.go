package readapi

// 剧集投影读法（后端长期优化第二步）回归钉：
//   - 投影页与 live 两段式在同一 fixture 下的 A 形态（普通库
//     ParentId＋Recursive＋IncludeItemTypes=Episode＋SortBy=
//     SortName）逐页 item id 序列与 TotalRecordCount 逐字相等，
//     含跨页、merge_same 关库、货架门开/关两模式；
//   - 投影过期/模式不一致时回落 live 且结果不变；
//   - 工人写入的分组键/剧名键/季集号物化正确。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），与
// items_perf_test 同口径。

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/itemproj"
)

func TestParseProjectionLibraries(t *testing.T) {
	cases := []struct {
		raw  string
		want map[int64]bool
	}{
		{"", map[int64]bool{}},
		{"2", map[int64]bool{2: true}},
		{"2, 3,,x,04", map[int64]bool{2: true, 3: true, 4: true}},
	}
	for _, c := range cases {
		got := parseProjectionLibraries(c.raw)
		if len(got) != len(c.want) {
			t.Fatalf("parseProjectionLibraries(%q) = %v, want %v", c.raw, got, c.want)
		}
		for k := range c.want {
			if !got[k] {
				t.Fatalf("parseProjectionLibraries(%q) = %v, want %v", c.raw, got, c.want)
			}
		}
	}
}

const projTestLibDDL = `
CREATE TABLE emby_libraries (
	id bigint PRIMARY KEY, guid text, name text, collection_type text,
	is_enabled boolean, is_virtual boolean, platform text, kind text,
	cover_path text, cover_template text, cover_title text,
	cover_subtitle text, item_count bigint, sort_order bigint,
	merge_same boolean, enable_merge boolean, created_at timestamptz)`

const projTestAuxDDL = `
CREATE TABLE emby_item_sort_projection (
	item_id bigint PRIMARY KEY, library_id bigint, title_key text,
	year_key bigint, computed_at timestamp);
CREATE TABLE emby_user_media_data (
	id bigint PRIMARY KEY, user_id bigint, item_id bigint,
	playback_position_ticks bigint, max_position_ticks bigint,
	play_count bigint, played boolean, is_favorite boolean,
	hide_from_resume boolean, last_played_at timestamptz,
	updated_at timestamptz);
CREATE TABLE emby_people (
	id bigint PRIMARY KEY, item_id bigint, name text, role text,
	image text, sort_order bigint, person_tmdb_id text);
CREATE TABLE system_configs (key text PRIMARY KEY, value text);
CREATE TABLE server_realms (
	id bigint PRIMARY KEY, is_active boolean, allow_download boolean);`

func projTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	for _, stmt := range []string{
		"DROP TABLE IF EXISTS emby_episode_sort_projection",
		"DROP TABLE IF EXISTS emby_episode_projection_state",
		"DROP TABLE IF EXISTS emby_item_sort_projection",
		"DROP TABLE IF EXISTS emby_user_media_data",
		"DROP TABLE IF EXISTS emby_people",
		"DROP TABLE IF EXISTS system_configs",
		"DROP TABLE IF EXISTS server_realms",
		"DROP TABLE IF EXISTS emby_libraries",
		"DROP TABLE IF EXISTS emby_items",
		latestTestItemsDDL, projTestLibDDL, projTestAuxDDL,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("setup %q: %v", stmt, err)
		}
	}
	return pool
}

// projFixture 灌 A 形态等价 fixture：库 2（merge_same 开）含
// 同组多副本/货架门外副本/合并/隐藏/软删/无剧/空 sort_name 集；
// 库 3（merge_same 关）含同组双副本（应全保留）。
func projFixture(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	libs := `INSERT INTO emby_libraries
		(id, guid, name, is_enabled, is_virtual, kind, sort_order, merge_same, enable_merge)
		VALUES (2, 'lib2-guid', '国产剧', true, false, '', 1, true, false),
		       (3, 'lib3-guid', '电影', true, false, '', 2, false, false)`
	if _, err := pool.Exec(ctx, libs); err != nil {
		t.Fatalf("libs: %v", err)
	}
	type row struct {
		id, lib        int64
		typ, name      string
		sortName       *string
		year           *int64
		overview       *string
		poster         *string
		series, parent *int64
		season, ep     *int64
		tmdb           *string
		hidden         bool
		identity       *bool
		merged         *int64
		deleted        bool
	}
	tr, fl := true, false
	rows := []row{
		// series
		{id: 1001, lib: 2, typ: "series", name: "三体", sortName: sp("santi"), year: ip(2023), tmdb: sp("s1tmdb"), identity: &tr},
		{id: 1002, lib: 2, typ: "series", name: "狂飙", sortName: sp("kuangbiao"), year: ip(2023), identity: &tr},
		{id: 1003, lib: 2, typ: "series", name: "无身份剧", sortName: sp("wushenfenju"), tmdb: sp("s3tmdb"), identity: &fl},
		{id: 1004, lib: 3, typ: "series", name: "四海", sortName: sp("sihai"), tmdb: sp("s4tmdb"), identity: &tr},
		// seasons
		{id: 5001, lib: 2, typ: "season", name: "第 1 季", series: ip(1001), season: ip(1), identity: &tr},
		{id: 5002, lib: 2, typ: "season", name: "第 2 季", series: ip(1001), season: ip(2), identity: &tr},
		{id: 5003, lib: 2, typ: "season", name: "第 1 季", series: ip(1002), season: ip(1), identity: &tr},
		{id: 5004, lib: 2, typ: "season", name: "第 1 季", series: ip(1003), season: ip(1), identity: &fl},
		{id: 5005, lib: 3, typ: "season", name: "第 1 季", series: ip(1004), season: ip(1), identity: &tr},
		// 库 2 episodes
		{id: 2001, lib: 2, typ: "episode", name: "第1集", sortName: sp("a01"), series: ip(1001), parent: ip(5001), season: ip(1), ep: ip(1), tmdb: sp("e1"), overview: sp("简介一"), poster: sp("/p.jpg"), identity: &tr},
		{id: 2002, lib: 2, typ: "episode", name: "第1集", sortName: sp("a01"), series: ip(1001), parent: ip(5001), season: ip(1), ep: ip(1), tmdb: sp("e1"), overview: sp("简介一"), identity: &tr},
		{id: 2003, lib: 2, typ: "episode", name: "第1集", sortName: sp("a01"), series: ip(1001), parent: ip(5001), season: ip(1), ep: ip(1), identity: &tr},
		{id: 2004, lib: 2, typ: "episode", name: "第2集", sortName: sp("a02"), series: ip(1001), parent: ip(5001), season: ip(1), ep: ip(2), identity: &tr},
		{id: 2005, lib: 2, typ: "episode", name: "第2集", sortName: sp("a02"), series: ip(1001), parent: ip(5001), season: ip(1), ep: ip(2), poster: sp("/p2.jpg"), identity: &fl},
		{id: 2006, lib: 2, typ: "episode", name: "第3集", sortName: sp("a03"), series: ip(1001), parent: ip(5001), season: ip(1), ep: ip(3), merged: ip(2004), identity: &tr},
		{id: 2007, lib: 2, typ: "episode", name: "第4集", sortName: sp("a04"), series: ip(1001), parent: ip(5001), season: ip(1), ep: ip(4), hidden: true, identity: &tr},
		{id: 2008, lib: 2, typ: "episode", name: "第5集", sortName: sp("a05"), series: ip(1001), parent: ip(5001), season: ip(1), ep: ip(5), identity: &tr, deleted: true},
		{id: 2009, lib: 2, typ: "episode", name: "第1集", sortName: sp("b01"), series: ip(1002), parent: ip(5003), season: ip(1), ep: ip(1), identity: &tr},
		{id: 2010, lib: 2, typ: "episode", name: "第1集", sortName: sp("a03"), series: ip(1003), parent: ip(5004), season: ip(1), ep: ip(1), identity: &fl},
		{id: 2011, lib: 2, typ: "episode", name: "散集", sortName: sp("c01"), identity: &tr},
		{id: 2012, lib: 2, typ: "episode", name: "季首", sortName: nil, series: ip(1001), parent: ip(5002), season: ip(2), ep: ip(1), identity: &tr},
		// 库 3 episodes（merge_same 关：同组全保留）
		{id: 3001, lib: 3, typ: "episode", name: "第1集", sortName: sp("a01"), series: ip(1004), parent: ip(5005), season: ip(1), ep: ip(1), identity: &tr},
		{id: 3002, lib: 3, typ: "episode", name: "第1集", sortName: sp("a01"), series: ip(1004), parent: ip(5005), season: ip(1), ep: ip(1), identity: &tr},
		{id: 3003, lib: 3, typ: "episode", name: "第2集", sortName: sp("a02"), series: ip(1004), parent: ip(5005), season: ip(1), ep: ip(2), identity: &tr},
	}
	for _, r := range rows {
		deletedAt := "NULL"
		if r.deleted {
			deletedAt = "now()"
		}
		_, err := pool.Exec(ctx, fmt.Sprintf(`
			INSERT INTO emby_items
			(id, guid, library_id, item_type, name, sort_name, production_year,
			 overview, poster_path, series_id, parent_id, season_number,
			 episode_number, tmdb_id, is_hidden, has_identity, merged_into_id,
			 deleted_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14,
			 $15, $16, $17, %s)`, deletedAt),
			r.id, fmt.Sprintf("g%d", r.id), r.lib, r.typ, r.name, r.sortName,
			r.year, r.overview, r.poster, r.series, r.parent, r.season, r.ep,
			r.tmdb, r.hidden, r.identity, r.merged)
		if err != nil {
			t.Fatalf("insert %d: %v", r.id, err)
		}
	}
}

func projServer(t *testing.T, pool *pgxpool.Pool, whitelist, gate string) *Server {
	t.Helper()
	t.Setenv("READAPI_PROJECTION_LIBRARIES", whitelist)
	t.Setenv("IDENTITY_SHELF_GATE", gate)
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	return New(pool, cfg)
}

// projQuery 跑一页 A 形态查询，返回 guid 序与 TotalRecordCount。
func projQuery(t *testing.T, s *Server, libGUID string, start, limit int) ([]string, int64) {
	t.Helper()
	url := fmt.Sprintf("/Items?ParentId=%s&Recursive=true&IncludeItemTypes=Episode&SortBy=SortName&Limit=%d&StartIndex=%d",
		libGUID, limit, start)
	req := httptest.NewRequest("GET", url, nil)
	res, herr := s.queryItems(context.Background(), req, &User{ID: 1, IsStaff: true})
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
	return guids, total
}

func projSequence(t *testing.T, s *Server, libGUID string, limit int) ([]string, int64) {
	t.Helper()
	var all []string
	var total int64
	for start := 0; ; start += limit {
		page, tot := projQuery(t, s, libGUID, start, limit)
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

func equalStrs(a, b []string) bool {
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

func TestProjectionEpisodeEquivalence(t *testing.T) {
	pool := projTestPool(t)
	projFixture(t, pool)
	ctx := context.Background()

	// 工人按货架门开构建投影。
	if _, err := itemproj.NewPgStore(pool).Rebuild(ctx, true); err != nil {
		t.Fatalf("rebuild gate-on: %v", err)
	}

	// 物化键正确性（库 2 两行：tmdb 键形与剧名键形）。
	var key1, title1 string
	var season1, ep1 int64
	if err := pool.QueryRow(ctx,
		`SELECT series_key, series_title_key, season_number, episode_number
		 FROM emby_episode_sort_projection WHERE item_id = 2001`).
		Scan(&key1, &title1, &season1, &ep1); err != nil {
		t.Fatalf("row 2001: %v", err)
	}
	if key1 != "episode|lib2|series|tmdb|s1tmdb|1|1" || title1 != "santi" || season1 != 1 || ep1 != 1 {
		t.Fatalf("row 2001 keys: %q %q %d %d", key1, title1, season1, ep1)
	}
	var key2 string
	if err := pool.QueryRow(ctx,
		`SELECT series_key FROM emby_episode_sort_projection WHERE item_id = 2009`).
		Scan(&key2); err != nil {
		t.Fatalf("row 2009: %v", err)
	}
	if key2 != "episode|lib2|series|name|狂飙|2023|1|1" {
		t.Fatalf("row 2009 key: %q", key2)
	}

	proj := projServer(t, pool, "2,3", "")
	live := projServer(t, pool, "", "")

	// 货架门开：两库逐页等价（含总数）。
	wantLib2 := []string{"g2001", "g2004", "g2009", "g2011", "g2012"}
	for _, tc := range []struct {
		guid string
		want []string
	}{
		{"lib2-guid", wantLib2},
		{"lib3-guid", []string{"g3001", "g3002", "g3003"}},
	} {
		gotProj, totProj := projSequence(t, proj, tc.guid, 2)
		gotLive, totLive := projSequence(t, live, tc.guid, 2)
		if !equalStrs(gotProj, gotLive) {
			t.Fatalf("%s proj %v != live %v", tc.guid, gotProj, gotLive)
		}
		if !equalStrs(gotProj, tc.want) {
			t.Fatalf("%s proj %v != want %v", tc.guid, gotProj, tc.want)
		}
		if totProj != totLive || totProj != int64(len(tc.want)) {
			t.Fatalf("%s totals: proj %d live %d want %d", tc.guid, totProj, totLive, len(tc.want))
		}
	}

	// 投影过期 → 回落 live、结果不变。
	if _, err := pool.Exec(ctx,
		`UPDATE emby_episode_projection_state
		 SET computed_at = computed_at - interval '2 hours'`); err != nil {
		t.Fatalf("age state: %v", err)
	}
	gotStale, _ := projSequence(t, proj, "lib2-guid", 2)
	if !equalStrs(gotStale, wantLib2) {
		t.Fatalf("stale fallback: %v != %v", gotStale, wantLib2)
	}

	// 货架门关重建：状态模式翻转。门开的 readapi 与之不一致 →
	// 回落 live（门开口径）；门关的 readapi 用门关投影，与门关
	// live 逐字等价（2005 凭海报成为 S1E2 主记录、2010 入选）。
	if _, err := itemproj.NewPgStore(pool).Rebuild(ctx, false); err != nil {
		t.Fatalf("rebuild gate-off: %v", err)
	}
	gotMismatch, _ := projSequence(t, proj, "lib2-guid", 2)
	if !equalStrs(gotMismatch, wantLib2) {
		t.Fatalf("gate mismatch fallback: %v != %v", gotMismatch, wantLib2)
	}
	projOff := projServer(t, pool, "2,3", "0")
	liveOff := projServer(t, pool, "", "0")
	wantOff := []string{"g2001", "g2005", "g2010", "g2009", "g2011", "g2012"}
	gotOff, totOff := projSequence(t, projOff, "lib2-guid", 2)
	gotOffLive, _ := projSequence(t, liveOff, "lib2-guid", 2)
	if !equalStrs(gotOff, gotOffLive) || !equalStrs(gotOff, wantOff) {
		t.Fatalf("gate-off proj %v live %v want %v", gotOff, gotOffLive, wantOff)
	}
	if totOff != int64(len(wantOff)) {
		t.Fatalf("gate-off total: %d", totOff)
	}
}
