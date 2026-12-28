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
)

func TestNormalizeTimingPath(t *testing.T) {
	cases := map[string]string{
		"/":                 "/",
		"/Items/123/Images": "/Items/{id}/Images",
		"/Items/b4045cd7063923131e1bf88f94a2ce31":           "/Items/{id}",
		"/Users/550e8400-e29b-41d4-a716-446655440000/Views": "/Users/{id}/Views",
		"/api/admin/users/42":                               "/api/admin/users/{id}",
		"/Items/Counts":                                     "/Items/Counts",
		"/api/admin/api-keys/ak_AbCdEfGh1":                   "/api/admin/api-keys/{id}",
		"/api/admin/api-keys/verify":                        "/api/admin/api-keys/verify",
		"/api/user/security/api-keys/123":                   "/api/user/security/api-keys/{id}",
	}
	for in, want := range cases {
		if got := NormalizeTimingPath(in); got != want {
			t.Errorf("NormalizeTimingPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRequestTimingRecords(t *testing.T) {
	resetTimingForTests()
	h := RequestTiming(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/Items/123", nil))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/Items/456", nil))
	snap := TimingSnapshotNow()
	e, ok := snap.Routes["GET /Items/{id} 418"]
	if !ok {
		t.Fatalf("routes = %v", snap.Routes)
	}
	if e.Count != 2 {
		t.Errorf("count = %d, want 2", e.Count)
	}
	if len(e.Buckets) != len(timingBucketBoundsMs)+1 {
		t.Errorf("buckets len = %d", len(e.Buckets))
	}
	if snap.Stream.Count != 0 {
		t.Errorf("stream count = %d, want 0", snap.Stream.Count)
	}
}

func TestRequestTimingStreamGroup(t *testing.T) {
	resetTimingForTests()
	recordTiming(http.MethodGet, "/emby/Videos/{id}/stream", 206, 3000)
	recordTiming(http.MethodGet, "/Videos/{id}/stream.mkv", 206, 100)
	snap := TimingSnapshotNow()
	if snap.Stream.Count != 2 {
		t.Errorf("stream count = %d, want 2", snap.Stream.Count)
	}
	if got := ApproxPercentileMs(snap.Stream, 0.5); got != 100 {
		t.Errorf("p50 approx = %v, want 100 (bucket bound)", got)
	}
	// 路由表原样保留流路由。
	if _, ok := snap.Routes["GET /emby/Videos/{id}/stream 206"]; !ok {
		t.Errorf("routes missing stream entry: %v", snap.Routes)
	}
}

// TestRequestTimingCanceledWithoutWriteRecords499（L-078 幻影 500）：
// handler 因客户端断开从未写头时，直方图与慢日志记 499（客户端断开，
// 对齐 nginx），不记 500——用户实际根本没收到响应，500 是误标。
func TestRequestTimingCanceledWithoutWriteRecords499(t *testing.T) {
	resetTimingForTests()
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/Users/73/Items", nil).WithContext(ctx)
	started := make(chan struct{})
	returned := make(chan struct{})
	h := RequestTiming(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done() // 等客户端断开，全程不写头不写体
	}))
	go func() {
		defer close(returned)
		h.ServeHTTP(httptest.NewRecorder(), req)
	}()
	<-started
	cancel()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not return after cancel")
	}
	snap := TimingSnapshotNow()
	if _, ok := snap.Routes["GET /Users/{id}/Items 500"]; ok {
		t.Errorf("phantom 500 recorded: %v", snap.Routes)
	}
	e, ok := snap.Routes["GET /Users/{id}/Items 499"]
	if !ok {
		t.Fatalf("499 not recorded: %v", snap.Routes)
	}
	if e.Count != 1 {
		t.Errorf("499 count = %d, want 1", e.Count)
	}
}

// TestRequestTimingNoWriteWithoutCancelStill500：上下文未取消、
// handler 真抛错未写头时仍记 500（保持原有语义，不改错归因）。
func TestRequestTimingNoWriteWithoutCancelStill500(t *testing.T) {
	resetTimingForTests()
	h := RequestTiming(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 模拟抛错未写头：直接返回，什么都不写。
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/Users/73/Items", nil))
	snap := TimingSnapshotNow()
	if _, ok := snap.Routes["GET /Users/{id}/Items 500"]; !ok {
		t.Fatalf("500 not recorded: %v", snap.Routes)
	}
	if _, ok := snap.Routes["GET /Users/{id}/Items 499"]; ok {
		t.Errorf("499 recorded without cancel: %v", snap.Routes)
	}
}

// TestRequestTimingWrittenThenCanceledKeepsStatus：已写头后再断开，
// 状态码以实际写出的为准（不断开改写）。
func TestRequestTimingWrittenThenCanceledKeepsStatus(t *testing.T) {
	resetTimingForTests()
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/Users/73/Items", nil).WithContext(ctx)
	h := RequestTiming(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		cancel()
	}))
	h.ServeHTTP(httptest.NewRecorder(), req)
	snap := TimingSnapshotNow()
	if _, ok := snap.Routes["GET /Users/{id}/Items 200"]; !ok {
		t.Fatalf("200 not recorded: %v", snap.Routes)
	}
}

// captureSlogJSON 把包级 slog 默认输出换成写 buf 的 JSON handler，
// 测试结束恢复（在途慢请求与慢请求日志都走包级 slog）。
func captureSlogJSON(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func slogJSONLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimRight(buf.String(), "\n"), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("slog 输出不是合法 JSON：%v，行：%s", err, line)
		}
		out = append(out, m)
	}
	return out
}

func slogLinesWithMsg(lines []map[string]any, msg string) []map[string]any {
	var out []map[string]any
	for _, m := range lines {
		if m["msg"] == msg {
			out = append(out, m)
		}
	}
	return out
}

// TestRequestTimingInflightSlowLogsOnce：在途慢请求——handler 睡
// 300ms、阈值 100ms，应在返回前打恰好一条「在途慢请求」，带
// request_id（与响应头一致），返回后不再补打。
func TestRequestTimingInflightSlowLogsOnce(t *testing.T) {
	resetTimingForTests()
	old := inflightSlowThreshold
	inflightSlowThreshold = 100 * time.Millisecond
	t.Cleanup(func() { inflightSlowThreshold = old })
	buf := captureSlogJSON(t)
	h := RequestID(RequestTiming(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	})))
	req := httptest.NewRequest(http.MethodGet, "/emby/Studios", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	rid := rec.Header().Get(RequestIDHeader)
	if rid == "" {
		t.Fatal("响应头缺 X-Request-Id")
	}
	got := slogLinesWithMsg(slogJSONLines(t, buf), "在途慢请求")
	if len(got) != 1 {
		t.Fatalf("在途慢请求行数 = %d, want 1，全部日志：%s", len(got), buf.String())
	}
	if got[0]["request_id"] != rid {
		t.Fatalf("在途慢请求 request_id = %v, want %s", got[0]["request_id"], rid)
	}
	if got[0]["method"] != "GET" || got[0]["path"] != "/emby/Studios" {
		t.Fatalf("在途慢请求缺 method/path：%v", got[0])
	}
	if got[0]["elapsed_ms"] == nil {
		t.Fatalf("在途慢请求缺 elapsed_ms：%v", got[0])
	}
}

// TestRequestTimingInflightSkipsFast：快请求不应打在途慢请求。
func TestRequestTimingInflightSkipsFast(t *testing.T) {
	resetTimingForTests()
	old := inflightSlowThreshold
	inflightSlowThreshold = 100 * time.Millisecond
	t.Cleanup(func() { inflightSlowThreshold = old })
	buf := captureSlogJSON(t)
	h := RequestID(RequestTiming(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/emby/Studios", nil))
	if got := slogLinesWithMsg(slogJSONLines(t, buf), "在途慢请求"); len(got) != 0 {
		t.Fatalf("快请求打了在途慢请求：%v", got)
	}
}

// TestRequestTimingInflightSkipsWebSocket：WebSocket 升级请求是
// 长连接，永不触发在途慢请求（否则每个长连接都误报）。
func TestRequestTimingInflightSkipsWebSocket(t *testing.T) {
	resetTimingForTests()
	old := inflightSlowThreshold
	inflightSlowThreshold = 100 * time.Millisecond
	t.Cleanup(func() { inflightSlowThreshold = old })
	buf := captureSlogJSON(t)
	h := RequestID(RequestTiming(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	})))
	req := httptest.NewRequest(http.MethodGet, "/embywebsocket", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if got := slogLinesWithMsg(slogJSONLines(t, buf), "在途慢请求"); len(got) != 0 {
		t.Fatalf("WebSocket 请求打了在途慢请求：%v", got)
	}
}

// TestRequestTimingSlowLogHasRequestID：返回后的慢请求日志（>1s）
// 必须是结构化字段，且带 request_id（与响应头一致）。
func TestRequestTimingSlowLogHasRequestID(t *testing.T) {
	resetTimingForTests()
	buf := captureSlogJSON(t)
	h := RequestID(RequestTiming(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(1100 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	})))
	req := httptest.NewRequest(http.MethodGet, "/emby/Studios", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	rid := rec.Header().Get(RequestIDHeader)
	got := slogLinesWithMsg(slogJSONLines(t, buf), "慢请求")
	if len(got) != 1 {
		t.Fatalf("慢请求行数 = %d, want 1，全部日志：%s", len(got), buf.String())
	}
	if got[0]["request_id"] != rid {
		t.Fatalf("慢请求 request_id = %v, want %s", got[0]["request_id"], rid)
	}
	if got[0]["method"] != "GET" || got[0]["status"] == nil || got[0]["duration_ms"] == nil {
		t.Fatalf("慢请求缺 method/status/duration_ms 结构化字段：%v", got[0])
	}
}

// TestRequestTimingWritten500AfterClientCancelRecords499（L-089）：
// 客户端断开后 handler 写出的 500，慢请求日志与直方图记 499，
// 不污染 500 统计（readapi 列表口同形态）。
func TestRequestTimingWritten500AfterClientCancelRecords499(t *testing.T) {
	resetTimingForTests()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodGet, "/Users/29/Items", nil).WithContext(ctx)
	h := RequestTiming(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("Internal Server Error"))
	}))
	h.ServeHTTP(httptest.NewRecorder(), req)
	snap := TimingSnapshotNow()
	if _, ok := snap.Routes["GET /Users/{id}/Items 500"]; ok {
		t.Errorf("phantom 500 recorded: %v", snap.Routes)
	}
	if _, ok := snap.Routes["GET /Users/{id}/Items 499"]; !ok {
		t.Fatalf("499 not recorded: %v", snap.Routes)
	}
}

// TestRequestTimingWritten500BeforeCancelKeeps500（L-089 守卫）。
func TestRequestTimingWritten500BeforeCancelKeeps500(t *testing.T) {
	resetTimingForTests()
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/Users/29/Items", nil).WithContext(ctx)
	h := RequestTiming(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		cancel()
	}))
	h.ServeHTTP(httptest.NewRecorder(), req)
	snap := TimingSnapshotNow()
	if _, ok := snap.Routes["GET /Users/{id}/Items 500"]; !ok {
		t.Fatalf("500 not recorded: %v", snap.Routes)
	}
}
