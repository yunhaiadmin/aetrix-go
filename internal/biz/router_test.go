package biz

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func okHandler(body string) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request, params map[string]string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(body))
	}
}

func doReq(rt *Router, method, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	rt.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

// DV-37 口径钉子：只登记 GET 的路由收到 HEAD 回 405（不是 200）。
func TestRouterHeadOnGetOnlyIs405(t *testing.T) {
	rt := &Router{}
	rt.Handle([]string{"GET"}, "/api/admin/plugins", okHandler(`{"plugins":[]}`))
	rec := doReq(rt, "HEAD", "/api/admin/plugins")
	if rec.Code != 405 {
		t.Fatalf("HEAD on GET-only route = %d, want 405", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Method Not Allowed") {
		t.Fatalf("body = %q", rec.Body.String())
	}
	if allow := rec.Header().Get("Allow"); allow != "GET" {
		t.Fatalf("Allow = %q, want GET", allow)
	}
}

func TestRouterOptions405AndAllowUnion(t *testing.T) {
	rt := &Router{}
	rt.Handle([]string{"GET", "POST", "PUT", "PATCH", "DELETE"},
		"/api/plugins/{plugin_id}/{path:path}", okHandler(`{}`))
	rec := doReq(rt, "OPTIONS", "/api/plugins/a.b/x")
	if rec.Code != 405 {
		t.Fatalf("OPTIONS = %d, want 405", rec.Code)
	}
	allow := rec.Header().Get("Allow")
	for _, m := range []string{"DELETE", "GET", "PATCH", "POST", "PUT"} {
		if !strings.Contains(allow, m) {
			t.Fatalf("Allow %q missing %s", allow, m)
		}
	}
}

func TestRouterNotFoundShape(t *testing.T) {
	rt := &Router{}
	rt.Handle([]string{"GET"}, "/api/health", okHandler(`{}`))
	rec := doReq(rt, "GET", "/nope")
	if rec.Code != 404 || rec.Body.String() != `{"detail":"Not Found"}` {
		t.Fatalf("got %d %q", rec.Code, rec.Body.String())
	}
}

func TestRouterCatchAllAndParams(t *testing.T) {
	rt := &Router{}
	var got map[string]string
	rt.Handle([]string{"GET"}, "/api/plugins/{plugin_id}/{path:path}",
		func(w http.ResponseWriter, r *http.Request, params map[string]string) {
			got = params
			w.WriteHeader(200)
		})
	rec := doReq(rt, "GET", "/api/plugins/aetrix.tickets/tickets/12/messages")
	if rec.Code != 200 {
		t.Fatalf("code = %d", rec.Code)
	}
	if got["plugin_id"] != "aetrix.tickets" || got["path"] != "tickets/12/messages" {
		t.Fatalf("params = %v", got)
	}
	// 通配前的分隔斜杠必须存在：/api/plugins/{id} 无尾段不命中。
	rec = doReq(rt, "GET", "/api/plugins/aetrix.tickets")
	if rec.Code != 404 {
		t.Fatalf("bare plugin path code = %d, want 404", rec.Code)
	}
	// 尾斜杠形态命中且 path 为空。
	rec = doReq(rt, "GET", "/api/plugins/aetrix.tickets/")
	if rec.Code != 200 || got["path"] != "" {
		t.Fatalf("trailing slash: code=%d path=%q", rec.Code, got["path"])
	}
}

func TestRouterTrailingSlashStripped(t *testing.T) {
	rt := &Router{}
	rt.Handle([]string{"GET"}, "/api/admin/plugins", okHandler(`{"plugins":[]}`))
	rec := doReq(rt, "GET", "/api/admin/plugins/")
	if rec.Code != 200 {
		t.Fatalf("code = %d, want 200", rec.Code)
	}
}
