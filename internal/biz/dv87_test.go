package biz

// DV-87 补迁回归：站内信 HTTP 面四条＋panel 通知偏好两条。
// 语义真源＝cedar 现行实现（api/user.py 站内消息段、
// notifications.py get_messages/get_unread_count/mark_as_read、
// api/panel.py notify-prefs、notify_prefs.get_prefs），逐格：
//
//   - 鉴权 get_current_user：无凭证 401「未提供认证凭证」、
//     坏 token 401「无效或已过期的凭证」、禁用用户 403
//     「用户已被禁用」；
//   - 列表：to_user 本人、created_at DESC、unread_only 过滤、
//     limit 缺省 50 且夹 [1,200]（夹不是报错）、limit 非整数
//     422 int_parsing、unread_only 非 bool 422 bool_parsing、
//     from_user＝发送者 username（无发送者/行不存在 → null）；
//   - 未读数：本人 is_read=false 计数；
//   - 单条已读：不存在/他人消息 404「消息不存在」、已读再标
//     仍 200（幂等）、message_id 非整数 422 int_parsing；
//   - 全部已读：本人未读清零、回固定文案；
//   - notify-prefs：信封 {code:0,msg:"ok",data:{seek,expiry}}、
//     PUT 只改传入（非 null）的类别、空体 422 missing、非
//     bool 422；PANEL_V4_ENABLED=0 时 403「面板 v4 未启用」
//     （守卫先行——与 Go panel 既定形态 hPanelServer 一致）。
//
// 无 DB 部分只验路由/方法/鉴权前置（不触池）；真库部分走
// MB_TEST_DATABASE_URL 门控（未设自动 skip，与 dv78 同口径），
// 经 New＋Handler＋真 JWT 全链打六条端点。

import (
	"context"
	"encoding/json"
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

func TestDV87RoutesAuthAndMethods(t *testing.T) {
	s := &Server{log: slog.Default()}
	h := s.Handler()

	// 无凭证：六条端点一律 401（panel 两条守卫缺省开、通过
	// 后同样先落鉴权）。
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/user/messages"},
		{"GET", "/api/user/messages/unread-count"},
		{"POST", "/api/user/messages/5/read"},
		{"POST", "/api/user/messages/read-all"},
		{"GET", "/api/panel/notify-prefs"},
		{"PUT", "/api/panel/notify-prefs"},
	} {
		code, body := dv87Do(h, tc.method, tc.path, "", "")
		if code != 401 || !strings.Contains(body, "未提供认证凭证") {
			t.Errorf("%s %s: got %d %s, want 401 未提供认证凭证", tc.method, tc.path, code, body)
		}
	}

	// 方法口径：GET 路由 HEAD → 405；POST-only 路径 GET → 405。
	if code, _ := dv87Do(h, "HEAD", "/api/user/messages", "", ""); code != 405 {
		t.Errorf("HEAD /api/user/messages: got %d, want 405", code)
	}
	if code, _ := dv87Do(h, "GET", "/api/user/messages/5/read", "", ""); code != 405 {
		t.Errorf("GET ../read: got %d, want 405", code)
	}
	if code, _ := dv87Do(h, "DELETE", "/api/panel/notify-prefs", "", ""); code != 405 {
		t.Errorf("DELETE notify-prefs: got %d, want 405", code)
	}
}

func TestDV87PanelGuardPrecedesAuth(t *testing.T) {
	t.Setenv("PANEL_V4_ENABLED", "0")
	s := &Server{log: slog.Default()}
	h := s.Handler()
	code, body := dv87Do(h, "GET", "/api/panel/notify-prefs", "", "")
	if code != 403 || !strings.Contains(body, "面板 v4 未启用") {
		t.Errorf("guard: got %d %s, want 403 面板 v4 未启用", code, body)
	}
	// 站内信面不受 panel 守卫影响（仍是 401）。
	if code, _ := dv87Do(h, "GET", "/api/user/messages", "", ""); code != 401 {
		t.Errorf("messages under panel-off: got %d, want 401", code)
	}
}

func TestDV87MessagesAndPrefsRealDB(t *testing.T) {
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
		DROP TABLE IF EXISTS station_messages;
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
		CREATE TABLE station_messages (
			id bigint PRIMARY KEY,
			from_user_id bigint, to_user_id bigint NOT NULL,
			title varchar(200) NOT NULL, content text NOT NULL,
			message_type varchar(20) NOT NULL DEFAULT 'system',
			related_id bigint, is_read boolean NOT NULL DEFAULT false,
			read_at timestamp, created_at timestamp NOT NULL);
		CREATE TABLE revoked_jwt (jti varchar(64) PRIMARY KEY);
		INSERT INTO web_users (id, username, is_active, tg_notify_seek, tg_notify_expiry) VALUES
			(1, 'alice', true, true, false),
			(2, 'bob', true, true, true),
			(3, 'carol', false, true, true);
		INSERT INTO station_messages
			(id, from_user_id, to_user_id, title, content, message_type, related_id, is_read, read_at, created_at) VALUES
			(11, 2, 1, '标题一', '内容一', 'system', NULL, false, NULL, '2026-01-03 10:00:00'),
			(12, NULL, 1, '系统通知', '内容二', 'announcement', 7, false, NULL, '2026-01-02 09:00:00'),
			(13, 2, 1, '旧消息', '内容三', 'ticket', 42, true, '2026-01-01 12:00:00', '2026-01-01 08:00:00'),
			(14, 1, 2, '给bob的', '内容四', 'system', NULL, false, NULL, '2026-01-03 11:00:00');`)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	secret := "dv87-test-secret"
	s := New(pool, slog.Default(), secret)
	h := s.Handler()
	tok := func(uid int64) string {
		return "Bearer " + webauth.CreateAccessToken([]byte(secret), uid, nil, 0, "", 120)
	}
	alice, bob, carol := tok(1), tok(2), tok(3)

	// ---- 鉴权三态 ----
	if code, body := dv87Do(h, "GET", "/api/user/messages", "Bearer garbage", ""); code != 401 ||
		!strings.Contains(body, "无效或已过期的凭证") {
		t.Errorf("bad token: got %d %s, want 401 无效或已过期的凭证", code, body)
	}
	if code, body := dv87Do(h, "GET", "/api/user/messages", carol, ""); code != 403 ||
		!strings.Contains(body, "用户已被禁用") {
		t.Errorf("inactive user: got %d %s, want 403 用户已被禁用", code, body)
	}

	// ---- 列表：顺序/字段/from_user ----
	code, body := dv87Do(h, "GET", "/api/user/messages", alice, "")
	if code != 200 {
		t.Fatalf("list: got %d %s", code, body)
	}
	var list []map[string]any
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatalf("list json: %v (%s)", err, body)
	}
	if len(list) != 3 {
		t.Fatalf("list len = %d, want 3 (%s)", len(list), body)
	}
	wantIDs := []float64{11, 12, 13}
	for i, want := range wantIDs {
		if list[i]["id"] != want {
			t.Errorf("list[%d].id = %v, want %v (created_at DESC)", i, list[i]["id"], want)
		}
	}
	if list[0]["from_user"] != "bob" || list[0]["title"] != "标题一" ||
		list[0]["created_at"] != "2026-01-03T10:00:00" || list[0]["is_read"] != false ||
		list[0]["related_id"] != nil {
		t.Errorf("list[0] = %v", list[0])
	}
	if list[1]["from_user"] != nil || list[1]["related_id"] != float64(7) {
		t.Errorf("list[1] = %v, want from_user null / related_id 7", list[1])
	}
	if list[2]["is_read"] != true {
		t.Errorf("list[2] = %v, want is_read true", list[2])
	}

	// unread_only + limit 夹取。
	if code, body := dv87Do(h, "GET", "/api/user/messages?unread_only=true", alice, ""); code != 200 ||
		!strings.Contains(body, `"id":11`) || strings.Contains(body, `"id":13`) {
		t.Errorf("unread_only: got %d %s", code, body)
	}
	if code, body := dv87Do(h, "GET", "/api/user/messages?limit=0", alice, ""); code != 200 ||
		!strings.Contains(body, `"id":11`) || strings.Contains(body, `"id":12`) {
		t.Errorf("limit=0 clamp to 1: got %d %s", code, body)
	}
	if code, body := dv87Do(h, "GET", "/api/user/messages?limit=2", alice, ""); code != 200 ||
		strings.Contains(body, `"id":13`) {
		t.Errorf("limit=2: got %d %s", code, body)
	}
	if code, body := dv87Do(h, "GET", "/api/user/messages?limit=abc", alice, ""); code != 422 ||
		!strings.Contains(body, "int_parsing") {
		t.Errorf("limit=abc: got %d %s, want 422 int_parsing", code, body)
	}
	if code, body := dv87Do(h, "GET", "/api/user/messages?unread_only=banana", alice, ""); code != 422 ||
		!strings.Contains(body, "bool_parsing") {
		t.Errorf("unread_only=banana: got %d %s, want 422 bool_parsing", code, body)
	}
	// bob 只看得到自己的。
	if code, body := dv87Do(h, "GET", "/api/user/messages", bob, ""); code != 200 ||
		!strings.Contains(body, `"id":14`) || strings.Contains(body, `"id":11`) {
		t.Errorf("bob list: got %d %s", code, body)
	}

	// ---- 未读数 ----
	if code, body := dv87Do(h, "GET", "/api/user/messages/unread-count", alice, ""); code != 200 ||
		body != `{"unread_count":2}` {
		t.Errorf("unread-count: got %d %s, want 2", code, body)
	}

	// ---- 单条已读：成功/幂等/404/422 ----
	if code, body := dv87Do(h, "POST", "/api/user/messages/11/read", alice, ""); code != 200 ||
		body != `{"success":true,"message":"消息已标记为已读"}` {
		t.Errorf("read 11: got %d %s", code, body)
	}
	if code, body := dv87Do(h, "GET", "/api/user/messages/unread-count", alice, ""); code != 200 ||
		body != `{"unread_count":1}` {
		t.Errorf("unread after read: got %d %s, want 1", code, body)
	}
	if code, _ := dv87Do(h, "POST", "/api/user/messages/11/read", alice, ""); code != 200 {
		t.Errorf("read 11 again (idempotent): got %d, want 200", code)
	}
	var readAtSet bool
	if err := pool.QueryRow(ctx,
		`SELECT read_at IS NOT NULL FROM station_messages WHERE id = 11`).Scan(&readAtSet); err != nil ||
		!readAtSet {
		t.Errorf("read_at not set for 11: err=%v set=%v", err, readAtSet)
	}
	if code, body := dv87Do(h, "POST", "/api/user/messages/14/read", alice, ""); code != 404 ||
		!strings.Contains(body, "消息不存在") {
		t.Errorf("read other's: got %d %s, want 404 消息不存在", code, body)
	}
	if code, _ := dv87Do(h, "POST", "/api/user/messages/99999/read", alice, ""); code != 404 {
		t.Errorf("read missing: got %d, want 404", code)
	}
	if code, body := dv87Do(h, "POST", "/api/user/messages/abc/read", alice, ""); code != 422 ||
		!strings.Contains(body, "int_parsing") {
		t.Errorf("read abc: got %d %s, want 422 int_parsing", code, body)
	}

	// ---- 全部已读 ----
	if code, body := dv87Do(h, "POST", "/api/user/messages/read-all", alice, ""); code != 200 ||
		body != `{"success":true,"message":"所有消息已标记为已读"}` {
		t.Errorf("read-all: got %d %s", code, body)
	}
	if code, body := dv87Do(h, "GET", "/api/user/messages/unread-count", alice, ""); code != 200 ||
		body != `{"unread_count":0}` {
		t.Errorf("unread after read-all: got %d %s, want 0", code, body)
	}
	// bob 的未读不受影响。
	if code, body := dv87Do(h, "GET", "/api/user/messages/unread-count", bob, ""); code != 200 ||
		body != `{"unread_count":1}` {
		t.Errorf("bob unread: got %d %s, want 1", code, body)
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
