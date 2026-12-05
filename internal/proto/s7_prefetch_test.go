package proto

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestPrefetchInternalTokenGate 覆盖内部口的开关语义：未配令牌恒
// 404（口关闭）；配了令牌后无/错令牌 401。两条路径都在触库前
// 返回，故用不连库的测试 Server。
func TestPrefetchInternalTokenGate(t *testing.T) {
	post := func(h http.HandlerFunc, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/internal/prefetch",
			strings.NewReader(`{"item_id":1,"kind":"head"}`))
		if token != "" {
			req.Header.Set("X-Prefetch-Token", token)
		}
		rec := httptest.NewRecorder()
		h(rec, req)
		return rec
	}
	// 未配令牌（置空模拟）：恒 404。
	t.Setenv("PROTO_PREFETCH_TOKEN", "")
	s := newTestServer(t)
	if rec := post(s.PrefetchInternalHandler(), "anything"); rec.Code != http.StatusNotFound {
		t.Errorf("no token configured: status = %d, want 404", rec.Code)
	}
	// 配令牌后（Load 时快照进程 env）：无/错令牌 401。
	t.Setenv("PROTO_PREFETCH_TOKEN", "test-token-123")
	s2 := newTestServer(t)
	if rec := post(s2.PrefetchInternalHandler(), ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("missing token header: status = %d, want 401", rec.Code)
	}
	if rec := post(s2.PrefetchInternalHandler(), "wrong"); rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong token: status = %d, want 401", rec.Code)
	}
}
