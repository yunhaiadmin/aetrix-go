package biz

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// 本文件覆盖「媒体库设置」新功能：GET/PUT
// /api/user/media-library/settings 与 home/sections 的设置应用。
// 真库部分以 MB_TEST_DATABASE_URL 门控（未设 skip），与
// useremby_medialib_test.go 同一 harness。
// 非法输入口径（handler 注释同款，一律 400）：default_theme
// 缺失/不在注册表、sections 含未知 key、含不属于该主题的 key、
// key 重复、字段类型不符、body 非合法 JSON 对象。

func librarySettingsPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := userEmbyPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, librarySettingsDDL); err != nil {
		t.Fatalf("create settings table: %v", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM user_library_settings`); err != nil {
		t.Fatalf("clean settings table: %v", err)
	}
	return pool
}

type settingsResp struct {
	DefaultTheme string `json:"default_theme"`
	Themes       []struct {
		Key   string `json:"key"`
		Title string `json:"title"`
	} `json:"themes"`
	Sections []struct {
		Key     string `json:"key"`
		Title   string `json:"title"`
		Visible bool   `json:"visible"`
		Sort    int64  `json:"sort"`
	} `json:"sections"`
}

func getSettings(t *testing.T, s *Server, token string) settingsResp {
	t.Helper()
	rec := doUserReq(s.Handler(), "GET", "/api/user/media-library/settings", token, "")
	if rec.Code != 200 {
		t.Fatalf("GET settings = %d %s", rec.Code, rec.Body.String())
	}
	var out settingsResp
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("GET settings decode: %v (%s)", err, rec.Body.String())
	}
	return out
}

// 无保存记录：默认主题 film、两主题齐、分区全显且默认序。
func TestLibrarySettingsGetDefault(t *testing.T) {
	pool := librarySettingsPool(t)
	s, token := userEmbyServer(t, pool)
	out := getSettings(t, s, token)
	if out.DefaultTheme != "film" {
		t.Fatalf("default_theme = %q", out.DefaultTheme)
	}
	if len(out.Themes) != 2 || out.Themes[0].Key != "film" || out.Themes[0].Title != "影视" ||
		out.Themes[1].Key != "anime" || out.Themes[1].Title != "动漫" {
		t.Fatalf("themes = %+v", out.Themes)
	}
	if len(out.Sections) != 2 {
		t.Fatalf("sections = %+v", out.Sections)
	}
	if out.Sections[0].Key != "continue_watching" || out.Sections[0].Title != "继续观看" ||
		!out.Sections[0].Visible || out.Sections[0].Sort != 0 {
		t.Fatalf("section[0] = %+v", out.Sections[0])
	}
	if out.Sections[1].Key != "recently_updated" || !out.Sections[1].Visible ||
		out.Sections[1].Sort != 1 {
		t.Fatalf("section[1] = %+v", out.Sections[1])
	}
}

// 未登录：与本组其余端点一致地被 requirePortalUser 拦下。
func TestLibrarySettingsRequireAuth(t *testing.T) {
	pool := librarySettingsPool(t)
	s, _ := userEmbyServer(t, pool)
	rec := doUserReq(s.Handler(), "GET", "/api/user/media-library/settings", "", "")
	if rec.Code == 200 {
		t.Fatalf("unauthenticated GET settings = 200 %s", rec.Body.String())
	}
	rec = doUserReq(s.Handler(), "PUT", "/api/user/media-library/settings", "",
		`{"default_theme":"film"}`)
	if rec.Code == 200 {
		t.Fatalf("unauthenticated PUT settings = 200 %s", rec.Body.String())
	}
}

// 保存后读回：换序＋隐藏，PUT 出参与 GET 读回一致；只改主题时
// 已存的分区设置保留。
func TestLibrarySettingsPutAndReadBack(t *testing.T) {
	pool := librarySettingsPool(t)
	s, token := userEmbyServer(t, pool)
	h := s.Handler()
	rec := doUserReq(h, "PUT", "/api/user/media-library/settings", token,
		`{"default_theme":"film","sections":[
			{"key":"recently_updated","visible":true,"sort":0},
			{"key":"continue_watching","visible":false,"sort":1}]}`)
	if rec.Code != 200 {
		t.Fatalf("PUT settings = %d %s", rec.Code, rec.Body.String())
	}
	var putOut settingsResp
	if err := json.Unmarshal(rec.Body.Bytes(), &putOut); err != nil {
		t.Fatal(err)
	}
	if len(putOut.Sections) != 2 || putOut.Sections[0].Key != "recently_updated" ||
		putOut.Sections[1].Key != "continue_watching" || putOut.Sections[1].Visible {
		t.Fatalf("PUT out sections = %+v", putOut.Sections)
	}
	got := getSettings(t, s, token)
	if got.DefaultTheme != "film" || len(got.Sections) != 2 ||
		got.Sections[0].Key != "recently_updated" || got.Sections[0].Sort != 0 ||
		got.Sections[1].Key != "continue_watching" || got.Sections[1].Visible {
		t.Fatalf("read back = %+v", got)
	}
	// 只改主题（不带 sections）：主题切换成功，分区回该主题默认。
	rec = doUserReq(h, "PUT", "/api/user/media-library/settings", token,
		`{"default_theme":"anime"}`)
	if rec.Code != 200 {
		t.Fatalf("PUT theme only = %d %s", rec.Code, rec.Body.String())
	}
	got = getSettings(t, s, token)
	if got.DefaultTheme != "anime" {
		t.Fatalf("after theme switch default_theme = %q", got.DefaultTheme)
	}
	if len(got.Sections) != 2 || !got.Sections[0].Visible || !got.Sections[1].Visible {
		t.Fatalf("anime sections should default visible: %+v", got.Sections)
	}
	// 切回 film：先前存的 film 分区设置还在。
	rec = doUserReq(h, "PUT", "/api/user/media-library/settings", token,
		`{"default_theme":"film"}`)
	if rec.Code != 200 {
		t.Fatalf("PUT back to film = %d %s", rec.Code, rec.Body.String())
	}
	got = getSettings(t, s, token)
	if got.Sections[1].Key != "continue_watching" || got.Sections[1].Visible {
		t.Fatalf("film prefs lost after theme roundtrip: %+v", got.Sections)
	}
}

// 非法输入一律 400，且不落库。
func TestLibrarySettingsPutInvalid(t *testing.T) {
	pool := librarySettingsPool(t)
	s, token := userEmbyServer(t, pool)
	h := s.Handler()
	bodies := map[string]string{
		"bad theme":          `{"default_theme":"kids"}`,
		"missing theme":      `{"sections":[]}`,
		"unknown key":        `{"default_theme":"film","sections":[{"key":"nope","visible":true,"sort":0}]}`,
		"duplicate key":      `{"default_theme":"film","sections":[{"key":"continue_watching"},{"key":"continue_watching"}]}`,
		"bad sections_theme": `{"default_theme":"anime","sections_theme":"kids","sections":[]}`,
		"visible notbool":    `{"default_theme":"film","sections":[{"key":"continue_watching","visible":"yes"}]}`,
		"sort notnumber":     `{"default_theme":"film","sections":[{"key":"continue_watching","sort":"1"}]}`,
		"not json":           `{oops`,
		"array body":         `[{"default_theme":"film"}]`,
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

// 切主题 PUT：sections_theme=旧主题、default_theme=新主题 →
// 旧主题设置被保存、回包是新主题的完整清单；切回旧主题能读回。
func TestLibrarySettingsPutSectionsThemeSwitch(t *testing.T) {
	pool := librarySettingsPool(t)
	s, token := userEmbyServer(t, pool)
	h := s.Handler()
	// 在 film 下先存一版：继续观看隐藏。
	rec := doUserReq(h, "PUT", "/api/user/media-library/settings", token,
		`{"default_theme":"film","sections":[
			{"key":"continue_watching","visible":false,"sort":0},
			{"key":"recently_updated","visible":true,"sort":1}]}`)
	if rec.Code != 200 {
		t.Fatalf("PUT film prefs = %d %s", rec.Code, rec.Body.String())
	}
	// 切到 anime，同时回传 film 的新清单（继续观看恢复显示、换序）。
	rec = doUserReq(h, "PUT", "/api/user/media-library/settings", token,
		`{"default_theme":"anime","sections_theme":"film","sections":[
			{"key":"recently_updated","visible":true,"sort":0},
			{"key":"continue_watching","visible":true,"sort":1}]}`)
	if rec.Code != 200 {
		t.Fatalf("PUT switch = %d %s", rec.Code, rec.Body.String())
	}
	var out settingsResp
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	// 回包必须是新主题 anime 的完整清单（默认全显、canonical 序），
	// 不是刚存的 film 清单。
	if out.DefaultTheme != "anime" {
		t.Fatalf("switch resp default_theme = %q", out.DefaultTheme)
	}
	if len(out.Sections) != 2 || out.Sections[0].Key != "continue_watching" ||
		!out.Sections[0].Visible || out.Sections[1].Key != "recently_updated" ||
		!out.Sections[1].Visible {
		t.Fatalf("switch resp sections = %+v", out.Sections)
	}
	// 切回 film：读回的是 sections_theme 那批（继续观看可见、在后）。
	rec = doUserReq(h, "PUT", "/api/user/media-library/settings", token,
		`{"default_theme":"film"}`)
	if rec.Code != 200 {
		t.Fatalf("PUT back = %d %s", rec.Code, rec.Body.String())
	}
	got := getSettings(t, s, token)
	if got.DefaultTheme != "film" || len(got.Sections) != 2 ||
		got.Sections[0].Key != "recently_updated" || got.Sections[0].Sort != 0 ||
		got.Sections[1].Key != "continue_watching" || !got.Sections[1].Visible {
		t.Fatalf("film prefs after switch roundtrip = %+v", got)
	}
}

// home/sections 应用设置：隐藏的分区不出、顺序按用户 sort；
// 无设置记录的用户出参与现状一致（两区、canonical 序）。
func TestHomeSectionsApplyLibrarySettings(t *testing.T) {
	pool := librarySettingsPool(t)
	s, token := userEmbyServer(t, pool)
	old := homeSectionsEnabled
	homeSectionsEnabled = 1
	defer func() { homeSectionsEnabled = old }()
	h := s.Handler()

	homeKeys := func() []string {
		rec := doUserReq(h, "GET", "/api/user/media-library/home/sections", token, "")
		if rec.Code != 200 {
			t.Fatalf("home sections = %d %s", rec.Code, rec.Body.String())
		}
		var out struct {
			Sections []struct {
				Key      string `json:"key"`
				Position int64  `json:"position"`
			} `json:"sections"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		keys := []string{}
		for _, sec := range out.Sections {
			keys = append(keys, sec.Key)
		}
		return keys
	}

	if got := homeKeys(); strings.Join(got, ",") != "continue_watching,recently_updated" {
		t.Fatalf("no-settings home keys = %v", got)
	}
	rec := doUserReq(h, "PUT", "/api/user/media-library/settings", token,
		`{"default_theme":"film","sections":[
			{"key":"recently_updated","visible":true,"sort":0},
			{"key":"continue_watching","visible":false,"sort":1}]}`)
	if rec.Code != 200 {
		t.Fatalf("PUT settings = %d %s", rec.Code, rec.Body.String())
	}
	if got := homeKeys(); strings.Join(got, ",") != "recently_updated" {
		t.Fatalf("with-settings home keys = %v", got)
	}
	// 换序（都可见）：recently_updated 在前。
	rec = doUserReq(h, "PUT", "/api/user/media-library/settings", token,
		`{"default_theme":"film","sections":[
			{"key":"continue_watching","visible":true,"sort":5},
			{"key":"recently_updated","visible":true,"sort":2}]}`)
	if rec.Code != 200 {
		t.Fatalf("PUT reorder = %d %s", rec.Code, rec.Body.String())
	}
	if got := homeKeys(); strings.Join(got, ",") != "recently_updated,continue_watching" {
		t.Fatalf("reordered home keys = %v", got)
	}
}
