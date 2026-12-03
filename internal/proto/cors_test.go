package proto

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// CORS 全局中间件对齐 Python cors_origins.py（EA 与 EM 共用同一套）：
// 此前 proto 无 CORS，预检 OPTIONS 被 getOnly 路由回 405，网页端
// 跨域调用全线「加载失败」。

func TestCORSPreflightAllowedOrigin(t *testing.T) {
	s := newTestServer(t)
	h := s.Handler()
	req := httptest.NewRequest("OPTIONS", "/emby/Shows/NextUp", nil)
	req.Header.Set("Origin", "https://www.aetrix.love")
	req.Header.Set("Access-Control-Request-Method", "GET")
	req.Header.Set("Access-Control-Request-Headers", "X-Emby-Token")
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
}

func TestCORSPreflightDisallowedOrigin(t *testing.T) {
	s := newTestServer(t)
	h := s.Handler()
	req := httptest.NewRequest("OPTIONS", "/emby/Shows/NextUp", nil)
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

func TestCORSActualRequestAddsHeaders(t *testing.T) {
	s := newTestServer(t)
	h := s.Handler()
	req := httptest.NewRequest("GET", "/emby/System/Ping", nil)
	req.Header.Set("Origin", "https://cdn.aetrix.love")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	hdr := rec.Header()
	if got := hdr.Get("Access-Control-Allow-Origin"); got != "https://cdn.aetrix.love" {
		t.Errorf("ACAO = %q, want echo of origin", got)
	}
	if got := hdr.Get("Access-Control-Expose-Headers"); !strings.Contains(got, "Accept-Ranges") {
		t.Errorf("Expose = %q, want incl Accept-Ranges", got)
	}
	if got := hdr.Get("Vary"); !strings.Contains(got, "Origin") {
		t.Errorf("Vary = %q, want Origin", got)
	}
}

func TestCORSNoOriginUntouched(t *testing.T) {
	s := newTestServer(t)
	h := s.Handler()
	req := httptest.NewRequest("GET", "/emby/System/Ping", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("ACAO = %q, want empty without Origin", got)
	}
}
