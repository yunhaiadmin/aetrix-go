package tmdb

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

func testCfg(t *testing.T, env map[string]string) *config.Config {
	t.Helper()
	dir := t.TempDir()
	for k, v := range env {
		t.Setenv(k, v)
	}
	// config.Load 需要 env 文件或环境变量；直接用空配置 + 环境变量。
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	_ = dir
	return cfg
}

func newTestClient(t *testing.T, env map[string]string, handler http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	shared.reset()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	env["TMDB_API_BASE"] = srv.URL
	env["TMDB_API_KEYS"] = "key1,key2"
	env["EMBY_TMDB_CACHE_DIR"] = t.TempDir()
	env["EMBY_CACHE_DIR"] = t.TempDir()
	cfg := testCfg(t, env)
	c := New(cfg, nil, nil)
	return c, srv
}

func TestSplitKeys(t *testing.T) {
	got := splitKeys("a, b\nc;a；d，e  f,,")
	want := []string{"a", "b", "c", "d", "e", "f"}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
	if len(splitKeys("a,a,b")) != 2 {
		t.Fatalf("dedup failed: %v", splitKeys("a,a,b"))
	}
}

func TestDetailsSuccessAndL1(t *testing.T) {
	var calls atomic.Int32
	c, _ := newTestClient(t, map[string]string{}, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Query().Get("api_key") == "" {
			t.Error("api_key missing")
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":123,"title":"T","credits":{"cast":[]},"alternative_titles":{},"external_ids":{}}`)
	})
	ctx := t.Context()
	d1, err := c.Details(ctx, "123", "movie")
	if err != nil || d1["title"] != "T" {
		t.Fatalf("details: %v %v", d1, err)
	}
	d2, err := c.Details(ctx, "123", "movie")
	if err != nil || d2["title"] != "T" {
		t.Fatalf("details cached: %v %v", d2, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 HTTP call (L1 hit), got %d", calls.Load())
	}
}

func TestDetails404Negative(t *testing.T) {
	var calls atomic.Int32
	c, _ := newTestClient(t, map[string]string{}, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(404)
		fmt.Fprint(w, `{"success":false,"status_code":34}`)
	})
	ctx := t.Context()
	d, err := c.Details(ctx, "999", "movie")
	if err != nil || d != nil {
		t.Fatalf("404 details: %v %v", d, err)
	}
	// 第二次应命中持久阴性标记，不再发请求。
	d, err = c.Details(ctx, "999", "movie")
	if err != nil || d != nil {
		t.Fatalf("404 details cached: %v %v", d, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 HTTP call (negative marker), got %d", calls.Load())
	}
	// 磁盘信封里应是哨兵。
	hit, data := c.cache.LoadDetails("movie", "999", "zh-CN")
	if !hit || !IsDetailsNegative(data) {
		t.Fatalf("negative marker not on disk: hit=%v data=%v", hit, data)
	}
}

func TestDetailsStaleWithoutCreditsRefetch(t *testing.T) {
	var calls atomic.Int32
	c, _ := newTestClient(t, map[string]string{}, func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			// 首次重拉即拿到带 credits 的新载荷。
			fmt.Fprint(w, `{"id":5,"title":"New","credits":{"cast":[]}}`)
			return
		}
		fmt.Fprint(w, `{"id":5,"title":"Old"}`)
	})
	ctx := t.Context()
	// 先写一条无 credits 的 L2 缓存，模拟老版本。
	c.cache.SaveDetails("movie", "5", map[string]any{"id": float64(5), "title": "Old"}, "zh-CN", nil)
	d, err := c.Details(ctx, "5", "movie")
	if err != nil || d["title"] != "New" {
		t.Fatalf("stale refetch: %v %v", d, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 HTTP call, got %d", calls.Load())
	}
}

func TestAllKeys429Transient(t *testing.T) {
	c, _ := newTestClient(t, map[string]string{}, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(429)
		fmt.Fprint(w, `{}`)
	})
	ctx := t.Context()
	_, _, err := c.getWithStatus(ctx, "/movie/1", nil)
	if !IsTransient(err) {
		t.Fatalf("expected transient, got %v", err)
	}
}

func TestAllKeys401Negative(t *testing.T) {
	c, _ := newTestClient(t, map[string]string{}, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		fmt.Fprint(w, `{}`)
	})
	ctx := t.Context()
	data, status, err := c.getWithStatus(ctx, "/movie/1", nil)
	if err != nil || data != nil || status != 401 {
		t.Fatalf("expected (nil,401,nil), got (%v,%d,%v)", data, status, err)
	}
}

func TestSeasonEpisodes(t *testing.T) {
	var calls atomic.Int32
	c, _ := newTestClient(t, map[string]string{}, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":7,"episodes":[{"episode_number":1,"name":"Pilot","air_date":"2024-01-01"},{"episode_number":2,"name":"Two","air_date":"2024-01-08"}]}`)
	})
	ctx := t.Context()
	eps, err := c.SeasonEpisodes(ctx, "7", 1)
	if err != nil || len(eps) != 2 {
		t.Fatalf("season: %v %v", eps, err)
	}
	ep, err := c.FindEpisode(ctx, "7", 1, 2)
	if err != nil || ep["name"] != "Two" {
		t.Fatalf("find episode: %v %v", ep, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 HTTP call, got %d", calls.Load())
	}
}

func TestSeasonEpisodesNoEpisodesTransient(t *testing.T) {
	c, _ := newTestClient(t, map[string]string{}, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"success":false,"status_message":"bad"}`)
	})
	ctx := t.Context()
	_, err := c.SeasonEpisodes(ctx, "7", 1)
	if !IsTransient(err) {
		t.Fatalf("expected transient, got %v", err)
	}
}

func TestBreakerTripsOn429(t *testing.T) {
	t.Setenv("PROVIDER_BREAKER_ENABLED", "1")
	t.Setenv("PROVIDER_BREAKER_THRESHOLD", "3")
	t.Setenv("PROVIDER_BREAKER_COOLDOWN_SEC", "60")
	t.Setenv("PROVIDER_BREAKER_FAST_SEC", "60")
	b := newBreaker()
	if !b.allow("tmdb") {
		t.Fatal("should allow initially")
	}
	b.recordFailure("tmdb", 429, "test")
	if b.allow("tmdb") {
		t.Fatal("429 should trip immediately")
	}
	b.recordSuccess("tmdb")
	if !b.allow("tmdb") {
		t.Fatal("success should close breaker")
	}
	// 3 次普通失败开断。
	for i := 0; i < 3; i++ {
		b.recordFailure("tmdb", 500, "test")
	}
	if b.allow("tmdb") {
		t.Fatal("3 failures should trip")
	}
}

func TestDiskCacheRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cfg := testCfg(t, map[string]string{"EMBY_TMDB_CACHE_DIR": dir})
	dc := newDiskCache(cfg)
	ok := dc.SaveDetails("movie", "42", map[string]any{"id": float64(42), "title": "X"}, "zh-CN", map[string]any{"id": 42})
	if !ok {
		t.Fatal("save failed")
	}
	hit, data := dc.LoadDetails("movie", "42", "zh-CN")
	if !hit {
		t.Fatal("load miss")
	}
	m, _ := data.(map[string]any)
	if m["title"] != "X" {
		t.Fatalf("roundtrip: %v", data)
	}
	// 信封文件应与 Python 格式一致（at/v/hits）。
	entries, _ := filepath.Glob(filepath.Join(dir, "*", "*.json"))
	if len(entries) != 1 {
		t.Fatalf("expected 1 cache file, got %v", entries)
	}
	blob, _ := os.ReadFile(entries[0])
	var env map[string]any
	if err := json.Unmarshal(blob, &env); err != nil {
		t.Fatalf("envelope json: %v", err)
	}
	if _, ok := env["at"]; !ok {
		t.Fatal("envelope missing at")
	}
	if _, ok := env["v"]; !ok {
		t.Fatal("envelope missing v")
	}
	if _, ok := env["hits"]; !ok {
		t.Fatal("envelope missing hits")
	}
}

func TestLimiterThrottles(t *testing.T) {
	l := newLimiter(10, 1, 5)
	ctx := t.Context()
	start := time.Now()
	for i := 0; i < 12; i++ {
		l.acquire(ctx)
	}
	if time.Since(start) < 100*time.Millisecond {
		t.Fatal("limiter did not throttle")
	}
	w := l.noteThrottled(nil)
	if w <= 0 {
		t.Fatalf("noteThrottled wait: %v", w)
	}
	if l.currentRate() >= 10 {
		t.Fatalf("rate should drop after 429, got %v", l.currentRate())
	}
}

func TestNoKeysReturnsZero(t *testing.T) {
	t.Setenv("TMDB_API_KEYS", "")
	t.Setenv("TMDB_API_KEY", "")
	cfg := testCfg(t, map[string]string{
		"TMDB_API_BASE":       "http://127.0.0.1:1",
		"EMBY_TMDB_CACHE_DIR": t.TempDir(),
	})
	c := New(cfg, nil, nil)
	// 清掉 settings 缓存里的 keys（env 未设 key）。
	c.mu.Lock()
	c.settings = nil
	c.mu.Unlock()
	_, status, err := c.getWithStatus(t.Context(), "/movie/1", nil)
	if err != nil || status != 0 {
		t.Fatalf("expected (nil,0,nil), got status=%d err=%v", status, err)
	}
}
