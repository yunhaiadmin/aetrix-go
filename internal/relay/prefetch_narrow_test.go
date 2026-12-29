package relay

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"bytes"
	"encoding/json"
)

func narrowTestConfig(t *testing.T, mutate func(*Config)) Config {
	t.Helper()
	cfg := Config{
		HotCacheEnabled:            true,
		HotCacheDir:                t.TempDir(),
		HotCacheMinFreeBytes:       0,
		HotCachePartialEnabled:     true,
		PrefetchBytes:              8 * SegmentSize,
		PrefetchFetchBytes:         SegmentSize,
		PrefetchConcurrency:        4,
		PrefetchNarrowEnabled:      true,
		PrefetchSmallRangeEnabled:  true,
		PrefetchSmallRangeMaxBytes: 2 * SegmentSize,
		PrefetchNarrowBytes:        2 * SegmentSize,
		PrefetchNarrowConcurrency:  1,
		WarmupBytes:                0,
		MountMaxConns:              8,
		MountKeepalive:             4,
		DriveMaxConns:              8,
		DriveKeepalive:             4,
		KeepaliveExpiry:            30 * time.Second,
		ConnectTimeout:             5 * time.Second,
		ReadTimeout:                30 * time.Second,
		PoolTimeout:                10 * time.Second,
		FinalURLCacheTTL:           120 * time.Second,
		BreakerThreshold:           3,
		BreakerCooldown:            15 * time.Second,
		SAFailoverMaxAttempts:      3,
		DefaultUA:                  "test-ua",
		DriveUsercontentBase:       "https://drive.usercontent.google.com",
		DriveAPIBase:               "https://www.googleapis.com",
	}
	if mutate != nil {
		mutate(&cfg)
	}
	return cfg
}

// waitPrefetchDone 等身份的后台预读任务收敛（single-flight 表清空）
// 后 flush 写队列，保证断言看到最终统计。
func waitPrefetchDone(t *testing.T, h *HotCache, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		h.pfMu.Lock()
		n := len(h.pfInflight)
		h.pfMu.Unlock()
		if n == 0 {
			h.FlushWrites()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("prefetch did not finish within %v (inflight=%d)", timeout, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// 预读收窄判定矩阵：边界长度、无 Range、开放尾 Range、后半段、后缀、
// 多段、畸形、显式标记与开关开/关。
func TestPrefetchPolicyClassification(t *testing.T) {
	base := Config{
		PrefetchBytes:              128 << 20,
		PrefetchConcurrency:        4,
		PrefetchNarrowEnabled:      true,
		PrefetchSmallRangeEnabled:  true,
		PrefetchSmallRangeMaxBytes: 8 << 20,
		PrefetchNarrowBytes:        16 << 20,
		PrefetchNarrowConcurrency:  1,
	}
	cases := []struct {
		name        string
		rangeHeader string
		marked      bool
		mutate      func(*Config)
		wantClass   prefetchClass
		wantWindow  int64
		wantConc    int
		wantReason  string
		wantNarrow  bool
	}{
		{name: "explicit_marked", rangeHeader: "bytes=0-6291455", marked: true,
			wantClass: prefetchClassSmallRange, wantWindow: 16 << 20, wantConc: 1, wantReason: "marked", wantNarrow: true},
		{name: "marked_open_range", rangeHeader: "bytes=100-", marked: true,
			wantClass: prefetchClassSmallRange, wantWindow: 16 << 20, wantConc: 1, wantReason: "marked", wantNarrow: true},
		{name: "marked_no_range", rangeHeader: "", marked: true,
			wantClass: prefetchClassSmallRange, wantWindow: 16 << 20, wantConc: 1, wantReason: "marked", wantNarrow: true},
		{name: "marked_master_off", rangeHeader: "bytes=0-6291455", marked: true,
			mutate:    func(c *Config) { c.PrefetchNarrowEnabled = false },
			wantClass: prefetchClassRegular, wantWindow: 128 << 20, wantConc: 4},
		{name: "small_auto_off", rangeHeader: "bytes=0-6291455", marked: false,
			mutate:    func(c *Config) { c.PrefetchSmallRangeEnabled = false },
			wantClass: prefetchClassRegular, wantWindow: 128 << 20, wantConc: 4},
		{name: "small_boundary_exact", rangeHeader: "bytes=0-8388607", marked: false,
			wantClass: prefetchClassSmallRange, wantWindow: 16 << 20, wantConc: 1, wantReason: "small_range", wantNarrow: true},
		{name: "small_boundary_plus_one", rangeHeader: "bytes=0-8388608", marked: false,
			wantClass: prefetchClassRegular, wantWindow: 128 << 20, wantConc: 4},
		{name: "small_one_byte", rangeHeader: "bytes=1048576-1048576", marked: false,
			wantClass: prefetchClassSmallRange, wantWindow: 16 << 20, wantConc: 1, wantReason: "small_range", wantNarrow: true},
		{name: "small_case_space", rangeHeader: "BYTES= 0 - 1023 ", marked: false,
			wantClass: prefetchClassSmallRange, wantWindow: 16 << 20, wantConc: 1, wantReason: "small_range", wantNarrow: true},
		{name: "open_tail_range", rangeHeader: "bytes=0-", marked: false,
			wantClass: prefetchClassRegular, wantWindow: 128 << 20, wantConc: 4},
		{name: "suffix_range", rangeHeader: "bytes=-1048576", marked: false,
			wantClass: prefetchClassRegular, wantWindow: 128 << 20, wantConc: 4},
		{name: "multi_range", rangeHeader: "bytes=0-100,200-300", marked: false,
			wantClass: prefetchClassRegular, wantWindow: 128 << 20, wantConc: 4},
		{name: "malformed_range", rangeHeader: "bytes=abc-def", marked: false,
			wantClass: prefetchClassRegular, wantWindow: 128 << 20, wantConc: 4},
		{name: "reversed_range", rangeHeader: "bytes=100-50", marked: false,
			wantClass: prefetchClassRegular, wantWindow: 128 << 20, wantConc: 4},
		{name: "no_range", rangeHeader: "", marked: false,
			wantClass: prefetchClassRegular, wantWindow: 128 << 20, wantConc: 4},
		{name: "narrow_window_zero_skips", rangeHeader: "bytes=0-99", marked: true,
			mutate:    func(c *Config) { c.PrefetchNarrowBytes = 0 },
			wantClass: prefetchClassSmallRange, wantWindow: 0, wantConc: 1, wantReason: "marked", wantNarrow: true},
		{name: "narrow_concurrency_zero_defaults_one", rangeHeader: "bytes=0-99", marked: true,
			mutate:    func(c *Config) { c.PrefetchNarrowConcurrency = 0 },
			wantClass: prefetchClassSmallRange, wantWindow: 16 << 20, wantConc: 1, wantReason: "marked", wantNarrow: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			if tc.mutate != nil {
				tc.mutate(&cfg)
			}
			got := cfg.PrefetchPolicyFor(tc.rangeHeader, tc.marked)
			if got.class != tc.wantClass || got.window != tc.wantWindow ||
				got.concurrency != tc.wantConc || got.reason != tc.wantReason || got.narrow != tc.wantNarrow {
				t.Fatalf("policy = %+v, want class=%v window=%d conc=%d reason=%q narrow=%v",
					got, tc.wantClass, tc.wantWindow, tc.wantConc, tc.wantReason, tc.wantNarrow)
			}
		})
	}
	// 零值 Config：新开关全关 → 既有行为不变（常规窗口/并发）。
	zero := Config{PrefetchBytes: 128 << 20, PrefetchConcurrency: 4}
	if got := zero.PrefetchPolicyFor("bytes=0-99", true); got.narrow || got.class != prefetchClassRegular {
		t.Fatalf("zero Config should stay regular, got %+v", got)
	}
}

func TestHasRemuxMarker(t *testing.T) {
	cases := []struct {
		name   string
		target string
		header string
		want   bool
	}{
		{"query_mse_1", "/emby/Videos/x/stream.mkv?mse=1", "", true},
		{"query_mse_true", "/emby/Videos/x/stream.mkv?mse=true", "", true},
		{"query_mse_upper", "/emby/Videos/x/stream.mkv?mse=TRUE", "", true},
		{"query_mse_0", "/emby/Videos/x/stream.mkv?mse=0", "", false},
		{"query_mse_bad", "/emby/Videos/x/stream.mkv?mse=banana", "", false},
		{"header_web_player", "/emby/Videos/x/stream.mkv", "web-player", true},
		{"header_web_player_upper", "/emby/Videos/x/stream.mkv", "WEB-PLAYER", true},
		{"header_other", "/emby/Videos/x/stream.mkv", "emby", false},
		{"no_marker", "/emby/Videos/x/stream.mkv", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.target, nil)
			if tc.header != "" {
				req.Header.Set("X-Aetrix-Client", tc.header)
			}
			if got := HasRemuxMarker(req); got != tc.want {
				t.Fatalf("HasRemuxMarker = %v, want %v", got, tc.want)
			}
		})
	}
	if HasRemuxMarker(nil) {
		t.Fatal("nil request must not be marked")
	}
}

// 预读收窄端到端：small_range 任务窗口 2 段、并发 1、字节/触发/命中
// 归入 small_range 桶；常规任务维持 8 段窗口并归入 regular 桶。
func TestNarrowPrefetchWindowConcurrencyAndMetrics(t *testing.T) {
	cfg := narrowTestConfig(t, nil)
	h := NewHotCache(cfg, MapStore{hotCacheMaxBytesConfigKey: "1073741824"})
	const total = 16 * SegmentSize
	id := "mount:narrow"
	mustMeta(t, h, id, total)

	var active, maxActive, calls atomic.Int64
	fetcher := func(ctx context.Context, start, end int64) []byte {
		calls.Add(1)
		n := active.Add(1)
		defer active.Add(-1)
		for {
			m := maxActive.Load()
			if n <= m || maxActive.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
		if end < start || start < 0 || end >= total {
			return nil
		}
		return make([]byte, end-start+1)
	}
	policy := cfg.PrefetchPolicyFor("bytes=0-2097151", false)
	if !policy.narrow || policy.class != prefetchClassSmallRange {
		t.Fatalf("policy = %+v, want narrow small_range", policy)
	}
	task := &prefetchTask{identity: id, cancel: func() {}, done: make(chan struct{})}
	h.runPrefetch(context.Background(), task, "bytes=0-2097151", fetcher, policy.window, true, policy)
	h.FlushWrites()

	st := h.Stats()
	if st.PrefetchSmallRangeTriggers != 1 || st.PrefetchSmallRangeFetched != 2 || st.PrefetchSmallRangeBytes != 2*SegmentSize {
		t.Fatalf("small_range counters = triggers %d fetched %d bytes %d, want 1/2/%d",
			st.PrefetchSmallRangeTriggers, st.PrefetchSmallRangeFetched, st.PrefetchSmallRangeBytes, 2*SegmentSize)
	}
	if st.PrefetchRegularTriggers != 0 || st.PrefetchRegularFetched != 0 || st.PrefetchRegularBytes != 0 {
		t.Fatalf("regular counters must stay zero, got %+v", st)
	}
	if st.PrefetchFetched != 2 || st.PrefetchBytes != 2*SegmentSize {
		t.Fatalf("aggregate prefetch = %d/%d, want 2/%d", st.PrefetchFetched, st.PrefetchBytes, 2*SegmentSize)
	}
	if calls.Load() != 2 || maxActive.Load() != 1 {
		t.Fatalf("narrow fetch calls=%d max_concurrency=%d, want 2/1", calls.Load(), maxActive.Load())
	}
	// 真播命中转正按 small_range 类别记命中率分子（用 prefetch 类
	// 段投递模拟信号预存段被小 Range 请求命中转正）。
	hitID := "mount:narrow-hit"
	const hitTotal = 4 * SegmentSize
	mustMeta(t, h, hitID, hitTotal)
	hitGen := h.CurrentGeneration(hitID)
	for idx := int64(0); idx < 2; idx++ {
		if !h.SubmitSegmentPrefetch(hitID, idx, make([]byte, SegmentSize), hitTotal, hitGen) {
			t.Fatalf("seed prefetch segment %d rejected", idx)
		}
	}
	h.FlushWrites()
	h.NoteServedClass(hitID, 0, 1, prefetchClassSmallRange)
	st = h.Stats()
	if st.PrefetchSmallRangeHitRequests != 1 || st.PrefetchSmallRangeHitSegments != 2 {
		t.Fatalf("small_range hit = %d/%d, want 1/2", st.PrefetchSmallRangeHitRequests, st.PrefetchSmallRangeHitSegments)
	}
	if st.PrefetchRegularHitRequests != 0 || st.PrefetchRegularHitSegments != 0 {
		t.Fatalf("regular hit counters must stay zero, got %+v", st)
	}

	// 常规 open-tail 请求：8 段窗口、归 regular 桶、small_range 不涨。
	id2 := "mount:regular"
	mustMeta(t, h, id2, total)
	active.Store(0)
	maxActive.Store(0)
	calls.Store(0)
	regular := cfg.PrefetchPolicyFor("bytes=0-", false)
	if regular.narrow || regular.class != prefetchClassRegular || regular.window != 8*SegmentSize {
		t.Fatalf("regular policy = %+v", regular)
	}
	task2 := &prefetchTask{identity: id2, cancel: func() {}, done: make(chan struct{})}
	h.runPrefetch(context.Background(), task2, "bytes=0-", fetcher, regular.window, true, regular)
	h.FlushWrites()
	st = h.Stats()
	if st.PrefetchRegularTriggers != 1 || st.PrefetchRegularFetched != 8 || st.PrefetchRegularBytes != 8*SegmentSize {
		t.Fatalf("regular counters = %d/%d/%d, want 1/8/%d",
			st.PrefetchRegularTriggers, st.PrefetchRegularFetched, st.PrefetchRegularBytes, 8*SegmentSize)
	}
	if st.PrefetchSmallRangeTriggers != 1 || st.PrefetchSmallRangeFetched != 2 || st.PrefetchSmallRangeBytes != 2*SegmentSize {
		t.Fatalf("small_range counters changed after regular run: %+v", st)
	}
	if calls.Load() != 8 || maxActive.Load() > 4 {
		t.Fatalf("regular fetch calls=%d max_concurrency=%d, want 8 and <=4", calls.Load(), maxActive.Load())
	}
}

func TestNarrowPrefetchWindowZeroSkips(t *testing.T) {
	cfg := narrowTestConfig(t, func(c *Config) { c.PrefetchNarrowBytes = 0 })
	h := NewHotCache(cfg, MapStore{hotCacheMaxBytesConfigKey: "1073741824"})
	id := "mount:skip"
	mustMeta(t, h, id, 8*SegmentSize)
	policy := cfg.PrefetchPolicyFor("bytes=0-99", true)
	if policy.window != 0 || policy.class != prefetchClassSmallRange {
		t.Fatalf("policy = %+v", policy)
	}
	called := atomic.Int64{}
	fetcher := func(ctx context.Context, start, end int64) []byte {
		called.Add(1)
		return make([]byte, end-start+1)
	}
	h.schedulePrefetch(id, "bytes=0-99", fetcher, 0, true, policy)
	time.Sleep(30 * time.Millisecond)
	h.FlushWrites()
	st := h.Stats()
	if called.Load() != 0 || st.PrefetchSmallRangeTriggers != 0 || st.PrefetchSmallRangeFetched != 0 || st.PrefetchSmallRangeBytes != 0 {
		t.Fatalf("window=0 must skip prefetch: calls=%d stats=%+v", called.Load(), st)
	}
}

// ServeMount 集成：Remux 标记的小块请求走收窄窗口（2 段 1MiB）并写
// req_class=small_range 日志；未标记请求保持常规窗口（8 段 1MiB）。
func TestServeMountRemuxMarkerNarrowsPrefetchAndLogs(t *testing.T) {
	stub := newRangeStub(t)
	rl := testRelay(t, stub, func(c *Config) {
		c.PrefetchBytes = 8 * SegmentSize
		c.PrefetchFetchBytes = SegmentSize
		c.PrefetchConcurrency = 4
		c.PrefetchNarrowEnabled = true
		c.PrefetchSmallRangeEnabled = false
		c.PrefetchNarrowBytes = 2 * SegmentSize
		c.PrefetchNarrowConcurrency = 1
		c.PrefetchSmallRangeMaxBytes = SegmentSize
	})
	var buf bytes.Buffer
	rl.SetLogger(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	req := httptest.NewRequest(http.MethodGet, "/emby/Videos/g/stream.mkv?mse=1", nil)
	req.Header.Set("Range", "bytes=0-99")
	rec := httptest.NewRecorder()
	if err := rl.ServeMount(context.Background(), rec, req, MountArgs{
		UpstreamURL: stub.srv.URL + "/file", MediaType: "video/mp4", HotIdentity: "mount:remux",
		Remux: true,
	}); err != nil {
		t.Fatalf("ServeMount: %v", err)
	}
	// 等预读 goroutine 被调度并完成（serveMount 在响应返回后才调度，
	// 短等触发出现再等 inflight 清空）。
	deadline := time.Now().Add(2 * time.Second)
	for rl.HotCache().Stats().PrefetchSmallRangeTriggers == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	waitPrefetchDone(t, rl.HotCache(), 2*time.Second)
	st := rl.HotCache().Stats()
	// 收窄窗口 2 段：预读最多落 2 段（请求自身透传覆盖的段 0 若已被
	// 在途登记则剔除、只剩段 1；登记时序有竞态，故按窗口上界断言）。
	if st.PrefetchSmallRangeTriggers != 1 || st.PrefetchSmallRangeFetched < 1 || st.PrefetchSmallRangeFetched > 2 ||
		st.PrefetchSmallRangeBytes < SegmentSize || st.PrefetchSmallRangeBytes > 2*SegmentSize {
		t.Fatalf("small_range stats = triggers %d fetched %d bytes %d, want 1/1..2/%d..%d",
			st.PrefetchSmallRangeTriggers, st.PrefetchSmallRangeFetched, st.PrefetchSmallRangeBytes, SegmentSize, 2*SegmentSize)
	}
	if st.PrefetchRegularTriggers != 0 {
		t.Fatalf("regular triggers = %d, want 0", st.PrefetchRegularTriggers)
	}
	smallFetchedBefore := st.PrefetchSmallRangeFetched
	// 日志：outcome 行带 req_class=small_range、remux=true 与有界长度。
	var found bool
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("bad log line %q: %v", line, err)
		}
		if m["msg"] == "relay served" {
			found = true
			if m["req_class"] != "small_range" || m["remux"] != true || m["bounded_range_bytes"] != float64(100) {
				t.Fatalf("outcome log fields = %v", m)
			}
		}
	}
	if !found {
		t.Fatalf("missing relay served log: %s", buf.String())
	}

	// 未标记同形小块请求：small_range 开关关 → 常规 8 段（文件仅 3.5 段，
	// 全部 4 段落盘；窗口 8 段被文件尾钳制）。
	buf.Reset()
	req2 := httptest.NewRequest(http.MethodGet, "/emby/Videos/g/stream.mkv", nil)
	req2.Header.Set("Range", "bytes=0-99")
	rec2 := httptest.NewRecorder()
	if err := rl.ServeMount(context.Background(), rec2, req2, MountArgs{
		UpstreamURL: stub.srv.URL + "/file", MediaType: "video/mp4", HotIdentity: "mount:regular2",
	}); err != nil {
		t.Fatalf("ServeMount regular: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for rl.HotCache().Stats().PrefetchRegularTriggers == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	waitPrefetchDone(t, rl.HotCache(), 2*time.Second)
	st = rl.HotCache().Stats()
	// 常规 8 段窗口覆盖整个 3.5 段文件：剔段 0 时取 3 段（2.5MiB），
	// 未剔则取满 4 段（3.5MiB），两种时序都远大于收窄窗口上界 2 段。
	if st.PrefetchRegularTriggers != 1 || st.PrefetchRegularFetched < 3 || st.PrefetchRegularFetched > 4 ||
		st.PrefetchRegularBytes < int64(stubTotal-SegmentSize) || st.PrefetchRegularBytes > int64(stubTotal) {
		t.Fatalf("regular stats = triggers %d fetched %d bytes %d, want 1/3..4/%d..%d",
			st.PrefetchRegularTriggers, st.PrefetchRegularFetched, st.PrefetchRegularBytes, stubTotal-SegmentSize, stubTotal)
	}
	if st.PrefetchSmallRangeFetched != smallFetchedBefore {
		t.Fatalf("small_range fetched changed: %d -> %d", smallFetchedBefore, st.PrefetchSmallRangeFetched)
	}
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("bad log line %q: %v", line, err)
		}
		if m["msg"] == "relay served" && m["req_class"] != "regular" {
			t.Fatalf("unmarked request req_class = %v, want regular", m["req_class"])
		}
	}
}

func TestLoadConfigNarrowDefaultsAndClamps(t *testing.T) {
	def := loadCfgFromEnv(t, map[string]string{})
	if !def.PrefetchNarrowEnabled || def.PrefetchSmallRangeEnabled {
		t.Fatalf("narrow defaults on/off = %v/%v, want true/false", def.PrefetchNarrowEnabled, def.PrefetchSmallRangeEnabled)
	}
	if def.PrefetchNarrowBytes != 16<<20 || def.PrefetchNarrowConcurrency != 1 || def.PrefetchSmallRangeMaxBytes != 8<<20 {
		t.Fatalf("narrow defaults = %d/%d/%d", def.PrefetchNarrowBytes, def.PrefetchNarrowConcurrency, def.PrefetchSmallRangeMaxBytes)
	}
	hi := loadCfgFromEnv(t, map[string]string{
		"RELAY_HOT_CACHE_PREFETCH_NARROW_ENABLED":        "off",
		"RELAY_HOT_CACHE_PREFETCH_SMALL_RANGE_ENABLED":   "on",
		"RELAY_HOT_CACHE_PREFETCH_SMALL_RANGE_MAX_BYTES": "999999999",
		"RELAY_HOT_CACHE_PREFETCH_NARROW_BYTES":          "100000000",
		"RELAY_HOT_CACHE_PREFETCH_NARROW_CONCURRENCY":    "99",
	})
	if hi.PrefetchNarrowEnabled || !hi.PrefetchSmallRangeEnabled {
		t.Fatalf("narrow flags = %v/%v, want false/true", hi.PrefetchNarrowEnabled, hi.PrefetchSmallRangeEnabled)
	}
	if hi.PrefetchNarrowConcurrency != prefetchConcurrencyMax {
		t.Fatalf("narrow concurrency = %d, want %d", hi.PrefetchNarrowConcurrency, prefetchConcurrencyMax)
	}
	if hi.PrefetchSmallRangeMaxBytes != prefetchSmallRangeMaxBytesCeil {
		t.Fatalf("small range max = %d, want %d", hi.PrefetchSmallRangeMaxBytes, prefetchSmallRangeMaxBytesCeil)
	}
	if hi.PrefetchNarrowBytes != 95*SegmentSize { // 100000000 向下对齐整段
		t.Fatalf("narrow bytes = %d, want %d", hi.PrefetchNarrowBytes, 95*SegmentSize)
	}
	off := loadCfgFromEnv(t, map[string]string{
		"RELAY_HOT_CACHE_PREFETCH_NARROW_ENABLED":     "banana", // 未知值回缺省 true
		"RELAY_HOT_CACHE_PREFETCH_NARROW_BYTES":       "0",
		"RELAY_HOT_CACHE_PREFETCH_NARROW_CONCURRENCY": "0", // 钳到 1
	})
	if !off.PrefetchNarrowEnabled || off.PrefetchNarrowBytes != 0 || off.PrefetchNarrowConcurrency != 1 {
		t.Fatalf("narrow off values = %v/%d/%d", off.PrefetchNarrowEnabled, off.PrefetchNarrowBytes, off.PrefetchNarrowConcurrency)
	}
}
