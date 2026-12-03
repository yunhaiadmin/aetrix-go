package httpx

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNormalizeTimingPath(t *testing.T) {
	cases := map[string]string{
		"/":                    "/",
		"/Items/123/Images":    "/Items/{id}/Images",
		"/Items/b4045cd7063923131e1bf88f94a2ce31": "/Items/{id}",
		"/Users/550e8400-e29b-41d4-a716-446655440000/Views": "/Users/{id}/Views",
		"/api/admin/users/42": "/api/admin/users/{id}",
		"/Items/Counts":       "/Items/Counts",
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
