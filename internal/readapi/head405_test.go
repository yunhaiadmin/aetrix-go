package readapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// DV-85：readapi 方法口径对齐 Python（FastAPI GET 路由对 HEAD 回
// 405，见 DV-37）。routeHandler 只放行 GET，HEAD 与其余方法一律
// FastAPI 形 405；图片路由同闸。GET 行为不受影响。

func TestRouteHandlerHead405(t *testing.T) {
	s := testServer(t)
	called := false
	h := s.routeHandler("/Users/{uid}/Views", func(w http.ResponseWriter, r *http.Request, params map[string]string) {
		called = true
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	for _, method := range []string{http.MethodHead, http.MethodPost, http.MethodPut, http.MethodDelete} {
		called = false
		req := httptest.NewRequest(method, "/emby/Users/1/Views", nil)
		rec := httptest.NewRecorder()
		h(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s: status = %d, want 405", method, rec.Code)
		}
		if called {
			t.Errorf("%s: handler was called, want gate rejection", method)
		}
		if !strings.Contains(rec.Body.String(), "Method Not Allowed") {
			t.Errorf("%s: body = %q, want FastAPI-shaped 405 detail", method, rec.Body.String())
		}
	}

	called = false
	req := httptest.NewRequest(http.MethodGet, "/emby/Users/1/Views", nil)
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusOK || !called {
		t.Errorf("GET: status = %d called = %v, want 200/true", rec.Code, called)
	}
}

func TestRouteHandlerHead405ImageRoute(t *testing.T) {
	s := testServer(t)
	h := s.routeHandler("/Items/{id}/Images/{type}", func(w http.ResponseWriter, r *http.Request, params map[string]string) {
		w.WriteHeader(http.StatusOK)
	})
	req := httptest.NewRequest(http.MethodHead, "/emby/Items/abc/Images/Primary", nil)
	rec := httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("HEAD image route: status = %d, want 405", rec.Code)
	}
}

// emitImage 的 GET 口径在去 HEAD 后逐字不变：条件请求 304、
// 正文原样写出。
func TestEmitImageGetUnchanged(t *testing.T) {
	s := testServer(t)
	resp := &imgResp{
		status: 200, contentType: "image/jpeg", etag: `"1-3"`,
		cacheControl: "private, max-age=86400", body: []byte("abc"),
	}
	req := httptest.NewRequest(http.MethodGet, "/emby/Items/x/Images/Primary", nil)
	req.Header.Set("If-None-Match", `"1-3"`)
	rec := httptest.NewRecorder()
	s.emitImage(rec, req, resp)
	if rec.Code != http.StatusNotModified {
		t.Errorf("GET conditional: status = %d, want 304", rec.Code)
	}

	req2 := httptest.NewRequest(http.MethodGet, "/emby/Items/x/Images/Primary", nil)
	rec2 := httptest.NewRecorder()
	s.emitImage(rec2, req2, resp)
	if rec2.Code != http.StatusOK || rec2.Body.String() != "abc" {
		t.Errorf("GET body: status = %d body = %q, want 200/\"abc\"", rec2.Code, rec2.Body.String())
	}
}
