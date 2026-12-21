package relay

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestRedirectHeadersDriveAllowlist 钉住跨主机跳转到 Drive 白名单目标
// 的头保留口径（审计 M-1）：Authorization/Range/If-Range/User-Agent/
// Accept-Encoding 保留，Cookie/Proxy-Authorization/X-Custom 等不带。
func TestRedirectHeadersDriveAllowlist(t *testing.T) {
	h := http.Header{}
	h.Set("Authorization", "Bearer tok")
	h.Set("Range", "bytes=0-99")
	h.Set("If-Range", `"etag-1"`)
	h.Set("User-Agent", "ua-1")
	h.Set("Accept-Encoding", "identity")
	h.Set("Cookie", "sid=secret")
	h.Set("Proxy-Authorization", "Basic secret")
	h.Set("X-Custom", "drop-me")

	got := redirectHeaders(h, "https://origin.example.test/start",
		"https://drive.usercontent.google.com/download?id=1&confirm=t")
	wantPresent := map[string]string{
		"Authorization":   "Bearer tok",
		"Range":           "bytes=0-99",
		"If-Range":        `"etag-1"`,
		"User-Agent":      "ua-1",
		"Accept-Encoding": "identity",
	}
	for k, want := range wantPresent {
		if v := got.Get(k); v != want {
			t.Errorf("drive redirect header %s = %q, want %q", k, v, want)
		}
	}
	for _, k := range []string{"Cookie", "Proxy-Authorization", "X-Custom"} {
		if v := got.Get(k); v != "" {
			t.Errorf("drive redirect leaked header %s = %q", k, v)
		}
	}
}

// TestRedirectToDrivePreservesRange206 验证跨主机 302 到 Drive 时
// 第二跳实际带上 Range（不再整文件 200），并把上游 206 正确回传。
func TestRedirectToDrivePreservesRange206(t *testing.T) {
	const driveURL = "https://drive.usercontent.google.com/download?id=file-1&confirm=t"
	body := stubBytes(100)

	var hop2 http.Header
	calls := 0
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		switch req.URL.String() {
		case "https://origin.example.test/start":
			hdr := http.Header{}
			hdr.Set("Location", driveURL)
			return &http.Response{
				StatusCode: 302, Header: hdr,
				Body: io.NopCloser(http.NoBody), Request: req,
			}, nil
		case driveURL:
			hop2 = req.Header.Clone()
			hdr := http.Header{}
			hdr.Set("Content-Type", "video/mp4")
			hdr.Set("Content-Range", "bytes 0-99/1000")
			hdr.Set("Content-Length", "100")
			return &http.Response{
				StatusCode: 206, Header: hdr,
				Body:    io.NopCloser(io.LimitReader(&sliceReader{b: body}, int64(len(body)))),
				Request: req,
			}, nil
		default:
			t.Errorf("unexpected upstream URL %s", req.URL.String())
			return &http.Response{StatusCode: 404, Header: http.Header{},
				Body: io.NopCloser(http.NoBody)}, nil
		}
	})

	rl := testRelay(t, nil, func(c *Config) {
		c.HotCacheEnabled = false
		c.MediaURLAllowlist = []string{"drive.usercontent.google.com"}
	})
	rl.mountPool.client.Transport = rt

	req := httptest.NewRequest(http.MethodGet, "/relay/mount", nil)
	req.Header.Set("Range", "bytes=0-99")
	rec := httptest.NewRecorder()
	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer tok")
	hdr.Set("If-Range", `"etag-1"`)
	hdr.Set("User-Agent", "test-agent")
	hdr.Set("Accept-Encoding", "identity")
	hdr.Set("Cookie", "sid=secret")
	hdr.Set("X-Custom", "drop-me")
	err := rl.ServeMount(context.Background(), rec, req, MountArgs{
		UpstreamURL: "https://origin.example.test/start",
		Headers:     hdr, MediaType: "video/mp4",
	})
	if err != nil {
		t.Fatalf("ServeMount: %v", err)
	}
	if calls != 2 {
		t.Fatalf("upstream calls = %d, want 2", calls)
	}
	if got := hop2.Get("Range"); got != "bytes=0-99" {
		t.Fatalf("Drive hop Range = %q, want bytes=0-99（Range 被重定向剥离）", got)
	}
	if got := hop2.Get("Authorization"); got != "Bearer tok" {
		t.Errorf("Drive hop Authorization = %q", got)
	}
	if got := hop2.Get("If-Range"); got != `"etag-1"` {
		t.Errorf("Drive hop If-Range = %q", got)
	}
	if got := hop2.Get("Cookie"); got != "" {
		t.Errorf("Drive hop leaked Cookie = %q", got)
	}
	if got := hop2.Get("X-Custom"); got != "" {
		t.Errorf("Drive hop leaked X-Custom = %q", got)
	}
	if rec.Code != 206 {
		t.Fatalf("status = %d, want 206", rec.Code)
	}
	if cr := rec.Header().Get("Content-Range"); cr != "bytes 0-99/1000" {
		t.Errorf("Content-Range = %q", cr)
	}
	if rec.Body.Len() != len(body) {
		t.Errorf("body len = %d, want %d", rec.Body.Len(), len(body))
	}
}

type sliceReader struct{ b []byte }

func (r *sliceReader) Read(p []byte) (int, error) {
	if len(r.b) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.b)
	r.b = r.b[n:]
	return n, nil
}

// TestMemoryFinalURLCacheBounded 钉住 M-2：条目数封顶、过期键清理。
func TestMemoryFinalURLCacheBounded(t *testing.T) {
	c := newMemoryFinalURLCache(time.Hour)
	c.max = 3
	for i := 0; i < 5; i++ {
		c.Put("scope-"+string(rune('a'+i)), "https://example.com/"+string(rune('a'+i)))
	}
	c.mu.Lock()
	n := len(c.m)
	c.mu.Unlock()
	if n > 3 {
		t.Fatalf("cache entries = %d, want <= 3", n)
	}
	// 最新写入的键仍在。
	if _, ok := c.Get("scope-e"); !ok {
		t.Error("latest entry should survive eviction")
	}
	// 过期条目 Get 时删除。
	c.mu.Lock()
	c.m["scope-e"] = finalURLEntry{url: "https://example.com/e", exp: time.Now().Add(-time.Second)}
	c.mu.Unlock()
	if _, ok := c.Get("scope-e"); ok {
		t.Error("expired entry should miss")
	}
	c.mu.Lock()
	_, still := c.m["scope-e"]
	c.mu.Unlock()
	if still {
		t.Error("expired entry should be deleted on Get")
	}
}
