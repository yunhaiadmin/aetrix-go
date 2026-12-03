package biz

// census_test.go 覆盖普查补迁（census_*.go）的形状/开关类测试：
// 纯函数口径直接断言，真库部分以 MB_TEST_DATABASE_URL 门控
// （未设 skip），schema 按各 handler 实际查询的列最小自建。

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcore"
	"github.com/yunhaiadmin/aetrix-go/internal/plugins"
	"github.com/yunhaiadmin/aetrix-go/internal/plugins/builtin"
	"github.com/yunhaiadmin/aetrix-go/internal/tgbot"
)

// ---- 纯函数：115 ----

func TestCensusMaskCookie115(t *testing.T) {
	if got := maskCookie115(""); got != "" {
		t.Fatalf("empty = %q", got)
	}
	if got := maskCookie115("  abc  "); got != "…" {
		t.Fatalf("short = %q", got)
	}
	if got := maskCookie115("UID=1234567_CID=xyz"); got != "…ID=xyz" {
		t.Fatalf("long = %q", got)
	}
	if got := normalizeCookie115("  a=1;\n\tb=2  c=3 "); got != "a=1; b=2 c=3" {
		t.Fatalf("normalize = %q", got)
	}
}

// ---- 纯函数：节点签名 ----

func TestCensusNodeSignRoundtrip(t *testing.T) {
	t.Setenv("NODE_SHARED_SECRET", "ns-test-secret")
	s := &Server{log: slog.Default()}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	nonce := "nonce-census-1"
	sign := nodeSign("ns-test-secret", ts, nonce, "GET", "/api/admin/stream-nodes")
	req := httptest.NewRequest("GET", "/api/admin/stream-nodes", nil)
	req.Header.Set("X-Panel-Ts", ts)
	req.Header.Set("X-Panel-Nonce", nonce)
	req.Header.Set("X-Panel-Sign", sign)
	if !s.verifyNodeSigned(req) {
		t.Fatal("valid signature rejected")
	}
	// 同 nonce 重放应被拒。
	req2 := httptest.NewRequest("GET", "/api/admin/stream-nodes", nil)
	req2.Header.Set("X-Panel-Ts", ts)
	req2.Header.Set("X-Panel-Nonce", nonce)
	req2.Header.Set("X-Panel-Sign", sign)
	if s.verifyNodeSigned(req2) {
		t.Fatal("replayed nonce accepted")
	}
	// 路径不符应被拒。
	req3 := httptest.NewRequest("GET", "/api/admin/stream-nodes/bundle", nil)
	req3.Header.Set("X-Panel-Ts", ts)
	req3.Header.Set("X-Panel-Nonce", "nonce-census-2")
	req3.Header.Set("X-Panel-Sign", sign)
	if s.verifyNodeSigned(req3) {
		t.Fatal("signature for another path accepted")
	}
	// 静态键回退（verify_headers 口径）。
	req4 := httptest.NewRequest("GET", "/api/admin/stream-nodes", nil)
	req4.Header.Set("X-Panel-Key", "ns-test-secret")
	if !s.verifyNodeHeaders(req4) {
		t.Fatal("static panel key rejected")
	}
	req5 := httptest.NewRequest("GET", "/api/admin/stream-nodes", nil)
	req5.Header.Set("X-Panel-Key", "wrong")
	if s.verifyNodeHeaders(req5) {
		t.Fatal("wrong static panel key accepted")
	}
}

func TestCensusIsPublicNodeURL(t *testing.T) {
	cases := map[string]bool{
		"http://127.0.0.1:8000": false,
		"http://localhost:8000": false,
		"http://192.168.1.10":   false,
		"http://10.0.0.5":       false,
		"https://example.com":   true,
		"http://8.8.8.8:9000":   true,
		"ftp://example.com":     true, // 只看 host 形态，scheme 由端点另验
		"http://":               false,
		"not a url":             false,
	}
	for raw, want := range cases {
		if got := isPublicNodeURL(raw); got != want {
			t.Fatalf("isPublicNodeURL(%q) = %v, want %v", raw, got, want)
		}
	}
}

// ---- 纯函数：API Key 规则 ----

func TestCensusAPIKeyRules(t *testing.T) {
	t.Setenv("API_KEY_PEPPER", "")
	t.Setenv("API_KEY_SCOPES", "")
	t.Setenv("API_KEY_MAX_EXPIRE_DAYS", "")
	s := &Server{secret: []byte("unit-secret"), log: slog.Default()}
	if p := s.apiKeyPepper(); p == "" {
		t.Fatal("pepper should derive from SECRET_KEY")
	}
	t.Setenv("API_KEY_PEPPER", "pepper-x")
	if p := s.apiKeyPepper(); p != "pepper-x" {
		t.Fatalf("env pepper = %q", p)
	}
	h1 := s.apiKeyHash("ak_abc")
	if h1 != s.apiKeyHash("ak_abc") || len(h1) != 64 {
		t.Fatalf("hash unstable: %q", h1)
	}
	if got := apiKeyAllowedScopes(); len(got) != 3 || got[0] != "read" {
		t.Fatalf("default scopes = %v", got)
	}
	t.Setenv("API_KEY_SCOPES", "Read, ops ,")
	if got := apiKeyAllowedScopes(); len(got) != 2 || got[0] != "read" || got[1] != "ops" {
		t.Fatalf("env scopes = %v", got)
	}
	if msg := checkScopesBiz([]string{"read", "bogus"}); !strings.Contains(msg, "未知 scope: bogus") {
		t.Fatalf("scope msg = %q", msg)
	}
	if msg := checkScopesBiz([]string{"read"}); msg != "" {
		t.Fatalf("scope ok msg = %q", msg)
	}
	big := int64(99999)
	if msg := checkExpiresDaysBiz(&big); !strings.Contains(msg, "有效期不能超过") {
		t.Fatalf("expire msg = %q", msg)
	}
	small := int64(30)
	if msg := checkExpiresDaysBiz(&small); msg != "" {
		t.Fatalf("expire ok msg = %q", msg)
	}
	if msg := checkExpiresDaysBiz(nil); msg != "" {
		t.Fatalf("expire nil msg = %q", msg)
	}
}

// ---- 纯函数：挂载配置与类型 ----

func TestCensusMountTypesAndConfigMask(t *testing.T) {
	payload := mountTypesPayload()
	if len(payload) != 5 {
		t.Fatalf("mount types = %d, want 5", len(payload))
	}
	wantValues := []string{"local", "115", "rclone", "drive", "yun139"}
	for i, want := range wantValues {
		obj := payload[i].(*PyObj)
		v, _ := obj.Get("value")
		if v != want {
			t.Fatalf("mount type %d = %v, want %s", i, v, want)
		}
	}
	cfg := NewPyObj(
		KV("rc_url", "http://127.0.0.1:5572"),
		KV("rc_pass", "secret-pass"),
		KV("mode", "rc"),
	)
	masked, secretKeys := maskMountConfig(cfg)
	if _, has := masked.Vals["rc_pass"]; has {
		t.Fatal("rc_pass should be masked out")
	}
	if len(secretKeys) != 1 || secretKeys[0] != "rc_pass" {
		t.Fatalf("secret keys = %v", secretKeys)
	}
	// merge：secret 键传空串保留旧值，非 secret 正常覆盖。
	merged := mergeMountConfig(cfg, NewPyObj(
		KV("rc_pass", ""), KV("mode", "cli")))
	if v, _ := merged.Get("rc_pass"); v != "secret-pass" {
		t.Fatalf("merged rc_pass = %v", v)
	}
	if v, _ := merged.Get("mode"); v != "cli" {
		t.Fatalf("merged mode = %v", v)
	}
}

func TestCensusNormalizeBrowsePath(t *testing.T) {
	if got, err := normalizeBrowsePath(`a\b/./c/`); err != nil || got != "/a/b/c" {
		t.Fatalf("normalize = %q, %v", got, err)
	}
	if got, err := normalizeBrowsePath(""); err != nil || got != "/" {
		t.Fatalf("empty = %q, %v", got, err)
	}
	if _, err := normalizeBrowsePath("/a/../b"); err == nil ||
		!strings.Contains(err.Error(), "路径不允许包含") {
		t.Fatalf("dotdot err = %v", err)
	}
}

// ---- 纯函数：fs-watch / thumbs env 口径 ----

func TestCensusFSReconcileInterval(t *testing.T) {
	t.Setenv("FS_RECONCILE_INTERVAL_SEC", "")
	if got := fsReconcileInterval(); got != 900 {
		t.Fatalf("default = %v", got)
	}
	t.Setenv("FS_RECONCILE_INTERVAL_SEC", "30")
	if got := fsReconcileInterval(); got != 60 {
		t.Fatalf("clamp = %v", got)
	}
	t.Setenv("FS_RECONCILE_INTERVAL_SEC", "120")
	if got := fsReconcileInterval(); got != 120 {
		t.Fatalf("value = %v", got)
	}
	t.Setenv("FS_RECONCILE_INTERVAL_SEC", "abc")
	if got := fsReconcileInterval(); got != 900 {
		t.Fatalf("bad = %v", got)
	}
}

func TestCensusThumbWidthsBiz(t *testing.T) {
	t.Setenv("EMBY_THUMB_WIDTHS", "")
	if got := thumbWidthsBiz(); len(got) != 5 || got[0] != 160 || got[4] != 1280 {
		t.Fatalf("default widths = %v", got)
	}
	t.Setenv("EMBY_THUMB_WIDTHS", "320,abc,320,99999")
	if got := thumbWidthsBiz(); len(got) != 1 || got[0] != 320 {
		t.Fatalf("parsed widths = %v", got)
	}
	t.Setenv("EMBY_THUMB_WIDTHS", "abc")
	if got := thumbWidthsBiz(); len(got) != 1 || got[0] != 320 {
		t.Fatalf("fallback widths = %v", got)
	}
}

// ---- 纯函数：来源派生 ----

func TestCensusDeriveSourceRows(t *testing.T) {
	mid := int64(7)
	rows := deriveSourceRows(
		[]string{"mount://7/Movies", "/media/local", "mount://7/Movies"},
		[]int64{7, 9})
	if len(rows) != 3 {
		t.Fatalf("rows = %+v", rows)
	}
	if rows[0].MountID == nil || *rows[0].MountID != mid || rows[0].SubPath != "/Movies" {
		t.Fatalf("row0 = %+v", rows[0])
	}
	if rows[1].MountID == nil || *rows[1].MountID != 9 || rows[1].SubPath != "/" {
		t.Fatalf("row1 = %+v", rows[1])
	}
	if rows[2].MountID != nil || rows[2].SubPath != "/media/local" {
		t.Fatalf("row2 = %+v", rows[2])
	}
}

// ---- 纯函数：PyObj 构造与 ISO 解析 ----

func TestCensusNewPyObjPresentSet(t *testing.T) {
	o := NewPyObj(KV("a", 1), KV("b", "x"))
	if len(o.Keys) != 2 || o.Keys[0] != "a" || o.Keys[1] != "b" {
		t.Fatalf("keys = %v", o.Keys)
	}
	ps := presentSet(o)
	if !ps["a"] || !ps["b"] || ps["c"] {
		t.Fatalf("present = %v", ps)
	}
	if _, ok := parseISODateTimeBiz("2026-12-03T10:20:30"); !ok {
		t.Fatal("naive iso parse failed")
	}
	if _, ok := parseISODateTimeBiz("2026-12-03T10:20:30.123456"); !ok {
		t.Fatal("frac iso parse failed")
	}
	if _, ok := parseISODateTimeBiz("not-a-time"); ok {
		t.Fatal("bad iso accepted")
	}
	if _, ok := parseISODateTimeBiz(""); ok {
		t.Fatal("empty iso accepted")
	}
}

// ---- 真库：公告 + 首页汇总 + API Key 生命周期 ----

func censusPool(t *testing.T) *pgxpool.Pool {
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
		DROP TABLE IF EXISTS web_users, revoked_jwt,
			revoked_token_families, system_configs, server_realms,
			emby_items CASCADE;
		CREATE TABLE web_users (id bigint PRIMARY KEY, username text,
			is_active boolean, is_staff boolean, admin_role text,
			token_version bigint, telegram_id bigint, tg_notify_seek boolean,
			email text, password_hash text, public_id text,
			parent_user_id bigint, emby_username text, register_channel text,
			created_at timestamp, last_login_at timestamp);
		INSERT INTO web_users (id, username, is_active, is_staff,
			token_version, tg_notify_seek, admin_role)
		VALUES (1, 'tester', true, true, 0, false, 'super');
		CREATE TABLE revoked_jwt (jti text);
		CREATE TABLE revoked_token_families (fid text);
		CREATE TABLE system_configs (key text PRIMARY KEY, value text,
			description text, updated_at timestamp);
		CREATE TABLE server_realms (id bigserial PRIMARY KEY, name text);
		CREATE TABLE emby_items (id bigint PRIMARY KEY, guid text,
			name text, item_type text, duration_ticks bigint,
			deleted_at timestamp);
		DROP TABLE IF EXISTS announcements, invitation_codes,
			invitation_records, user_subscriptions, subscription_plans,
			emby_user_media_data, emby_playback_sessions, movie_requests,
			tickets, api_keys, admin_logs CASCADE;
		CREATE TABLE announcements (id bigserial PRIMARY KEY,
			title text, content text, type text, is_active boolean,
			is_pinned boolean, created_at timestamp, updated_at timestamp);
		CREATE TABLE invitation_codes (id bigserial PRIMARY KEY,
			code text, user_id bigint, reward_points bigint,
			use_count bigint, max_uses bigint, is_active boolean,
			created_at timestamp);
		CREATE TABLE invitation_records (id bigserial PRIMARY KEY,
			inviter_id bigint, invitee_id bigint, created_at timestamp);
		CREATE TABLE user_subscriptions (id bigserial PRIMARY KEY,
			user_id bigint, plan_id bigint, realm_id bigint,
			start_date timestamp, end_date timestamp, status text,
			auto_renew boolean, created_at timestamp, updated_at timestamp);
		CREATE TABLE subscription_plans (id bigint PRIMARY KEY, name text);
		CREATE TABLE emby_user_media_data (id bigserial PRIMARY KEY,
			user_id bigint, item_id bigint, play_count bigint);
		CREATE TABLE emby_playback_sessions (id bigserial PRIMARY KEY,
			session_key text, user_id bigint, item_id bigint,
			device_name text, client_name text, remote_addr text,
			play_method text, is_paused boolean, position_ticks bigint,
			start_time timestamp, last_update_at timestamp,
			ended_at timestamp);
		CREATE TABLE movie_requests (id bigserial PRIMARY KEY,
			user_id bigint, movie_name text, year bigint, type text,
			note text, status text, admin_note text, season text,
			emby_item_id text, realm_id bigint, created_at timestamp,
			updated_at timestamp);
		CREATE TABLE tickets (id bigserial PRIMARY KEY, user_id bigint,
			title text, category text, status text, priority text,
			created_at timestamp, updated_at timestamp);
		CREATE TABLE api_keys (id bigserial PRIMARY KEY, key_id text,
			key_hash text, name text, scopes jsonb, expires_at timestamp,
			is_active boolean, last_used_at timestamp, created_by bigint,
			created_at timestamp);
		CREATE TABLE admin_logs (id bigserial PRIMARY KEY,
			admin_user_id bigint, action text, target_type text,
			target_id bigint, details jsonb, ip_address text,
			created_at timestamp);
		INSERT INTO announcements (title, content, type, is_active,
			is_pinned, created_at, updated_at)
		VALUES ('普通公告', 'c1', 'system', true, false, now() - interval '2 hours', now()),
		       ('置顶公告', 'c2', 'system', true, true, now() - interval '1 hours', now()),
		       ('下线公告', 'c3', 'system', false, false, now(), now());`)
	if err != nil {
		t.Fatalf("census setup: %v", err)
	}
	return pool
}

// censusServer 在 userEmbyServer 基础上补 core/registry（审计与
// 插件面判定要用），并与生产 New() 同口径补 proact：home/summary
// 的 media_seek 段懒构造 seekHandlers 时读 s.proact.Sender，手拼
// Server 缺 proact 会空指针 panic（整包真库跑时
// TestCensusHomeSummaryShape 即死于此）。Wake 在生产指向插件
// 调度器，测试无调度器、置空操作。
func censusServer(t *testing.T, pool *pgxpool.Pool) (*Server, string) {
	t.Helper()
	s, token := userEmbyServer(t, pool)
	s.core = bizcore.New(pool, slog.Default(), "")
	s.registry = plugins.NewRegistry(pool, builtin.Entries)
	s.proact = &tgbot.Proactive{
		Pool:   pool,
		Cfg:    s.cfg,
		Sender: tgbot.NewSender(s.cfg),
		Log:    s.log,
		PluginActive: func(ctx context.Context, q tgbot.Querier) bool {
			return s.registry.IsEnabled(ctx, q, tgbot.PluginID)
		},
		SeekFaceActive: func(ctx context.Context, q tgbot.Querier) bool {
			return s.registry.PluginFaceEnabled(ctx, q, plugins.SeekCenterPluginID)
		},
		Wake: func() {},
	}
	return s, token
}

func TestCensusAnnouncementsPublic(t *testing.T) {
	pool := censusPool(t)
	s, _ := censusServer(t, pool)
	rec := doUserReq(s.Handler(), "GET", "/api/user/announcements", "", "")
	if rec.Code != 200 {
		t.Fatalf("announcements = %d %s", rec.Code, rec.Body.String())
	}
	var arr []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &arr); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(arr) != 2 {
		t.Fatalf("announcements len = %d", len(arr))
	}
	if arr[0]["title"] != "置顶公告" || arr[1]["title"] != "普通公告" {
		t.Fatalf("order = %v / %v", arr[0]["title"], arr[1]["title"])
	}
}

func TestCensusHomeSummaryShape(t *testing.T) {
	pool := censusPool(t)
	s, token := censusServer(t, pool)
	rec := doUserReq(s.Handler(), "GET", "/api/user/home/summary", token, "")
	if rec.Code != 200 {
		t.Fatalf("summary = %d %s", rec.Code, rec.Body.String())
	}
	var top map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &top); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, k := range []string{"invite", "subscriptions", "announcements",
		"stats", "media_seek", "tickets", "sessions"} {
		if _, ok := top[k]; !ok {
			t.Fatalf("missing key %s in %v", k, top)
		}
	}
	invite, ok := top["invite"].(map[string]any)
	if !ok {
		t.Fatalf("invite = %v", top["invite"])
	}
	if code, _ := invite["code"].(string); code == "" {
		t.Fatalf("invite code empty: %v", invite)
	}
	anns, ok := top["announcements"].([]any)
	if !ok || len(anns) != 2 {
		t.Fatalf("summary announcements = %v", top["announcements"])
	}
	stats, ok := top["stats"].(map[string]any)
	if !ok {
		t.Fatalf("stats = %v", top["stats"])
	}
	if stats["total_plays"] == nil || stats["watched_items"] == nil {
		t.Fatalf("stats shape = %v", stats)
	}
}

func TestCensusAPIKeyLifecycle(t *testing.T) {
	pool := censusPool(t)
	s, token := censusServer(t, pool)
	h := s.Handler()
	rec := doUserReq(h, "POST", "/api/admin/api-keys", token,
		`{"name":"测试钥匙","scopes":["read"],"expires_days":30}`)
	if rec.Code != 200 {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create: %v", err)
	}
	plain, _ := created["key"].(string)
	if !strings.HasPrefix(plain, "ak_") {
		t.Fatalf("plaintext = %v", created["key"])
	}
	if created["key_id_masked"] == "" || created["name"] != "测试钥匙" {
		t.Fatalf("created shape = %v", created)
	}
	// verify：带 X-API-Key 应 200。
	req := httptest.NewRequest("GET", "/api/admin/api-keys/verify", nil)
	req.Header.Set("X-API-Key", plain)
	vrec := httptest.NewRecorder()
	h.ServeHTTP(vrec, req)
	if vrec.Code != 200 {
		t.Fatalf("verify = %d %s", vrec.Code, vrec.Body.String())
	}
	// 未知 scope 创建应 400。
	rec = doUserReq(h, "POST", "/api/admin/api-keys", token,
		`{"name":"坏钥匙","scopes":["bogus"]}`)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "未知 scope: bogus") {
		t.Fatalf("bad scope = %d %s", rec.Code, rec.Body.String())
	}
	// 吊销后 verify 应 401。
	keyID, _ := created["key_id"].(string)
	rec = doUserReq(h, "DELETE", "/api/admin/api-keys/"+keyID, token, "")
	if rec.Code != 200 {
		t.Fatalf("revoke = %d %s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest("GET", "/api/admin/api-keys/verify", nil)
	req.Header.Set("X-API-Key", plain)
	vrec = httptest.NewRecorder()
	h.ServeHTTP(vrec, req)
	if vrec.Code != 401 {
		t.Fatalf("verify after revoke = %d", vrec.Code)
	}
	// 不存在的 key 删除应 404。
	rec = doUserReq(h, "DELETE", "/api/admin/api-keys/ak_nope", token, "")
	if rec.Code != 404 {
		t.Fatalf("revoke missing = %d", rec.Code)
	}
}

func TestCensusVersionsLifecycle(t *testing.T) {
	pool := censusPool(t)
	ctx := context.Background()
	_, err := pool.Exec(ctx, `
		DROP TABLE IF EXISTS emby_items CASCADE;
		CREATE TABLE emby_items (id bigint PRIMARY KEY, guid text,
			library_id bigint, item_type text, name text,
			production_year bigint, tmdb_id text, imdb_id text,
			external_ids text, file_path text, size bigint, height bigint,
			poster_path text, primary_image_url text, overview text,
			enrich_status text, enrich_attempts bigint,
			enrich_next_retry_at timestamp, merged_into_id bigint,
			deleted_at timestamp, series_id bigint, parent_id bigint,
			season_number bigint, episode_number bigint,
			manual_unbound boolean, metadata_locked boolean,
			last_scraped_at timestamp, metadata_source text,
			tmdb_loose_repair_at timestamp, upstream_source_id text,
			duration_ticks bigint);
		INSERT INTO emby_items (id, guid, library_id, item_type, name,
			file_path, size, height, enrich_status, merged_into_id)
		VALUES (1, 'guid-primary', 5, 'movie', '主版本', '/a.mkv', 100, 1080, 'done', NULL),
		       (2, 'guid-copy', 5, 'movie', '副本', '/b.mkv', 200, 720, 'done', 1);`)
	if err != nil {
		t.Fatalf("versions setup: %v", err)
	}
	s, token := censusServer(t, pool)
	h := s.Handler()
	rec := doUserReq(h, "GET", "/api/admin/media/versions/guid-copy", token, "")
	if rec.Code != 200 {
		t.Fatalf("versions = %d %s", rec.Code, rec.Body.String())
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got["primary_id"] != float64(1) {
		t.Fatalf("primary_id = %v", got["primary_id"])
	}
	versions, _ := got["versions"].([]any)
	if len(versions) != 2 {
		t.Fatalf("versions len = %d (%v)", len(versions), got)
	}
	// 解合并副本。
	rec = doUserReq(h, "POST", "/api/admin/media/versions/guid-copy/unmerge", token, "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "已解除合并：副本") {
		t.Fatalf("unmerge = %d %s", rec.Code, rec.Body.String())
	}
	var mergedInto any
	if err := pool.QueryRow(ctx,
		`SELECT merged_into_id FROM emby_items WHERE id = 2`).Scan(&mergedInto); err != nil {
		t.Fatalf("check merged: %v", err)
	}
	if mergedInto != nil {
		t.Fatalf("merged_into_id = %v, want NULL", mergedInto)
	}
	// 再解一次应 400。
	rec = doUserReq(h, "POST", "/api/admin/media/versions/guid-copy/unmerge", token, "")
	if rec.Code != 400 {
		t.Fatalf("unmerge again = %d", rec.Code)
	}
	// 不存在条目 404。
	rec = doUserReq(h, "GET", "/api/admin/media/versions/guid-nope", token, "")
	if rec.Code != 404 {
		t.Fatalf("versions missing = %d", rec.Code)
	}
}
