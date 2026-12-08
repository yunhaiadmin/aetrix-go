package biz

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// 本文件覆盖本轮新移植的用户接口（useremby.go / userbindings.go
// / usermedialib.go）：纯函数口径 + 开关/形状 + 真库状态翻转。
// 真库部分以 MB_TEST_DATABASE_URL 门控（未设 skip），schema
// 按各 handler 实际查询的列最小自建。

// ---- 纯函数 ----

func TestCursorCodecRoundtripAndErrors(t *testing.T) {
	c := encodeCursor("title", "alpha", 42)
	d, err := decodeCursor(c)
	if err != nil {
		t.Fatalf("decode own cursor: %v", err)
	}
	if d.sort != "title" || d.key != "alpha" || d.id != 42 {
		t.Fatalf("roundtrip = %+v", d)
	}
	y := encodeCursor("year", nil, 7)
	d, err = decodeCursor(y)
	if err != nil || d.key != nil || d.id != 7 {
		t.Fatalf("year null roundtrip = %+v, %v", d, err)
	}
	y2 := encodeCursor("year", int64(2024), 9)
	d, err = decodeCursor(y2)
	if err != nil || d.key == nil || *(d.key.(*int64)) != 2024 {
		t.Fatalf("year roundtrip = %+v, %v", d, err)
	}
	if _, err := decodeCursor("!!!not-base64!!!"); err == nil ||
		!strings.HasPrefix(err.Error(), "非法游标：") {
		t.Fatalf("bad cursor err = %v", err)
	}
	// sort 非法：手工拼一个 {"s":"size",...} 的游标。
	raw := encodeCursor("size", "x", 1)
	if _, err := decodeCursor(raw); err == nil ||
		!strings.HasPrefix(err.Error(), "非法游标排序：") {
		t.Fatalf("bad sort err = %v", err)
	}
	// title 的 key 非字符串。
	bad := encodeCursor("title", int64(3), 1)
	if _, err := decodeCursor(bad); err == nil ||
		err.Error() != "title 游标的 key 必须是字符串" {
		t.Fatalf("title key err = %v", err)
	}
	// year 的 key 非整数。
	bad2 := encodeCursor("year", "2024", 1)
	if _, err := decodeCursor(bad2); err == nil ||
		err.Error() != "year 游标的 key 必须是整数或 null" {
		t.Fatalf("year key err = %v", err)
	}
}

func TestUserBindingErrorMessage(t *testing.T) {
	cases := map[[2]string]string{
		{"auth_error", "drive"}:           "账号凭据不对，请重新绑定。",
		{"expired", "quark"}:              "夸克登录已过期，请重新绑定。",
		{"throttled", "quark"}:            "夸克临时拦截了这次验证（风控或操作频繁），账号没有过期，请稍后再试。",
		{"expired", "drive"}:              "登录已过期，请重新绑定。",
		{"pan115_vip_required", "pan115"}: "该 115 账号不是 VIP，115 绑定需要 VIP 账号，请开通后重新绑定。",
		{"provider_removed", "quark"}:     "该网盘已下线，请改绑 Google Drive。",
		{"whatever", "drive"}:             "绑定不可用，请重新绑定。",
	}
	for in, want := range cases {
		if got := userBindingErrorMessage(in[0], in[1]); got != want {
			t.Errorf("userBindingErrorMessage(%q, %q) = %q, want %q", in[0], in[1], got, want)
		}
	}
}

func TestBindingErrorStatus(t *testing.T) {
	want := map[string]int{
		"not_found": 404, "transient": 502, "conflict": 409,
		"disabled": 403, "forbidden": 403, "unsupported": 400, "auth_error": 400,
	}
	for kind, code := range want {
		if got := bindingErrorStatus(kind); got != code {
			t.Errorf("bindingErrorStatus(%q) = %d, want %d", kind, got, code)
		}
	}
}

func TestClassifyHTTPFailure(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   string
	}{
		{400, `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`, "expired"},
		{429, `{}`, "throttled"},
		{403, `{"error":{"message":"rateLimitExceeded","errors":[{"reason":"rateLimitExceeded"}]}}`, "throttled"},
		{401, `{"error":"invalid_client"}`, "auth_error"},
		{401, `{}`, "expired"},
		{403, `{}`, "auth_error"},
		{500, `{}`, ""},
		{400, `{"error":{"message":"invalid_client"}}`, "auth_error"},
	}
	for _, tc := range cases {
		if got := classifyHTTPFailure(tc.status, []byte(tc.body)); got != tc.want {
			t.Errorf("classifyHTTPFailure(%d, %s) = %q, want %q", tc.status, tc.body, got, tc.want)
		}
	}
}

func TestSerializeBindingShape(t *testing.T) {
	kind := "expired"
	scopes := "https://www.googleapis.com/auth/drive.readonly"
	client := "oauth2"
	b := &bindingRow{
		ID: 3, UserID: 1, Provider: "drive", AccountLabel: "我的盘",
		Status: "expired", LastErrorKind: &kind, GrantedScopes: &scopes,
		OAuthClient: &client,
	}
	out := serializeBinding(b)
	raw, _ := json.Marshal(out)
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m["needs_rebind"] != true {
		t.Errorf("drive without file scope should need rebind: %s", raw)
	}
	if m["oauth_client"] != "oauth2" || m["has_credential"] != true {
		t.Errorf("shape mismatch: %s", raw)
	}
	if m["error_message"] != "登录已过期，请重新绑定。" {
		t.Errorf("error_message = %v", m["error_message"])
	}
	granted, _ := m["granted_scopes"].([]any)
	if len(granted) != 1 {
		t.Errorf("granted_scopes = %v", m["granted_scopes"])
	}
	// 非 drive：三件套为空/false。
	b2 := &bindingRow{ID: 4, Provider: "quark", Status: "active"}
	raw2, _ := json.Marshal(serializeBinding(b2))
	var m2 map[string]any
	_ = json.Unmarshal(raw2, &m2)
	if m2["oauth_client"] != nil || m2["needs_rebind"] != false || m2["granted_scopes"] != nil {
		t.Errorf("non-drive shape mismatch: %s", raw2)
	}
	if m2["error_message"] != nil || m2["last_error_kind"] != nil {
		t.Errorf("no-error shape mismatch: %s", raw2)
	}
}

func TestCalendarDayParse(t *testing.T) {
	if d := calendarDay("2026-02-29"); d != nil {
		t.Errorf("2026-02-29 should be invalid, got %v", d)
	}
	if d := calendarDay("2024-02-29"); d == nil {
		t.Errorf("2024-02-29 should be valid")
	}
	if d := calendarDay("2026-1-5"); d == nil || d.Month() != 1 || d.Day() != 5 {
		t.Errorf("2026-1-5 = %v", d)
	}
	if d := calendarDay("garbage"); d != nil {
		t.Errorf("garbage should be invalid")
	}
}

func TestYearRowLessOrder(t *testing.T) {
	y := func(v int64) *int64 { return &v }
	rows := []*cursorPageRow{
		{item: &mlItem{ID: 1}, yearKey: nil},
		{item: &mlItem{ID: 2}, yearKey: y(2020)},
		{item: &mlItem{ID: 3}, yearKey: y(2024)},
		{item: &mlItem{ID: 4}, yearKey: y(2024)},
	}
	// 期望顺序：2024(id3), 2024(id4), 2020(id2), NULL(id1)。
	for i := 0; i < len(rows); i++ {
		for j := 0; j < len(rows); j++ {
			less := yearRowLess(rows[i], rows[j])
			_ = less
		}
	}
	if !yearRowLess(rows[2], rows[3]) || yearRowLess(rows[3], rows[2]) {
		t.Errorf("same year should order by id asc")
	}
	if !yearRowLess(rows[1], rows[0]) || yearRowLess(rows[0], rows[1]) {
		t.Errorf("NULL year should sort last")
	}
	if !yearRowLess(rows[2], rows[1]) {
		t.Errorf("newer year should come first")
	}
}

func TestPyQuoteBasics(t *testing.T) {
	if got := pyQuote("a b/c", ""); got != "a%20b%2Fc" {
		t.Errorf("pyQuote = %q", got)
	}
	if got := pyQuote("a/b", "/"); got != "a/b" {
		t.Errorf("pyQuote safe = %q", got)
	}
	if got := pyQuote("中文", ""); got != "%E4%B8%AD%E6%96%87" {
		t.Errorf("pyQuote utf8 = %q", got)
	}
}

// ---- 真库 ----

const userEmbyTestSecret = "test-secret-for-useremby"

func userEmbyPool(t *testing.T) *pgxpool.Pool {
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
	_, err = pool.Exec(ctx, `
		DROP TABLE IF EXISTS web_users, revoked_jwt, revoked_token_families,
			system_configs, server_realms, emby_libraries, emby_items,
			emby_user_media_data, emby_playback_sessions, emby_home_sections,
			user_nextup_dismissals, emby_item_sort_projection,
			emby_cover_mirrors, emby_search_term_stats,
			emby_search_term_overrides, user_storage_bindings,
			mount_credentials, emby_item_artwork_overrides,
			user_library_settings CASCADE;
		CREATE TABLE web_users (id bigint PRIMARY KEY, username text,
			is_active boolean, is_staff boolean, admin_role text,
			token_version bigint, telegram_id bigint, tg_notify_seek boolean);
		CREATE TABLE revoked_jwt (jti text);
		CREATE TABLE revoked_token_families (fid text);
		CREATE TABLE system_configs (key text PRIMARY KEY, value text);
		CREATE TABLE server_realms (id bigserial PRIMARY KEY, name text,
			slug text, url text, description text, allow_download boolean,
			is_active boolean, sort_order bigint, created_at timestamp,
			updated_at timestamp);
		CREATE TABLE emby_libraries (id bigint PRIMARY KEY, guid text,
			name text, is_enabled boolean, cover_path text, cover_template text,
			kind text, is_virtual boolean, sort_order bigint, collection_type text);
		CREATE TABLE emby_items (
			id bigint PRIMARY KEY, guid text, library_id bigint,
			item_type text, name text, original_title text, sort_name text,
			file_path text, drive_file_id text, size bigint, container text,
			duration_ticks bigint, metadata_runtime_ticks bigint,
			bitrate bigint, width bigint, height bigint, video_codec text,
			audio_codec text, production_year bigint, premiere_date timestamp,
			date_added timestamp, community_rating double precision,
			official_rating text, overview text, genres text, tags text,
			studios text, countries text, languages text, poster_path text,
			primary_image_url text, backdrop_path text, backdrop_image_url text,
			poster_blur_hash text, backdrop_blur_hash text, series_id bigint,
			parent_id bigint, season_number bigint, episode_number bigint,
			tmdb_id text, imdb_id text, external_ids text, metadata_source text,
			is_hidden boolean, has_identity boolean, merged_into_id bigint,
			deleted_at timestamp, is_announced boolean);
		CREATE TABLE emby_user_media_data (
			id bigserial PRIMARY KEY, user_id bigint, item_id bigint,
			playback_position_ticks bigint, max_position_ticks bigint,
			play_count bigint, played boolean, is_favorite boolean,
			hide_from_resume boolean, last_played_at timestamp,
			updated_at timestamp);
		CREATE TABLE emby_playback_sessions (
			id bigserial PRIMARY KEY, session_key text, user_id bigint,
			item_id bigint, device_name text, client_name text,
			remote_addr text, play_method text, is_paused boolean,
			position_ticks bigint, start_time timestamp,
			last_update_at timestamp, ended_at timestamp);
		CREATE TABLE emby_home_sections (
			id bigserial PRIMARY KEY, key text UNIQUE, title text,
			provider text, position bigint, enabled boolean);
		CREATE TABLE user_nextup_dismissals (
			id bigserial PRIMARY KEY, user_id bigint, series_id bigint,
			dismissed_episode_guid text, created_at timestamp,
			UNIQUE (user_id, series_id));
		CREATE TABLE emby_item_sort_projection (
			item_id bigint PRIMARY KEY, library_id bigint, title_key text,
			year_key bigint, computed_at timestamp);
		CREATE TABLE emby_cover_mirrors (
			source_hash text PRIMARY KEY, source_url text, source text,
			backend text, status text, mirror_rel text, content_type text,
			local_path_hint text, attempts bigint, last_error_kind text,
			next_attempt_at timestamp, created_at timestamp,
			updated_at timestamp);
		CREATE TABLE emby_search_term_stats (
			id bigserial PRIMARY KEY, term_key text, display_term text,
			day date, count bigint, last_seen_at timestamp);
		CREATE TABLE emby_search_term_overrides (
			id bigserial PRIMARY KEY, term_key text, display_term text,
			mode text, pin_order bigint, created_at timestamp,
			updated_at timestamp);
		INSERT INTO web_users (id, username, is_active, is_staff, token_version, tg_notify_seek, admin_role)
		VALUES (1, 'tester', true, true, 0, false, 'super');`)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	return pool
}

func userEmbyServer(t *testing.T, pool *pgxpool.Pool) (*Server, string) {
	t.Helper()
	s := &Server{
		pool:       pool,
		log:        slog.Default(),
		secret:     []byte(userEmbyTestSecret),
		revokedJTI: newRevokedSet(),
		revokedFam: newRevokedSet(),
	}
	s.validator = &webauth.Validator{
		Secret:     []byte(userEmbyTestSecret),
		Pool:       pool,
		Log:        s.log,
		RevokedJTI: s.revokedJTI,
		RevokedFam: s.revokedFam,
	}
	s.cfg = bizcfg.New(pool)
	token := webauth.CreateAccessToken([]byte(userEmbyTestSecret), 1, nil, 0, "", 120)
	return s, token
}

func doUserReq(h http.Handler, method, path, token string, body string) *httptest.ResponseRecorder {
	var rd *strings.Reader
	if body != "" {
		rd = strings.NewReader(body)
	} else {
		rd = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func seedItem(t *testing.T, pool *pgxpool.Pool, id int64, guid, typ, name string, libraryID int64, extra string) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`INSERT INTO emby_items (id, guid, library_id, item_type, name,
			is_hidden, has_identity, date_added)
		 VALUES ($1, $2, $3, $4, $5, false, true, now()) `+extra,
		id, guid, libraryID, typ, name)
	if err != nil {
		t.Fatalf("seed item %d: %v", id, err)
	}
}

func TestHomeSectionsOff404(t *testing.T) {
	pool := userEmbyPool(t)
	s, token := userEmbyServer(t, pool)
	if homeSectionsEnabled == 1 {
		t.Skip("env already enables sections")
	}
	rec := doUserReq(s.Handler(), "GET", "/api/user/media-library/home/sections", token, "")
	if rec.Code != 404 || !strings.Contains(rec.Body.String(), "首页分区未开启") {
		t.Fatalf("sections off = %d %s", rec.Code, rec.Body.String())
	}
}

func TestHomeSectionsShapeAndResume(t *testing.T) {
	pool := userEmbyPool(t)
	s, token := userEmbyServer(t, pool)
	old := homeSectionsEnabled
	homeSectionsEnabled = 1
	defer func() { homeSectionsEnabled = old }()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO emby_libraries (id, guid, name, is_enabled) VALUES (10, 'lib-guid', '电影', true)`); err != nil {
		t.Fatal(err)
	}
	seedItem(t, pool, 100, "g-series", "series", "剧集A", 10, "")
	seedItem(t, pool, 101, "g-ep1", "episode", "第1集", 10, "")
	// series_id / 季集号用显式更新补上。
	if _, err := pool.Exec(ctx, `UPDATE emby_items SET series_id = 100, season_number = 1, episode_number = 1 WHERE id = 101`); err != nil {
		t.Fatal(err)
	}
	seedItem(t, pool, 102, "g-ep2", "episode", "第2集", 10, "")
	if _, err := pool.Exec(ctx, `UPDATE emby_items SET series_id = 100, season_number = 1, episode_number = 2 WHERE id = 102`); err != nil {
		t.Fatal(err)
	}
	seedItem(t, pool, 200, "g-movie", "movie", "电影B", 10, "")
	/* P4 元信息：给电影补类型/评分/总时长，断言 recently_updated 下发
	   （1小时32分 = 5520 秒 = 55200000000 ticks） */
	if _, err := pool.Exec(ctx, `UPDATE emby_items SET genres = '剧情,动作', community_rating = 9.0, duration_ticks = 55200000000 WHERE id = 200`); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for _, u := range []struct {
		itemID int64
		pos    int64
		at     time.Time
	}{
		{101, 500, base},
		{102, 300, base.Add(time.Hour)},
		{200, 100, base.Add(2 * time.Hour)},
	} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO emby_user_media_data (user_id, item_id, playback_position_ticks, play_count, played, is_favorite, hide_from_resume, last_played_at, updated_at)
			 VALUES (1, $1, $2, 0, false, false, false, $3, $3)`, u.itemID, u.pos, u.at); err != nil {
			t.Fatal(err)
		}
	}
	h := s.Handler()
	// 首页分区：两区种子 + 最近更新含电影与剧集。
	rec := doUserReq(h, "GET", "/api/user/media-library/home/sections", token, "")
	if rec.Code != 200 {
		t.Fatalf("sections = %d %s", rec.Code, rec.Body.String())
	}
	var sections struct {
		Sections []struct {
			Key   string            `json:"key"`
			Title string            `json:"title"`
			Items []json.RawMessage `json:"items"`
		} `json:"sections"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &sections); err != nil {
		t.Fatal(err)
	}
	if len(sections.Sections) != 2 || sections.Sections[0].Key != "continue_watching" ||
		sections.Sections[1].Key != "recently_updated" {
		t.Fatalf("sections shape = %s", rec.Body.String())
	}
	if len(sections.Sections[1].Items) != 2 {
		t.Fatalf("recently_updated items = %s", rec.Body.String())
	}
	var recentItem struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(sections.Sections[1].Items[0], &recentItem); err != nil || recentItem.ID == 0 {
		t.Fatalf("recently_updated item shape = %s", sections.Sections[1].Items[0])
	}
	/* P4：电影行的类型/评分/总时长必须下发（前端「年份 · 类型 · 评分 · 时长」用） */
	foundMovie := false
	for _, raw := range sections.Sections[1].Items {
		var it struct {
			ID              int64    `json:"id"`
			Genres          []string `json:"genres"`
			CommunityRating *float64 `json:"community_rating"`
			DurationTicks   *int64   `json:"duration_ticks"`
		}
		if err := json.Unmarshal(raw, &it); err != nil {
			t.Fatal(err)
		}
		if it.ID != 200 {
			continue
		}
		foundMovie = true
		if len(it.Genres) != 2 || it.Genres[0] != "剧情" || it.Genres[1] != "动作" {
			t.Errorf("movie genres = %v", it.Genres)
		}
		if it.CommunityRating == nil || *it.CommunityRating != 9.0 {
			t.Errorf("movie community_rating = %v", it.CommunityRating)
		}
		if it.DurationTicks == nil || *it.DurationTicks != 55200000000 {
			t.Errorf("movie duration_ticks = %v", it.DurationTicks)
		}
	}
	if !foundMovie {
		t.Errorf("movie id 200 missing from recently_updated: %s", rec.Body.String())
	}
	// 继续观看：电影在前（最近），剧集按最近一集聚合为一条。
	rec = doUserReq(h, "GET", "/api/user/emby/resume", token, "")
	if rec.Code != 200 {
		t.Fatalf("resume = %d %s", rec.Code, rec.Body.String())
	}
	var resume struct {
		Items []struct {
			ID          string `json:"id"`
			Type        string `json:"type"`
			EpisodeID   string `json:"episode_id"`
			EpisodeName string `json:"episode_name"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resume); err != nil {
		t.Fatal(err)
	}
	if len(resume.Items) != 2 {
		t.Fatalf("resume items = %s", rec.Body.String())
	}
	if resume.Items[0].ID != "g-movie" || resume.Items[1].ID != "g-series" || resume.Items[1].EpisodeID != "g-ep2" {
		t.Fatalf("resume aggregation = %s", rec.Body.String())
	}
	// 藏起电影 → resume 只剩剧集；hidden 清单含电影；取消藏恢复。
	rec = doUserReq(h, "POST", "/api/user/media-library/resume/g-movie/hide", token, "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"hidden":true`) {
		t.Fatalf("hide = %d %s", rec.Code, rec.Body.String())
	}
	rec = doUserReq(h, "GET", "/api/user/emby/resume", token, "")
	if !strings.Contains(rec.Body.String(), `"id":"g-series"`) || strings.Contains(rec.Body.String(), `"id":"g-movie"`) {
		t.Fatalf("resume after hide = %s", rec.Body.String())
	}
	rec = doUserReq(h, "GET", "/api/user/media-library/resume/hidden", token, "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"item_guid":"g-movie"`) {
		t.Fatalf("hidden list = %d %s", rec.Code, rec.Body.String())
	}
	rec = doUserReq(h, "POST", "/api/user/media-library/resume/g-movie/unhide", token, "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"hidden":false`) {
		t.Fatalf("unhide = %d %s", rec.Code, rec.Body.String())
	}
	rec = doUserReq(h, "GET", "/api/user/emby/resume", token, "")
	if !strings.Contains(rec.Body.String(), `"id":"g-movie"`) {
		t.Fatalf("resume after unhide = %s", rec.Body.String())
	}
	// 收藏翻转。
	rec = doUserReq(h, "POST", "/api/user/emby/favorites/g-movie", token, "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"is_favorite":true`) {
		t.Fatalf("fav on = %d %s", rec.Code, rec.Body.String())
	}
	rec = doUserReq(h, "POST", "/api/user/emby/favorites/g-movie", token, "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"is_favorite":false`) {
		t.Fatalf("fav off = %d %s", rec.Code, rec.Body.String())
	}
}

func TestNextUpHideAndHidden(t *testing.T) {
	pool := userEmbyPool(t)
	s, token := userEmbyServer(t, pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO emby_libraries (id, guid, name, is_enabled) VALUES (10, 'lib-guid', '剧集', true)`); err != nil {
		t.Fatal(err)
	}
	seedItem(t, pool, 100, "g-series", "series", "剧集A", 10, "")
	seedItem(t, pool, 101, "g-ep1", "episode", "第1集", 10, "")
	if _, err := pool.Exec(ctx, `UPDATE emby_items SET series_id = 100, season_number = 1, episode_number = 1 WHERE id = 101`); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	rec := doUserReq(h, "POST", "/api/user/media-library/next-up/g-ep1/hide", token, "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"series_guid":"g-series"`) {
		t.Fatalf("next-up hide = %d %s", rec.Code, rec.Body.String())
	}
	rec = doUserReq(h, "GET", "/api/user/media-library/next-up/hidden", token, "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"episode_guid":"g-ep1"`) {
		t.Fatalf("next-up hidden = %d %s", rec.Code, rec.Body.String())
	}
	rec = doUserReq(h, "POST", "/api/user/media-library/next-up/g-ep1/unhide", token, "")
	if rec.Code != 200 {
		t.Fatalf("next-up unhide = %d %s", rec.Code, rec.Body.String())
	}
	rec = doUserReq(h, "GET", "/api/user/media-library/next-up/hidden", token, "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"items":[]`) {
		t.Fatalf("next-up hidden after unhide = %d %s", rec.Code, rec.Body.String())
	}
	// 非单集 → 400。
	rec = doUserReq(h, "POST", "/api/user/media-library/next-up/g-series/hide", token, "")
	if rec.Code != 400 {
		t.Fatalf("next-up hide series = %d %s", rec.Code, rec.Body.String())
	}
}

func TestLibraryItemsCursor(t *testing.T) {
	pool := userEmbyPool(t)
	s, token := userEmbyServer(t, pool)
	old := itemCursorPaginationEnabled
	itemCursorPaginationEnabled = 1
	defer func() { itemCursorPaginationEnabled = old }()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO emby_libraries (id, guid, name, is_enabled) VALUES (10, 'lib-guid', '电影', true)`); err != nil {
		t.Fatal(err)
	}
	seedItem(t, pool, 201, "g-a", "movie", "Alpha", 10, "")
	seedItem(t, pool, 202, "g-b", "movie", "Beta", 10, "")
	seedItem(t, pool, 203, "g-c", "movie", "Gamma", 10, "")
	h := s.Handler()
	// 现算回落（无投影行）：第一页 2 条 + next_cursor。
	rec := doUserReq(h, "GET", "/api/user/media-library/libraries/10/items?limit=2", token, "")
	if rec.Code != 200 {
		t.Fatalf("items page1 = %d %s", rec.Code, rec.Body.String())
	}
	var page struct {
		Items []struct {
			Name string `json:"name"`
		} `json:"items"`
		NextCursor *string `json:"next_cursor"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 2 || page.Items[0].Name != "Alpha" || page.Items[1].Name != "Beta" ||
		page.NextCursor == nil {
		t.Fatalf("page1 = %s", rec.Body.String())
	}
	rec = doUserReq(h, "GET", "/api/user/media-library/libraries/10/items?limit=2&cursor="+*page.NextCursor, token, "")
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].Name != "Gamma" || page.NextCursor != nil {
		t.Fatalf("page2 = %s", rec.Body.String())
	}
	// 投影路径：补齐投影行（computed_at 新鲜）后结果一致。
	for i, name := range []string{"alpha", "beta", "gamma"} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO emby_item_sort_projection (item_id, library_id, title_key, year_key, computed_at)
			 VALUES ($1, 10, $2, NULL, now())`, 201+i, name); err != nil {
			t.Fatal(err)
		}
	}
	rec = doUserReq(h, "GET", "/api/user/media-library/libraries/10/items?limit=2", token, "")
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 2 || page.Items[0].Name != "Alpha" {
		t.Fatalf("projection page1 = %s", rec.Body.String())
	}
	// 非法游标 → 400；sort 非法 → 400；库不存在 → 404。
	rec = doUserReq(h, "GET", "/api/user/media-library/libraries/10/items?cursor=zzz", token, "")
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "非法游标") {
		t.Fatalf("bad cursor = %d %s", rec.Code, rec.Body.String())
	}
	rec = doUserReq(h, "GET", "/api/user/media-library/libraries/10/items?sort=size", token, "")
	if rec.Code != 400 {
		t.Fatalf("bad sort = %d %s", rec.Code, rec.Body.String())
	}
	rec = doUserReq(h, "GET", "/api/user/media-library/libraries/99/items", token, "")
	if rec.Code != 404 {
		t.Fatalf("missing library = %d %s", rec.Code, rec.Body.String())
	}
}

func TestCoverMirrorServe(t *testing.T) {
	pool := userEmbyPool(t)
	s, _ := userEmbyServer(t, pool)
	h := s.Handler()
	// hash 非法 → 404（不查库）。
	rec := doUserReq(h, "GET", "/cdn/covers/xyz", "", "")
	if rec.Code != 404 || !strings.Contains(rec.Body.String(), "镜像不存在") {
		t.Fatalf("bad hash = %d %s", rec.Code, rec.Body.String())
	}
	// 成功行 + 文件在 → 200 出字节。
	dir := t.TempDir()
	t.Setenv("EMBY_IMAGE_DIR", dir)
	hash := strings.Repeat("a", 64)
	mdir := filepath.Join(dir, "cover-mirrors")
	if err := os.MkdirAll(mdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mdir, hash+".jpg"), []byte("JPEGDATA"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO emby_cover_mirrors (source_hash, source_url, source, backend, status, mirror_rel, content_type, attempts)
		 VALUES ($1, 'http://x/y.jpg', 'borrow', 'local', 'success', $2, 'image/jpeg', 0)`,
		hash, hash+".jpg"); err != nil {
		t.Fatal(err)
	}
	rec = doUserReq(h, "GET", "/cdn/covers/"+hash, "", "")
	if rec.Code != 200 || rec.Body.String() != "JPEGDATA" ||
		rec.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("mirror serve = %d %q %q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Type"))
	}
}

func TestPlayLineAlwaysRelay(t *testing.T) {
	pool := userEmbyPool(t)
	s, token := userEmbyServer(t, pool)
	h := s.Handler()
	rec := doUserReq(h, "GET", "/api/user/emby/play-line", token, "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"line":"relay"`) {
		t.Fatalf("play-line GET = %d %s", rec.Code, rec.Body.String())
	}
	rec = doUserReq(h, "PUT", "/api/user/emby/play-line", token, `{"line":"direct"}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"line":"relay"`) {
		t.Fatalf("play-line PUT = %d %s", rec.Code, rec.Body.String())
	}
}
