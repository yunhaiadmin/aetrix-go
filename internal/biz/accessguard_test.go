package biz

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAccessGuardIsLocalClient(t *testing.T) {
	for _, ip := range []string{"127.0.0.1", "10.0.0.5", "172.16.3.4", "192.168.1.1", "::1", "fe80::1", "169.254.1.1", "127.0.0.1:8080"} {
		if !accessGuardIsLocalClient(ip) {
			t.Errorf("accessGuardIsLocalClient(%q) = false, want true", ip)
		}
	}
	for _, ip := range []string{"8.8.8.8", "1.1.1.1", "", "unknown", "not-an-ip"} {
		if accessGuardIsLocalClient(ip) {
			t.Errorf("accessGuardIsLocalClient(%q) = true, want false", ip)
		}
	}
}

func TestRenderAccessGuardBlockPageBiz(t *testing.T) {
	page := renderAccessGuardBlockPage("A<B", "ua_blocked", "当前客户端已被站点屏蔽")
	if !strings.Contains(page, "A&lt;B") || !strings.Contains(page, "<title>访问受限 · A&lt;B</title>") {
		t.Fatal("page escaping/title mismatch")
	}
	if !strings.HasPrefix(page, "<!doctype html>\n<html lang=\"zh-CN\">") {
		t.Fatal("page head shape mismatch")
	}
	page = renderAccessGuardBlockPage("", "nope", "")
	if !strings.Contains(page, "当前请求无法处理") || !strings.Contains(page, "<p class=\"site\">本站</p>") ||
		!strings.Contains(page, "<code>nope</code>") {
		t.Fatal("fallback tone/site/note mismatch")
	}
	// message 与 reason 都空才回落「策略限制」。
	page = renderAccessGuardBlockPage("", "", "")
	if !strings.Contains(page, "<code>策略限制</code>") {
		t.Fatal("empty message+reason must fall back to 策略限制")
	}
}

// TestAccessGuardMiddlewareExecution 是执行点贯通测试：规则经热
// 缓存注入（绕开 DB），验证关→放行、UA 命中→403、本网来源→放行。
// 规则判定本身由 adminops2 既有实现与 preview 端点覆盖。
func TestAccessGuardMiddlewareExecution(t *testing.T) {
	s := &Server{log: slog.Default()}
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mkState := func(values map[string]string) *accessGuardState {
		st := newAccessGuardState()
		// 直接以原始值构造规则（与 accessGuardLoadRules 同解析路径
		// 的等价物：借 splitKeywordsBiz/accessGuardBool 组装）。
		mode := strings.ToLower(strings.TrimSpace(values["access_guard_region_mode"]))
		if mode != "block" && mode != "allow" {
			mode = "block"
		}
		st.hot = &accessGuardRules{
			uaEnabled:       accessGuardBool(values["access_guard_ua_enabled"]),
			uaAllow:         splitKeywordsBiz(values["access_guard_ua_allow"]),
			uaDeny:          splitKeywordsBiz(values["access_guard_ua_deny"]),
			regionEnabled:   accessGuardBool(values["access_guard_region_enabled"]),
			regionMode:      mode,
			regionCountries: splitKeywordsBiz(values["access_guard_region_countries"]),
			regionKeywords:  splitKeywordsBiz(values["access_guard_region_keywords"]),
		}
		st.hotDeadline = time.Now().Add(time.Minute)
		return st
	}
	mkReq := func(ua, remote, accept string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/api/user/me", nil)
		r.Header.Set("User-Agent", ua)
		if accept != "" {
			r.Header.Set("Accept", accept)
		}
		r.RemoteAddr = remote
		return r
	}

	// 默认全关：坏 UA 也放行（零行为变化）。
	h := s.accessGuardMiddleware(mkState(map[string]string{}), ok)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, mkReq("BadBot", "8.8.8.8:443", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("disabled: got %d", rec.Code)
	}

	// UA 黑名单开：公网命中 → 403 JSON；浏览器 → HTML 页。
	h = s.accessGuardMiddleware(mkState(map[string]string{
		"access_guard_ua_enabled": "true",
		"access_guard_ua_deny":    "badbot",
	}), ok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, mkReq("BadBot/2.0", "8.8.8.8:443", "application/json"))
	if rec.Code != http.StatusForbidden || rec.Body.String() != `{"detail":"当前客户端已被站点屏蔽"}` {
		t.Fatalf("denied: code=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, mkReq("BadBot/2.0", "8.8.8.8:443", "text/html"))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "你的客户端已被本站屏蔽") {
		t.Fatalf("denied html: code=%d", rec.Code)
	}
	// 同 UA 从内网来 → 放行（防自锁保险）。
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, mkReq("BadBot/2.0", "192.168.1.10:443", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("local client: got %d", rec.Code)
	}
	// 正常 UA 公网 → 放行。
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, mkReq("Mozilla/5.0", "8.8.8.8:443", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("clean UA: got %d", rec.Code)
	}
}
