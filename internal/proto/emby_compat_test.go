package proto

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 官方 Emby 客户端兼容（工单 #3，Emby for Android / Android TV）：
// 客户端会发小写固定段路径（/emby/users/327），真 Emby 服务端
// 路由大小写不敏感；我方 ServeMux 大小写敏感，小写变体此前 404。
// 折叠只许动固定段，路径参数（ID/名称）原样保留。

func TestLowercaseFixedSegmentsRoute(t *testing.T) {
	s := newTestServer(t)
	// 需鉴权端点无凭据应 401（路由命中），不是 404（未命中）。
	for _, p := range []string{
		"/emby/users/327", // 工单实测形态
		"/emby/users/me",
		"/emby/users",
		"/emby/users/327/policy",
		"/emby/sessions",
		"/emby/items/AbC123/similar", // 参数段大小写保留、固定段折叠
		"/EMBY/USERS/327",
		"/users/327",
	} {
		rec := doReq(s, "GET", p)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("GET %s: status = %d, want 401 (route hit, no credentials), body %s",
				p, rec.Code, rec.Body.String())
		}
	}
	// 写面小写变体同样命中（POST 无凭据 401，不是 404）。
	if rec := doReq(s, "POST", "/emby/users/327/favoriteitems/AbC123"); rec.Code != http.StatusUnauthorized {
		t.Errorf("POST favoriteitems lowercase: status = %d, want 401", rec.Code)
	}
	// 免鉴权静态面小写变体应 200。
	for _, p := range []string{
		"/emby/users/public",
		"/emby/branding/configuration",
		"/emby/branding/css",
		"/emby/localization/culture",
	} {
		rec := doReq(s, "GET", p)
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s: status = %d, want 200, body %s", p, rec.Code, rec.Body.String())
		}
	}
	// 未知路径仍 404，不因折叠误命中。
	rec := doReq(s, "GET", "/emby/nosuchthing/327")
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET unknown: status = %d, want 404", rec.Code)
	}
	// 方法口径不变：小写路径 HEAD 仍 405。
	rec = doReq(s, "HEAD", "/emby/users/327")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("HEAD /emby/users/327: status = %d, want 405", rec.Code)
	}
}

// AuthenticateByName 表单编码：官方客户端手动登录发
// application/x-www-form-urlencoded（Username/Pw），此前只收 JSON
// 回 422。表单与 JSON 双收，字段名大小写变体兼容。
func TestParseLoginBodyForm(t *testing.T) {
	mk := func(body, ct string) (map[string]any, *loginBodyFail) {
		r := httptest.NewRequest("POST", "/emby/Users/AuthenticateByName", strings.NewReader(body))
		if ct != "" {
			r.Header.Set("Content-Type", ct)
		}
		return parseLoginBody(r)
	}
	const formCT = "application/x-www-form-urlencoded"
	creds, fail := mk("Username=alice&Pw=s3cret", formCT)
	if fail != nil || creds["Username"] != "alice" || creds["Pw"] != "s3cret" {
		t.Fatalf("form Username/Pw: creds=%v fail=%+v", creds, fail)
	}
	// 带 charset 参数、字段名小写变体、URL 编码值。
	creds, fail = mk("username=bob&password=p%40ss+word", formCT+"; charset=utf-8")
	if fail != nil {
		t.Fatalf("form lowercase fields: fail=%+v", fail)
	}
	if name, crash := extractCredUsername(creds); crash || name != "bob" {
		t.Fatalf("form username extract: (%q,%v) creds=%v", name, crash, creds)
	}
	if pw := extractCredPassword(creds); !pw.truthy || pw.str != "p@ss word" {
		t.Fatalf("form password extract: %+v creds=%v", pw, creds)
	}
	// Password 大写变体。
	creds, fail = mk("Username=carol&Password=hunter2", formCT)
	if fail != nil || extractCredPassword(creds).str != "hunter2" {
		t.Fatalf("form Password: creds=%v fail=%+v", creds, fail)
	}
	// JSON 路径不回归。
	creds, fail = mk(`{"Username":"dave","Pw":"x"}`, "application/json")
	if fail != nil || creds["Username"] != "dave" {
		t.Fatalf("json still works: creds=%v fail=%+v", creds, fail)
	}
}
