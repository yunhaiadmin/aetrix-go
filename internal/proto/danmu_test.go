package proto

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yunhaiadmin/aetrix-go/internal/danmusrc"
)

// 第三方弹幕口停服守卫：任何条目都立即回空文档，不查库不拉源
// （Server 零值、无 pool 也必须成立），避免起播被弹幕阻塞。
func TestHandleDanmuReturnsEmptyImmediately(t *testing.T) {
	s := &Server{}
	for _, id := range []string{"123", "some-guid", ""} {
		req := httptest.NewRequest(http.MethodGet, "/api/danmu/"+id, nil)
		rec := httptest.NewRecorder()
		s.handleDanmu(rec, req, map[string]string{"item_id": id})
		if rec.Code != http.StatusOK {
			t.Fatalf("id=%q status=%d, want 200", id, rec.Code)
		}
		if got := rec.Body.String(); got != danmusrc.EmptyXML {
			t.Fatalf("id=%q body=%q, want EmptyXML", id, got)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "text/xml; charset=utf-8" {
			t.Fatalf("id=%q content-type=%q", id, ct)
		}
	}
}
