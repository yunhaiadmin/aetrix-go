package biz

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// 本文件覆盖「媒体库设置」：GET/PUT
// /api/user/media-library/settings 与 home/sections 的设置应用。
// 真库部分以 MB_TEST_DATABASE_URL 门控（未设 skip），与
// useremby_medialib_test.go 同一 harness。
// 非法输入口径（handler 注释同款，一律 400）：sections 含未知
// key、key 重复、字段类型不符、body 非合法 JSON 对象。
// 默认主题已删（2026-12-15 用户拍板）：出参无
// default_theme/themes，旧客户端带的主题字段忽略。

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
	Sections []struct {
		Key     string `json:"key"`
		Kind    string `json:"kind"`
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
	if strings.Contains(rec.Body.String(), "default_theme") ||
		strings.Contains(rec.Body.String(), "\"themes\"") {
		t.Fatalf("GET settings still carries theme fields: %s", rec.Body.String())
	}
	var out settingsResp
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("GET settings decode: %v (%s)", err, rec.Body.String())
	}
	return out
}

// 无保存记录：分区全显且默认序。设置清单的分区只剩
// recently_updated（继续观看由首页独立供数、不进设置，
// 2026-12-15 删除）。
func TestLibrarySettingsGetDefault(t *testing.T) {
	pool := librarySettingsPool(t)
	s, token := userEmbyServer(t, pool)
	out := getSettings(t, s, token)
	if len(out.Sections) != 1 {
		t.Fatalf("sections = %+v", out.Sections)
	}
	if out.Sections[0].Key != "recently_updated" || out.Sections[0].Title != "最近更新" ||
		!out.Sections[0].Visible || out.Sections[0].Sort != 0 {
		t.Fatalf("section[0] = %+v", out.Sections[0])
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
		`{"sections":[]}`)
	if rec.Code == 200 {
		t.Fatalf("unauthenticated PUT settings = 200 %s", rec.Body.String())
	}
}

// 保存后读回：隐藏＋非默认 sort，PUT 出参与 GET 读回一致；
// 不带 sections 的 PUT 不改动；旧客户端带的 default_theme /
// sections_theme 字段忽略、不报错。
func TestLibrarySettingsPutAndReadBack(t *testing.T) {
	pool := librarySettingsPool(t)
	s, token := userEmbyServer(t, pool)
	h := s.Handler()
	rec := doUserReq(h, "PUT", "/api/user/media-library/settings", token,
		`{"sections":[{"key":"recently_updated","visible":false,"sort":3}]}`)
	if rec.Code != 200 {
		t.Fatalf("PUT settings = %d %s", rec.Code, rec.Body.String())
	}
	var putOut settingsResp
	if err := json.Unmarshal(rec.Body.Bytes(), &putOut); err != nil {
		t.Fatal(err)
	}
	if len(putOut.Sections) != 1 || putOut.Sections[0].Key != "recently_updated" ||
		putOut.Sections[0].Visible || putOut.Sections[0].Sort != 3 {
		t.Fatalf("PUT out sections = %+v", putOut.Sections)
	}
	got := getSettings(t, s, token)
	if len(got.Sections) != 1 || got.Sections[0].Key != "recently_updated" ||
		got.Sections[0].Sort != 3 || got.Sections[0].Visible {
		t.Fatalf("read back = %+v", got)
	}
	// 不带 sections：不改动、回当前清单。
	rec = doUserReq(h, "PUT", "/api/user/media-library/settings", token, `{}`)
	if rec.Code != 200 {
		t.Fatalf("PUT empty = %d %s", rec.Code, rec.Body.String())
	}
	got = getSettings(t, s, token)
	if len(got.Sections) != 1 || got.Sections[0].Sort != 3 || got.Sections[0].Visible {
		t.Fatalf("empty PUT changed prefs: %+v", got.Sections)
	}
	// 旧客户端主题字段忽略：带 default_theme 照常保存 sections。
	rec = doUserReq(h, "PUT", "/api/user/media-library/settings", token,
		`{"default_theme":"anime","sections_theme":"film","sections":[
			{"key":"recently_updated","visible":true,"sort":7}]}`)
	if rec.Code != 200 {
		t.Fatalf("PUT legacy theme fields = %d %s", rec.Code, rec.Body.String())
	}
	got = getSettings(t, s, token)
	if len(got.Sections) != 1 || !got.Sections[0].Visible || got.Sections[0].Sort != 7 {
		t.Fatalf("legacy-field PUT read back = %+v", got.Sections)
	}
}

// 非法输入一律 400，且不落库。含回归：已删分区
// continue_watching 不再是合法 key，PUT 带它按未知 key 400。
func TestLibrarySettingsPutInvalid(t *testing.T) {
	pool := librarySettingsPool(t)
	s, token := userEmbyServer(t, pool)
	h := s.Handler()
	bodies := map[string]string{
		"unknown key":     `{"sections":[{"key":"nope","visible":true,"sort":0}]}`,
		"removed section": `{"sections":[{"key":"continue_watching","visible":true,"sort":0}]}`,
		"duplicate key":   `{"sections":[{"key":"recently_updated"},{"key":"recently_updated"}]}`,
		"visible notbool": `{"sections":[{"key":"recently_updated","visible":"yes"}]}`,
		"sort notnumber":  `{"sections":[{"key":"recently_updated","sort":"1"}]}`,
		"not json":        `{oops`,
		"array body":      `[{"sections":[]}]`,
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

// home/sections 应用设置：隐藏的分区不出；无设置记录的用户
// 出参只剩 recently_updated（继续观看不在此端点、首页独立
// 供数）。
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

	if got := homeKeys(); strings.Join(got, ",") != "recently_updated" {
		t.Fatalf("no-settings home keys = %v", got)
	}
	// 隐藏唯一分区：home/sections 出参为空。
	rec := doUserReq(h, "PUT", "/api/user/media-library/settings", token,
		`{"sections":[{"key":"recently_updated","visible":false,"sort":0}]}`)
	if rec.Code != 200 {
		t.Fatalf("PUT settings = %d %s", rec.Code, rec.Body.String())
	}
	if got := homeKeys(); len(got) != 0 {
		t.Fatalf("with-settings home keys = %v", got)
	}
	// 恢复显示（非默认 sort）：分区回来。
	rec = doUserReq(h, "PUT", "/api/user/media-library/settings", token,
		`{"sections":[{"key":"recently_updated","visible":true,"sort":2}]}`)
	if rec.Code != 200 {
		t.Fatalf("PUT reshow = %d %s", rec.Code, rec.Body.String())
	}
	if got := homeKeys(); strings.Join(got, ",") != "recently_updated" {
		t.Fatalf("reshown home keys = %v", got)
	}
}
