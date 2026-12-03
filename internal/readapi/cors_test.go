package readapi

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// CORS 全局中间件对齐 Python cors_origins.py（EA 与 EM 共用同一套）：
// 此前 readapi 无 CORS，网页端从 www 跨域调 cdn 的 /emby/* 时预检
// 无人应答，片库/下一集/推荐全线「加载失败」。

func TestCORSPreflightAllowedOrigin(t *testing.T) {
	s := testServer(t)
	h := s.Handler()
	req := httptest.NewRequest("OPTIONS", "/emby/Users/me/Views", nil)
	req.Header.Set("Origin", "https://www.aetrix.love")
	req.Header.Set("Access-Control-Request-Method", "GET")
	// 请求头名大小写不敏感比对：前端实际发小写 x-emby-token 时也须放行。
	req.Header.Set("Access-Control-Request-Headers", "x-emby-token")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("preflight status = %d, want 200", rec.Code)
	}
	hdr := rec.Header()
	if got := hdr.Get("Access-Control-Allow-Origin"); got != "https://www.aetrix.love" {
		t.Errorf("ACAO = %q, want echo of origin", got)
	}
	if got := hdr.Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Errorf("ACAC = %q, want true", got)
	}
	if got := hdr.Get("Access-Control-Allow-Methods"); got != "GET, POST, PUT, DELETE, PATCH, OPTIONS" {
		t.Errorf("ACAM = %q", got)
	}
	if got := hdr.Get("Access-Control-Allow-Headers"); !strings.Contains(got, "X-Emby-Token") {
		t.Errorf("ACAH = %q, want configured list incl X-Emby-Token", got)
	}
	if got := hdr.Get("Access-Control-Max-Age"); got != "600" {
		t.Errorf("Max-Age = %q, want 600", got)
	}
	if got := hdr.Get("Vary"); !strings.Contains(got, "Origin") {
		t.Errorf("Vary = %q, want Origin", got)
	}
}

func TestCORSPreflightDisallowedOrigin(t *testing.T) {
	s := testServer(t)
	h := s.Handler()
	req := httptest.NewRequest("OPTIONS", "/emby/Users/me/Views", nil)
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Access-Control-Request-Method", "GET")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("preflight status = %d, want 400", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("ACAO = %q, want empty for disallowed origin", got)
	}
}

// 实际请求（哪怕鉴权失败回 401）也必须带 CORS 头，浏览器才读得到响应。
func TestCORSActualRequestAddsHeaders(t *testing.T) {
	s := testServer(t)
	h := s.Handler()
	req := httptest.NewRequest("GET", "/emby/Users/me/Views", nil)
	req.Header.Set("Origin", "https://www.aetrix.love")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	hdr := rec.Header()
	if got := hdr.Get("Access-Control-Allow-Origin"); got != "https://www.aetrix.love" {
		t.Errorf("ACAO = %q, want echo of origin (status %d)", got, rec.Code)
	}
	if got := hdr.Get("Access-Control-Expose-Headers"); !strings.Contains(got, "Content-Range") {
		t.Errorf("Expose = %q, want incl Content-Range", got)
	}
	if got := hdr.Get("Vary"); !strings.Contains(got, "Origin") {
		t.Errorf("Vary = %q, want Origin", got)
	}
}

func TestCORSNoOriginUntouched(t *testing.T) {
	s := testServer(t)
	h := s.Handler()
	req := httptest.NewRequest("GET", "/emby/Users/me/Views", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("ACAO = %q, want empty without Origin", got)
	}
}
