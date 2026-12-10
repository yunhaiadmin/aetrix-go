package httpx

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNewRequestIDFormat(t *testing.T) {
	a, b := NewRequestID(), NewRequestID()
	for _, id := range []string{a, b} {
		if len(id) != 32 {
			t.Fatalf("request_id 长度 = %d, want 32 hex 字符，值：%s", len(id), id)
		}
		for _, c := range id {
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				t.Fatalf("request_id 含非 hex 字符 %q，值：%s", c, id)
			}
		}
	}
	if a == b {
		t.Fatalf("两次生成的 request_id 相同：%s", a)
	}
}

func TestRequestIDMiddlewareGeneratesWhenMissing(t *testing.T) {
	var got string
	h := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = RequestIDFromContext(r.Context())
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if got == "" {
		t.Fatal("缺请求头时应生成 request_id 注入 context")
	}
	if rec.Header().Get(RequestIDHeader) != got {
		t.Fatalf("响应头 X-Request-Id = %q, want %q（应原样回显）",
			rec.Header().Get(RequestIDHeader), got)
	}
}

func TestRequestIDMiddlewarePropagatesValidHeader(t *testing.T) {
	var got string
	h := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = RequestIDFromContext(r.Context())
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(RequestIDHeader, "upstream-trace-123")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got != "upstream-trace-123" {
		t.Fatalf("合法上游 request_id 应沿用，got %q", got)
	}
	if rec.Header().Get(RequestIDHeader) != "upstream-trace-123" {
		t.Fatalf("响应头应原样回显上游 id，got %q", rec.Header().Get(RequestIDHeader))
	}
}

func TestRequestIDMiddlewareRejectsBadHeader(t *testing.T) {
	var got string
	h := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = RequestIDFromContext(r.Context())
	}))
	for _, bad := range []string{
		"has space", "has\nnewline", strings.Repeat("x", 200),
		"has\"quote", "has\x7fctl",
	} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set(RequestIDHeader, bad)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if got == bad {
			t.Fatalf("非法请求头 %q 应被丢弃重生成", bad)
		}
		if got == "" {
			t.Fatalf("非法请求头 %q 被丢弃后应生成新 id", bad)
		}
		if rec.Header().Get(RequestIDHeader) != got {
			t.Fatalf("响应头应回显重生成的 id，got %q want %q",
				rec.Header().Get(RequestIDHeader), got)
		}
	}
}

func TestRequestIDFromContextEmptyWithoutMiddleware(t *testing.T) {
	if got := RequestIDFromContext(context.Background()); got != "" {
		t.Fatalf("无中间件时 RequestIDFromContext = %q, want \"\"", got)
	}
}

func TestWithRequestIDRoundTrip(t *testing.T) {
	ctx := WithRequestID(context.Background(), "abc123")
	if got := RequestIDFromContext(ctx); got != "abc123" {
		t.Fatalf("WithRequestID 后取出 = %q, want abc123", got)
	}
}

func TestSetRequestIDHeaderPropagatesFromContext(t *testing.T) {
	req, _ := http.NewRequestWithContext(
		WithRequestID(context.Background(), "downstream-9"),
		http.MethodPost, "http://127.0.0.1/internal/prefetch", nil)
	SetRequestIDHeader(req)
	if got := req.Header.Get(RequestIDHeader); got != "downstream-9" {
		t.Fatalf("出站请求头 = %q, want downstream-9", got)
	}
}

func TestSetRequestIDHeaderGeneratesWhenAbsent(t *testing.T) {
	req, _ := http.NewRequest(http.MethodPost, "http://127.0.0.1/internal/prefetch", nil)
	SetRequestIDHeader(req)
	got := req.Header.Get(RequestIDHeader)
	if len(got) != 32 {
		t.Fatalf("无 context id 时出站请求应生成 32 字符 id，got %q", got)
	}
}
