package biz

// DV-87 补迁回归：panel 通知偏好两条（GET/PUT /api/panel/notify-prefs）。
// 语义真源＝cedar 现行实现（api/panel.py notify-prefs、
// notify_prefs.get_prefs）：
//
//   - 鉴权 get_current_user：无凭证 401「未提供认证凭证」、坏 token
//     401「无效或已过期的凭证」、禁用用户 403「用户已被禁用」；
//   - notify-prefs：信封 {code:0,msg:"ok",data:{seek,expiry}}、
//     PUT 只改传入（非 null）的类别、空体 422 missing、非 bool 422；
//     PANEL_V4_ENABLED=0 时 403「面板 v4 未启用」（守卫先行——与 Go
//     panel 既定形态 hPanelServer 一致）。
//
// 2026-12-19：站内信 in_app 通道退役，原与本文件同处的四条用户站内
// 消息端点（/api/user/messages*）已删除，这里只保留实际在用的 TG 私聊
// 通知偏好回归。
//
// 无 DB 部分只验路由/方法/鉴权前置（不触池）；真库部分走
// MB_TEST_DATABASE_URL 门控（未设自动 skip），经 New＋Handler＋真
// JWT 全链打两条端点。

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

func dv87Do(h http.Handler, method, path, token, body string) (int, string) {
	var rdr *strings.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	} else {
		rdr = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, rdr)
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func TestNotifyPrefsRoutesAuthAndMethods(t *testing.T) {
	s := &Server{log: slog.Default()}
	h := s.Handler()

	// 无凭证：两条端点一律 401（panel 守卫缺省开、通过后同样先落鉴权）。
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/panel/notify-prefs"},
		{"PUT", "/api/panel/notify-prefs"},
	} {
		code, body := dv87Do(h, tc.method, tc.path, "", "")
		if code != 401 || !strings.Contains(body, "未提供认证凭证") {
			t.Errorf("%s %s: got %d %s, want 401 未提供认证凭证", tc.method, tc.path, code, body)
		}
	}

	// 方法口径：GET 路由 HEAD → 405；DELETE → 405。
	if code, _ := dv87Do(h, "HEAD", "/api/panel/notify-prefs", "", ""); code != 405 {
		t.Errorf("HEAD notify-prefs: got %d, want 405", code)
	}
	if code, _ := dv87Do(h, "DELETE", "/api/panel/notify-prefs", "", ""); code != 405 {
		t.Errorf("DELETE notify-prefs: got %d, want 405", code)
	}
	// 已退役的站内信端点不再有路由（落 404，不再回 401/405）。
	for _, path := range []string{"/api/user/messages", "/api/user/messages/unread-count"} {
		if code, _ := dv87Do(h, "GET", path, "", ""); code != 404 {
			t.Errorf("retired %s: got %d, want 404", path, code)
		}
	}
	if code, _ := dv87Do(h, "POST", "/api/user/messages/5/read", "", ""); code != 404 {
		t.Errorf("retired read: got %d, want 404", code)
	}
	if code, _ := dv87Do(h, "POST", "/api/user/messages/read-all", "", ""); code != 404 {
		t.Errorf("retired read-all: got %d, want 404", code)
	}
}

func TestNotifyPrefsPanelGuardPrecedesAuth(t *testing.T) {
	t.Setenv("PANEL_V4_ENABLED", "0")
	s := &Server{log: slog.Default()}
	h := s.Handler()
	code, body := dv87Do(h, "GET", "/api/panel/notify-prefs", "", "")
	if code != 403 || !strings.Contains(body, "面板 v4 未启用") {
		t.Errorf("guard: got %d %s, want 403 面板 v4 未启用", code, body)
	}
}

func TestNotifyPrefsRealDB(t *testing.T) {
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()
	_, err = pool.Exec(ctx, `
		DROP TABLE IF EXISTS web_users;
		DROP TABLE IF EXISTS revoked_jwt;
		CREATE TABLE web_users (
			id bigint PRIMARY KEY, username varchar(50) NOT NULL,
			is_active boolean NOT NULL DEFAULT true,
			is_staff boolean NOT NULL DEFAULT false,
			admin_role varchar(20), token_version bigint NOT NULL DEFAULT 0,
			telegram_id bigint,
			tg_notify_seek boolean NOT NULL DEFAULT true,
			tg_notify_expiry boolean NOT NULL DEFAULT true);
		CREATE TABLE revoked_jwt (jti varchar(64) PRIMARY KEY);
		INSERT INTO web_users (id, username, is_active, tg_notify_seek, tg_notify_expiry) VALUES
			(1, 'alice', true, true, false),
			(2, 'bob', true, true, true),
			(3, 'carol', false, true, true);`)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	secret := "dv87-test-secret"
	s := New(pool, slog.Default(), secret)
	h := s.Handler()
	tok := func(uid int64) string {
		return "Bearer " + webauth.CreateAccessToken([]byte(secret), uid, nil, 0, "", 120)
	}
	alice, carol := tok(1), tok(3)

	// ---- 鉴权三态 ----
	if code, body := dv87Do(h, "GET", "/api/panel/notify-prefs", "Bearer garbage", ""); code != 401 ||
		!strings.Contains(body, "无效或已过期的凭证") {
		t.Errorf("bad token: got %d %s, want 401 无效或已过期的凭证", code, body)
	}
	if code, body := dv87Do(h, "GET", "/api/panel/notify-prefs", carol, ""); code != 403 ||
		!strings.Contains(body, "用户已被禁用") {
		t.Errorf("inactive user: got %d %s, want 403 用户已被禁用", code, body)
	}

	// ---- notify-prefs ----
	if code, body := dv87Do(h, "GET", "/api/panel/notify-prefs", alice, ""); code != 200 ||
		body != `{"code":0,"msg":"ok","data":{"seek":true,"expiry":false}}` {
		t.Errorf("prefs get: got %d %s", code, body)
	}
	if code, body := dv87Do(h, "PUT", "/api/panel/notify-prefs", alice, `{"seek":false}`); code != 200 ||
		body != `{"code":0,"msg":"ok","data":{"seek":false,"expiry":false}}` {
		t.Errorf("prefs put seek: got %d %s", code, body)
	}
	if code, body := dv87Do(h, "PUT", "/api/panel/notify-prefs", alice, `{"expiry":true}`); code != 200 ||
		body != `{"code":0,"msg":"ok","data":{"seek":false,"expiry":true}}` {
		t.Errorf("prefs put expiry: got %d %s", code, body)
	}
	if code, body := dv87Do(h, "PUT", "/api/panel/notify-prefs", alice, `{}`); code != 200 ||
		body != `{"code":0,"msg":"ok","data":{"seek":false,"expiry":true}}` {
		t.Errorf("prefs put empty: got %d %s", code, body)
	}
	if code, body := dv87Do(h, "PUT", "/api/panel/notify-prefs", alice, `{"seek":null}`); code != 200 ||
		body != `{"code":0,"msg":"ok","data":{"seek":false,"expiry":true}}` {
		t.Errorf("prefs put null: got %d %s", code, body)
	}
	var dbSeek, dbExpiry bool
	if err := pool.QueryRow(ctx,
		`SELECT tg_notify_seek, tg_notify_expiry FROM web_users WHERE id = 1`).Scan(&dbSeek, &dbExpiry); err != nil ||
		dbSeek != false || dbExpiry != true {
		t.Errorf("prefs db state: err=%v seek=%v expiry=%v, want false/true", err, dbSeek, dbExpiry)
	}
	if code, _ := dv87Do(h, "PUT", "/api/panel/notify-prefs", alice, `{"seek":"abc"}`); code != 422 {
		t.Errorf("prefs put bad bool: got %d, want 422", code)
	}
	if code, body := dv87Do(h, "PUT", "/api/panel/notify-prefs", alice, ""); code != 422 ||
		!strings.Contains(body, "missing") {
		t.Errorf("prefs put no body: got %d %s, want 422 missing", code, body)
	}
}
