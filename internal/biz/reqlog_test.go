package biz

// L-055 回归（biz 侧同根）：hMediaLibraryHomeSections 等 handler 把
// 客户端中途断开（context.Canceled）经 s.log.Error 记成服务端故障
// （生产实见 "home sections recent failed" / context canceled）。
// logReqError 统一记录口：Canceled 降级为 Info 并带 canceled=true，
// 真错误仍记 Error，两档都带 method/path/duration_ms 归因字段。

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

func TestLogReqErrorContextCanceledDowngradedToInfo(t *testing.T) {
	var buf bytes.Buffer
	s := &Server{log: slog.New(slog.NewJSONHandler(&buf, nil))}
	r := httptest.NewRequest(http.MethodGet, "/api/user/media-library/home/sections", nil)
	s.logReqError(r, "home sections recent failed", fmt.Errorf("query recent: %w", context.Canceled))

	out := buf.String()
	if strings.Contains(out, `"level":"ERROR"`) {
		t.Fatalf("canceled 不应记 ERROR，日志：%s", out)
	}
	if !strings.Contains(out, `"level":"INFO"`) || !strings.Contains(out, `"canceled":true`) {
		t.Fatalf("canceled 应降级为 Info 并带 canceled=true，日志：%s", out)
	}
	for _, want := range []string{`"method":"GET"`, `"path":"/api/user/media-library/home/sections"`, `"msg":"home sections recent failed"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("日志缺字段 %s，日志：%s", want, out)
		}
	}
}

func TestLogReqErrorGenericStaysError(t *testing.T) {
	var buf bytes.Buffer
	s := &Server{log: slog.New(slog.NewJSONHandler(&buf, nil))}
	r := httptest.NewRequest(http.MethodGet, "/api/user/media-library/home/sections", nil)
	s.logReqError(r, "home sections recent failed", errors.New("boom"))

	out := buf.String()
	if !strings.Contains(out, `"level":"ERROR"`) {
		t.Fatalf("真错误应仍记 ERROR，日志：%s", out)
	}
	if strings.Contains(out, `"canceled":true`) {
		t.Fatalf("真错误不应带 canceled=true，日志：%s", out)
	}
}

func TestLogReqErrorIncludesDurationWhenStamped(t *testing.T) {
	var buf bytes.Buffer
	s := &Server{log: slog.New(slog.NewJSONHandler(&buf, nil))}
	r := httptest.NewRequest(http.MethodGet, "/api/user/media-library/home/sections", nil)
	r = r.WithContext(context.WithValue(r.Context(), reqStartCtxKey{}, time.Now()))
	s.logReqError(r, "home sections recent failed", errors.New("boom"))

	if !strings.Contains(buf.String(), `"duration_ms":`) {
		t.Fatalf("入口打点在场时日志应带 duration_ms，日志：%s", buf.String())
	}
}
