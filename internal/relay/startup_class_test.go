package relay

import (
	"context"
	"testing"
	"time"
)

// 起播大窗类别记账：runStartup 逐段落盘按触发请求的预读类别归桶，
// remux 标记 / 有界小块 Range 的请求（policy.class=small_range）起播
// 取数记入 prefetch_small_range_*，不再一律错记成 prefetch_regular_*；
// 零值/常规类别仍记 regular，聚合口径守恒。

func startupClassStream(total int64, segs int64) SegmentStreamFetcher {
	return func(ctx context.Context, start, end int64, onMeta func(m StreamMeta) bool, emit func(idx int64, seg []byte) bool) bool {
		if onMeta != nil && !onMeta(StreamMeta{Total: total, ETag: `"v1"`, ContentType: "video/mp4"}) {
			return false
		}
		data := make([]byte, SegmentSize)
		for idx := int64(0); idx < segs; idx++ {
			if !emit(idx, data) {
				return false
			}
		}
		return true
	}
}

// waitStartupStats 等到 h.Stats() 满足 cond（后台起播 goroutine 落盘与
// 记账完成后返回）再 flush 写队列。
func waitStartupStats(t *testing.T, h *HotCache, cond func(Stats) bool) Stats {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		st := h.Stats()
		if cond(st) {
			h.FlushWrites()
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("startup stats condition not met within timeout: %+v", st)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStartupWindowClassAccounting(t *testing.T) {
	cfg := startupCfg(t.TempDir())
	h := startupHot(t, cfg)
	const total = 16 * SegmentSize
	const winSegs = 4

	// 1) 已有 meta 的起播大窗（scheduleStartup）：small_range 类别。
	id1 := "mount:startup-small-warm"
	meta1 := h.NoteValidators(id1, total, "", "", "")
	if meta1 == nil {
		t.Fatal("meta1 nil")
	}
	h.scheduleStartup(id1, meta1, startupClassStream(total, winSegs), prefetchClassSmallRange)
	st := waitStartupStats(t, h, func(s Stats) bool {
		return s.PrefetchSmallRangeFetched == winSegs && s.PrefetchSmallRangeBytes == winSegs*SegmentSize
	})
	if st.PrefetchRegularFetched != 0 || st.PrefetchRegularBytes != 0 {
		t.Fatalf("warm regular counters must stay zero, got %d/%d",
			st.PrefetchRegularFetched, st.PrefetchRegularBytes)
	}
	if st.PrefetchFetched != winSegs || st.PrefetchBytes != winSegs*SegmentSize {
		t.Fatalf("aggregate PrefetchFetched/Bytes = %d/%d, want %d/%d",
			st.PrefetchFetched, st.PrefetchBytes, winSegs, winSegs*SegmentSize)
	}

	// 2) 冷启起播大窗（scheduleStartupCold）：small_range 类别。
	id2 := "mount:startup-small-cold"
	cs := h.scheduleStartupCold(id2, startupClassStream(total, winSegs), prefetchClassSmallRange)
	if cs == nil {
		t.Fatal("cold start handle nil")
	}
	if m := cs.waitMeta(context.Background(), 2*time.Second); m == nil {
		t.Fatal("cold start meta not filled")
	}
	st = waitStartupStats(t, h, func(s Stats) bool {
		return s.PrefetchSmallRangeFetched == 2*winSegs && s.PrefetchSmallRangeBytes == 2*winSegs*SegmentSize
	})
	if st.PrefetchRegularFetched != 0 {
		t.Fatalf("cold run must not touch regular bucket, got %d", st.PrefetchRegularFetched)
	}

	// 3) 常规类别：记入 regular，small_range 不涨。
	id3 := "mount:startup-regular"
	meta3 := h.NoteValidators(id3, total, "", "", "")
	if meta3 == nil {
		t.Fatal("meta3 nil")
	}
	h.scheduleStartup(id3, meta3, startupClassStream(total, winSegs), prefetchClassRegular)
	st = waitStartupStats(t, h, func(s Stats) bool {
		return s.PrefetchRegularFetched == winSegs && s.PrefetchRegularBytes == winSegs*SegmentSize
	})
	if st.PrefetchSmallRangeFetched != 2*winSegs {
		t.Fatalf("small_range counters changed after regular run: %d", st.PrefetchSmallRangeFetched)
	}

	// 4) Relay 入口 maybeStartupFetch 把触发请求的类别透传给起播窗。
	id4 := "mount:startup-via-relay"
	if h.NoteValidators(id4, total, "", "", "") == nil {
		t.Fatal("meta4 nil")
	}
	rl := NewRelay(cfg, h, nil)
	rl.maybeStartupFetch(id4, startupClassStream(total, winSegs), prefetchClassSmallRange)
	st = waitStartupStats(t, h, func(s Stats) bool {
		return s.PrefetchSmallRangeFetched == 3*winSegs && s.PrefetchSmallRangeBytes == 3*winSegs*SegmentSize
	})
	if st.PrefetchRegularFetched != winSegs || st.PrefetchRegularBytes != winSegs*SegmentSize {
		t.Fatalf("regular counters = %d/%d, want unchanged %d/%d",
			st.PrefetchRegularFetched, st.PrefetchRegularBytes, winSegs, winSegs*SegmentSize)
	}
	if st.PrefetchFetched != 4*winSegs || st.PrefetchBytes != 4*winSegs*SegmentSize {
		t.Fatalf("aggregate = %d/%d, want %d/%d",
			st.PrefetchFetched, st.PrefetchBytes, 4*winSegs, 4*winSegs*SegmentSize)
	}
}
