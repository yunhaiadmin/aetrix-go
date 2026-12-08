package httpx

import (
	"context"
	"net/http"
	"net/http/httptest"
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
