package readapi

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// 批 13b 钉死：readapi writeDetail 非 5xx 走流式 writeJSON，
// 带尾换行——与 httpx.WriteDetail（无尾换行）字节形状不同，
// 协议面不并入 httpx 出口。5xx 与全站一致走错误信封。
func TestWriteDetailShapePinned(t *testing.T) {
	rec := httptest.NewRecorder()
	writeDetail(rec, 404, "Not found")
	if rec.Code != 404 || rec.Body.String() != "{\"detail\":\"Not found\"}\n" {
		t.Fatalf("non-5xx: %d %q", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	writeDetail(rec, 500, "查询失败")
	body := rec.Body.String()
	if rec.Code != 500 || !strings.Contains(body, `"code":"query_failed"`) ||
		!strings.Contains(body, `"detail":"查询失败"`) || strings.HasSuffix(body, "\n") {
		t.Fatalf("5xx envelope: %d %q", rec.Code, body)
	}
}
