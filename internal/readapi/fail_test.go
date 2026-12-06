package readapi

// L-055 回归：fail() 把客户端中途断开（context.Canceled）当 internal
// error 记 ERROR。修复后 Canceled 降级为 Info 并带 method/path/
// duration_ms 归因字段；真错误仍记 Error；回客户端行为（状态码与
// 响应体）与修复前逐字一致。

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func failTestServer(buf *bytes.Buffer) *Server {
	return &Server{log: slog.New(slog.NewJSONHandler(buf, nil))}
}

func TestFailContextCanceledDowngradedToInfo(t *testing.T) {
	var buf bytes.Buffer
	s := failTestServer(&buf)
	r := httptest.NewRequest(http.MethodGet, "/emby/Users/u1/Items", nil)
	rec := httptest.NewRecorder()
	s.fail(rec, r, fmt.Errorf("query items: %w", context.Canceled))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500（回客户端行为不变）", rec.Code)
	}
	out := buf.String()
	if strings.Contains(out, `"level":"ERROR"`) {
		t.Fatalf("canceled 不应记 ERROR，日志：%s", out)
	}
	if !strings.Contains(out, `"level":"INFO"`) || !strings.Contains(out, `"msg":"request canceled"`) {
		t.Fatalf("canceled 应降级为 Info/request canceled，日志：%s", out)
	}
	for _, want := range []string{`"method":"GET"`, `"path":"/emby/Users/u1/Items"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("日志缺归因字段 %s，日志：%s", want, out)
		}
	}
}

func TestFailGenericErrorStaysError(t *testing.T) {
	var buf bytes.Buffer
	s := failTestServer(&buf)
	r := httptest.NewRequest(http.MethodGet, "/emby/Items", nil)
	rec := httptest.NewRecorder()
	s.fail(rec, r, errors.New("boom"))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	out := buf.String()
	if !strings.Contains(out, `"level":"ERROR"`) || !strings.Contains(out, `"msg":"internal error"`) {
		t.Fatalf("真错误应仍记 ERROR/internal error，日志：%s", out)
	}
	if !strings.Contains(out, `"method":"GET"`) || !strings.Contains(out, `"path":"/emby/Items"`) {
		t.Fatalf("日志缺 method/path，日志：%s", out)
	}
}

func TestFailIncludesDurationWhenStamped(t *testing.T) {
	var buf bytes.Buffer
	s := failTestServer(&buf)
	r := httptest.NewRequest(http.MethodGet, "/emby/Items", nil)
	r = r.WithContext(context.WithValue(r.Context(), reqStartCtxKey{}, time.Now()))
	rec := httptest.NewRecorder()
	s.fail(rec, r, errors.New("boom"))

	if !strings.Contains(buf.String(), `"duration_ms":`) {
		t.Fatalf("入口打点在场时日志应带 duration_ms，日志：%s", buf.String())
	}
}

func TestFailHTTPErrorUnchanged(t *testing.T) {
	var buf bytes.Buffer
	s := failTestServer(&buf)
	r := httptest.NewRequest(http.MethodGet, "/emby/Items/1", nil)
	rec := httptest.NewRecorder()
	s.fail(rec, r, errNotFound("没有这个条目"))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "没有这个条目") {
		t.Fatalf("响应体应带 detail，实际：%s", rec.Body.String())
	}
	if buf.Len() != 0 {
		t.Fatalf("httpError 不应记错误日志，日志：%s", buf.String())
	}
}
