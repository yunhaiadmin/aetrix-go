package webauth

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestIsHTTPSRequest(t *testing.T) {
	cases := []struct {
		name string
		mut  func(r *http.Request)
		want bool
	}{
		{"plain http", func(r *http.Request) {}, false},
		{"tls", func(r *http.Request) { r.TLS = &tls.ConnectionState{} }, true},
		{"x-forwarded-proto https", func(r *http.Request) { r.Header.Set("X-Forwarded-Proto", "https") }, true},
		{"x-forwarded-proto list", func(r *http.Request) { r.Header.Set("X-Forwarded-Proto", "https, http") }, true},
		{"x-forwarded-proto http", func(r *http.Request) { r.Header.Set("X-Forwarded-Proto", "http") }, false},
		{"cf-visitor https", func(r *http.Request) { r.Header.Set("CF-Visitor", `{"scheme":"https"}`) }, true},
		{"cf-visitor http", func(r *http.Request) { r.Header.Set("CF-Visitor", `{"scheme":"http"}`) }, false},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "http://www.aetrix.love/emby/Items/1/Images/Primary", nil)
		c.mut(r)
		if got := IsHTTPSRequest(r); got != c.want {
			t.Errorf("%s: IsHTTPSRequest = %v, want %v", c.name, got, c.want)
		}
	}
	if IsHTTPSRequest(nil) {
		t.Error("nil request should not be https")
	}
}

func TestSetImageCookieAttributes(t *testing.T) {
	req := httptest.NewRequest("GET", "https://www.aetrix.love/api/user/emby/server", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	SetImageCookie(rec, req, "abc123", 30*86400)
	c := rec.Result().Cookies()
	if len(c) != 1 {
		t.Fatalf("SetImageCookie wrote %d cookies, want 1", len(c))
	}
	got := c[0]
	if got.Name != ImageCookieName || got.Value != "abc123" {
		t.Errorf("cookie name/value = %s=%q", got.Name, got.Value)
	}
	if got.Path != ImageCookiePath {
		t.Errorf("Path = %q, want %q", got.Path, ImageCookiePath)
	}
	if ImageCookiePath != "/emby" {
		t.Errorf("ImageCookiePath = %q, want /emby", ImageCookiePath)
	}
	if got.Domain != "" {
		t.Errorf("Domain = %q, want host-only (empty)", got.Domain)
	}
	if !got.HttpOnly {
		t.Error("HttpOnly should be true")
	}
	if !got.Secure {
		t.Error("Secure should be true on https")
	}
	if got.SameSite != http.SameSiteLaxMode {
		t.Errorf("SameSite = %v, want Lax", got.SameSite)
	}
	if got.MaxAge != 30*86400 {
		t.Errorf("MaxAge = %d, want %d", got.MaxAge, 30*86400)
	}

	// 本地 http 请求：Secure 不开，Cookie 仍可写入。
	rec2 := httptest.NewRecorder()
	SetImageCookie(rec2, httptest.NewRequest("GET", "http://127.0.0.1:8081/api/user/emby/server", nil), "tok", 60)
	got2 := rec2.Result().Cookies()[0]
	if got2.Secure {
		t.Error("Secure should be false on plain http")
	}
	if got2.MaxAge != 60 {
		t.Errorf("MaxAge = %d, want 60", got2.MaxAge)
	}
}

func TestClearImageCookie(t *testing.T) {
	req := httptest.NewRequest("GET", "https://www.aetrix.love/api/user/auth/logout", nil)
	rec := httptest.NewRecorder()
	ClearImageCookie(rec, req)
	cs := rec.Result().Cookies()
	if len(cs) != 1 {
		t.Fatalf("ClearImageCookie wrote %d cookies, want 1", len(cs))
	}
	c := cs[0]
	if c.Name != ImageCookieName || c.Value != "" {
		t.Errorf("clear cookie = %s=%q", c.Name, c.Value)
	}
	if c.Path != ImageCookiePath || c.MaxAge >= 0 {
		t.Errorf("clear cookie path=%q maxAge=%d, want /emby and <0 (Max-Age=0)", c.Path, c.MaxAge)
	}
	if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
		t.Errorf("clear cookie attrs not preserved: %+v", c)
	}
	if !c.Secure {
		t.Error("clear cookie should be Secure on https")
	}
	if !strings.Contains(rec.Header().Get("Set-Cookie"), "Max-Age=0") {
		t.Errorf("Set-Cookie = %q, want Max-Age=0", rec.Header().Get("Set-Cookie"))
	}
}

func TestImageCookieToken(t *testing.T) {
	r := httptest.NewRequest("GET", "/emby/Items/1/Images/Primary", nil)
	if got := ImageCookieToken(r); got != "" {
		t.Errorf("no cookie: got %q, want empty", got)
	}
	r.AddCookie(&http.Cookie{Name: ImageCookieName, Value: "  tok-1  "})
	if got := ImageCookieToken(r); got != "tok-1" {
		t.Errorf("cookie token = %q, want tok-1", got)
	}
	// 其他名字的 Cookie 不认。
	r2 := httptest.NewRequest("GET", "/emby/Items/1/Images/Primary", nil)
	r2.AddCookie(&http.Cookie{Name: "access_token", Value: "jwt"})
	if got := ImageCookieToken(r2); got != "" {
		t.Errorf("other cookie: got %q, want empty", got)
	}
}

func TestWebPortalTokenPlaintext(t *testing.T) {
	secret := []byte("test-secret")
	a := WebPortalTokenPlaintext(secret, 1, 10)
	if len(a) != 40 {
		t.Fatalf("len = %d, want 40 (hex of 20 bytes)", len(a))
	}
	for _, ch := range a {
		if !strings.ContainsRune("0123456789abcdef", ch) {
			t.Fatalf("non-lower-hex char %q in %q", ch, a)
		}
	}
	if b := WebPortalTokenPlaintext(secret, 1, 10); b != a {
		t.Errorf("not deterministic: %q != %q", a, b)
	}
	if b := WebPortalTokenPlaintext(secret, 1, 11); b == a {
		t.Error("different row id must derive different token")
	}
	if b := WebPortalTokenPlaintext(secret, 2, 10); b == a {
		t.Error("different user id must derive different token")
	}
	if b := WebPortalTokenPlaintext([]byte("other-secret"), 1, 10); b == a {
		t.Error("different secret must derive different token")
	}
}
