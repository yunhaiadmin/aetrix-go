package httpx

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

type fakeIncr struct {
	mu     sync.Mutex
	counts map[string]int64
	keys   []string
	err    error
}

func (f *fakeIncr) Incr(_ context.Context, key string, _ int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return 0, f.err
	}
	if f.counts == nil {
		f.counts = map[string]int64{}
	}
	f.counts[key]++
	f.keys = append(f.keys, key)
	return f.counts[key], nil
}

func rlRequest(path, ip string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, path, nil)
	r.RemoteAddr = ip + ":12345"
	return r
}

func rlOpts() RateLimitOptions {
	return RateLimitOptions{
		ClientIP:        func(r *http.Request) string { return strings.Split(r.RemoteAddr, ":")[0] },
		IsAuthenticated: func(*http.Request) bool { return false },
		Now:             func() time.Time { return time.Unix(1_700_000_000, 0) },
	}
}

func okHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
}

func TestRateLimitLoginBucketAnd429(t *testing.T) {
	incr := &fakeIncr{}
	store := NewRateLimitStore(true, incr)
	h := RateLimit(store, rlOpts(), okHandler())
	for i := 0; i < 10; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, rlRequest("/api/user/auth/login", "1.2.3.4"))
		if rec.Code != http.StatusOK {
			t.Fatalf("req %d: got %d, want 200", i+1, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, rlRequest("/api/user/auth/login", "1.2.3.4"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("11th: got %d, want 429", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "60" {
		t.Fatalf("Retry-After = %q, want 60", got)
	}
	want := `{"error":"请求太频繁，请稍后再试","reason":"每分钟最多 10 次"}`
	if rec.Body.String() != want {
		t.Fatalf("body = %s, want %s", rec.Body.String(), want)
	}
	wantKey := "ratelimit:1.2.3.4:/api/user/auth/login:anon:28333333"
	if len(incr.keys) == 0 || incr.keys[0] != wantKey {
		t.Fatalf("first key = %v, want %s", incr.keys, wantKey)
	}
	// 别的 IP 不受牵连。
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, rlRequest("/api/user/auth/login", "5.6.7.8"))
	if rec.Code != http.StatusOK {
		t.Fatalf("other ip: got %d, want 200", rec.Code)
	}
}

func TestRateLimitCanonicalLoginSharedBucket(t *testing.T) {
	incr := &fakeIncr{}
	store := NewRateLimitStore(true, incr)
	opts := rlOpts()
	opts.Namespace = "ea"
	h := RateLimit(store, opts, okHandler())
	paths := []string{"/emby/Users/AuthenticateByName", "/emby/users/authenticatebyname", "/Users/AuthenticateByName"}
	for i := 0; i < 15; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, rlRequest(paths[i%3], "9.9.9.9"))
		if rec.Code != http.StatusOK {
			t.Fatalf("req %d (%s): got %d, want 200", i+1, paths[i%3], rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, rlRequest("/emby/Users/AuthenticateByName", "9.9.9.9"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("16th: got %d, want 429 (四路径共用一桶)", rec.Code)
	}
	for _, k := range incr.keys {
		if !strings.HasPrefix(k, "ratelimit:ea:9.9.9.9:/emby/Users/AuthenticateByName:anon:") {
			t.Fatalf("unexpected key %q", k)
		}
	}
}

func TestRateLimitHealthUnlimitedAndScope(t *testing.T) {
	incr := &fakeIncr{}
	store := NewRateLimitStore(true, incr)
	h := RateLimit(store, rlOpts(), okHandler())
	for i := 0; i < 30; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, rlRequest("/api/health", "1.1.1.1"))
		if rec.Code != http.StatusOK {
			t.Fatalf("health req %d: got %d", i+1, rec.Code)
		}
	}
	if len(incr.keys) != 0 {
		t.Fatalf("health must not be counted, keys=%v", incr.keys)
	}
	// 适用面外路径不计数。
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, rlRequest("/videos/1/stream.mkv", "1.1.1.1"))
	if rec.Code != http.StatusOK || len(incr.keys) != 0 {
		t.Fatalf("out-of-scope path counted: code=%d keys=%v", rec.Code, incr.keys)
	}
	// 无规则命中的 /emby/ 路径放行不计数。
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, rlRequest("/emby/Items", "1.1.1.1"))
	if rec.Code != http.StatusOK || len(incr.keys) != 0 {
		t.Fatalf("unmatched emby path counted: code=%d keys=%v", rec.Code, incr.keys)
	}
}

func TestRateLimitAuthTier(t *testing.T) {
	secret := []byte("test-secret")
	store := NewRateLimitStore(true, &fakeIncr{})
	opts := rlOpts()
	opts.IsAuthenticated = func(r *http.Request) bool { return IsAuthenticatedRequest(secret, r) }
	h := RateLimit(store, opts, okHandler())

	// 匿名 /api/ 桶 120：打满后被限。
	for i := 0; i < 120; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, rlRequest("/api/user/me", "2.2.2.2"))
		if rec.Code != http.StatusOK {
			t.Fatalf("anon req %d: got %d", i+1, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, rlRequest("/api/user/me", "2.2.2.2"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("anon 121st: got %d, want 429", rec.Code)
	}
	// 同 IP 带合法 access JWT 走 auth 桶（600），不受 anon 桶影响。
	tok := webauth.CreateAccessToken(secret, 42, nil, 0, "", 60)
	r := rlRequest("/api/user/me", "2.2.2.2")
	r.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("auth req: got %d, want 200", rec.Code)
	}
	// 伪造 token 降回 anon 桶（已被限）。
	r = rlRequest("/api/user/me", "2.2.2.2")
	r.Header.Set("Authorization", "Bearer not-a-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("forged token req: got %d, want 429", rec.Code)
	}
}

func TestRateLimitStoreDisabledAndRedisFailureFallback(t *testing.T) {
	// 未启用：恒不限流。
	h := RateLimit(NewRateLimitStore(false, &fakeIncr{err: errors.New("down")}), rlOpts(), okHandler())
	for i := 0; i < 15; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, rlRequest("/api/user/auth/login", "3.3.3.3"))
		if rec.Code != http.StatusOK {
			t.Fatalf("disabled store req %d: got %d", i+1, rec.Code)
		}
	}
	// 启用但 Redis 出错：进程内计数回落，限流仍然生效。
	h = RateLimit(NewRateLimitStore(true, &fakeIncr{err: errors.New("down")}), rlOpts(), okHandler())
	for i := 0; i < 10; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, rlRequest("/api/user/auth/login", "3.3.3.3"))
		if rec.Code != http.StatusOK {
			t.Fatalf("fallback req %d: got %d", i+1, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, rlRequest("/api/user/auth/login", "3.3.3.3"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("fallback 11th: got %d, want 429", rec.Code)
	}
}

func TestRateLimitOnCheckHook(t *testing.T) {
	calls := 0
	opts := rlOpts()
	opts.OnCheck = func(context.Context) { calls++ }
	h := RateLimit(NewRateLimitStore(true, &fakeIncr{}), opts, okHandler())
	// 命中非零规则：每次检查都回调（放行与拦截都算——Python 在
	// 计数前打点，被限流的请求同样打点）。
	h.ServeHTTP(httptest.NewRecorder(), rlRequest("/api/user/auth/login", "4.4.4.4"))
	if calls != 1 {
		t.Fatalf("after matched rule: calls=%d, want 1", calls)
	}
	// 健康检查（限额 0）不回调。
	h.ServeHTTP(httptest.NewRecorder(), rlRequest("/api/health", "4.4.4.4"))
	if calls != 1 {
		t.Fatalf("after health: calls=%d, want 1", calls)
	}
	// 无规则命中的 /emby/ 路径不回调。
	h.ServeHTTP(httptest.NewRecorder(), rlRequest("/emby/Items", "4.4.4.4"))
	if calls != 1 {
		t.Fatalf("after unmatched: calls=%d, want 1", calls)
	}
	// 适用面外不回调。
	h.ServeHTTP(httptest.NewRecorder(), rlRequest("/videos/x", "4.4.4.4"))
	if calls != 1 {
		t.Fatalf("after out-of-scope: calls=%d, want 1", calls)
	}
}

func TestCanonicalRateLimitPath(t *testing.T) {
	cases := map[string]string{
		"/emby/Users/AuthenticateByName":  "/emby/Users/AuthenticateByName",
		"/EMBY/USERS/AUTHENTICATEBYNAME":  "/emby/Users/AuthenticateByName",
		"/users/authenticatebyname":       "/emby/Users/AuthenticateByName",
		"/emby/Users/AuthenticateByName/": "/emby/Users/AuthenticateByName/",
		"/emby/Items":                     "/emby/Items",
		"/api/user/auth/login":            "/api/user/auth/login",
		// 裸 /Videos/ 取流路由与 /emby/Videos/ 共用同一兜底桶。
		"/Videos/guid123/stream": "/emby/Videos/guid123/stream",
		// 起播预热两形态（含小写/尾斜杠）归一到专用桶，id 不进键。
		"/emby/Items/guid123/PlaybackPrewarm":   PlaybackPrewarmRateLimitPrefix,
		"/Items/guid123/PlaybackPrewarm":        PlaybackPrewarmRateLimitPrefix,
		"/emby/items/guid123/playbackprewarm":   PlaybackPrewarmRateLimitPrefix,
		"/items/guid123/playbackprewarm/":       PlaybackPrewarmRateLimitPrefix,
		"/emby/Items//PlaybackPrewarm":          "/emby/Items//PlaybackPrewarm",
		"/emby/Items/guid123/PlaybackPrewarm/x": "/emby/Items/guid123/PlaybackPrewarm/x",
		"/emby/Items/guid123/PlaybackInfo":      "/emby/Items/guid123/PlaybackInfo",
	}
	for in, want := range cases {
		if got := CanonicalRateLimitPath(in); got != want {
			t.Errorf("CanonicalRateLimitPath(%q) = %q, want %q", in, got, want)
		}
	}
}

// /emby/Videos/ 是 Go 侧默认兜底（用户拍板「以后默认开」）：600 次/分钟/IP，
// 既要对网页软解中继的 Range 分片足够宽裕（4MiB 分片约 30 次/分钟），
// 又要在极端刷取流时封顶回 429。
func TestRateLimitEmbyVideosGenerousFallback(t *testing.T) {
	incr := &fakeIncr{}
	store := NewRateLimitStore(true, incr)
	h := RateLimit(store, rlOpts(), okHandler())
	// 模拟同 IP 同分钟 300 次中继 Range 分片请求：全部放行，不误伤。
	for i := 0; i < 300; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, rlRequest("/emby/Videos/guid123/stream.mkv", "7.7.7.7"))
		if rec.Code != http.StatusOK {
			t.Fatalf("relay-scale req %d: got %d, want 200", i+1, rec.Code)
		}
	}
	// 补齐到 600 次上限，之后第 601 次 429。
	for i := 300; i < 600; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, rlRequest("/emby/Videos/guid123/stream", "7.7.7.7"))
		if rec.Code != http.StatusOK {
			t.Fatalf("req %d: got %d, want 200", i+1, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, rlRequest("/emby/Videos/guid123/stream", "7.7.7.7"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("601st: got %d, want 429", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "60" {
		t.Fatalf("Retry-After = %q, want 60", got)
	}
	want := `{"error":"请求太频繁，请稍后再试","reason":"每分钟最多 600 次"}`
	if rec.Body.String() != want {
		t.Fatalf("body = %s, want %s", rec.Body.String(), want)
	}
	wantKey := "ratelimit:7.7.7.7:/emby/Videos/:anon:28333333"
	if len(incr.keys) == 0 || incr.keys[0] != wantKey {
		t.Fatalf("first key = %v, want %s", incr.keys, wantKey)
	}
	// 别的 IP 不受牵连。
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, rlRequest("/emby/Videos/guid123/stream", "8.8.8.8"))
	if rec.Code != http.StatusOK {
		t.Fatalf("other ip: got %d, want 200", rec.Code)
	}
	// 同 IP 的非 /emby/Videos/ 路径（无规则命中）不受影响。
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, rlRequest("/emby/Items", "7.7.7.7"))
	if rec.Code != http.StatusOK {
		t.Fatalf("unmatched emby path: got %d, want 200", rec.Code)
	}
	// 裸 /Videos/ 取流路由与 /emby/Videos/ 共用同一兜底桶：同 IP 已达
	// 上限时裸路径同样 429，不许靠换前缀绕过兜底。
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, rlRequest("/Videos/guid123/stream", "7.7.7.7"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("bare /Videos/ over shared cap: got %d, want 429", rec.Code)
	}
}

func TestIsAuthenticatedRequestForms(t *testing.T) {
	secret := []byte("s3cret")
	tok := webauth.CreateAccessToken(secret, 7, nil, 0, "", 60)
	mk := func(auth string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/api/", nil)
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		return r
	}
	if !IsAuthenticatedRequest(secret, mk("Bearer "+tok)) {
		t.Fatal("bearer token should authenticate")
	}
	if !IsAuthenticatedRequest(secret, mk(tok)) {
		t.Fatal("bare token should authenticate")
	}
	if IsAuthenticatedRequest(secret, mk("Bearer "+tok+"x")) {
		t.Fatal("tampered token must not authenticate")
	}
	if IsAuthenticatedRequest(secret, mk("")) {
		t.Fatal("missing header must not authenticate")
	}
	if IsAuthenticatedRequest([]byte("other-secret"), mk("Bearer "+tok)) {
		t.Fatal("wrong secret must not authenticate")
	}
}

// 起播预热专用桶（D 单 P2）：不同条目、裸/带前缀、小写形态共用
// 同一桶按 IP 封顶——此前路径不匹配任一规则完全不限流，换条目
// 即可无限打同步段 SQL。未认证档（前端 X-Emby-Token 落此档）
// 30 次/分钟，认证档 60 次/分钟。
func TestRateLimitPlaybackPrewarmSharedBucket(t *testing.T) {
	incr := &fakeIncr{}
	store := NewRateLimitStore(true, incr)
	opts := rlOpts()
	opts.Namespace = "ea"
	h := RateLimit(store, opts, okHandler())
	paths := []string{
		"/emby/Items/guid1/PlaybackPrewarm",
		"/Items/guid2/PlaybackPrewarm",
		"/emby/items/guid3/playbackprewarm",
		"/emby/Items/guid4/PlaybackPrewarm/",
	}
	for i := 0; i < 30; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, rlRequest(paths[i%len(paths)], "6.6.6.6"))
		if rec.Code != http.StatusOK {
			t.Fatalf("prewarm req %d (%s): got %d, want 200", i+1, paths[i%len(paths)], rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, rlRequest("/emby/Items/guid999/PlaybackPrewarm", "6.6.6.6"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("31st prewarm (换条目): got %d, want 429", rec.Code)
	}
	want := "{\"error\":\"请求太频繁，请稍后再试\",\"reason\":\"每分钟最多 30 次\"}"
	if rec.Body.String() != want {
		t.Fatalf("body = %s, want %s", rec.Body.String(), want)
	}
	for _, k := range incr.keys {
		if !strings.HasPrefix(k, "ratelimit:ea:6.6.6.6:"+PlaybackPrewarmRateLimitPrefix+":anon:") {
			t.Fatalf("unexpected key %q (不同条目/形态须共用专用桶)", k)
		}
	}
	// 别的 IP 不受牵连；非预热的 Items 路径不进预热桶。
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, rlRequest("/emby/Items/guid1/PlaybackPrewarm", "7.7.7.7"))
	if rec.Code != http.StatusOK {
		t.Fatalf("other ip prewarm: got %d, want 200", rec.Code)
	}
	keysBefore := len(incr.keys)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, rlRequest("/emby/Items/guid1/PlaybackInfo", "6.6.6.6"))
	if rec.Code != http.StatusOK || len(incr.keys) != keysBefore {
		t.Fatalf("PlaybackInfo 不应进预热桶: code=%d keys %d->%d", rec.Code, keysBefore, len(incr.keys))
	}
}

func TestRateLimitPlaybackPrewarmAuthTier(t *testing.T) {
	incr := &fakeIncr{}
	store := NewRateLimitStore(true, incr)
	opts := rlOpts()
	opts.IsAuthenticated = func(*http.Request) bool { return true }
	h := RateLimit(store, opts, okHandler())
	for i := 0; i < 60; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, rlRequest("/emby/Items/guid"+strings.Repeat("x", i%5+1)+"/PlaybackPrewarm", "6.6.6.7"))
		if rec.Code != http.StatusOK {
			t.Fatalf("auth prewarm req %d: got %d, want 200", i+1, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, rlRequest("/Items/guid999/PlaybackPrewarm", "6.6.6.7"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("auth 61st prewarm: got %d, want 429", rec.Code)
	}
}
