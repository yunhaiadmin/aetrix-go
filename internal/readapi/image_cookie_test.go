package readapi

// 图片鉴权 HttpOnly Cookie 回归（2026-12-30 治本：图片 URL 去 api_key）：
//   - 网页端同源图片不再带 api_key，靠 HttpOnly Cookie（Path=/emby）鉴权；
//   - 公开库：匿名或持有效 Cookie 均 private, max-age=86400（带显式 format 无 Vary）；
//   - 受限库：有效 Cookie → private, max-age=86400；过期/吊销 Cookie → 401 no-store；
//     无凭据匿名 → 维持 F5-C 收敛 404 且 no-store；
//   - 第三方 Emby 客户端 api_key / X-Emby-Token 兼容不变；
//   - 失效 Cookie 访问公开图：按匿名出图 private 一次性并下发清 Cookie。
//
// 真库用例走 MB_TEST_DATABASE_URL 门控（未设自动 skip）。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

func TestTokenCandidatesIncludeImageCookieLast(t *testing.T) {
	r := httptest.NewRequest("GET", "/emby/Items/x/Images/Primary?api_key=querykey", nil)
	r.Header.Set("X-Emby-Token", "headerkey")
	r.AddCookie(&http.Cookie{Name: webauth.ImageCookieName, Value: "cookietoken"})

	base := nonCookieTokenCandidates(r)
	if len(base) != 2 || base[0] != "headerkey" || base[1] != "querykey" {
		t.Fatalf("nonCookieTokenCandidates = %v, want [headerkey querykey]", base)
	}
	all := tokenCandidates(r)
	if len(all) != 3 || all[0] != "headerkey" || all[1] != "querykey" || all[2] != "cookietoken" {
		t.Fatalf("tokenCandidates = %v, want header/query then cookie last", all)
	}
	if imageCookieOnly(r) {
		t.Error("request with header/query must not be imageCookieOnly")
	}

	// 只有 Cookie 的请求：cookie 是唯一候选，imageCookieOnly 为真。
	r2 := httptest.NewRequest("GET", "/emby/Items/x/Images/Primary", nil)
	r2.AddCookie(&http.Cookie{Name: webauth.ImageCookieName, Value: "cookietoken"})
	if got := tokenCandidates(r2); len(got) != 1 || got[0] != "cookietoken" {
		t.Fatalf("cookie-only tokenCandidates = %v", got)
	}
	if !imageCookieOnly(r2) {
		t.Error("cookie-only request should be imageCookieOnly")
	}

	// 完全无凭据：匿名。
	r3 := httptest.NewRequest("GET", "/emby/Items/x/Images/Primary", nil)
	if hasAnyCredential(r3) || imageCookieOnly(r3) {
		t.Error("bare request must be anonymous, not cookie-credentialed")
	}
}

func TestOptionalUserCookieOnlyIsNotAnonymous(t *testing.T) {
	s := imageCookieServer(t)
	ctx := context.Background()

	// 仅带过期/无效 Cookie：optionalUser 不降级为匿名（返回 401）。
	r := httptest.NewRequest("GET", "/emby/Items/g-open/Images/Primary", nil)
	r.AddCookie(&http.Cookie{Name: webauth.ImageCookieName, Value: "no-such-token"})
	u, herr := s.optionalUser(ctx, r)
	if u != nil || herr == nil || herr.Status != 401 {
		t.Fatalf("invalid cookie optionalUser = (%v, %+v), want (nil, 401)", u, herr)
	}
	if !imageCookieOnly(r) {
		t.Error("invalid-cookie-only request should be imageCookieOnly")
	}

	// 有效 Cookie：解析到用户。
	r2 := httptest.NewRequest("GET", "/emby/Items/g-open/Images/Primary", nil)
	r2.AddCookie(&http.Cookie{Name: webauth.ImageCookieName, Value: "tok-valid"})
	u2, herr2 := s.optionalUser(ctx, r2)
	if herr2 != nil || u2 == nil || u2.ID != 1 {
		t.Fatalf("valid cookie optionalUser = (%v, %+v), want user 1", u2, herr2)
	}
}

const imageCookieUsersDDL = `
DROP TABLE IF EXISTS web_users;
DROP TABLE IF EXISTS emby_api_tokens;
CREATE TABLE web_users (
	id bigint PRIMARY KEY, username text, is_active boolean, is_staff boolean,
	parent_user_id bigint, admin_role text);
CREATE TABLE emby_api_tokens (
	id bigserial PRIMARY KEY, token text, user_id bigint, device_id text,
	app_name text, app_version text, last_ip text,
	created_at timestamp, last_used_at timestamp,
	is_revoked boolean NOT NULL DEFAULT false, expires_at timestamp);
`

func imageCookieServer(t *testing.T) *Server {
	t.Helper()
	s := imageCacheServer(t)
	if os.Getenv("MB_TEST_DATABASE_URL") == "" {
		return s
	}
	ctx := context.Background()
	pool := s.store.pool
	if _, err := pool.Exec(ctx, imageCookieUsersDDL); err != nil {
		t.Fatalf("setup cookie tables: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO web_users (id, username, is_active, is_staff) VALUES
			(1, 'u1', true, true), (2, 'u2', true, false)`); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	now := time.Now()
	hash := func(raw string) string {
		sum := sha256.Sum256([]byte(raw))
		return hex.EncodeToString(sum[:])
	}
	rows := []struct {
		raw     string
		revoked bool
		expires *time.Time
	}{
		{"tok-valid", false, ptrTime(now.Add(10 * 24 * time.Hour))},
		{"tok-expired", false, ptrTime(now.Add(-time.Hour))},
		{"tok-revoked", true, ptrTime(now.Add(10 * 24 * time.Hour))},
		{"tok-near-expiry", false, ptrTime(now.Add(2 * time.Hour))},
	}
	for _, r := range rows {
		if _, err := pool.Exec(ctx,
			`INSERT INTO emby_api_tokens (token, user_id, device_id, app_name, is_revoked, expires_at)
			 VALUES ($1, 1, 'aetrix-web-portal', 'Aetrix Web', $2, $3)`,
			hash(r.raw), r.revoked, r.expires); err != nil {
			t.Fatalf("seed token %s: %v", r.raw, err)
		}
	}
	return s
}

func ptrTime(t time.Time) *time.Time { return &t }

func TestItemImageCookieAuth(t *testing.T) {
	if os.Getenv("MB_TEST_DATABASE_URL") == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	s := imageCookieServer(t)
	h := s.Handler()

	do := func(target string, mut func(r *http.Request)) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		if mut != nil {
			mut(req)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	withCookie := func(tok string) func(r *http.Request) {
		return func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: webauth.ImageCookieName, Value: tok})
		}
	}
	hasClearCookie := func(rec *httptest.ResponseRecorder) bool {
		for _, c := range rec.Result().Cookies() {
			if c.Name == webauth.ImageCookieName && c.MaxAge < 0 && c.Value == "" {
				return true
			}
		}
		return false
	}

	// ① 公开库 + 有效 Cookie（URL 无 api_key）→ 200 private，format 钉死无 Vary。
	rec := do("/emby/Items/g-open/Images/Primary?maxWidth=320&format=webp", withCookie("tok-valid"))
	if rec.Code != 200 {
		t.Fatalf("public+cookie status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != imgCacheControlPrivate {
		t.Errorf("public+cookie Cache-Control = %q, want private", got)
	}
	if got := rec.Header().Get("Vary"); got != "" {
		t.Errorf("public+cookie format pinned Vary = %q, want empty", got)
	}

	// ② 公开库 + 匿名（无凭据）→ 200 private。
	rec = do("/emby/Items/g-open/Images/Primary?maxWidth=320&format=webp", nil)
	if rec.Code != 200 {
		t.Fatalf("public+anon status = %d", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != imgCacheControlPrivate {
		t.Errorf("public+anon Cache-Control = %q, want private", got)
	}

	// ③ 受限库 + 有效 Cookie → 200 private（绝不进共享缓存）。
	rec = do("/emby/Items/g-restricted/Images/Primary?maxWidth=320&format=webp", withCookie("tok-valid"))
	if rec.Code != 200 {
		t.Fatalf("restricted+cookie status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != imgCacheControlPrivate {
		t.Errorf("restricted+cookie Cache-Control = %q, want private", got)
	}

	// ④ 受限库 + 过期 Cookie → 401 no-store，并下发清 Cookie。
	rec = do("/emby/Items/g-restricted/Images/Primary?maxWidth=320&format=webp", withCookie("tok-expired"))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("restricted+expired cookie status = %d, want 401 body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("restricted+expired cookie Cache-Control = %q, want no-store", got)
	}
	if !hasClearCookie(rec) {
		t.Error("expired cookie response should clear the stale cookie")
	}

	// ⑤ 受限库 + 被吊销 Cookie → 401 no-store。
	rec = do("/emby/Items/g-restricted/Images/Primary?maxWidth=320&format=webp", withCookie("tok-revoked"))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("restricted+revoked cookie status = %d, want 401", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("restricted+revoked cookie Cache-Control = %q, want no-store", got)
	}

	// ⑥ 受限库 + 匿名（完全无凭据）→ F5-C 保持 404，但也不缓存（no-store）。
	rec = do("/emby/Items/g-restricted/Images/Primary?maxWidth=320&format=webp", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("restricted+anon status = %d, want 404 (F5-C)", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("restricted+anon Cache-Control = %q, want no-store", got)
	}

	// ⑦ 公开库 + 过期 Cookie：仍出图 200，下发清 Cookie，这一次响应不进共享缓存（private）。
	rec = do("/emby/Items/g-open/Images/Primary?maxWidth=320&format=webp", withCookie("tok-expired"))
	if rec.Code != 200 {
		t.Fatalf("public+expired cookie status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != imgCacheControlPrivate {
		t.Errorf("public+stale cookie Cache-Control = %q, want private (one-shot with Set-Cookie)", got)
	}
	if !hasClearCookie(rec) {
		t.Error("public+stale cookie should clear the stale cookie")
	}

	// ⑧ 第三方 Emby 客户端兼容：api_key 查询参数 / X-Emby-Token 头照旧。
	rec = do("/emby/Items/g-restricted/Images/Primary?maxWidth=320&format=webp&api_key=tok-valid", nil)
	if rec.Code != 200 {
		t.Fatalf("restricted+api_key status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != imgCacheControlPrivate {
		t.Errorf("restricted+api_key Cache-Control = %q, want private", got)
	}
	rec = do("/emby/Items/g-open/Images/Primary?maxWidth=320&format=webp&api_key=tok-valid", nil)
	if rec.Code != 200 {
		t.Fatalf("public+api_key status = %d", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != imgCacheControlPrivate {
		t.Errorf("public+api_key Cache-Control = %q, want private", got)
	}
	rec = do("/emby/Items/g-restricted/Images/Primary?maxWidth=320&format=webp", func(r *http.Request) {
		r.Header.Set("X-Emby-Token", "tok-valid")
	})
	if rec.Code != 200 {
		t.Fatalf("restricted+X-Emby-Token status = %d body=%s", rec.Code, rec.Body.String())
	}
	// 无效 api_key / 头 → 401 no-store（原有口径不降级为匿名 404）。
	rec = do("/emby/Items/g-restricted/Images/Primary?maxWidth=320&format=webp&api_key=bad-key", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("restricted+bad api_key status = %d, want 401", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("bad api_key Cache-Control = %q, want no-store", got)
	}

	// ⑨ 公开库 + 有效 Cookie 未带 format → Vary: Accept 仍在（防 CDN 串格式）。
	rec = do("/emby/Items/g-open/Images/Primary?maxWidth=320", withCookie("tok-valid"))
	if rec.Code != 200 {
		t.Fatalf("public+cookie no format status = %d", rec.Code)
	}
	if got := rec.Header().Get("Vary"); !strings.Contains(got, "Accept") {
		t.Errorf("no format Vary = %q, want Accept", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != imgCacheControlPrivate {
		t.Errorf("no format Cache-Control = %q, want private", got)
	}
}

// 镜像实现 rotateWebPortalToken（readapi/auth_full.go）与 biz 同口径：
// 多端读卡复用同一把 aetrix-web-portal 令牌，不再对不上就吊销全部。
func TestRotateWebPortalTokenReusesFreshRow(t *testing.T) {
	if os.Getenv("MB_TEST_DATABASE_URL") == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	s := imageCookieServer(t)
	ctx := context.Background()
	countActive := func(uid int64) int {
		var n int
		if err := s.store.pool.QueryRow(ctx,
			`SELECT count(*) FROM emby_api_tokens WHERE user_id = $1 AND device_id = $2 AND is_revoked = false`,
			uid, webPortalDeviceID).Scan(&n); err != nil {
			t.Fatalf("count: %v", err)
		}
		return n
	}

	tok1, err := s.rotateWebPortalToken(ctx, 2, "")
	if err != nil {
		t.Fatalf("first rotate: %v", err)
	}
	if len(tok1) != 40 {
		t.Fatalf("token len = %d, want 40", len(tok1))
	}
	if tok2, err := s.rotateWebPortalToken(ctx, 2, ""); err != nil || tok2 != tok1 {
		t.Fatalf("second device rotate = (%q, %v), want %q", tok2, err, tok1)
	}
	if tok3, err := s.rotateWebPortalToken(ctx, 2, "stale-key"); err != nil || tok3 != tok1 {
		t.Fatalf("stale key rotate = (%q, %v), want %q", tok3, err, tok1)
	}
	if n := countActive(2); n != 1 {
		t.Fatalf("active portal rows = %d, want 1", n)
	}
	// 轮换出的明文就是库里摘要对应的令牌（Cookie 鉴权能解析到该用户）。
	r := httptest.NewRequest("GET", "/emby/Items/g-open/Images/Primary", nil)
	r.AddCookie(&http.Cookie{Name: webauth.ImageCookieName, Value: tok1})
	u, herr := s.optionalUser(ctx, r)
	if herr != nil || u == nil || u.ID != 2 {
		t.Fatalf("rotated token should authenticate user 2, got (%v, %+v)", u, herr)
	}

	// 剩余 <=24h：轮换吊销旧行、签发新行；之后无 key 复用新行。
	if _, err := s.store.pool.Exec(ctx,
		`UPDATE emby_api_tokens SET expires_at = $1 WHERE user_id = 2 AND is_revoked = false`,
		time.Now().Add(2*time.Hour)); err != nil {
		t.Fatalf("age token: %v", err)
	}
	tok4, err := s.rotateWebPortalToken(ctx, 2, tok1)
	if err != nil {
		t.Fatalf("near-expiry rotate: %v", err)
	}
	if tok4 == tok1 || len(tok4) != 40 {
		t.Fatalf("near-expiry rotate should issue new token, got %q", tok4)
	}
	if n := countActive(2); n != 1 {
		t.Fatalf("active rows after rotation = %d, want 1", n)
	}
	if tok5, err := s.rotateWebPortalToken(ctx, 2, ""); err != nil || tok5 != tok4 {
		t.Fatalf("reuse after rotation = (%q, %v), want %q", tok5, err, tok4)
	}
}
