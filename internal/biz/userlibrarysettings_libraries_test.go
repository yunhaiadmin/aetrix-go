package biz

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// 本文件覆盖「媒体库设置」合并清单口径（真库，
// MB_TEST_DATABASE_URL 门控，与 userlibrarysettings_test.go
// 同一 harness）：
//   - GET 默认出参：完整合并清单（分区 kind=section 在前、
//     全部片库 kind=library 在后），片库 key 为
//     "library:<id>"（默认主题已删，恒全库呈现）；
//   - PUT 片库显隐/排序落库可读回；非法片库 key 一律 400；
//   - 老设置行（分主题文档）读回合并：两主题片库条目并集，
//     已删分区 continue_watching 不出参。

// librarySettingsLibPool 播种四个库（sort_order 全 0 →
// canonical 序 = id 序）。
func librarySettingsLibPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := librarySettingsPool(t)
	ctx := context.Background()
	_, err := pool.Exec(ctx, `
		INSERT INTO emby_libraries (id, guid, name, is_enabled, kind, collection_type, sort_order)
		VALUES (21, 'lib-21', '动漫', true, 'local', 'tvshows', 0),
			(22, 'lib-22', '国产剧', true, 'local', 'tvshows', 0),
			(23, 'lib-23', '动画电影', true, 'local', 'movies', 0),
			(24, 'lib-24', '高分电影', true, 'dynamic', 'movies', 0);`)
	if err != nil {
		t.Fatalf("seed libraries: %v", err)
	}
	return pool
}

type settingsLibResp struct {
	Sections []struct {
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

// 默认：合并清单 = recently_updated 分区＋全部片库，kind 与
// 默认 sort（合并序号）正确。
func TestLibrarySettingsMergedDefault(t *testing.T) {
	pool := librarySettingsLibPool(t)
	s, token := userEmbyServer(t, pool)

	out := getSettingsLib(t, s, token)
	want := "recently_updated,library:21,library:22,library:23,library:24"
	if got := entryKeys(out); got != want {
		t.Fatalf("merged = %s, want %s", got, want)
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
	if out.Sections[1].Title != "动漫" || out.Sections[4].Title != "高分电影" {
		t.Fatalf("library titles = %+v", out.Sections[1:])
	}
}

// PUT 片库显隐/排序：隐藏 22、把 24 提到最前，读回一致。
func TestLibrarySettingsPutLibraryPrefs(t *testing.T) {
	pool := librarySettingsLibPool(t)
	s, token := userEmbyServer(t, pool)
	h := s.Handler()
	rec := doUserReq(h, "PUT", "/api/user/media-library/settings", token,
		`{"sections":[
			{"key":"library:24","visible":true,"sort":0},
			{"key":"library:22","visible":false,"sort":9}]}`)
	if rec.Code != 200 {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body.String())
	}
	out := getSettingsLib(t, s, token)
	// 有效序：library:24(sort 0) 与 recently_updated(默认 0)
	// 同分时按合并序号——分区在前；未提交的 21/23 补默认
	// （合并序号 1/3）；library:22 隐藏但仍在清单里殿后。
	want := "recently_updated,library:24,library:21,library:23,library:22"
	if got := entryKeys(out); got != want {
		t.Fatalf("merged after PUT = %s, want %s", got, want)
	}
	last := out.Sections[len(out.Sections)-1]
	if last.Key != "library:22" || last.Visible {
		t.Fatalf("library:22 should be hidden: %+v", last)
	}
}

// 非法片库 key 一律 400 且不落库：不存在的库、格式坏的 key、
// 重复 key。
func TestLibrarySettingsPutInvalidLibraryKeys(t *testing.T) {
	pool := librarySettingsLibPool(t)
	s, token := userEmbyServer(t, pool)
	h := s.Handler()
	bodies := map[string]string{
		"unknown library": `{"sections":[{"key":"library:999","visible":true,"sort":0}]}`,
		"malformed key":   `{"sections":[{"key":"library:abc","visible":true,"sort":0}]}`,
		"dup library":     `{"sections":[{"key":"library:22"},{"key":"library:22"}]}`,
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

// 老设置行（默认主题时期的分主题文档，含已删分区
// continue_watching）：读回合并两主题片库条目（动漫主题里
// 藏的 21、影视主题里藏的 22 都保留隐藏），已删分区不出参，
// 通用分区以当时 default_theme（anime）那份为准。
func TestLibrarySettingsOldRowMerged(t *testing.T) {
	pool := librarySettingsLibPool(t)
	s, token := userEmbyServer(t, pool)
	ctx := context.Background()
	_, err := pool.Exec(ctx,
		`INSERT INTO user_library_settings (user_id, default_theme, sections)
		 VALUES (1, 'anime', '{
			"film":[
				{"key":"continue_watching","visible":false,"sort":0},
				{"key":"recently_updated","visible":true,"sort":1},
				{"key":"library:22","visible":false,"sort":2}],
			"anime":[
				{"key":"recently_updated","visible":false,"sort":0},
				{"key":"library:21","visible":false,"sort":1}]}'::jsonb)`)
	if err != nil {
		t.Fatalf("insert old row: %v", err)
	}
	out := getSettingsLib(t, s, token)
	byKey := map[string]int{}
	for i, e := range out.Sections {
		byKey[e.Key] = i
	}
	if _, ok := byKey["continue_watching"]; ok {
		t.Fatalf("deleted section in output: %+v", out.Sections)
	}
	if len(out.Sections) != 5 {
		t.Fatalf("merged sections = %+v", out.Sections)
	}
	// 通用分区以 anime 那份为准：隐藏。
	if out.Sections[byKey["recently_updated"]].Visible {
		t.Fatalf("recently_updated should follow anime pref: %+v", out.Sections)
	}
	// 两主题的片库隐藏并集保留，未设置的库默认全显。
	if out.Sections[byKey["library:21"]].Visible ||
		out.Sections[byKey["library:22"]].Visible {
		t.Fatalf("library hides lost in merge: %+v", out.Sections)
	}
	if !out.Sections[byKey["library:23"]].Visible ||
		!out.Sections[byKey["library:24"]].Visible {
		t.Fatalf("unset libraries should default visible: %+v", out.Sections)
	}
}
