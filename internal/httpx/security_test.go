package httpx

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSecurityHeadersBasic(t *testing.T) {
	h := SecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/user/auth/login", nil))
	res := rec.Result()
	if got := res.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := res.Header.Get("X-Frame-Options"); got != "DENY" {
		t.Errorf("X-Frame-Options = %q, want DENY", got)
	}
	if got := res.Header.Get("Referrer-Policy"); got != "strict-origin-when-cross-origin" {
		t.Errorf("Referrer-Policy = %q", got)
	}
	if got := res.Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("/api/ Cache-Control = %q, want no-store", got)
	}
}

func TestSecurityHeadersSetDefault(t *testing.T) {
	// 下游已显式设置时不覆盖（setdefault 语义）。
	h := SecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, max-age=60")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/emby/Items", nil))
	res := rec.Result()
	if got := res.Header.Get("Cache-Control"); got != "private, max-age=60" {
		t.Errorf("Cache-Control overridden: %q", got)
	}
	if got := res.Header.Get("X-Frame-Options"); got != "SAMEORIGIN" {
		t.Errorf("X-Frame-Options overridden: %q", got)
	}
}

func TestSecurityHeadersNoStoreScope(t *testing.T) {
	cases := []struct {
		path string
		want string
	}{
		{"/api/admin/users", "no-store"},
		{"/emby/Items/Counts", "no-store"},
		{"/emby/Videos/abc/stream.mkv", ""},              // 分片/直流：不强制
		{"/emby/Videos/abc/master.m3u8", "no-store"},     // 播放列表不算分片
		{"/Items/Counts", ""},                            // 裸路径与 Python 同口径：不强制
		{"/speedtest/bin", ""},
	}
	for _, c := range cases {
		h := SecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, c.path, nil))
		if got := rec.Result().Header.Get("Cache-Control"); got != c.want {
			t.Errorf("path %s Cache-Control = %q, want %q", c.path, got, c.want)
		}
	}
}

func TestIsSegmentPath(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"/emby/Videos/abc/stream", true},
		{"/emby/Videos/abc/stream.mkv", true},
		{"/emby/Videos/abc/seg1.ts", true},
		{"/emby/Videos/abc/seg.m4s", true},
		{"/emby/Videos/abc/master.m3u8", false},
		{"/emby/Videos/abc/sub.vtt", false},
		{"/emby/Items/abc", false},
		{"/api/user/file.mp4", false}, // 无 /videos/ 且非 /stream 结尾
		{"/Videos/abc/movie.mp4", true},
		{"/emby/Videos/abc/stream.ts?x=1", true},
	}
	for _, c := range cases {
		if got := IsSegmentPath(c.path); got != c.want {
			t.Errorf("IsSegmentPath(%q) = %v, want %v", c.path, got, c.want)
		}
	}
}
