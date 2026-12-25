package proto

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

// probeTestClock 是可拨动的测试时钟。
type probeTestClock struct{ at time.Time }

func (c *probeTestClock) Now() time.Time          { return c.at }
func (c *probeTestClock) Advance(d time.Duration) { c.at = c.at.Add(d) }
func newProbeTestClock() *probeTestClock {
	return &probeTestClock{at: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)}
}

func newTestUsercontentProbe(t *testing.T, clk *probeTestClock,
	handler http.HandlerFunc) (*driveUsercontentProbe, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	p := newDriveUsercontentProbeWith(srv.Client(), func(fid string) string {
		return srv.URL + "/download?id=" + fid + "&export=download&confirm=t"
	}, clk.Now)
	return p, &hits
}

func TestMountDirectProbe206AllowedAndPositiveCache(t *testing.T) {
	clk := newProbeTestClock()
	var gotRange, gotUA, gotID, gotMethod string
	p, hits := newTestUsercontentProbe(t, clk, func(w http.ResponseWriter, r *http.Request) {
		gotRange = r.Header.Get("Range")
		gotUA = r.Header.Get("User-Agent")
		gotMethod = r.Method
		gotID = r.URL.Query().Get("id")
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("x"))
	})
	ctx := context.Background()
	fresh := 0
	var freshRes driveProbeResult
	res := p.Check(ctx, "pubfid", func(r driveProbeResult) {
		fresh++
		freshRes = r
	})
	if !res.Allow || res.Reason != "ok_206" || res.Status != 206 || res.Transient {
		t.Fatalf("206 应放行直连: %+v", res)
	}
	if gotMethod != http.MethodGet || gotRange != "bytes=0-0" || gotUA != mountUA || gotID != "pubfid" {
		t.Fatalf("探测请求口径漂移: method=%q range=%q ua=%q id=%q", gotMethod, gotRange, gotUA, gotID)
	}
	if hits.Load() != 1 || fresh != 1 || !freshRes.Allow {
		t.Fatalf("首探应只打一次上游且回调一次: hits=%d fresh=%d", hits.Load(), fresh)
	}
	// 正缓存期内（19 分钟）零额外 RTT。
	clk.Advance(19 * time.Minute)
	res = p.Check(ctx, "pubfid", nil)
	if !res.Allow || hits.Load() != 1 {
		t.Fatalf("正缓存命中期间不应再探测: allow=%v hits=%d", res.Allow, hits.Load())
	}
	// 超过 20 分钟正缓存后重新探测。
	clk.Advance(2 * time.Minute)
	res = p.Check(ctx, "pubfid", nil)
	if !res.Allow || hits.Load() != 2 {
		t.Fatalf("正缓存过期应重探: allow=%v hits=%d", res.Allow, hits.Load())
	}
}

func TestMountDirectProbe302LoginFallbackAndNegativeCache(t *testing.T) {
	clk := newProbeTestClock()
	const loginURL = "https://accounts.google.com/ServiceLogin?service=wise&continue=https%3A%2F%2Fdrive.usercontent.google.com%2Fdownload%3Fid%3Dprivatefid"
	p, hits := newTestUsercontentProbe(t, clk, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", loginURL)
		w.WriteHeader(http.StatusFound)
	})
	ctx := context.Background()
	fresh := 0
	var freshRes driveProbeResult
	res := p.Check(ctx, "privatefid", func(r driveProbeResult) {
		fresh++
		freshRes = r
	})
	if res.Allow || res.Reason != "redirect" || res.Status != 302 || res.LocationHost != "accounts.google.com" {
		t.Fatalf("302 登录墙应判 fallback: %+v", res)
	}
	if res.Transient || p.ttlFor(res) != driveProbeNegativeTTL {
		t.Fatalf("302 登录墙是确定性负缓存，TTL=%v transient=%v", p.ttlFor(res), res.Transient)
	}
	if hits.Load() != 1 || fresh != 1 || freshRes.Allow {
		t.Fatalf("首探应只打一次上游且回调一次: hits=%d fresh=%d", hits.Load(), fresh)
	}
	// 负缓存期内（7 分钟）直接命中负缓存，不再探测。
	clk.Advance(7 * time.Minute)
	res = p.Check(ctx, "privatefid", func(driveProbeResult) { fresh++ })
	if res.Allow || res.Reason != "redirect" || hits.Load() != 1 || fresh != 1 {
		t.Fatalf("负缓存命中应直接回落且不再打日志: res=%+v hits=%d fresh=%d", res, hits.Load(), fresh)
	}
	// 超过 8 分钟负缓存后自动重探（权限修好即可恢复 302）。
	clk.Advance(2 * time.Minute)
	res = p.Check(ctx, "privatefid", nil)
	if res.Allow || hits.Load() != 2 {
		t.Fatalf("负缓存过期应重探: res=%+v hits=%d", res, hits.Load())
	}
}

func TestMountDirectProbe403AndHTMLFallback(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		contentTyp string
		location   string
		wantAllow  bool
		wantReason string
		wantTrans  bool
	}{
		{"401", 401, "text/plain", "", false, "status_401", false},
		{"403", 403, "application/binary", "", false, "status_403", false},
		{"404", 404, "text/plain", "", false, "status_404", false},
		{"429", 429, "text/plain", "", false, "status_429", false},
		{"200 html login page", 200, "text/html", "", false, "html_interstitial", false},
		{"206 html with charset", 206, "text/html; charset=utf-8", "", false, "html_interstitial", false},
		{"200 xhtml", 200, "application/xhtml+xml", "", false, "html_interstitial", false},
		{"302 other host", 302, "text/html", "https://example.com/blocked", false, "redirect", false},
		{"200 video", 200, "video/mp4", "", true, "ok_200", false},
		{"206 mkv", 206, "video/x-matroska", "", true, "ok_206", false},
		{"200 no content-type", 200, "", "", true, "ok_200", false},
		{"500 upstream", 500, "text/plain", "", false, "status_500", true},
		{"503 upstream", 503, "", "", false, "status_503", true},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clk := newProbeTestClock()
			p, hits := newTestUsercontentProbe(t, clk, func(w http.ResponseWriter, r *http.Request) {
				if tc.contentTyp != "" {
					w.Header().Set("Content-Type", tc.contentTyp)
				}
				if tc.location != "" {
					w.Header().Set("Location", tc.location)
				}
				w.WriteHeader(tc.status)
			})
			fid := "fid-" + itoa(i)
			res := p.Check(context.Background(), fid, nil)
			if res.Allow != tc.wantAllow || res.Reason != tc.wantReason ||
				res.Status != tc.status || res.Transient != tc.wantTrans {
				t.Fatalf("case %s: res=%+v", tc.name, res)
			}
			if hits.Load() != 1 {
				t.Fatalf("case %s: hits=%d, want 1", tc.name, hits.Load())
			}
			if tc.wantAllow && p.ttlFor(res) != driveProbePositiveTTL {
				t.Fatalf("case %s: 放行应走正缓存 TTL=%v", tc.name, p.ttlFor(res))
			}
			if !tc.wantAllow && !tc.wantTrans && p.ttlFor(res) != driveProbeNegativeTTL {
				t.Fatalf("case %s: 确定性失败应走负缓存 TTL=%v", tc.name, p.ttlFor(res))
			}
			if tc.wantTrans && p.ttlFor(res) != driveProbeTransientTTL {
				t.Fatalf("case %s: 不确定结果应走极短负缓存 TTL=%v", tc.name, p.ttlFor(res))
			}
		})
	}
}

func TestMountDirectProbeTimeoutDoesNotPolluteNegativeCache(t *testing.T) {
	clk := newProbeTestClock()
	var fast atomic.Bool
	release := make(chan struct{})
	p, hits := newTestUsercontentProbe(t, clk, func(w http.ResponseWriter, r *http.Request) {
		if !fast.Load() {
			<-release // 卡住首探，等客户端超时
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusPartialContent)
	})
	t.Cleanup(func() { close(release) })
	p.timeout = 60 * time.Millisecond

	ctx := context.Background()
	fresh := 0
	res := p.Check(ctx, "slowfid", func(driveProbeResult) { fresh++ })
	if res.Allow || res.Reason != "timeout" || !res.Transient || res.Status != 0 {
		t.Fatalf("超时应判 transient fallback: %+v", res)
	}
	if p.ttlFor(res) != driveProbeTransientTTL {
		t.Fatalf("超时只允许极短负缓存: ttl=%v", p.ttlFor(res))
	}
	if hits.Load() != 1 || fresh != 1 {
		t.Fatalf("hits=%d fresh=%d", hits.Load(), fresh)
	}
	// 20 秒（仍在 30 秒极短缓存内）不重探。
	clk.Advance(20 * time.Second)
	if r := p.Check(ctx, "slowfid", nil); r.Allow || hits.Load() != 1 {
		t.Fatalf("极短负缓存期内不应重探: %+v hits=%d", r, hits.Load())
	}
	// 31 秒后重探：上游恢复 206，应立刻恢复放行（超时没有写进 8 分钟负缓存）。
	fast.Store(true)
	clk.Advance(11 * time.Second)
	res = p.Check(ctx, "slowfid", nil)
	if !res.Allow || res.Reason != "ok_206" || hits.Load() != 2 {
		t.Fatalf("超时后重探应恢复放行: %+v hits=%d", res, hits.Load())
	}
}

func TestMountDirectProbeNetworkErrorAndNilClient(t *testing.T) {
	clk := newProbeTestClock()
	// 连接被拒（127.0.0.1:1）→ network_error，transient。
	p := newDriveUsercontentProbeWith(&http.Client{
		Timeout: driveProbeTimeout,
		Transport: &http.Transport{
			Proxy: nil,
		},
	}, func(fid string) string { return "http://127.0.0.1:1/download?id=" + fid }, clk.Now)
	p.timeout = 3 * time.Second
	res := p.Check(context.Background(), "netfid", nil)
	if res.Allow || !res.Transient || (res.Reason != "network_error" && res.Reason != "timeout") {
		t.Fatalf("连接失败应判 transient fallback: %+v", res)
	}
	if p.ttlFor(res) != driveProbeTransientTTL {
		t.Fatalf("网络错误只允许极短负缓存: ttl=%v", p.ttlFor(res))
	}
	// nil 探测器放行（未装配的极简 Server 保持旧行为）。
	var nilProbe *driveUsercontentProbe
	if r := nilProbe.Check(context.Background(), "x", nil); !r.Allow {
		t.Fatalf("nil probe 应放行: %+v", r)
	}
}

func TestMountDirectProbeSingleflightDedupe(t *testing.T) {
	clk := newProbeTestClock()
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	p, hits := newTestUsercontentProbe(t, clk, func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started) })
		<-release
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusPartialContent)
	})
	const n = 12
	var wg sync.WaitGroup
	var fresh atomic.Int64
	results := make([]driveProbeResult, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			results[i] = p.Check(context.Background(), "hotfid", func(driveProbeResult) {
				fresh.Add(1)
			})
		}(i)
	}
	<-started
	// 给其余 goroutine 时间进 singleflight 等待同一结果。
	time.Sleep(80 * time.Millisecond)
	close(release)
	wg.Wait()
	if hits.Load() != 1 {
		t.Fatalf("并发同键探测应只打一次上游，hits=%d", hits.Load())
	}
	if fresh.Load() != 1 {
		t.Fatalf("onFresh 只应在真正的探测执行者回调一次，fresh=%d", fresh.Load())
	}
	for i, r := range results {
		if !r.Allow || r.Reason != "ok_206" {
			t.Fatalf("goroutine %d result=%+v", i, r)
		}
	}
	// 并发结束后结果已进正缓存，再查不再打上游。
	if r := p.Check(context.Background(), "hotfid", nil); !r.Allow || hits.Load() != 1 {
		t.Fatalf("并发后应命中正缓存: %+v hits=%d", r, hits.Load())
	}
}

func TestMountDirectProbeCacheCapacityBounded(t *testing.T) {
	clk := newProbeTestClock()
	p, hits := newTestUsercontentProbe(t, clk, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusPartialContent)
	})
	p.maxEntries = 3
	ctx := context.Background()
	for _, fid := range []string{"a", "b", "c"} {
		if r := p.Check(ctx, fid, nil); !r.Allow {
			t.Fatalf("%s should allow", fid)
		}
	}
	if p.cacheLen() != 3 {
		t.Fatalf("cacheLen=%d want 3", p.cacheLen())
	}
	// 访问 a，使它成为最近使用；随后插入 d 应淘汰最久未用的 b。
	if r := p.Check(ctx, "a", nil); !r.Allow {
		t.Fatal("a should hit cache")
	}
	if p.cacheLen() != 3 || hits.Load() != 3 {
		t.Fatalf("访问 a 后 cacheLen=%d hits=%d", p.cacheLen(), hits.Load())
	}
	if r := p.Check(ctx, "d", nil); !r.Allow {
		t.Fatal("d should allow")
	}
	if p.cacheLen() != 3 {
		t.Fatalf("插入 d 后 cacheLen=%d want 3（有界 LRU）", p.cacheLen())
	}
	p.mu.Lock()
	_, hasA := p.entries["a"]
	_, hasB := p.entries["b"]
	_, hasC := p.entries["c"]
	_, hasD := p.entries["d"]
	p.mu.Unlock()
	if !hasA || hasB || !hasC || !hasD {
		t.Fatalf("LRU 淘汰错误: a=%v b=%v c=%v d=%v", hasA, hasB, hasC, hasD)
	}
	// 被淘汰的 b 再查需重新探测。
	if r := p.Check(ctx, "b", nil); !r.Allow || hits.Load() != 5 {
		t.Fatalf("被淘汰条目重查应重探: hits=%d", hits.Load())
	}
	if p.cacheLen() != 3 {
		t.Fatalf("cacheLen=%d want 3", p.cacheLen())
	}
}

func TestDriveUsercontentProbeFID(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"https://drive.usercontent.google.com/download?id=abc123&export=download&confirm=t", "abc123"},
		{"https://drive.usercontent.google.com/download?export=download&id=xyz", "xyz"},
		{"https://DRIVE.USERCONTENT.GOOGLE.COM./download?id=uper", "uper"},
		{"https://cdn.example.com/a.mkv", ""},
		{"https://drive.google.com/uc?id=abc", ""},
		{"https://user:pass@drive.usercontent.google.com/download?id=abc", ""},
		{"https://drive.usercontent.google.com/download?export=download", ""},
		{"", ""},
		{"://bad", ""},
	}
	for _, tc := range cases {
		if got := driveUsercontentProbeFID(tc.raw); got != tc.want {
			t.Fatalf("driveUsercontentProbeFID(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestMountDirectProbeAllowsLogsWarnOnceWithoutFullURL(t *testing.T) {
	clk := newProbeTestClock()
	const loginURL = "https://accounts.google.com/ServiceLogin?service=wise&continue=secret-continue-token"
	p, hits := newTestUsercontentProbe(t, clk, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", loginURL)
		w.WriteHeader(http.StatusFound)
	})
	var buf bytes.Buffer
	s := &Server{
		s7:  &s7Fields{usercontentProbe: p},
		log: slog.New(slog.NewTextHandler(&buf, nil)),
	}
	const fid = "1QBnHZtk7BJqLqtJbWcFuBmPlmxRM7L9Z"
	vs := &vsCtx{
		s:   s,
		ctx: context.Background(),
		it:  &readapi.Item{ID: 421577},
	}
	target := driveUsercontentDownloadURL(fid)
	if vs.mountDirectProbeAllows(target) {
		t.Fatal("302 登录墙应回落 mount_relay（return false）")
	}
	logs := buf.String()
	for _, want := range []string{
		"mount_direct usercontent probe failed",
		"item_id=421577",
		"fid=" + fid,
		"reason=redirect",
		"status=302",
		"location_host=accounts.google.com",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("WARN 日志缺少 %q: %s", want, logs)
		}
	}
	if strings.Contains(logs, "ServiceLogin") || strings.Contains(logs, "secret-continue-token") ||
		strings.Contains(logs, "accounts.google.com/") {
		t.Fatalf("WARN 日志不得带完整 URL/签名参数: %s", logs)
	}
	// 第二次（负缓存命中）回落仍生效，但不重复打 WARN。
	if vs.mountDirectProbeAllows(target) {
		t.Fatal("负缓存命中应继续回落")
	}
	if n := strings.Count(buf.String(), "mount_direct usercontent probe failed"); n != 1 {
		t.Fatalf("WARN 应只在真正探测时打一次，got %d: %s", n, buf.String())
	}
	if hits.Load() != 1 {
		t.Fatalf("hits=%d want 1", hits.Load())
	}
	// 非 usercontent 公网目标不探测直接放行。
	if !vs.mountDirectProbeAllows("https://cdn.example.com/a.mkv") {
		t.Fatal("非 Drive usercontent 目标应直接放行")
	}
	if hits.Load() != 1 {
		t.Fatalf("非 usercontent 目标不应触发探测: hits=%d", hits.Load())
	}
	// 未装配探测器的极简 Server 保持旧行为（放行）。
	bare := &vsCtx{s: &Server{}, ctx: context.Background(), it: &readapi.Item{ID: 1}}
	if !bare.mountDirectProbeAllows(target) {
		t.Fatal("未装配探测器的 Server 应保持放行")
	}
}

// TestMountDirectProbeConcurrencyCap 钉死探测全局并发上限：探测在 302
// 限流之前执行，枚举不同 fid 可绕过限流；并发探测打满上限后，新 fid
// 不再打上游、直接 transient 回落中继且不写缓存（风暴过后可重探）。
func TestMountDirectProbeConcurrencyCap(t *testing.T) {
	clk := newProbeTestClock()
	release := make(chan struct{})
	p, hits := newTestUsercontentProbe(t, clk, func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("x"))
	})
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < driveProbeMaxConcurrent; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			p.Check(ctx, "fid-block-"+itoa(i), nil)
		}(i)
	}
	deadline := time.Now().Add(5 * time.Second)
	for hits.Load() < int64(driveProbeMaxConcurrent) {
		if time.Now().After(deadline) {
			t.Fatalf("阻塞探测未打满: hits=%d", hits.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	res := p.Check(ctx, "fid-overflow", nil)
	if res.Allow || !res.Transient || res.Reason != "probe_busy" {
		t.Fatalf("并发打满应 transient 回落 probe_busy: %+v", res)
	}
	if hits.Load() != int64(driveProbeMaxConcurrent) {
		t.Fatalf("打满后不应再打上游: hits=%d", hits.Load())
	}
	close(release)
	wg.Wait()
	// busy 不写缓存：释放后同一 fid 可正常探测放行。
	res = p.Check(ctx, "fid-overflow", nil)
	if !res.Allow {
		t.Fatalf("busy 不应写缓存，释放后应可重探放行: %+v", res)
	}
}

// TestMountDirectProbe429GlobalCooldown 钉死 429 全局冷却：上游对探测
// 出口限流时，30 秒内其他 fid 不再继续打探测（避免风暴加重限流），
// 直接 transient 回落中继；冷却过后恢复探测。
func TestMountDirectProbe429GlobalCooldown(t *testing.T) {
	clk := newProbeTestClock()
	p, hits := newTestUsercontentProbe(t, clk, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("id") == "fid-limited" {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("x"))
	})
	ctx := context.Background()
	res := p.Check(ctx, "fid-limited", nil)
	if res.Allow || res.Status != http.StatusTooManyRequests {
		t.Fatalf("429 应回落: %+v", res)
	}
	res = p.Check(ctx, "fid-other", nil)
	if res.Allow || !res.Transient || res.Reason != "probe_cooldown" {
		t.Fatalf("429 冷却期内其他 fid 应 transient 回落 probe_cooldown: %+v", res)
	}
	if hits.Load() != 1 {
		t.Fatalf("冷却期内不应再打上游: hits=%d", hits.Load())
	}
	clk.Advance(31 * time.Second)
	res = p.Check(ctx, "fid-other", nil)
	if !res.Allow || hits.Load() != 2 {
		t.Fatalf("冷却过后应恢复探测: res=%+v hits=%d", res, hits.Load())
	}
}
