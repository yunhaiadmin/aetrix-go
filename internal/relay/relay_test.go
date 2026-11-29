package relay

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// stubFile 是确定性字节内容（与对拍桩同思路：按偏移可复算）。
func stubBytes(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte((i*31 + (i>>8)*7 + 13) % 256)
	}
	return b
}

const stubTotal = 3670016 // 3 段 + 524288

// rangeStub 是支持 Range 的桩上游，记录命中数与收到的头。
type rangeStub struct {
	srv      *httptest.Server
	hits     atomic.Int64
	lastAuth atomic.Value
	etag     string
}

func newRangeStub(t *testing.T) *rangeStub {
	t.Helper()
	rs := &rangeStub{etag: `"stub-v1"`}
	data := stubBytes(stubTotal)
	rs.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rs.hits.Add(1)
		rs.lastAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("ETag", rs.etag)
		w.Header().Set("Last-Modified", "Wed, 01 Jan 2025 00:00:00 GMT")
		w.Header().Set("Content-Type", "video/mp4")
		rg := r.Header.Get("Range")
		if rg == "" {
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(200)
			_, _ = w.Write(data)
			return
		}
		start, end, ok := ParseRange(rg, int64(len(data)))
		if !ok {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(data)))
			w.WriteHeader(416)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		w.WriteHeader(206)
		_, _ = w.Write(data[start : end+1])
	}))
	t.Cleanup(rs.srv.Close)
	return rs
}

func testRelay(t *testing.T, stub *rangeStub, mutate func(*Config)) *Relay {
	t.Helper()
	cfg := Config{
		HotCacheEnabled:        true,
		HotCacheDir:            t.TempDir(),
		HotCacheMinFreeBytes:   0,
		HotCachePartialEnabled: true,
		PrefetchBytes:          0, // 跨请求预读关掉：命中只由写穿决定，确定性
		PrefetchFetchBytes:     SegmentSize,
		PrefetchConcurrency:    2,
		WarmupBytes:            0,
		MountMaxConns:          8,
		MountKeepalive:         4,
		DriveMaxConns:          8,
		DriveKeepalive:         4,
		KeepaliveExpiry:        30000000000,
		ConnectTimeout:         5000000000,
		ReadTimeout:            30000000000,
		PoolTimeout:            10000000000,
		StreamPrefetchChunks:   0,
		FinalURLCacheTTL:       120000000000,
		BreakerThreshold:       3,
		BreakerCooldown:        15000000000,
		SAFailoverMaxAttempts:  3,
		DefaultUA:              "test-ua",
		DriveUsercontentBase:   "https://drive.usercontent.google.com",
		DriveAPIBase:           "https://www.googleapis.com",
	}
	if mutate != nil {
		mutate(&cfg)
	}
	hot := NewHotCache(cfg, MapStore{hotCacheMaxBytesConfigKey: "1073741824"})
	return NewRelay(cfg, hot, nil)
}

func doMount(t *testing.T, rl *Relay, url, identity, rangeHdr string) (*httptest.ResponseRecorder, error) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/relay/mount", nil)
	if rangeHdr != "" {
		req.Header.Set("Range", rangeHdr)
	}
	rec := httptest.NewRecorder()
	err := rl.ServeMount(context.Background(), rec, req, MountArgs{
		UpstreamURL: url, MediaType: "video/mp4", HotIdentity: identity,
	})
	return rec, err
}

func TestMountPassthroughAndCacheHit(t *testing.T) {
	stub := newRangeStub(t)
	rl := testRelay(t, stub, nil)
	url := stub.srv.URL + "/file"

	// 冷请求：全文件透传 200，写穿落盘。
	rec, err := doMount(t, rl, url, "mount:f1", "")
	if err != nil {
		t.Fatalf("cold: %v", err)
	}
	if rec.Code != 200 {
		t.Fatalf("cold status = %d", rec.Code)
	}
	if rec.Body.Len() != stubTotal {
		t.Fatalf("cold body len = %d", rec.Body.Len())
	}
	if rec.Header().Get("Accept-Ranges") != "bytes" || rec.Header().Get("X-Accel-Buffering") != "no" {
		t.Errorf("cold headers: %v", rec.Header())
	}
	rl.HotCache().FlushWrites()
	hitsAfterCold := stub.hits.Load()

	// 同请求再来：全命中出流，不回源。
	rec2, err := doMount(t, rl, url, "mount:f1", "")
	if err != nil {
		t.Fatalf("hit: %v", err)
	}
	if rec2.Code != 200 || rec2.Body.Len() != stubTotal {
		t.Fatalf("hit status/len = %d/%d", rec2.Code, rec2.Body.Len())
	}
	if stub.hits.Load() != hitsAfterCold {
		t.Error("cache hit still went upstream")
	}
	if rec2.Header().Get("ETag") != `"stub-v1"` {
		t.Errorf("hit etag = %q", rec2.Header().Get("ETag"))
	}
	if got := rl.HotCache().Stats().HitRequests; got != 1 {
		t.Errorf("hit_requests = %d, want 1", got)
	}

	// Range 命中：206 + Content-Range。
	rec3, err := doMount(t, rl, url, "mount:f1", "bytes=100-199")
	if err != nil {
		t.Fatalf("range hit: %v", err)
	}
	if rec3.Code != 206 {
		t.Fatalf("range hit status = %d", rec3.Code)
	}
	if cr := rec3.Header().Get("Content-Range"); cr != "bytes 100-199/3670016" {
		t.Errorf("content-range = %q", cr)
	}
	want := stubBytes(stubTotal)[100:200]
	if rec3.Body.String() != string(want) {
		t.Error("range hit body mismatch")
	}
}

func TestMountPartialHit(t *testing.T) {
	stub := newRangeStub(t)
	rl := testRelay(t, stub, nil)
	url := stub.srv.URL + "/file"
	// 只播第 0 段（写穿落第 0 段）。
	rec, err := doMount(t, rl, url, "mount:p1", "bytes=0-1048575")
	if err != nil || rec.Code != 206 {
		t.Fatalf("seed: code=%d err=%v", rec.Code, err)
	}
	rl.HotCache().FlushWrites()
	hits := stub.hits.Load()
	// 请求两段：部分覆盖短 206，只出第 0 段、不回源。
	rec2, err := doMount(t, rl, url, "mount:p1", "bytes=0-2097151")
	if err != nil {
		t.Fatalf("partial: %v", err)
	}
	if rec2.Code != 206 {
		t.Fatalf("partial status = %d", rec2.Code)
	}
	if cr := rec2.Header().Get("Content-Range"); cr != "bytes 0-1048575/3670016" {
		t.Errorf("partial content-range = %q", cr)
	}
	if rec2.Body.Len() != SegmentSize {
		t.Errorf("partial body len = %d", rec2.Body.Len())
	}
	if stub.hits.Load() != hits {
		t.Error("partial hit went upstream")
	}
	if got := rl.HotCache().Stats().PartialRequests; got != 1 {
		t.Errorf("partial_requests = %d", got)
	}
	// 后缀 Range 不走部分出流：起始段（尾段）未缓存 → 透传。
	rec3, err := doMount(t, rl, url, "mount:p1", "bytes=-1000")
	if err != nil || rec3.Code != 206 || rec3.Body.Len() != 1000 {
		t.Errorf("suffix passthrough: code=%d len=%d err=%v", rec3.Code, rec3.Body.Len(), err)
	}
}

func TestMountErrorShapes(t *testing.T) {
	stub := newRangeStub(t)
	rl := testRelay(t, stub, nil)

	// 上游 404 → 404 源站返回 404。
	notFound := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
	}))
	defer notFound.Close()
	_, err := doMount(t, rl, notFound.URL, "", "")
	assertRelayError(t, err, 404, "源站返回 404")

	// 上游 500 → 502 源站返回 500。
	boom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}))
	defer boom.Close()
	_, err = doMount(t, rl, boom.URL, "", "")
	assertRelayError(t, err, 502, "源站返回 500")

	// 不可达 → 502 源站不可达。
	_, err = doMount(t, rl, "http://127.0.0.1:1/x", "", "")
	assertRelayError(t, err, 502, "源站不可达")

	// 畸形 Range 透传给上游、上游 416 → 416 源站返回 416。
	_, err = doMount(t, rl, stub.srv.URL+"/file", "mount:bad", "bytes=abc-")
	assertRelayError(t, err, 416, "源站返回 416")
}

func assertRelayError(t *testing.T, err error, status int, detail string) {
	t.Helper()
	var re *RelayError
	if err == nil {
		t.Fatalf("expected RelayError %d, got nil", status)
	}
	if !errors.As(err, &re) {
		t.Fatalf("expected RelayError, got %T: %v", err, err)
	}
	if re.Status != status || re.Detail != detail {
		t.Fatalf("RelayError = %d %q, want %d %q", re.Status, re.Detail, status, detail)
	}
}

func TestRedirectCredentialStripping(t *testing.T) {
	// 跨主机（127.0.0.1 → localhost）跳转：剥 Authorization/Cookie，
	// 其余头保留。
	var seenAuth, seenCustom atomic.Value
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth.Store(r.Header.Get("Authorization"))
		seenCustom.Store(r.Header.Get("X-Custom"))
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(200)
		_, _ = w.Write([]byte("ok"))
	}))
	defer target.Close()
	targetHost := strings.Replace(target.URL, "127.0.0.1", "localhost", 1)
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", targetHost+"/file")
		w.WriteHeader(302)
	}))
	defer redir.Close()

	rl := testRelay(t, nil, func(c *Config) {
		c.MediaURLAllowlist = []string{"localhost", "127.0.0.1"}
		c.HotCacheEnabled = false
	})
	req := httptest.NewRequest(http.MethodGet, "/relay/mount", nil)
	rec := httptest.NewRecorder()
	hdr := http.Header{
		"Authorization": []string{"Bearer secret"},
		"Cookie":        []string{"sid=1"},
		"X-Custom":      []string{"keep-me"},
	}
	err := rl.ServeMount(context.Background(), rec, req, MountArgs{
		UpstreamURL: redir.URL + "/start", Headers: hdr, MediaType: "video/mp4",
	})
	if err != nil {
		t.Fatalf("redirect serve: %v", err)
	}
	if rec.Body.String() != "ok" {
		t.Fatalf("body = %q", rec.Body.String())
	}
	if got := seenAuth.Load(); got != "" {
		t.Errorf("Authorization leaked cross-host: %v", got)
	}
	if got := seenCustom.Load(); got != "keep-me" {
		t.Errorf("X-Custom = %v, want keep-me", got)
	}
}

func TestRedirectToPrivateBlocked(t *testing.T) {
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "http://127.0.0.1:9/x")
		w.WriteHeader(302)
	}))
	defer redir.Close()
	rl := testRelay(t, nil, func(c *Config) { c.HotCacheEnabled = false })
	_, err := doMount(t, rl, redir.URL+"/start", "", "")
	assertRelayError(t, err, 403, "播放地址指向受保护的内部地址")
}

func TestRedirectLoop(t *testing.T) {
	var loop *httptest.Server
	loop = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", loop.URL+"/again")
		w.WriteHeader(302)
	}))
	defer loop.Close()
	rl := testRelay(t, nil, func(c *Config) {
		c.HotCacheEnabled = false
		c.MediaURLAllowlist = []string{"127.0.0.1"}
	})
	_, err := doMount(t, rl, loop.URL+"/start", "", "")
	assertRelayError(t, err, 502, "源站重定向次数过多")
}

func TestTeeMidSegmentStart(t *testing.T) {
	stub := newRangeStub(t)
	rl := testRelay(t, stub, nil)
	url := stub.srv.URL + "/file"
	// 从段中间开始播：首段不完整、永不投递。
	rec, err := doMount(t, rl, url, "mount:tee", "bytes=100-1048575")
	if err != nil || rec.Code != 206 {
		t.Fatalf("mid: code=%d err=%v", rec.Code, err)
	}
	rl.HotCache().FlushWrites()
	meta := rl.HotCache().GetMeta("mount:tee")
	if meta == nil {
		t.Fatal("meta should exist after tee plan")
	}
	if rl.HotCache().SegmentPresent("mount:tee", meta, 0) {
		t.Error("mid-segment-start segment must not be cached")
	}
	// 从段界开始播下一段：完整覆盖 → 落盘。
	rec2, err := doMount(t, rl, url, "mount:tee", "bytes=1048576-2097151")
	if err != nil || rec2.Code != 206 {
		t.Fatalf("seg1: code=%d err=%v", rec2.Code, err)
	}
	rl.HotCache().FlushWrites()
	if !rl.HotCache().SegmentPresent("mount:tee", meta, 1) {
		t.Error("fully covered segment 1 should be cached")
	}
}

func TestPickcodeHook(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
	}))
	defer stub.Close()
	rl := testRelay(t, nil, nil)
	var gotPick atomic.Value
	req := httptest.NewRequest(http.MethodGet, "/relay/mount", nil)
	rec := httptest.NewRecorder()
	hdr := http.Header{"X-Pickcode": []string{"pc-123"}}
	err := rl.ServeMount(context.Background(), rec, req, MountArgs{
		UpstreamURL: stub.URL, Headers: hdr, MediaType: "video/mp4",
		OnPickcodeDead: func(p string) { gotPick.Store(p) },
	})
	assertRelayError(t, err, 404, "源站返回 404")
	if gotPick.Load() != "pc-123" {
		t.Errorf("pickcode hook got %v", gotPick.Load())
	}
}
