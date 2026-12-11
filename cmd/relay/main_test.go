package main

import (
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/yunhaiadmin/aetrix-go/internal/relay"
)

// 批 13b 钉死：relay writeDetail 是独立形状——json.Encoder 直出
// （HTML 转义开、带尾换行、5xx 不套错误信封），与 httpx 出口
// 语义不同，保留原地。renderRelayError 三分支口径一并钉死。
func TestRelayErrorShapePinned(t *testing.T) {
	rec := httptest.NewRecorder()
	writeDetail(rec, 500, "a<b")
	if rec.Code != 500 || rec.Body.String() != "{\"detail\":\"a\\u003cb\"}\n" {
		t.Fatalf("writeDetail: %d %q", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	renderRelayError(rec, &relay.RelayError{Status: 503, Detail: "池超时", RetryAfter: "2"})
	if rec.Code != 503 || rec.Header().Get("Retry-After") != "2" ||
		rec.Body.String() != "{\"detail\":\"池超时\"}\n" {
		t.Fatalf("relayErr: %d %q %q", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}

	rec = httptest.NewRecorder()
	renderRelayError(rec, &relay.QuotaPageError{})
	if rec.Code != 502 || rec.Body.String() != "{\"detail\":\"上游响应为 Quota 额度页\"}\n" {
		t.Fatalf("quotaErr: %d %q", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	renderRelayError(rec, errors.New("boom"))
	if rec.Code != 500 || rec.Body.String() != "{\"detail\":\"internal error\"}\n" {
		t.Fatalf("default: %d %q", rec.Code, rec.Body.String())
	}
}
