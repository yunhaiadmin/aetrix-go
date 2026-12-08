package httpx

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 本文件钉住 CORS 中间件与 Python cors_origins.py + Starlette
// CORSMiddleware 的对齐口径（三服务共用这一份实现）。

func stubHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("stub"))
	})
}

func preflight(h http.Handler, path, origin, method, reqHeaders string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodOptions, path, nil)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if method != "" {
		req.Header.Set("Access-Control-Request-Method", method)
	}
	if reqHeaders != "" {
		req.Header.Set("Access-Control-Request-Headers", reqHeaders)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestResolveOrigins(t *testing.T) {
	// 空 / 纯空白 → 缺省本站清单。
	for _, raw := range []string{"", "   "} {
		got := ResolveOrigins(raw)
		if len(got) != 4 || got[0] != "https://www.aetrix.love" || got[3] != "https://emby.aetrix.love" {
			t.Errorf("ResolveOrigins(%q) = %v, want default site list", raw, got)
		}
	}
	// env 覆盖：逗号拆分、去空白、丢空项。
	got := ResolveOrigins(" https://a.example ,,https://b.example ,")
	if len(got) != 2 || got[0] != "https://a.example" || got[1] != "https://b.example" {
		t.Errorf("ResolveOrigins override = %v", got)
	}
	// 非空但全是分隔符 → 空列表（与 Python 同口径：谁都不放行），
	// 不回落缺省清单。
	if got := ResolveOrigins(",,"); len(got) != 0 {
		t.Errorf("ResolveOrigins(\",,\") = %v, want empty", got)
	}
	// 缺省清单绝不含 "*"，且返回值是副本（改它不污染包级清单）。
	got = ResolveOrigins("")
	for _, o := range got {
		if o == "*" {
			t.Fatal("default origins must never contain *")
		}
	}
	got[0] = "mutated"
	if again := ResolveOrigins(""); again[0] == "mutated" {
		t.Error("ResolveOrigins must return a copy of the default list")
	}
}

func TestPreflightAllowed(t *testing.T) {
	h := CORS("", stubHandler())
	rec := preflight(h, "/emby/Users/me/Views", "https://www.aetrix.love", "GET", "x-emby-token")
	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	hdr := rec.Header()
	if got := hdr.Get("Access-Control-Allow-Origin"); got != "https://www.aetrix.love" {
		t.Errorf("ACAO = %q", got)
	}
	if got := hdr.Get("Access-Control-Allow-Methods"); got != "GET, POST, PUT, DELETE, PATCH, OPTIONS" {
		t.Errorf("ACAM = %q", got)
	}
	if got := hdr.Get("Access-Control-Allow-Headers"); got != "Content-Type, Authorization, X-Emby-Authorization, X-Emby-Token, X-MediaBrowser-Token, X-Device-Id, Range, X-Aetrix-Client" {
		t.Errorf("ACAH = %q", got)
	}
	if got := hdr.Get("Access-Control-Max-Age"); got != "600" {
		t.Errorf("Max-Age = %q, want 600", got)
	}
	if got := hdr.Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Errorf("ACAC = %q", got)
	}
	if got := hdr.Get("Vary"); !strings.Contains(got, "Origin") {
		t.Errorf("Vary = %q", got)
	}
	if rec.Body.String() != "OK" {
		t.Errorf("body = %q, want OK", rec.Body.String())
	}
}

func TestPreflightAllDefaultOrigins(t *testing.T) {
	h := CORS("", stubHandler())
	for _, origin := range []string{
		"https://www.aetrix.love", "https://aetrix.love",
		"https://cdn.aetrix.love", "https://emby.aetrix.love",
	} {
		rec := preflight(h, "/x", origin, "POST", "")
		if rec.Code != 200 {
			t.Errorf("origin %s: status = %d, want 200", origin, rec.Code)
		}
	}
}

func TestPreflightDisallowedOrigin(t *testing.T) {
	h := CORS("", stubHandler())
	rec := preflight(h, "/x", "https://evil.example", "GET", "")
	if rec.Code != 400 {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("ACAO = %q, want empty", got)
	}
	if !strings.Contains(rec.Body.String(), "Disallowed CORS origin") {
		t.Errorf("body = %q", rec.Body.String())
	}
}

func TestPreflightDisallowedMethodAndHeaders(t *testing.T) {
	h := CORS("", stubHandler())
	// 来源合法但方法不在清单 → 400（Starlette 口径）。
	rec := preflight(h, "/x", "https://www.aetrix.love", "TRACE", "")
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "method") {
		t.Errorf("method case: status = %d body = %q", rec.Code, rec.Body.String())
	}
	// 请求头不在清单 → 400。
	rec = preflight(h, "/x", "https://www.aetrix.love", "GET", "X-Custom-Nope")
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "headers") {
		t.Errorf("headers case: status = %d body = %q", rec.Code, rec.Body.String())
	}
	// 清单内请求头大小写混写 → 放行。
	rec = preflight(h, "/x", "https://www.aetrix.love", "GET", "content-type, RANGE")
	if rec.Code != 200 {
		t.Errorf("mixed-case allowed headers: status = %d, want 200", rec.Code)
	}
}

// X-Aetrix-Client 是网页播放器给 PlaybackInfo 加的标记头（服务端凭
// 它追加音频转码源，见 #157）：预检必须放行，否则浏览器直接拦掉
// 整个 PlaybackInfo 请求、播放器报 Network Error（2026-12-08
// 《香肠派对》S01E01 真机事故：三次 OPTIONS 预检全 400）。
func TestPreflightAllowsAetrixClient(t *testing.T) {
	h := CORS("", stubHandler())
	// 单头。
	rec := preflight(h, "/x", "https://www.aetrix.love", "GET", "x-aetrix-client")
	if rec.Code != 200 {
		t.Fatalf("single header: status = %d, want 200", rec.Code)
	}
	// 实际请求的三头组合（webPlayer.ts 的 PlaybackInfo 请求形态）。
	rec = preflight(h, "/x", "https://www.aetrix.love", "GET", "authorization, content-type, x-aetrix-client")
	if rec.Code != 200 {
		t.Fatalf("three-header combo: status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Headers"); !strings.Contains(got, "X-Aetrix-Client") {
		t.Errorf("ACAH = %q, want X-Aetrix-Client listed", got)
	}
}

func TestActualRequestAllowedOrigin(t *testing.T) {
	h := CORS("", stubHandler())
	req := httptest.NewRequest("GET", "/emby/Items", nil)
	req.Header.Set("Origin", "https://cdn.aetrix.love")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Body.String() != "stub" {
		t.Fatalf("status = %d body = %q", rec.Code, rec.Body.String())
	}
	hdr := rec.Header()
	if got := hdr.Get("Access-Control-Allow-Origin"); got != "https://cdn.aetrix.love" {
		t.Errorf("ACAO = %q", got)
	}
	if got := hdr.Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Errorf("ACAC = %q", got)
	}
	if got := hdr.Get("Access-Control-Expose-Headers"); got != "Content-Range, Accept-Ranges, Content-Length" {
		t.Errorf("Expose = %q", got)
	}
	if got := hdr.Get("Vary"); !strings.Contains(got, "Origin") {
		t.Errorf("Vary = %q", got)
	}
}

func TestActualRequestDisallowedOrigin(t *testing.T) {
	h := CORS("", stubHandler())
	req := httptest.NewRequest("GET", "/x", nil)
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200 (request still served)", rec.Code)
	}
	hdr := rec.Header()
	if got := hdr.Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("ACAO = %q, want empty", got)
	}
	if got := hdr.Get("Access-Control-Expose-Headers"); got != "" {
		t.Errorf("Expose = %q, want empty", got)
	}
	// Starlette 口径：带 Origin 的响应恒带 Vary: Origin。
	if got := hdr.Get("Vary"); !strings.Contains(got, "Origin") {
		t.Errorf("Vary = %q, want Origin", got)
	}
}

func TestNoOriginPassthrough(t *testing.T) {
	h := CORS("", stubHandler())
	req := httptest.NewRequest("GET", "/x", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("ACAO = %q, want empty", got)
	}
	if got := rec.Header().Get("Vary"); got != "" {
		t.Errorf("Vary = %q, want empty (middleware must not touch)", got)
	}
}

// 非预检 OPTIONS（无 ACRM）不归中间件应答，透传给下游（下游自决
// 405 等口径），但实际请求规则仍给它加 CORS 头。
func TestNonPreflightOptionsPassthrough(t *testing.T) {
	h := CORS("", stubHandler())
	req := httptest.NewRequest(http.MethodOptions, "/x", nil)
	req.Header.Set("Origin", "https://www.aetrix.love")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Body.String() != "stub" {
		t.Fatalf("body = %q, want stub (passed through)", rec.Body.String())
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://www.aetrix.love" {
		t.Errorf("ACAO = %q", got)
	}
}

// 绕行路径：预检形状的 OPTIONS 也整体放行给下游端点，中间件不接管。
func TestBypassPath(t *testing.T) {
	h := CORS("", stubHandler())
	rec := preflight(h, "/speedtest/bin", "https://www.aetrix.love", "GET", "")
	if rec.Body.String() != "stub" {
		t.Fatalf("body = %q, want stub (bypassed to endpoint)", rec.Body.String())
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("ACAO = %q, want empty (middleware must not answer bypass path)", got)
	}
}

func TestEnvOverrideOrigins(t *testing.T) {
	h := CORS("https://example.com", stubHandler())
	rec := preflight(h, "/x", "https://example.com", "GET", "")
	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200 for env-listed origin", rec.Code)
	}
	rec = preflight(h, "/x", "https://www.aetrix.love", "GET", "")
	if rec.Code != 400 {
		t.Fatalf("status = %d, want 400 for default origin under override", rec.Code)
	}
}

// 下游已写 Vary 时只并入 Origin、不重复添加。
func TestVaryMerge(t *testing.T) {
	downstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Vary", "Accept-Encoding")
		w.WriteHeader(http.StatusOK)
	})
	h := CORS("", downstream)
	req := httptest.NewRequest("GET", "/x", nil)
	req.Header.Set("Origin", "https://www.aetrix.love")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	vary := strings.Join(rec.Header().Values("Vary"), ",")
	if !strings.Contains(vary, "Accept-Encoding") || !strings.Contains(vary, "Origin") {
		t.Errorf("Vary = %q, want both Accept-Encoding and Origin", vary)
	}
}
