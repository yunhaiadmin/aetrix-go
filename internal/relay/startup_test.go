package relay

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 本文件是 relay-startup-boost（起播加速）的测试：配置口径、在途
// 登记、合并等待、起播大窗调度与 ServeMount 集成（并发 Range 合并）。

func startupCfg(dir string) Config {
	return Config{
		HotCacheEnabled:        true,
		HotCacheDir:            dir,
		HotCacheMinFreeBytes:   0,
		HotCachePartialEnabled: true,
		PrefetchBytes:          0, // 常规预读关掉：只测起播机制本身
		PrefetchFetchBytes:     SegmentSize,
		PrefetchConcurrency:    4,
		WarmupBytes:            0,
		StartupBytes:           4 * SegmentSize,
		StartupWait:            3 * time.Second,
		MountMaxConns:          8,
		MountKeepalive:         4,
		DriveMaxConns:          8,
		DriveKeepalive:         4,
		KeepaliveExpiry:        30 * time.Second,
		ConnectTimeout:         5 * time.Second,
		ReadTimeout:            30 * time.Second,
		PoolTimeout:            10 * time.Second,
		StreamPrefetchChunks:   0,
		FinalURLCacheTTL:       120 * time.Second,
		BreakerThreshold:       3,
		BreakerCooldown:        15 * time.Second,
		SAFailoverMaxAttempts:  3,
		DefaultUA:              "test-ua",
		DriveUsercontentBase:   "https://drive.usercontent.google.com",
		DriveAPIBase:           "https://www.googleapis.com",
	}
}

func startupHot(t *testing.T, cfg Config) *HotCache {
	t.Helper()
	return NewHotCache(cfg, MapStore{hotCacheMaxBytesConfigKey: "1073741824"})
}

func TestStartupConfigDefaultsAndClamps(t *testing.T) {
	def := loadCfgFromEnv(t, map[string]string{
		"RELAY_HOT_CACHE_STARTUP_BYTES":   "",
		"RELAY_HOT_CACHE_STARTUP_WAIT_MS": "",
	})
	if def.StartupBytes != 16<<20 || def.StartupWait != 4*time.Second {
		t.Fatalf("defaults = %d/%v, want 16MiB/4s", def.StartupBytes, def.StartupWait)
	}
	hi := loadCfgFromEnv(t, map[string]string{
		"RELAY_HOT_CACHE_STARTUP_BYTES":   "1073741824",
		"RELAY_HOT_CACHE_STARTUP_WAIT_MS": "999999",
	})
	if hi.StartupBytes != 128<<20 || hi.StartupWait != 30*time.Second {
		t.Fatalf("clamped = %d/%v, want 128MiB/30s", hi.StartupBytes, hi.StartupWait)
	}
	off := loadCfgFromEnv(t, map[string]string{
		"RELAY_HOT_CACHE_STARTUP_BYTES":   "0",
		"RELAY_HOT_CACHE_STARTUP_WAIT_MS": "0",
	})
	if off.StartupBytes != 0 || off.StartupWait != 0 {
		t.Fatalf("off = %d/%v, want 0/0", off.StartupBytes, off.StartupWait)
	}
}

func TestSegClaimSoonAndCovered(t *testing.T) {
	h := startupHot(t, startupCfg(t.TempDir()))
	id := "mount:claim"
	c := h.ClaimSegments(id, 0, 31, true)
	if !h.segmentCovered(id, 5) {
		t.Fatal("seg5 should be covered")
	}
	if h.segmentCovered(id, 32) {
		t.Fatal("seg32 should not be covered")
	}
	// 前沿 0 + horizon 16：seg16 即将、seg17 不算。
	if !h.segmentSoon(id, 16, 16) {
		t.Fatal("seg16 should be soon")
	}
	if h.segmentSoon(id, 17, 16) {
		t.Fatal("seg17 should not be soon")
	}
	c.Advance(3) // 已投递到 seg3 → 前沿 4
	if !h.segmentSoon(id, 20, 16) {
		t.Fatal("seg20 should be soon after advance")
	}
	c.Release()
	if h.segmentCovered(id, 5) {
		t.Fatal("seg5 should be uncovered after release")
	}
	// 非渐进登记（预读块）不算 soon。
	b := h.ClaimSegments(id, 0, 31, false)
	if h.segmentSoon(id, 0, 16) {
		t.Fatal("block claim must not be soon")
	}
	b.Release()
}

func TestAwaitSegments(t *testing.T) {
	cfg := startupCfg(t.TempDir()) // StartupBytes=4MiB → horizon 4
	h := startupHot(t, cfg)
	id := "mount:await"
	const total = 8 * SegmentSize
	meta := h.NoteValidators(id, total, "", "", "")
	if meta == nil {
		t.Fatal("meta nil")
	}
	ctx := context.Background()

	// 无在途 → 立即 false、零等待。
	t0 := time.Now()
	if h.AwaitSegments(ctx, id, meta, 0, 1, 2*time.Second) {
		t.Fatal("should not wait without inflight")
	}
	if time.Since(t0) > 500*time.Millisecond {
		t.Fatal("returned too slowly without inflight")
	}

	// 渐进生产者逐段投递 → 等到 true。
	claim := h.ClaimSegments(id, 0, 3, true)
	go func() {
		data := make([]byte, SegmentSize)
		for idx := int64(0); idx <= 3; idx++ {
			if h.SubmitSegment(id, idx, data, total, h.CurrentGeneration(id)) {
				claim.Advance(idx)
			}
			time.Sleep(30 * time.Millisecond)
		}
	}()
	if !h.AwaitSegments(ctx, id, meta, 0, 1, 3*time.Second) {
		t.Fatal("await should succeed once producer lands segments")
	}
	claim.Release()

	// 请求的段无人接续 → 立即 false（在途只覆盖 seg4、请求 seg5）。
	claim2 := h.ClaimSegments(id, 4, 4, true)
	t0 = time.Now()
	if h.AwaitSegments(ctx, id, meta, 5, 5, 2*time.Second) {
		t.Fatal("await should refuse uncovered segment")
	}
	if time.Since(t0) > 500*time.Millisecond {
		t.Fatal("refusal too slow")
	}
	claim2.Release()

	// 在途结束但段未落盘 → 宽限后 false，不拖到总超时。
	claim3 := h.ClaimSegments(id, 6, 6, true)
	done := make(chan bool, 1)
	go func() { done <- h.AwaitSegments(ctx, id, meta, 6, 6, 5*time.Second) }()
	time.Sleep(100 * time.Millisecond)
	claim3.Release()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("await should fail when producer dies without landing")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("await did not bail after producer release")
	}
}

func TestScheduleStartupSingleFlight(t *testing.T) {
	h := startupHot(t, startupCfg(t.TempDir()))
	id := "mount:startup"
	const total = 8 * SegmentSize
	meta := h.NoteValidators(id, total, "", "", "")
	if meta == nil {
		t.Fatal("meta nil")
	}
	var calls atomic.Int64
	release := make(chan struct{})
	stream := func(ctx context.Context, start, end int64, onMeta func(m StreamMeta) bool, emit func(idx int64, seg []byte) bool) bool {
		calls.Add(1)
		<-release
		data := make([]byte, SegmentSize)
		for idx := start / SegmentSize; idx <= end/SegmentSize; idx++ {
			if !emit(idx, data) {
				return false
			}
		}
		return true
	}
	h.scheduleStartup(id, meta, stream, prefetchClassRegular)
	h.scheduleStartup(id, meta, stream, prefetchClassRegular) // 段 0 已被在途覆盖 → 让路
	close(release)
	deadline := time.Now().Add(3 * time.Second)
	for idx := int64(0); idx < 4; idx++ {
		for !h.SegmentPresent(id, meta, idx) {
			if time.Now().After(deadline) {
				t.Fatalf("seg%d not landed", idx)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("stream calls=%d, want 1 (single-flight)", got)
	}
}

func TestSubtractClaimed(t *testing.T) {
	h := startupHot(t, startupCfg(t.TempDir()))
	id := "mount:sub"
	c := h.ClaimSegments(id, 2, 3, true)
	defer c.Release()
	out := h.subtractClaimed(id, [][2]int64{{0, 8*SegmentSize - 1}})
	want := [][2]int64{{0, 2*SegmentSize - 1}, {4 * SegmentSize, 8*SegmentSize - 1}}
	if len(out) != len(want) {
		t.Fatalf("out=%v, want %v", out, want)
	}
	for i := range want {
		if out[i] != want[i] {
			t.Fatalf("out[%d]=%v, want %v", i, out[i], want[i])
		}
	}
}

// slowRangeStub 是带固定开流延迟的 Range 桩上游（模拟 Drive 冷开）。
type slowRangeStub struct {
	srv   *httptest.Server
	hits  atomic.Int64
	data  []byte
	delay time.Duration
}

func newSlowRangeStub(t *testing.T, total int, delay time.Duration) *slowRangeStub {
	t.Helper()
	st := &slowRangeStub{data: stubBytes(total), delay: delay}
	st.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st.hits.Add(1)
		if st.delay > 0 {
			time.Sleep(st.delay)
		}
		w.Header().Set("ETag", `"stub-v1"`)
		w.Header().Set("Content-Type", "video/mp4")
		rg := r.Header.Get("Range")
		if rg == "" {
			w.Header().Set("Content-Length", strconv.Itoa(len(st.data)))
			w.WriteHeader(200)
			_, _ = w.Write(st.data)
			return
		}
		start, end, ok := ParseRange(rg, int64(len(st.data)))
		if !ok {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(st.data)))
			w.WriteHeader(416)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(st.data)))
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		w.WriteHeader(206)
		_, _ = w.Write(st.data[start : end+1])
	}))
	t.Cleanup(st.srv.Close)
	return st
}

// TestServeMountStartupCoalesces 集成：冷 identity 上先发 1 字节
// 探测——relay-startup-converge 后探测本身即由冷启起播流回填
// meta 并命中出流，随后并发的头部相邻段 Range 合并等待起播取数
// 落盘后本地命中——上游总开流 = 1（收敛前为探测 1 + 起播 1 = 2）。
func TestServeMountStartupCoalesces(t *testing.T) {
	const total = 6 * SegmentSize
	stub := newSlowRangeStub(t, total, 100*time.Millisecond)
	cfg := startupCfg(t.TempDir())
	rl := NewRelay(cfg, startupHot(t, cfg), nil)
	url := stub.srv.URL + "/file"
	id := "mount:startup-it"

	rec, err := doMount(t, rl, url, id, "bytes=0-0")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != 206 {
		t.Fatalf("probe code=%d, want 206", rec.Code)
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	codes := make([]int, 2)
	bodies := make([][]byte, 2)
	for i, rg := range []string{"bytes=0-1048575", "bytes=1048576-2097151"} {
		wg.Add(1)
		go func(i int, rg string) {
			defer wg.Done()
			rec, err := doMount(t, rl, url, id, rg)
			errs[i] = err
			if rec != nil {
				codes[i] = rec.Code
				bodies[i] = rec.Body.Bytes()
			}
		}(i, rg)
	}
	wg.Wait()
	full := stubBytes(total)
	for i := range errs {
		if errs[i] != nil {
			t.Fatalf("R%d err=%v", i+2, errs[i])
		}
		if codes[i] != 206 {
			t.Fatalf("R%d code=%d, want 206", i+2, codes[i])
		}
		if want := full[i*SegmentSize : (i+1)*SegmentSize]; !bytes.Equal(bodies[i], want) {
			t.Fatalf("R%d body mismatch", i+2)
		}
	}
	if got := stub.hits.Load(); got != 1 {
		t.Fatalf("upstream hits=%d, want 1 (cold-start stream only)", got)
	}
}
