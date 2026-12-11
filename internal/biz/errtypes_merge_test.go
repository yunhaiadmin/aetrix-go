package biz

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcore"
	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
	"github.com/yunhaiadmin/aetrix-go/internal/seeksvc"
	"github.com/yunhaiadmin/aetrix-go/internal/tgbot"
)

// 批 13c：seeksvc.Error / bizcore.GovError / tgbot.GovError 与
// httpx.HTTPError 同形合一（别名），导出名保留不破 API。
func TestErrorTypesMerged13c(t *testing.T) {
	var _ *httpx.HTTPError = &seeksvc.Error{Status: 400, Detail: "x"}
	var _ *httpx.HTTPError = &bizcore.GovError{Status: 403, Detail: "y"}
	var _ *httpx.HTTPError = &tgbot.GovError{Status: 404, Detail: "z"}
	if got := seeksvc.Errf(409, "重复 %d", 1); got.Status != 409 || got.Error() != "重复 1" {
		t.Fatalf("Errf: %+v", got)
	}
}

// accessguard 内联 marshal 形状钉死（批 13c 核查保留）：
// json.Marshal 默认 HTML 转义开、无尾换行、Content-Type 无
// charset，与 httpx.WriteJSON（关转义）字节不同，不委托。
func TestAccessGuardBlockJSONShapePinned(t *testing.T) {
	s := &Server{}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept", "application/json")
	s.accessGuardRespondBlock(rec, req, &accessVerdict{message: "a<b>&c"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("code=%d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content-type=%q", ct)
	}
	if body := rec.Body.String(); body != `{"detail":"a\u003cb\u003e\u0026c"}` {
		t.Fatalf("body=%s", body)
	}
	// 空 message 回落文案。
	rec = httptest.NewRecorder()
	s.accessGuardRespondBlock(rec, req, &accessVerdict{})
	if body := rec.Body.String(); body != `{"detail":"访问受限"}` {
		t.Fatalf("fallback body=%s", body)
	}
}
