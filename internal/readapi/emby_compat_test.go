package readapi

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// 官方 Emby 客户端小写固定段（工单 #3）：只读面同样须命中路由
// （无凭据 401），而不是 404。参数段大小写原样保留。
func TestLowercaseFixedSegmentsRoute(t *testing.T) {
	s := testServer(t)
	h := s.Handler()
	for _, p := range []string{
		"/emby/users/327/views",
		"/emby/users/327/items",
		"/emby/users/327/items/resume",
		"/emby/users/327/items/latest",
		"/emby/items",
		"/emby/shows/AbC123/seasons",
		"/emby/shows/nextup",
		"/users/327/views",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", p, nil))
		if rec.Code != 401 {
			t.Errorf("GET %s: status = %d, want 401 (route hit), body %s",
				p, rec.Code, rec.Body.String())
		}
	}
	// 字面段优先于 {id}：小写 counts 不许落到详情 handler。
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/emby/items/counts", nil))
	if strings.Contains(rec.Body.String(), "Item not found") {
		t.Errorf("lowercase counts routed to detail handler: %s", rec.Body.String())
	}
}
