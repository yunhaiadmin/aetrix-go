package biz

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// 本文件覆盖「媒体库设置」扩片库后的合并清单口径（真库，
// MB_TEST_DATABASE_URL 门控，与 userlibrarysettings_test.go
// 同一 harness）：
//   - GET 默认出参：当前主题的合并清单（分区 kind=section 在
//     前、片库 kind=library 在后），片库 key 为 "library:<id>"；
//   - 主题过滤：片库按内容动画类型占比分类（libsettings 口径）
//     ——动漫类库只进动漫主题，其余（含动态库）进影视主题；
//   - PUT 片库显隐/排序落库可读回；非法片库 key 一律 400；
//   - 老设置行（#111 时期只有分区条目）读回不炸：片库默认
//     全显、默认序排在分区之后。

// librarySettingsLibPool 在 settings harness 之上补 facets /
// 动态成员表，并播种四个库：
//   - 21 动漫（local 剧集）：4 部剧 3 部挂「动画」→ 动漫类；
//   - 22 国产剧（local 剧集）：全「剧情」→ 影视类；
//   - 23 动画电影（local 电影）：全「动画」→ 动漫类；
//   - 24 高分电影（dynamic）：成员全「剧情」→ 影视类。
//
// 四库 sort_order 全 0 → canonical 序 = id 序。
func librarySettingsLibPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := librarySettingsPool(t)
	ctx := context.Background()
	_, err := pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS emby_item_facets (
			id bigserial PRIMARY KEY, item_id bigint, kind text, value text);
		CREATE TABLE IF NOT EXISTS emby_dynamic_library_items (
			id bigserial PRIMARY KEY, library_id bigint, item_id bigint,
			rank bigint, source text, generation bigint, created_at timestamp);
		DELETE FROM emby_item_facets;
		DELETE FROM emby_dynamic_library_items;
		INSERT INTO emby_libraries (id, guid, name, is_enabled, kind, collection_type, sort_order)
		VALUES (21, 'lib-21', '动漫', true, 'local', 'tvshows', 0),
			(22, 'lib-22', '国产剧', true, 'local', 'tvshows', 0),
			(23, 'lib-23', '动画电影', true, 'local', 'movies', 0),
			(24, 'lib-24', '高分电影', true, 'dynamic', 'movies', 0);`)
	if err != nil {
		t.Fatalf("seed libraries: %v", err)
	}
	// 条目：21 → 201..204（剧），22 → 211,212（剧），
	// 23 → 221,222（影），24 的成员 231,232 本体挂 22。
	seedItem(t, pool, 201, "g-201", "series", "番剧A", 21, "")
	seedItem(t, pool, 202, "g-202", "series", "番剧B", 21, "")
	seedItem(t, pool, 203, "g-203", "series", "番剧C", 21, "")
	seedItem(t, pool, 204, "g-204", "series", "番剧D", 21, "")
	seedItem(t, pool, 211, "g-211", "series", "国产剧A", 22, "")
	seedItem(t, pool, 212, "g-212", "series", "国产剧B", 22, "")
	seedItem(t, pool, 221, "g-221", "movie", "动画电影A", 23, "")
	seedItem(t, pool, 222, "g-222", "movie", "动画电影B", 23, "")
	seedItem(t, pool, 231, "g-231", "movie", "高分电影A", 22, "")
	seedItem(t, pool, 232, "g-232", "movie", "高分电影B", 22, "")
	_, err = pool.Exec(ctx, `
		INSERT INTO emby_item_facets (item_id, kind, value) VALUES
			(201, 'genre', '动画'), (202, 'genre', '动画'),
			(203, 'genre', '动画'), (204, 'genre', '喜剧'),
			(211, 'genre', '剧情'), (212, 'genre', '剧情'),
			(221, 'genre', '动画'), (222, 'genre', '动画'),
			(231, 'genre', '剧情'), (232, 'genre', '剧情');
		INSERT INTO emby_dynamic_library_items (library_id, item_id, generation)
		VALUES (24, 231, 1), (24, 232, 1);`)
	if err != nil {
		t.Fatalf("seed facets/members: %v", err)
	}
	return pool
}

type settingsLibResp struct {
	DefaultTheme string `json:"default_theme"`
	Sections     []struct {
		Key     string `json:"key"`
		Kind    string `json:"kind"`
		Title   string `json:"title"`
		Visible bool   `json:"visible"`
		Sort    int64  `json:"sort"`
	} `json:"sections"`
}

func getSettingsLib(t *testing.T, s *Server, token string) settingsLibResp {
	t.Helper()
	rec := doUserReq(s.Handler(), "GET", "/api/user/media-library/settings", token, "")
	if rec.Code != 200 {
		t.Fatalf("GET settings = %d %s", rec.Code, rec.Body.String())
	}
	var out settingsLibResp
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("GET settings decode: %v (%s)", err, rec.Body.String())
	}
	return out
}

func entryKeys(out settingsLibResp) string {
	keys := []string{}
	for _, e := range out.Sections {
		keys = append(keys, e.Key)
	}
	return strings.Join(keys, ",")
}

// 默认（film）：合并清单 = recently_updated 分区＋影视类片库
// （22、24），kind 与默认 sort（合并序号）正确；切 anime
// 只剩通用分区＋动漫类片库（21、23）。
func TestLibrarySettingsMergedDefaultAndThemeFilter(t *testing.T) {
	pool := librarySettingsLibPool(t)
	s, token := userEmbyServer(t, pool)

	out := getSettingsLib(t, s, token)
	if out.DefaultTheme != "film" {
		t.Fatalf("default_theme = %q", out.DefaultTheme)
	}
	want := "recently_updated,library:22,library:24"
	if got := entryKeys(out); got != want {
		t.Fatalf("film merged = %s, want %s", got, want)
	}
	for i, e := range out.Sections {
		wantKind := "section"
		if i >= 1 {
			wantKind = "library"
		}
		if e.Kind != wantKind || !e.Visible || e.Sort != int64(i) {
			t.Fatalf("entry[%d] = %+v", i, e)
		}
	}
	if out.Sections[1].Title != "国产剧" || out.Sections[2].Title != "高分电影" {
		t.Fatalf("library titles = %+v", out.Sections[1:])
	}

	rec := doUserReq(s.Handler(), "PUT", "/api/user/media-library/settings", token,
		`{"default_theme":"anime"}`)
	if rec.Code != 200 {
		t.Fatalf("PUT anime = %d %s", rec.Code, rec.Body.String())
	}
	out = getSettingsLib(t, s, token)
	want = "recently_updated,library:21,library:23"
	if got := entryKeys(out); got != want {
		t.Fatalf("anime merged = %s, want %s", got, want)
	}
	if out.Sections[1].Title != "动漫" || out.Sections[2].Title != "动画电影" {
		t.Fatalf("anime library titles = %+v", out.Sections[1:])
	}
}

// PUT 片库显隐/排序：隐藏 22、把 24 提到最前，读回一致。
func TestLibrarySettingsPutLibraryPrefs(t *testing.T) {
	pool := librarySettingsLibPool(t)
	s, token := userEmbyServer(t, pool)
	h := s.Handler()
	rec := doUserReq(h, "PUT", "/api/user/media-library/settings", token,
		`{"default_theme":"film","sections":[
			{"key":"library:24","visible":true,"sort":0},
			{"key":"library:22","visible":false,"sort":9}]}`)
	if rec.Code != 200 {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body.String())
	}
	out := getSettingsLib(t, s, token)
	// 有效序：library:24(sort 0) 与 recently_updated(默认 0)
	// 同分时按合并序号——分区在前；library:22 隐藏但仍在
	// 设置清单里（sort 9 殿后）。
	want := "recently_updated,library:24,library:22"
	if got := entryKeys(out); got != want {
		t.Fatalf("merged after PUT = %s, want %s", got, want)
	}
	last := out.Sections[len(out.Sections)-1]
	if last.Key != "library:22" || last.Visible {
		t.Fatalf("library:22 should be hidden: %+v", last)
	}
}

// 非法片库 key 一律 400 且不落库：不存在的库、他主题的库、
// 格式坏的 key。
func TestLibrarySettingsPutInvalidLibraryKeys(t *testing.T) {
	pool := librarySettingsLibPool(t)
	s, token := userEmbyServer(t, pool)
	h := s.Handler()
	bodies := map[string]string{
		"unknown library": `{"default_theme":"film","sections":[{"key":"library:999","visible":true,"sort":0}]}`,
		"wrong theme":     `{"default_theme":"film","sections":[{"key":"library:21","visible":true,"sort":0}]}`,
		"malformed key":   `{"default_theme":"film","sections":[{"key":"library:abc","visible":true,"sort":0}]}`,
		"dup library":     `{"default_theme":"film","sections":[{"key":"library:22"},{"key":"library:22"}]}`,
	}
	for name, body := range bodies {
		rec := doUserReq(h, "PUT", "/api/user/media-library/settings", token, body)
		if rec.Code != 400 {
			t.Errorf("%s: PUT = %d %s, want 400", name, rec.Code, rec.Body.String())
		}
	}
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM user_library_settings`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("invalid PUTs wrote %d rows", n)
	}
}

// 老设置行（只有 #111 时期的分区条目、含已删的
// continue_watching）：读回时已删分区被过滤不出参，片库
// 默认全显、按默认序排在分区之后，分区已存设置照常生效。
func TestLibrarySettingsOldRowLibrariesDefault(t *testing.T) {
	pool := librarySettingsLibPool(t)
	s, token := userEmbyServer(t, pool)
	ctx := context.Background()
	_, err := pool.Exec(ctx,
		`INSERT INTO user_library_settings (user_id, default_theme, sections)
		 VALUES (1, 'film', '{"film":[
			{"key":"continue_watching","visible":false,"sort":0},
			{"key":"recently_updated","visible":true,"sort":1}]}'::jsonb)`)
	if err != nil {
		t.Fatalf("insert old row: %v", err)
	}
	out := getSettingsLib(t, s, token)
	want := "recently_updated,library:22,library:24"
	if got := entryKeys(out); got != want {
		t.Fatalf("old row merged = %s, want %s", got, want)
	}
	// recently_updated 的已存设置（可见、sort 1）照常生效。
	if !out.Sections[0].Visible || out.Sections[0].Sort != 1 {
		t.Fatalf("old section pref lost: %+v", out.Sections[0])
	}
	for i, e := range out.Sections[1:] {
		if e.Kind != "library" || !e.Visible || e.Sort != int64(i+1) {
			t.Fatalf("old row library entry = %+v", e)
		}
	}
}
