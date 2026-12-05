package relay

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

// 本文件是信号预存（预见层第三层）的类别记账测试：prefetch 类与
// played 类的淘汰优先级、预存子额度、命中转正、窗口预取上限。
// 全部用 testHotCache 的临时目录盘面，不碰网络。

func segData(fill byte, n int64) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = fill
	}
	return b
}

func mustMeta(t *testing.T, h *HotCache, identity string, total int64) *Meta {
	t.Helper()
	m := h.NoteValidators(identity, total, "", "", "")
	if m == nil {
		t.Fatalf("NoteValidators(%s) = nil", identity)
	}
	return m
}

func TestPrefetchClassEvictedBeforePlayed(t *testing.T) {
	// 池上限 6MiB。A 的 played 段 mtime 最旧，B 的 prefetch 段较新；
	// 纯 mtime LRU 会先淘汰 A——类别口径必须先淘汰 B 的 prefetch 段。
	cfg := Config{
		HotCacheEnabled:      true,
		HotCacheDir:          t.TempDir(),
		HotCacheMinFreeBytes: 0,
		PrefetchConcurrency:  2,
	}
	h := NewHotCache(cfg, MapStore{hotCacheMaxBytesConfigKey: "6291456"})
	const total = 8 * SegmentSize
	metaA := mustMeta(t, h, "mount:A", total)
	metaB := mustMeta(t, h, "mount:B", total)
	gen := h.CurrentGeneration("mount:A")
	if !h.SubmitSegment("mount:A", 0, segData('a', SegmentSize), total, gen) ||
		!h.SubmitSegment("mount:A", 1, segData('a', SegmentSize), total, gen) {
		t.Fatal("played writes rejected")
	}
	genB := h.CurrentGeneration("mount:B")
	for idx := int64(0); idx < 4; idx++ {
		if !h.SubmitSegmentPrefetch("mount:B", idx, segData('b', SegmentSize), total, genB) {
			t.Fatalf("prefetch write %d rejected", idx)
		}
	}
	h.FlushWrites()
	// 把 A 的段 mtime 拨到一小时前（模拟早就播过的段）。
	old := time.Now().Add(-time.Hour)
	for idx := int64(0); idx < 2; idx++ {
		p := h.segmentPath("mount:A", idx)
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	// 再写一段 played（A 的段 2）：总量 7MiB > 6MiB 上限，触发淘汰
	// 到 95%（至少淘 2 段）。
	if !h.SubmitSegment("mount:A", 2, segData('a', SegmentSize), total, gen) {
		t.Fatal("played write 2 rejected")
	}
	h.FlushWrites()
	for idx := int64(0); idx < 3; idx++ {
		if !h.SegmentPresent("mount:A", metaA, idx) {
			t.Errorf("played segment A/%d evicted; want kept", idx)
		}
	}
	keptB := 0
	for idx := int64(0); idx < 4; idx++ {
		if h.SegmentPresent("mount:B", metaB, idx) {
			keptB++
		}
	}
	if keptB > 2 {
		t.Errorf("prefetch segments kept = %d, want <= 2 (prefetch evicted first)", keptB)
	}
	if got := h.PrefetchBytesTotal(); got != int64(keptB)*SegmentSize {
		t.Errorf("PrefetchBytesTotal = %d, want %d", got, int64(keptB)*SegmentSize)
	}
}

func TestPrefetchSubCapStopsWrites(t *testing.T) {
	cfg := Config{
		HotCacheEnabled:      true,
		HotCacheDir:          t.TempDir(),
		HotCacheMinFreeBytes: 0,
		PrefetchConcurrency:  2,
	}
	store := MapStore{
		hotCacheMaxBytesConfigKey:            "1073741824",
		"relay_hot_cache_prefetch_max_bytes": "2097152", // 2MiB 子额度
	}
	h := NewHotCache(cfg, store)
	const total = 8 * SegmentSize
	mustMeta(t, h, "mount:C", total)
	gen := h.CurrentGeneration("mount:C")
	if !h.SubmitSegmentPrefetch("mount:C", 0, segData('c', SegmentSize), total, gen) ||
		!h.SubmitSegmentPrefetch("mount:C", 1, segData('c', SegmentSize), total, gen) {
		t.Fatal("prefetch writes within sub-cap rejected")
	}
	h.FlushWrites()
	if h.SubmitSegmentPrefetch("mount:C", 2, segData('c', SegmentSize), total, gen) {
		t.Error("prefetch write beyond sub-cap accepted; want dropped")
	}
	if got := h.PrefetchBytesTotal(); got != 2*SegmentSize {
		t.Errorf("PrefetchBytesTotal = %d, want %d", got, 2*SegmentSize)
	}
	// played 写入不受子额度影响。
	if !h.SubmitSegment("mount:C", 3, segData('c', SegmentSize), total, gen) {
		t.Error("played write rejected by prefetch sub-cap; want accepted")
	}
	h.FlushWrites()
}

func TestPrefetchPromotionOnServe(t *testing.T) {
	h := testHotCache(t, nil)
	const total = 4 * SegmentSize
	meta := mustMeta(t, h, "mount:D", total)
	gen := h.CurrentGeneration("mount:D")
	for idx := int64(0); idx < 2; idx++ {
		if !h.SubmitSegmentPrefetch("mount:D", idx, segData('d', SegmentSize), total, gen) {
			t.Fatalf("prefetch write %d rejected", idx)
		}
	}
	h.FlushWrites()
	if got := h.PrefetchBytesTotal(); got != 2*SegmentSize {
		t.Fatalf("PrefetchBytesTotal before serve = %d, want %d", got, 2*SegmentSize)
	}
	rl := NewRelay(h.cfg, h, nil)
	req := httptest.NewRequest(http.MethodGet, "/relay/mount", nil)
	req.Header.Set("Range", "bytes=0-2097151")
	rec := httptest.NewRecorder()
	if !rl.tryHotCache(rec, "mount:D", req.Header.Get("Range"), "video/mp4") {
		t.Fatal("tryHotCache did not serve prefetched segments")
	}
	st := h.Stats()
	if st.PrefetchHitSegments != 2 {
		t.Errorf("PrefetchHitSegments = %d, want 2", st.PrefetchHitSegments)
	}
	if st.PrefetchHitRequests != 1 {
		t.Errorf("PrefetchHitRequests = %d, want 1", st.PrefetchHitRequests)
	}
	if got := h.PrefetchBytesTotal(); got != 0 {
		t.Errorf("PrefetchBytesTotal after promotion = %d, want 0", got)
	}
	_ = meta
}

func TestPrefetchWindowHeadLimitAndSkipPresent(t *testing.T) {
	h := testHotCache(t, nil)
	const total = 32 * SegmentSize
	var maxEnd int64 = -1
	stream := func(ctx context.Context, start, end int64, onMeta func(m StreamMeta) bool, emit func(idx int64, seg []byte) bool) bool {
		if end > maxEnd {
			maxEnd = end
		}
		if onMeta != nil && !onMeta(StreamMeta{Total: total, ContentType: "video/mp4"}) {
			return false
		}
		for off := start; off <= end; {
			n := int64(SegmentSize)
			if rem := end - off + 1; rem < n {
				n = rem
			}
			if !emit(off/SegmentSize, segData('w', n)) {
				return false
			}
			off += n
		}
		return true
	}
	res := h.PrefetchWindow("mount:W", 0, 15, stream)
	if res.Reason != "ok" || res.FetchedSegs != 16 {
		t.Fatalf("PrefetchWindow head = %+v, want 16 segs ok", res)
	}
	if maxEnd >= 16*SegmentSize {
		t.Errorf("fetcher asked beyond head window: maxEnd = %d", maxEnd)
	}
	meta := h.GetMeta("mount:W")
	if meta == nil {
		t.Fatal("meta not registered by prefetch window")
	}
	for idx := int64(0); idx < 16; idx++ {
		if !h.SegmentPresent("mount:W", meta, idx) {
			t.Errorf("head segment %d missing", idx)
		}
	}
	if h.SegmentPresent("mount:W", meta, 16) {
		t.Error("segment 16 present; head window over-fetched")
	}
	res = h.PrefetchWindow("mount:W", 0, 15, stream)
	if res.FetchedSegs != 0 || res.Reason != "already_cached" {
		t.Errorf("second PrefetchWindow = %+v, want 0/already_cached", res)
	}
	// 窗口越过文件尾钳到末段。
	res = h.PrefetchWindow("mount:W", 30, 40, stream)
	if res.FetchedSegs != 2 {
		t.Errorf("tail window fetched = %d, want 2 (segs 30,31)", res.FetchedSegs)
	}
}

func TestPrefetchWindowRespectsSubCap(t *testing.T) {
	cfg := Config{
		HotCacheEnabled:      true,
		HotCacheDir:          t.TempDir(),
		HotCacheMinFreeBytes: 0,
		PrefetchConcurrency:  2,
	}
	store := MapStore{
		hotCacheMaxBytesConfigKey:            "1073741824",
		"relay_hot_cache_prefetch_max_bytes": "1048576", // 1MiB
	}
	h := NewHotCache(cfg, store)
	const total = 32 * SegmentSize
	stream := func(ctx context.Context, start, end int64, onMeta func(m StreamMeta) bool, emit func(idx int64, seg []byte) bool) bool {
		if onMeta != nil && !onMeta(StreamMeta{Total: total, ContentType: "video/mp4"}) {
			return false
		}
		for off := start; off <= end; {
			n := int64(SegmentSize)
			if rem := end - off + 1; rem < n {
				n = rem
			}
			if !emit(off/SegmentSize, segData('w', n)) {
				return false
			}
			off += n
		}
		return true
	}
	res := h.PrefetchWindow("mount:X", 0, 15, stream)
	if res.FetchedSegs != 1 || res.Reason != "cap_reached" {
		t.Errorf("PrefetchWindow with 1MiB sub-cap = %+v, want 1 seg / cap_reached", res)
	}
}
