package relay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 本文件是 relay-startup-converge（冷启双开流收敛）的测试：取数器
// onMeta 钩子与区间钳制、scheduleStartupCold 的回填/single-flight/
// 先死、coldStartServe 的准入与回落、ServeMount 并发冷启合并。

// rangeFileStub 是按给定字节内容提供 Range 服务的桩（可带固定延迟
// 与固定状态码），记录命中数。
type rangeFileStub struct {
	srv  *httptest.Server
	hits atomic.Int64
}

func newRangeFileStub(t *testing.T, data []byte, delay time.Duration, status int) *rangeFileStub {
	t.Helper()
	st := &rangeFileStub{}
	st.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st.hits.Add(1)
		if delay > 0 {
			time.Sleep(delay)
		}
		if status != 0 {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("ETag", `"small-v1"`)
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
	t.Cleanup(st.srv.Close)
	return st
}

func TestStreamFetcherOnMetaAndClamp(t *testing.T) {
	const total = 2*SegmentSize + SegmentSize/2 // 2.5MiB：末段半截
	data := stubBytes(total)
	stub := newRangeFileStub(t, data, 0, 0)
	cfg := startupCfg(t.TempDir())
	rl := NewRelay(cfg, startupHot(t, cfg), nil)
	ctx := context.Background()

	var gotMeta *StreamMeta
	var lens []int
	emit := func(idx int64, seg []byte) bool {
		lens = append(lens, len(seg))
		want := data[idx*SegmentSize : idx*SegmentSize+int64(len(seg))]
		if !bytes.Equal(seg, want) {
			t.Errorf("seg%d bytes mismatch", idx)
		}
		return true
	}
	// 请求窗（8MiB）远大于文件：末段必须按 Content-Range 钳制读满。
	ok := rl.fetchMountRangeStream(ctx, stub.srv.URL+"/f", http.Header{}, 0, 8*SegmentSize-1,
		func(m StreamMeta) bool { cp := m; gotMeta = &cp; return true }, emit)
	if !ok {
		t.Fatal("stream should succeed with clamped tail")
	}
	if gotMeta == nil {
		t.Fatal("onMeta not called")
	}
	if gotMeta.Total != total || gotMeta.ETag != `"small-v1"` ||
		gotMeta.LastModified != "Wed, 01 Jan 2025 00:00:00 GMT" || gotMeta.ContentType != "video/mp4" {
		t.Fatalf("meta = %+v", gotMeta)
	}
	wantLens := []int{SegmentSize, SegmentSize, SegmentSize / 2}
	if len(lens) != len(wantLens) {
		t.Fatalf("emitted lens = %v, want %v", lens, wantLens)
	}
	for i := range wantLens {
		if lens[i] != wantLens[i] {
			t.Fatalf("emitted lens = %v, want %v", lens, wantLens)
		}
	}

	// 钩子回 false → 中止本流、零 emit。
	emits := 0
	ok = rl.fetchMountRangeStream(ctx, stub.srv.URL+"/f", http.Header{}, 0, 8*SegmentSize-1,
		func(m StreamMeta) bool { return false },
		func(idx int64, seg []byte) bool { emits++; return true })
	if ok || emits != 0 {
		t.Fatalf("hook rejection: ok=%v emits=%d, want false/0", ok, emits)
	}

	// onMeta 为 nil（既有起播路径）→ 钳制照样生效、整流成功。
	lens = nil
	ok = rl.fetchMountRangeStream(ctx, stub.srv.URL+"/f", http.Header{}, 0, 8*SegmentSize-1, nil, emit)
	if !ok || len(lens) != len(wantLens) {
		t.Fatalf("nil hook: ok=%v lens=%v", ok, lens)
	}

	// 非 206 → false 且钩子不触发。
	stub500 := newRangeFileStub(t, data, 0, 500)
	called := false
	ok = rl.fetchMountRangeStream(ctx, stub500.srv.URL+"/f", http.Header{}, 0, SegmentSize-1,
		func(m StreamMeta) bool { called = true; return true },
		func(idx int64, seg []byte) bool { return true })
	if ok || called {
		t.Fatalf("500: ok=%v hookCalled=%v, want false/false", ok, called)
	}
}

func TestScheduleStartupColdFillAndSingleFlight(t *testing.T) {
	h := startupHot(t, startupCfg(t.TempDir()))
	id := "mount:coldfill"
	const total = 8 * SegmentSize
	var calls atomic.Int64
	release := make(chan struct{})
	stream := func(ctx context.Context, start, end int64, onMeta func(m StreamMeta) bool, emit func(idx int64, seg []byte) bool) bool {
		calls.Add(1)
		if !onMeta(StreamMeta{Total: total, ETag: `"cold-v1"`, ContentType: "video/mp4"}) {
			return false
		}
		<-release
		data := make([]byte, SegmentSize)
		for idx := int64(0); idx <= 3; idx++ {
			if !emit(idx, data) {
				return false
			}
		}
		return true
	}
	cs1 := h.scheduleStartupCold(id, stream, prefetchClassRegular)
	cs2 := h.scheduleStartupCold(id, stream, prefetchClassRegular)
	if cs1 == nil || cs1 != cs2 {
		t.Fatal("concurrent cold triggers must share one handle (single-flight)")
	}
	meta := cs1.waitMeta(context.Background(), 2*time.Second)
	if meta == nil || meta.TotalSize != total || meta.ETag == nil || *meta.ETag != `"cold-v1"` {
		t.Fatalf("meta = %+v", meta)
	}
	close(release)
	deadline := time.Now().Add(3 * time.Second)
	for idx := int64(0); idx <= 3; idx++ {
		for !h.SegmentPresent(id, meta, idx) {
			if time.Now().After(deadline) {
				t.Fatalf("seg%d not landed", idx)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("stream calls=%d, want 1", got)
	}
	// meta 已存在 → 预置句柄，不再开流。
	cs3 := h.scheduleStartupCold(id, stream, prefetchClassRegular)
	if cs3 == nil || cs3.waitMeta(context.Background(), 0) == nil {
		t.Fatal("existing meta should resolve immediately")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("stream calls=%d after meta exists, want 1", got)
	}
}

func TestScheduleStartupColdDiesBeforeMeta(t *testing.T) {
	h := startupHot(t, startupCfg(t.TempDir()))
	id := "mount:colddie"
	stream := func(ctx context.Context, start, end int64, onMeta func(m StreamMeta) bool, emit func(idx int64, seg []byte) bool) bool {
		return false // 源站先死：从未回传 meta
	}
	cs := h.scheduleStartupCold(id, stream, prefetchClassRegular)
	if cs == nil {
		t.Fatal("handle nil")
	}
	t0 := time.Now()
	if m := cs.waitMeta(context.Background(), 5*time.Second); m != nil {
		t.Fatalf("waitMeta = %+v, want nil", m)
	}
	if time.Since(t0) > 2*time.Second {
		t.Fatal("waitMeta must return promptly when the stream dies")
	}
	if h.GetMeta(id) != nil {
		t.Fatal("meta must not be registered")
	}
}

func TestScheduleStartupColdRejectsHTML(t *testing.T) {
	h := startupHot(t, startupCfg(t.TempDir()))
	id := "mount:coldhtml"
	const total = 4 * SegmentSize
	var accepted atomic.Bool
	stream := func(ctx context.Context, start, end int64, onMeta func(m StreamMeta) bool, emit func(idx int64, seg []byte) bool) bool {
		accepted.Store(onMeta(StreamMeta{Total: total, ContentType: "text/html; charset=utf-8"}))
		return false
	}
	cs := h.scheduleStartupCold(id, stream, prefetchClassRegular)
	if cs == nil {
		t.Fatal("handle nil")
	}
	if m := cs.waitMeta(context.Background(), 2*time.Second); m != nil {
		t.Fatalf("waitMeta = %+v, want nil for HTML", m)
	}
	if accepted.Load() {
		t.Fatal("onMeta must be rejected for text/html (planTee 同规)")
	}
	if h.GetMeta(id) != nil {
		t.Fatal("meta must not be registered for HTML")
	}
}

func TestColdStartServeAdmission(t *testing.T) {
	cfg := startupCfg(t.TempDir()) // StartupBytes=4MiB、StartupWait=3s
	hot := startupHot(t, cfg)
	rl := NewRelay(cfg, hot, nil)
	var calls atomic.Int64
	stream := func(ctx context.Context, start, end int64, onMeta func(m StreamMeta) bool, emit func(idx int64, seg []byte) bool) bool {
		calls.Add(1)
		return false
	}
	args := MountArgs{MediaType: "video/mp4"}
	ctx := context.Background()
	cases := []struct {
		name  string
		ident string
		rg    string
	}{
		{"suffix range", "mount:adm-suffix", "bytes=-1024"},
		{"whole file", "mount:adm-whole", ""},
		{"start beyond window", "mount:adm-far", "bytes=4194304-4195327"},
		{"malformed", "mount:adm-bad", "bytes=abc-def"},
		{"multi range", "mount:adm-multi", "bytes=0-1,4-5"},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		if rl.coldStartServe(ctx, rec, args, c.ident, c.rg, stream) {
			t.Fatalf("%s: coldStartServe must refuse", c.name)
		}
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("stream calls=%d, want 0 for refused admissions", got)
	}
	// meta 已存在 → 不入（走既有命中路径）。
	if hot.NoteValidators("mount:adm-warm", 8*SegmentSize, "", "", "") == nil {
		t.Fatal("meta nil")
	}
	rec := httptest.NewRecorder()
	if rl.coldStartServe(ctx, rec, args, "mount:adm-warm", "bytes=0-0", stream) {
		t.Fatal("warm identity must not enter cold start")
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("stream calls=%d, want 0 for warm identity", got)
	}
	// StartupWait=0 → 整体关闭。
	cfg2 := startupCfg(t.TempDir())
	cfg2.StartupWait = 0
	rl2 := NewRelay(cfg2, startupHot(t, cfg2), nil)
	rec = httptest.NewRecorder()
	if rl2.coldStartServe(ctx, rec, args, "mount:adm-off", "bytes=0-0", stream) {
		t.Fatal("StartupWait=0 must disable cold start")
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("stream calls=%d, want 0 when disabled", got)
	}
}

// TestColdStartServeUpstream500FallsBack：源站首拉 500，冷流先死，
// 请求回落透传并拿到与既往一致的错误形状（500 → RelayError 502）。
func TestColdStartServeUpstream500FallsBack(t *testing.T) {
	stub := newRangeFileStub(t, stubBytes(4*SegmentSize), 0, 500)
	cfg := startupCfg(t.TempDir())
	rl := NewRelay(cfg, startupHot(t, cfg), nil)
	id := "mount:cold500"

	_, err := doMount(t, rl, stub.srv.URL+"/f", id, "bytes=0-0")
	var relayErr *RelayError
	if !errors.As(err, &relayErr) || relayErr.Status != 502 {
		t.Fatalf("err = %v, want RelayError 502", err)
	}
	if got := stub.hits.Load(); got != 2 {
		t.Fatalf("upstream hits=%d, want 2 (cold attempt + passthrough)", got)
	}
	if rl.HotCache().GetMeta(id) != nil {
		t.Fatal("meta must not be registered after 500")
	}
}

// TestColdStartServeMetaTimeoutFallsBack：上游开流慢于 StartupWait
// 预算 → 等 meta 超时回落透传，透传自身开流成功出流（fail-open，
// 总耗时约等于透传一次开流，不叠加成两次串行全价）。
func TestColdStartServeMetaTimeoutFallsBack(t *testing.T) {
	const total = 4 * SegmentSize
	stub := newRangeFileStub(t, stubBytes(total), 900*time.Millisecond, 0)
	cfg := startupCfg(t.TempDir())
	cfg.StartupWait = 250 * time.Millisecond
	rl := NewRelay(cfg, startupHot(t, cfg), nil)

	t0 := time.Now()
	rec, err := doMount(t, rl, stub.srv.URL+"/f", "mount:coldslow", "bytes=0-0")
	elapsed := time.Since(t0)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != 206 || rec.Body.Len() != 1 {
		t.Fatalf("code=%d body=%d, want 206/1", rec.Code, rec.Body.Len())
	}
	if elapsed > 2*time.Second {
		t.Fatalf("elapsed=%v: timeout fallback must not serialize two full opens", elapsed)
	}
	if got := stub.hits.Load(); got != 2 {
		t.Fatalf("upstream hits=%d, want 2 (cold attempt + passthrough)", got)
	}
}

// TestColdStartServeConcurrentSingleFlight：冷 identity 上四个并发
// 首请求（探测＋头部段）共用一条冷启流，全部命中出流，上游只开
// 流一次。
func TestColdStartServeConcurrentSingleFlight(t *testing.T) {
	const total = 6 * SegmentSize
	stub := newSlowRangeStub(t, total, 120*time.Millisecond)
	cfg := startupCfg(t.TempDir())
	rl := NewRelay(cfg, startupHot(t, cfg), nil)
	url := stub.srv.URL + "/file"
	id := "mount:cold-conc"
	full := stubBytes(total)

	ranges := []string{"bytes=0-0", "bytes=0-1048575", "bytes=1048576-2097151", "bytes=0-1048575"}
	var wg sync.WaitGroup
	errs := make([]error, len(ranges))
	codes := make([]int, len(ranges))
	bodies := make([][]byte, len(ranges))
	for i, rg := range ranges {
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
	for i, rg := range ranges {
		if errs[i] != nil {
			t.Fatalf("req %s: %v", rg, errs[i])
		}
		if codes[i] != 206 {
			t.Fatalf("req %s: code=%d, want 206", rg, codes[i])
		}
		s, e, _ := ParseRange(rg, total)
		if !bytes.Equal(bodies[i], full[s:e+1]) {
			t.Fatalf("req %s: body mismatch", rg)
		}
	}
	if got := stub.hits.Load(); got != 1 {
		t.Fatalf("upstream hits=%d, want 1 (single cold stream)", got)
	}
}

// TestColdStartSmallFileTailSegment：文件小于起播窗时冷启整流钳制
// 落盘，末段（半截段）随后可直接命中，开流仍只一次。
func TestColdStartSmallFileTailSegment(t *testing.T) {
	const total = 2*SegmentSize + SegmentSize/2
	stub := newRangeFileStub(t, stubBytes(total), 0, 0)
	cfg := startupCfg(t.TempDir()) // StartupBytes=4MiB > total
	hot := startupHot(t, cfg)
	rl := NewRelay(cfg, hot, nil)
	url := stub.srv.URL + "/f"
	id := "mount:coldsmall"

	rec, err := doMount(t, rl, url, id, "bytes=0-0")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != 206 {
		t.Fatalf("probe code=%d, want 206", rec.Code)
	}
	meta := hot.GetMeta(id)
	if meta == nil || meta.TotalSize != total {
		t.Fatalf("meta = %+v", meta)
	}
	deadline := time.Now().Add(3 * time.Second)
	for !hot.SegmentPresent(id, meta, 2) {
		if time.Now().After(deadline) {
			t.Fatal("tail segment not landed (clamp broken?)")
		}
		time.Sleep(20 * time.Millisecond)
	}
	rec, err = doMount(t, rl, url, id, "bytes=2097152-2621439")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != 206 {
		t.Fatalf("tail code=%d, want 206", rec.Code)
	}
	if want := stubBytes(total)[2*SegmentSize:]; !bytes.Equal(rec.Body.Bytes(), want) {
		t.Fatal("tail body mismatch")
	}
	if got := stub.hits.Load(); got != 1 {
		t.Fatalf("upstream hits=%d, want 1", got)
	}
}
