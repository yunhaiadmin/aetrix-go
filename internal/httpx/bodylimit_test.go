package httpx

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBodyLimitContentLengthReject(t *testing.T) {
	called := false
	h := BodyLimit("1", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	}))
	req := httptest.NewRequest(http.MethodPost, "/api/user/auth/login", strings.NewReader(""))
	req.ContentLength = 2 * 1024 * 1024
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if called {
		t.Fatal("handler should not be called when Content-Length exceeds limit")
	}
	res := rec.Result()
	if res.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", res.StatusCode)
	}
	body, _ := io.ReadAll(res.Body)
	if string(body) != `{"error":"请求体过大，上限 1MB"}` {
		t.Errorf("body = %s", body)
	}
}

func TestBodyLimitChunkedTruncation(t *testing.T) {
	// 无 Content-Length（分块）时靠 MaxBytesReader 累计截断：
	// 下游读 body 必须在上限处拿到错误，不得读到全量。
	var readErr error
	var readN int
	h := BodyLimit("1", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		readN = len(b)
		readErr = err
	}))
	req := httptest.NewRequest(http.MethodPost, "/emby/Items", strings.NewReader(strings.Repeat("x", 2*1024*1024)))
	req.ContentLength = -1 // 模拟分块传输
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if readErr == nil {
		t.Fatal("expected read error beyond limit")
	}
	if int64(readN) > 1024*1024 {
		t.Errorf("read %d bytes, limit is 1MB", readN)
	}
}

func TestBodyLimitPassThroughAndBypass(t *testing.T) {
	h := BodyLimit("10", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_, _ = w.Write(b)
	}))
	req := httptest.NewRequest(http.MethodPost, "/api/x", strings.NewReader("hello"))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Body.String() != "hello" {
		t.Errorf("body = %q", rec.Body.String())
	}
	// /speedtest/bin 绕行：超限也不拦（端点自管）。
	big := httptest.NewRequest(http.MethodPost, "/speedtest/bin", strings.NewReader(""))
	big.ContentLength = 99 * 1024 * 1024
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, big)
	if rec2.Code == http.StatusRequestEntityTooLarge {
		t.Error("/speedtest/bin must bypass the limit")
	}
}

func TestParseMaxRequestBodyMB(t *testing.T) {
	cases := map[string]float64{"": 10, "abc": 10, "2.5": 2.5, " 3 ": 3}
	for raw, want := range cases {
		if got := ParseMaxRequestBodyMB(raw); got != want {
			t.Errorf("ParseMaxRequestBodyMB(%q) = %v, want %v", raw, got, want)
		}
	}
}
