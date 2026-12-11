package proto

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// 批 13b 钉死：proto writeInternalError/fail500 文案
// "Internal Server Error"，与 biz 面「服务器内部错误」不同，
// 两面各保留；信封形状与逐点码口径不变。
func TestWriteInternalErrorDetailPinned(t *testing.T) {
	rec := httptest.NewRecorder()
	writeInternalError(rec, "some_failed")
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), `"detail":"Internal Server Error"`) ||
		!strings.Contains(rec.Body.String(), `"code":"some_failed"`) {
		t.Fatalf("proto internal: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	fail500(rec)
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), `"code":"proto_internal_error"`) {
		t.Fatalf("fail500: %d %s", rec.Code, rec.Body.String())
	}
}
