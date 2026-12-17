package readapi

// 性能优化回归钉（2026-12-16）：
//   - Episodes full DTO 整页批量预取（逐集 N+1 根因）；
//   - DateLastContentAdded 排序禁止相关子查询（逐行执行 1.3s+）；
//   - 普通分支去重结果缓存命中/合并/过期/淘汰口径；
//   - 片段选优批量版与逐条版同口径。

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDateLastContentAddedNoSubquery(t *testing.T) {
	raw, err := os.ReadFile("items.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if strings.Contains(s, "SELECT MAX(c.date_added)") {
		t.Fatal("items.go 带回 DateLastContentAdded 相关子查询（逐行执行）")
	}
	if !strings.Contains(s, "COALESCE(i.last_content_added_at, i.date_added)") {
		t.Fatal("DateLastContentAdded 应为 COALESCE(last, date_added)")
	}
}

func TestEpisodesPrefetchFullWired(t *testing.T) {
	raw, err := os.ReadFile("episodes.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "dc.prefetchFull(page)") {
		t.Fatal("Episodes wantSources 未整页批量预取 full DTO 输入")
	}
	raw, err = os.ReadFile("items.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "dc.prefetchFull(pageItems)") {
		t.Fatal("fillListMediaSources 未整页批量预取 full DTO 输入")
	}
}

func TestPickWinningSegments(t *testing.T) {
	manual := "manual"
	fixed := "fixed"
	segs := []*Segment{
		{ID: 1, ItemID: 9, SegmentType: "intro", Source: &fixed},
		{ID: 2, ItemID: 9, SegmentType: "intro", Source: &manual},
		{ID: 3, ItemID: 9, SegmentType: "outro", Source: &manual, IsSuppressed: true},
		{ID: 4, ItemID: 9, SegmentType: "outro", Source: &fixed},
	}
	out := pickWinningSegments(segs)
	if len(out) != 2 || out[0].ID != 2 || out[1].ID != 4 {
		t.Fatalf("pickWinningSegments = %+v, want [2 4]", out)
	}
}

func TestDedupCacheHitMissExpire(t *testing.T) {
	s := &Server{dedupCache: newDedupCache()}
	ctx := context.Background()
	var computes atomic.Int64
	compute := func(ctx context.Context) ([]int64, error) {
		computes.Add(1)
		return []int64{1, 2, 3}, nil
	}
	ids, hit, err := s.cachedPrimaryIDs(ctx, "k1", compute)
	if err != nil || hit || len(ids) != 3 {
		t.Fatalf("首次应 miss：ids=%v hit=%v err=%v", ids, hit, err)
	}
	ids, hit, err = s.cachedPrimaryIDs(ctx, "k1", compute)
	if err != nil || !hit || len(ids) != 3 || computes.Load() != 1 {
		t.Fatalf("二次应 hit 且不重算：ids=%v hit=%v computes=%d err=%v", ids, hit, computes.Load(), err)
	}
	// 过期后重算。
	s.dedupCache.mu.Lock()
	s.dedupCache.entries["k1"].expires = time.Now().Add(-time.Second)
	s.dedupCache.entries["k1"].staleUntil = time.Now().Add(-time.Second)
	s.dedupCache.mu.Unlock()
	_, hit, err = s.cachedPrimaryIDs(ctx, "k1", compute)
	if err != nil || hit || computes.Load() != 2 {
		t.Fatalf("过期应重算：hit=%v computes=%d err=%v", hit, computes.Load(), err)
	}
	// 版本快照变化失效。
	s.dedupCache.mu.Lock()
	s.dedupCache.entries["k1"].versions = "stale"
	s.dedupCache.mu.Unlock()
	_, hit, err = s.cachedPrimaryIDs(ctx, "k1", compute)
	if err != nil || hit || computes.Load() != 3 {
		t.Fatalf("版本变化应失效：hit=%v computes=%d err=%v", hit, computes.Load(), err)
	}
	// compute 失败不入缓存。
	fail := func(ctx context.Context) ([]int64, error) { return nil, errors.New("boom") }
	if _, _, err := s.cachedPrimaryIDs(ctx, "k2", fail); err == nil {
		t.Fatal("compute 失败应透出错误")
	}
	if _, hit, err := s.cachedPrimaryIDs(ctx, "k2", compute); err != nil || hit {
		t.Fatalf("失败后不应命中：hit=%v err=%v", hit, err)
	}
}

func TestDedupCacheCoalesce(t *testing.T) {
	s := &Server{dedupCache: newDedupCache()}
	ctx := context.Background()
	var computes atomic.Int64
	compute := func(ctx context.Context) ([]int64, error) {
		computes.Add(1)
		time.Sleep(50 * time.Millisecond)
		return []int64{7}, nil
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ids, _, err := s.cachedPrimaryIDs(ctx, "same", compute)
			if err != nil || len(ids) != 1 || ids[0] != 7 {
				t.Errorf("并发结果错：ids=%v err=%v", ids, err)
			}
		}()
	}
	wg.Wait()
	if computes.Load() != 1 {
		t.Fatalf("同键并发应只重算一次，实际 %d", computes.Load())
	}
}

func TestDedupCacheKeyShape(t *testing.T) {
	s := &Server{}
	a := s.dedupCacheKey(" FROM x WHERE y=$1", []string{"i.id ASC"}, []any{int64(10)})
	b := s.dedupCacheKey(" FROM x WHERE y=$1", []string{"i.id ASC"}, []any{int64(11)})
	c := s.dedupCacheKey(" FROM x WHERE y=$1", []string{"i.id ASC"}, []any{int64(10)})
	if a == b {
		t.Fatal("参数不同键不应相同（用户间串缓存）")
	}
	if a != c {
		t.Fatal("同形态同参数键应稳定")
	}
}

// SWR：新鲜期过、陈旧窗口内先回旧值（hit）并后台刷新，
// 刷新后拿新值；版本变化不走陈旧供数（上方用例已钉）。
func TestDedupCacheStaleWhileRevalidate(t *testing.T) {
	s := &Server{dedupCache: newDedupCache()}
	ctx := context.Background()
	var computes atomic.Int64
	compute := func(ctx context.Context) ([]int64, error) {
		n := computes.Add(1)
		return []int64{n}, nil
	}
	ids, hit, err := s.cachedPrimaryIDs(ctx, "swr", compute)
	if err != nil || hit || len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("首次应 miss 回 1：ids=%v hit=%v err=%v", ids, hit, err)
	}
	// 推入陈旧窗口（新鲜期已过、陈旧截止未到）。
	s.dedupCache.mu.Lock()
	e := s.dedupCache.entries["swr"]
	e.expires = time.Now().Add(-time.Second)
	e.staleUntil = time.Now().Add(time.Minute)
	s.dedupCache.mu.Unlock()
	ids, hit, err = s.cachedPrimaryIDs(ctx, "swr", compute)
	if err != nil || !hit || ids[0] != 1 {
		t.Fatalf("陈旧窗口应 hit 回旧值 1：ids=%v hit=%v err=%v", ids, hit, err)
	}
	// 后台刷新完成后应拿新值 2 且仍 hit。
	deadline := time.Now().Add(2 * time.Second)
	for {
		ids, hit, err = s.cachedPrimaryIDs(ctx, "swr", compute)
		if err == nil && hit && ids[0] == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("后台刷新未生效：ids=%v hit=%v computes=%d", ids, hit, computes.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if computes.Load() != 2 {
		t.Fatalf("应只重算一次后台刷新，实际 computes=%d", computes.Load())
	}
}

// PlaybackInfo 桥面禁止列表预取：MediaSourceBase/SignedStreamURL/
// VersionGroupItemsOf 各做一遍五分支预取是 p50 28ms 主因，
// 单条组装只许单查（streams/segments/relation 懒加载）。
func TestBridgeS5NoListPrefetch(t *testing.T) {
	raw, err := os.ReadFile("bridge_s5.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "dc.prefetch(") {
		t.Fatal("bridge_s5.go 带回列表预取（PlaybackInfo 往返浪费）")
	}
}
