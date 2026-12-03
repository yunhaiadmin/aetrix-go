package proto

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

// 本文件钉住 S8 搜索面（search_api.py / unified_search.py 的 Go 移植）：
// 统一搜索归一键、合并/响应体、开关口径、Hints DTO 形状与三端点的
// 路由/鉴权形状。触 DB 的候选管线由 readapi 桥 SearchSurface 承担
// （与 /Items 搜索同一套预筛/精排/折叠，见 bridge_search.go）。

func i64p(v int64) *int64   { return &v }
func strp(v string) *string { return &v }

func TestLocalAggregateKey(t *testing.T) {
	cases := []struct {
		name                        string
		itemName, itemType          string
		prodYear, scanYear          *int64
		tmdbID, imdbID              *string
		seasonNumber, episodeNumber *int64
		want                        string
	}{
		// tmdb 优先于 imdb 与标题。
		{"tmdb 优先", "某片", "movie", i64p(2020), nil, strp("12345"), strp("tt001"), nil, nil, "tmdb:12345"},
		// 无 tmdb 时 imdb。
		{"imdb 次之", "某片", "movie", i64p(2020), nil, nil, strp("tt001"), nil, nil, "imdb:tt001"},
		// 空串 tmdb 视为无（Python `str(x) if x else None`）。
		{"空 tmdb 视为无", "某片", "movie", i64p(2020), nil, strp(""), strp("tt001"), nil, nil, "imdb:tt001"},
		// 标题键：NFKC+小写+去掉分隔/标点/空白。
		{"标题键归一", "The Matrix: Reloaded!", "movie", i64p(2003), nil, nil, nil, nil, nil, "title:thematrixreloaded:2003"},
		// production_year 为空回落 scan_year。
		{"scan_year 回落", "旧片", "movie", nil, i64p(1999), nil, nil, nil, nil, "title:旧片:1999"},
		// 年份全空 → 键尾空年。
		{"无年份", "旧片", "movie", nil, nil, nil, nil, nil, nil, "title:旧片:"},
		// 单集：episode_number 非空即追加季集后缀（与类型字面无关）。
		{"单集带 tmdb", "某剧", "episode", i64p(2021), nil, strp("999"), nil, i64p(1), i64p(2), "tmdb:999:s1:e2"},
		// 小写 "episode" 且集号为空：类型判定是大小写敏感的
		// "Episode"，不追加后缀（Python 原样口径）。
		{"小写 episode 无集号不追加", "某剧", "episode", i64p(2021), nil, strp("999"), nil, nil, nil, "tmdb:999"},
		// 大写 "Episode" 且季集皆空：仍追加，None 渲染为 "None"。
		{"大写 Episode 恒追加", "某剧", "Episode", i64p(2021), nil, strp("999"), nil, nil, nil, "tmdb:999:sNone:eNone"},
	}
	for _, c := range cases {
		got := localAggregateKey(c.itemName, c.itemType, c.prodYear, c.scanYear,
			c.tmdbID, c.imdbID, c.seasonNumber, c.episodeNumber)
		if got != c.want {
			t.Fatalf("%s: localAggregateKey = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestUnifiedMergeAndBody(t *testing.T) {
	entries := []unifiedEntry{
		{Key: "tmdb:1", Name: strp("甲"), ItemType: "Movie", Year: i64p(2001)},
		{Key: "tmdb:2", Name: strp("乙"), ItemType: "series", Year: nil},
		{Key: "tmdb:1", Name: strp("甲副本"), ItemType: "movie", Year: i64p(2001)}, // 同键后现，丢弃
	}
	merged := mergeUnifiedResults(entries, "  甲  ")
	if merged.Query != "甲" {
		t.Fatalf("query = %q, want 甲（strip 后）", merged.Query)
	}
	if len(merged.Results) != 2 {
		t.Fatalf("results = %d, want 2（同键只留首现）", len(merged.Results))
	}
	if merged.Results[0].Name == nil || *merged.Results[0].Name != "甲" {
		t.Fatalf("首现优先被破坏: %+v", merged.Results[0])
	}
	// item_type 在合并层小写化。
	if merged.Results[0].ItemType != "movie" {
		t.Fatalf("item_type = %q, want movie", merged.Results[0].ItemType)
	}
	if len(merged.Sources) != 1 || merged.Sources[0].Count != 2 || merged.Sources[0].Status != "ok" {
		t.Fatalf("sources = %+v, want local/ok/count=2（截断前）", merged.Sources)
	}
	body := unifiedResponseBody(merged, 1)
	if body["total"] != 1 {
		t.Fatalf("total = %v, want 1（截断后行数）", body["total"])
	}
	rows := body["results"].([]any)
	if len(rows) != 1 {
		t.Fatalf("results rows = %d, want 1", len(rows))
	}
	row := rows[0].(map[string]any)
	if row["aggregate_key"] != "tmdb:1" || row["origin"] != "local" || row["source"] != "local" {
		t.Fatalf("row = %v", row)
	}
	if got := row["also_on_sources"].([]any); len(got) != 0 {
		t.Fatalf("also_on_sources = %v, want []", got)
	}
	// 空词合并：结果与 sources 皆空（不 dump 全库）。
	empty := mergeUnifiedResults(entries, "   ")
	if len(empty.Results) != 0 || len(empty.Sources) != 0 {
		t.Fatalf("空词合并 = %+v, want 全空", empty)
	}
	eb := unifiedResponseBody(empty, 20)
	if eb["total"] != 0 {
		t.Fatalf("空 body total = %v, want 0", eb["total"])
	}
	if got := eb["sources"].([]any); len(got) != 0 {
		t.Fatalf("空 body sources = %v, want []", got)
	}
}

func TestSearchSurfaceSwitchParsing(t *testing.T) {
	// unified_search_enabled / preflight_enabled 同口径：env 现读、
	// 默认关、falsy 集 {"0","false","no","off",""}（strip+lower 后）。
	for _, c := range []struct {
		v    string
		want bool
	}{
		{"", false}, {"0", false}, {"false", false}, {"FALSE", false},
		{"no", false}, {"off", false}, {" Off ", false},
		{"1", true}, {"true", true}, {"yes", true}, {"2", true},
	} {
		t.Setenv("UNIFIED_SEARCH_ENABLED", c.v)
		if got := unifiedSearchEnabled(); got != c.want {
			t.Fatalf("UNIFIED_SEARCH_ENABLED=%q: got %v, want %v", c.v, got, c.want)
		}
		t.Setenv("PLAY_PREFLIGHT_ENABLED", c.v)
		if got := preflightEnabled(); got != c.want {
			t.Fatalf("PLAY_PREFLIGHT_ENABLED=%q: got %v, want %v", c.v, got, c.want)
		}
	}
}

func TestSearchHintDTO(t *testing.T) {
	movie := &readapi.Item{
		GUID: "g-movie", ItemType: "movie", Name: strp("片名"),
		ProductionYear: i64p(2020), DurationTicks: i64p(36000000000),
		PosterPath: strp("/p.jpg"),
	}
	h := searchHintDTO(movie, nil)
	assertJSONField(t, h, "ItemId", "g-movie")
	assertJSONField(t, h, "Id", "g-movie")
	assertJSONField(t, h, "Name", "片名")
	assertJSONField(t, h, "Type", "Movie")
	assertJSONField(t, h, "MediaType", "Video")
	assertJSONField(t, h, "ProductionYear", float64(2020))
	assertJSONField(t, h, "RunTimeTicks", float64(36000000000))
	assertJSONField(t, h, "PrimaryImageTag", "1")
	assertJSONNull(t, h, "IndexNumber")
	assertJSONNull(t, h, "ParentIndexNumber")
	assertJSONNull(t, h, "SeriesId")

	series := &readapi.Item{GUID: "g-series", ItemType: "series", Name: strp("剧名")}
	h = searchHintDTO(series, nil)
	assertJSONField(t, h, "Type", "Series")
	assertJSONNull(t, h, "MediaType")       // 非 movie/episode → null
	assertJSONNull(t, h, "PrimaryImageTag") // 无图 → null
	assertJSONNull(t, h, "RunTimeTicks")    // duration 0/缺失 → null（Python `or None`）

	ep := &readapi.Item{
		GUID: "g-ep", ItemType: "episode", Name: strp("某集"),
		SeriesID: i64p(42), SeasonNumber: i64p(2), EpisodeNumber: i64p(3),
		PrimaryImageURL: strp("http://img/x.jpg"),
	}
	h = searchHintDTO(ep, map[int64]string{42: "g-parent"})
	assertJSONField(t, h, "Type", "Episode")
	assertJSONField(t, h, "MediaType", "Video")
	assertJSONField(t, h, "SeriesId", "g-parent")
	assertJSONField(t, h, "IndexNumber", float64(3))
	assertJSONField(t, h, "ParentIndexNumber", float64(2))
	assertJSONField(t, h, "PrimaryImageTag", "1")
	// series 行缺失（map 无此 id）→ SeriesId 为 null，不造假。
	h = searchHintDTO(ep, map[int64]string{})
	assertJSONNull(t, h, "SeriesId")
}

func assertJSONField(t *testing.T, m map[string]any, key string, want any) {
	t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back map[string]any
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got := back[key]; got != want {
		t.Fatalf("field %s = %#v, want %#v (body %s)", key, got, want, raw)
	}
}

func assertJSONNull(t *testing.T, m map[string]any, key string) {
	t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back map[string]any
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	v, ok := back[key]
	if !ok {
		t.Fatalf("field %s 缺失（Python 恒带键、值为 null）body %s", key, raw)
	}
	if v != nil {
		t.Fatalf("field %s = %#v, want null", key, v)
	}
}

// TestSearchSurfaceRouteShapes：三端点双注册 + 鉴权/方法形状。
// 无凭据时鉴权在 handler 之前回 401（与 Python get_emby_user
// 依赖先行同序：开关关着也先 401、不是 404）。
func TestSearchSurfaceRouteShapes(t *testing.T) {
	s := newTestServer(t)
	for _, p := range []string{
		"/Search/Hints", "/emby/Search/Hints",
		"/UnifiedSearch", "/emby/UnifiedSearch",
		"/PlayPreflight", "/emby/PlayPreflight",
	} {
		rec := doReq(s, "GET", p)
		if rec.Code != http.StatusUnauthorized || rec.Body.String() != `{"detail":"Invalid access token"}` {
			t.Fatalf("GET %s: %d %s, want 401 Invalid access token", p, rec.Code, rec.Body.String())
		}
		rec = doReq(s, "POST", p)
		if rec.Code != http.StatusMethodNotAllowed || rec.Body.String() != `{"detail":"Method Not Allowed"}` {
			t.Fatalf("POST %s: %d %s, want 405", p, rec.Code, rec.Body.String())
		}
		rec = doReq(s, "HEAD", p)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("HEAD %s: %d, want 405", p, rec.Code)
		}
	}
}

// TestUnifiedSearchGateShapes：开关与参数校验在触 DB 之前完成，
// 可直接调 handler 钉形状。
func TestUnifiedSearchGateShapes(t *testing.T) {
	s := newTestServer(t)
	call := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		rec := httptest.NewRecorder()
		s.handleUnifiedSearch(rec, req, nil)
		return rec
	}
	t.Setenv("UNIFIED_SEARCH_ENABLED", "")
	rec := call("/UnifiedSearch?SearchTerm=x")
	if rec.Code != http.StatusNotFound || rec.Body.String() != `{"detail":"统一搜索未启用"}` {
		t.Fatalf("关态: %d %s, want 404 统一搜索未启用", rec.Code, rec.Body.String())
	}
	t.Setenv("UNIFIED_SEARCH_ENABLED", "1")
	rec = call("/UnifiedSearch")
	if rec.Code != http.StatusBadRequest || rec.Body.String() != `{"detail":"SearchTerm 不能为空"}` {
		t.Fatalf("空词: %d %s, want 400 SearchTerm 不能为空", rec.Code, rec.Body.String())
	}
	// q 参数同为词源（SearchTerm 缺失时回落 q）。
	rec = call("/UnifiedSearch?q=%20%20")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("q 空白词: %d %s, want 400", rec.Code, rec.Body.String())
	}
}

// TestPlayPreflightGateShapes：体检开关关 → 404；开 + 缺 ItemId → 400。
func TestPlayPreflightGateShapes(t *testing.T) {
	s := newTestServer(t)
	call := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		rec := httptest.NewRecorder()
		s.handlePlayPreflight(rec, req, nil)
		return rec
	}
	t.Setenv("PLAY_PREFLIGHT_ENABLED", "0")
	rec := call("/PlayPreflight?ItemId=abc")
	if rec.Code != http.StatusNotFound || rec.Body.String() != `{"detail":"播放前体检未启用"}` {
		t.Fatalf("关态: %d %s, want 404 播放前体检未启用", rec.Code, rec.Body.String())
	}
	t.Setenv("PLAY_PREFLIGHT_ENABLED", "1")
	rec = call("/PlayPreflight")
	if rec.Code != http.StatusBadRequest || rec.Body.String() != `{"detail":"ItemId 不能为空"}` {
		t.Fatalf("缺 ItemId: %d %s, want 400 ItemId 不能为空", rec.Code, rec.Body.String())
	}
}
