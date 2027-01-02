package httpx

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/reqstats"
)

func accessLogLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("access 行不是合法 JSON：%v，行：%s", err, line)
		}
		out = append(out, m)
	}
	return out
}

func runAccess(t *testing.T, level slog.Level, status int, target string) []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: level}))
	h := RequestID(AccessLog(logger, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte("hello"))
	})))
	req := httptest.NewRequest(http.MethodGet, target, nil)
	h.ServeHTTP(httptest.NewRecorder(), req)
	return accessLogLines(t, &buf)
}

func TestAccessLogSuccessInfoNoQueryLeak(t *testing.T) {
	lines := runAccess(t, slog.LevelInfo, 200, "/emby/Items/123456789012345678901234?api_key=should-not-appear")
	if len(lines) != 1 {
		t.Fatalf("行数 = %d, want 1", len(lines))
	}
	m := lines[0]
	if m["level"] != "INFO" || m["msg"] != "access" || m["status"] != float64(200) ||
		m["bytes"] != float64(5) || m["path"] != "/emby/Items/{id}" {
		t.Fatalf("access 行字段不符：%v", m)
	}
	if m["request_id"] == nil || m["request_id"] == "" {
		t.Fatalf("access 行缺 request_id：%v", m)
	}
	raw, _ := json.Marshal(m)
	if strings.Contains(string(raw), "should-not-appear") || strings.Contains(string(raw), "api_key") {
		t.Fatalf("access 行泄漏 query：%s", raw)
	}
}

func TestAccessLogLevelsByStatus(t *testing.T) {
	if lines := runAccess(t, slog.LevelDebug, 404, "/emby/Nope"); len(lines) != 1 || lines[0]["level"] != "WARN" {
		t.Fatalf("4xx 应记 Warn：%v", lines)
	}
	if lines := runAccess(t, slog.LevelDebug, 500, "/emby/Studios"); len(lines) != 1 || lines[0]["level"] != "ERROR" {
		t.Fatalf("5xx 应记 Error：%v", lines)
	}
}

func TestAccessLogStreamSuccessIsDebug(t *testing.T) {
	if lines := runAccess(t, slog.LevelInfo, 206, "/emby/Videos/123/stream.mkv"); len(lines) != 0 {
		t.Fatalf("流面成功行在 info 级别不应输出：%v", lines)
	}
	if lines := runAccess(t, slog.LevelDebug, 206, "/emby/Videos/123/stream.mkv"); len(lines) != 1 || lines[0]["level"] != "DEBUG" {
		t.Fatalf("流面成功行应记 Debug：%v", lines)
	}
	if lines := runAccess(t, slog.LevelInfo, 502, "/relay/mount?u=https://example.invalid/x"); len(lines) != 1 || lines[0]["level"] != "ERROR" {
		t.Fatalf("relay 失败应记 Error：%v", lines)
	}
}

func TestAccessLogSkipsHealth(t *testing.T) {
	if lines := runAccess(t, slog.LevelDebug, 200, "/api/health"); len(lines) != 0 {
		t.Fatalf("健康探针不应记 access：%v", lines)
	}
}

func TestAccessLogClientCanceledIs499Warn(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h := AccessLog(logger, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	req := httptest.NewRequest(http.MethodGet, "/emby/Items", nil).WithContext(ctx)
	h.ServeHTTP(httptest.NewRecorder(), req)
	lines := accessLogLines(t, &buf)
	if len(lines) != 1 || lines[0]["status"] != float64(499) || lines[0]["level"] != "WARN" {
		t.Fatalf("客户端断开未写头应记 499 Warn：%v", lines)
	}
}

// TestAccessLogWritten500AfterClientCancelIs499（L-089）：客户端
// 先断开、handler 的下游调用因 ctx 取消报错后仍写 500——这行
// 500 根本送不到客户端（nginx 记 499），access 日志不许记
// ERROR status=500 污染真故障信号，应记 499 Warn。
func TestAccessLogWritten500AfterClientCancelIs499(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 客户端已断开
	h := AccessLog(logger, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("Internal Server Error"))
	}))
	req := httptest.NewRequest(http.MethodPost, "/emby/Users/AuthenticateByName", nil).WithContext(ctx)
	h.ServeHTTP(httptest.NewRecorder(), req)
	lines := accessLogLines(t, &buf)
	if len(lines) != 1 || lines[0]["status"] != float64(499) || lines[0]["level"] != "WARN" {
		t.Fatalf("断开后写的 500 应记 499 Warn：%v", lines)
	}
}

// TestAccessLogWritten500BeforeClientCancelStays500（L-089 守卫）：
// handler 先写出真 500、客户端之后才断开，仍记 ERROR 500，
// 不许把真故障洗成 499。
func TestAccessLogWritten500BeforeClientCancelStays500(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx, cancel := context.WithCancel(context.Background())
	h := AccessLog(logger, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("Internal Server Error"))
		cancel() // 写出之后才断开
	}))
	req := httptest.NewRequest(http.MethodGet, "/emby/Studios", nil).WithContext(ctx)
	h.ServeHTTP(httptest.NewRecorder(), req)
	lines := accessLogLines(t, &buf)
	if len(lines) != 1 || lines[0]["status"] != float64(500) || lines[0]["level"] != "ERROR" {
		t.Fatalf("先写的真 500 应保持 ERROR 500：%v", lines)
	}
}

func TestAccessLogReqStatsFields(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h := AccessLog(logger, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqstats.AddDB(r.Context(), 2*time.Millisecond)
		reqstats.AddDB(r.Context(), 3*time.Millisecond)
		reqstats.AddRedisOp(r.Context())
		w.WriteHeader(200)
		_, _ = w.Write([]byte("ok"))
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/emby/Items", nil))
	lines := accessLogLines(t, &buf)
	if len(lines) != 1 {
		t.Fatalf("行数 = %d, want 1", len(lines))
	}
	m := lines[0]
	if m["db_round_trips"] != float64(2) || m["db_total_ms"] != float64(5) || m["redis_ops"] != float64(1) {
		t.Fatalf("access 行往返计数字段不符：%v", m)
	}
	if m["bytes"] != float64(2) {
		t.Fatalf("bytes（即 response_bytes）应沿用：%v", m)
	}
}

// 无 DB/Redis 的请求三字段恒输出 0（稳定 schema，聚合不缺列）。
func TestAccessLogReqStatsZeroWhenNoIO(t *testing.T) {
	lines := runAccess(t, slog.LevelInfo, 200, "/emby/System/Info")
	if len(lines) != 1 {
		t.Fatalf("行数 = %d, want 1", len(lines))
	}
	m := lines[0]
	for _, k := range []string{"db_round_trips", "db_total_ms", "redis_ops"} {
		v, ok := m[k]
		if !ok || v != float64(0) {
			t.Fatalf("字段 %s 应恒输出 0：%v", k, m)
		}
	}
}
