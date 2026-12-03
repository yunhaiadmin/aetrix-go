package biz

import (
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
)

// CORS 全局中间件对齐 Python cors_origins.py（SiteCorsMiddleware）：
// 此前 biz 无全局 CORS，浏览器预检 OPTIONS 打到路由层拿 405，网页端
// 跨域调 /emby/* 全线「加载失败」。本文件钉住装配后的口径：
// 白名单预检由中间件应答、白名单实际请求回显来源、/speedtest/bin
// 绕行给端点自管。

func corsPreflightReq(path, origin, reqMethod, reqHeaders string) *httptest.ResponseRecorder {
	s := &Server{log: slog.Default()}
	h := s.Handler()
	req := httptest.NewRequest("OPTIONS", path, nil)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if reqMethod != "" {
		req.Header.Set("Access-Control-Request-Method", reqMethod)
	}
	if reqHeaders != "" {
		req.Header.Set("Access-Control-Request-Headers", reqHeaders)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestCORSPreflightAllowedOrigin(t *testing.T) {
	rec := corsPreflightReq("/api/health", "https://www.aetrix.love", "GET", "X-Emby-Token")
	if rec.Code != 200 {
		t.Fatalf("preflight status = %d, want 200", rec.Code)
	}
	h := rec.Header()
	if got := h.Get("Access-Control-Allow-Origin"); got != "https://www.aetrix.love" {
		t.Errorf("ACAO = %q, want echo of origin", got)
	}
	if got := h.Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Errorf("ACAC = %q, want true", got)
	}
	if got := h.Get("Access-Control-Allow-Methods"); got != "GET, POST, PUT, DELETE, PATCH, OPTIONS" {
		t.Errorf("ACAM = %q", got)
	}
	if got := h.Get("Access-Control-Allow-Headers"); !strings.Contains(got, "X-Emby-Token") {
		t.Errorf("ACAH = %q, want configured list incl X-Emby-Token", got)
	}
	if got := h.Get("Access-Control-Max-Age"); got != "600" {
		t.Errorf("Max-Age = %q, want 600", got)
	}
	if got := h.Get("Vary"); !strings.Contains(got, "Origin") {
		t.Errorf("Vary = %q, want Origin", got)
	}
}

func TestCORSPreflightDisallowedOrigin(t *testing.T) {
	rec := corsPreflightReq("/api/health", "https://evil.example", "GET", "")
	if rec.Code != 400 {
		t.Fatalf("preflight status = %d, want 400", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("ACAO = %q, want empty for disallowed origin", got)
	}
}

func TestCORSActualRequestAddsHeaders(t *testing.T) {
	s := &Server{log: slog.Default()}
	h := s.Handler()
	req := httptest.NewRequest("GET", "/api/cors-probe-unregistered", nil)
	req.Header.Set("Origin", "https://cdn.aetrix.love")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 404 {
		t.Fatalf("status = %d, want 404 (unregistered path)", rec.Code)
	}
	hdr := rec.Header()
	if got := hdr.Get("Access-Control-Allow-Origin"); got != "https://cdn.aetrix.love" {
		t.Errorf("ACAO = %q, want echo of origin", got)
	}
	if got := hdr.Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Errorf("ACAC = %q, want true", got)
	}
	if got := hdr.Get("Access-Control-Expose-Headers"); !strings.Contains(got, "Content-Range") {
		t.Errorf("Expose = %q, want incl Content-Range", got)
	}
	if got := hdr.Get("Vary"); !strings.Contains(got, "Origin") {
		t.Errorf("Vary = %q, want Origin", got)
	}
}

func TestCORSNoOriginUntouched(t *testing.T) {
	s := &Server{log: slog.Default()}
	h := s.Handler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/cors-probe-unregistered", nil))
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("ACAO = %q, want empty without Origin", got)
	}
	if got := rec.Header().Get("Access-Control-Expose-Headers"); got != "" {
		t.Errorf("Expose = %q, want empty without Origin", got)
	}
}

// /speedtest/bin 绕行：预检与实际请求都归端点自管（ACAO *、
// Max-Age 86400），全局中间件不许改写成白名单回显。
func TestCORSSpeedtestBypass(t *testing.T) {
	rec := corsPreflightReq("/speedtest/bin", "https://www.aetrix.love", "GET", "")
	if rec.Code != 204 {
		t.Fatalf("speedtest preflight status = %d, want 204 (endpoint)", rec.Code)
	}
	h := rec.Header()
	if got := h.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("ACAO = %q, want * (endpoint-managed)", got)
	}
	if got := h.Get("Access-Control-Allow-Methods"); got != "GET, OPTIONS" {
		t.Errorf("ACAM = %q, want endpoint's GET, OPTIONS", got)
	}
	if got := h.Get("Access-Control-Max-Age"); got != "86400" {
		t.Errorf("Max-Age = %q, want 86400 (endpoint)", got)
	}

	s := &Server{log: slog.Default()}
	req := httptest.NewRequest("GET", "/speedtest/bin?mb=1", nil)
	req.Header.Set("Origin", "https://www.aetrix.love")
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, req)
	if rec2.Code != 200 {
		t.Fatalf("speedtest GET status = %d, want 200", rec2.Code)
	}
	if got := rec2.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("GET ACAO = %q, want * (endpoint-managed, not middleware echo)", got)
	}
}

// CORS_ORIGINS env 覆盖缺省清单（biz 未装配 envCfg 时走进程环境）。
func TestCORSEnvOverride(t *testing.T) {
	t.Setenv("CORS_ORIGINS", "https://example.com, https://foo.test")
	rec := corsPreflightReq("/api/health", "https://foo.test", "GET", "")
	if rec.Code != 200 {
		t.Fatalf("preflight from env-listed origin = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://foo.test" {
		t.Errorf("ACAO = %q, want https://foo.test", got)
	}
	rec = corsPreflightReq("/api/health", "https://www.aetrix.love", "GET", "")
	if rec.Code != 400 {
		t.Fatalf("preflight from default-listed origin under env override = %d, want 400", rec.Code)
	}
}
