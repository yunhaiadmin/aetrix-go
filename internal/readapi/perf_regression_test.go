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
	compute := func() ([]int64, error) {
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
	fail := func() ([]int64, error) { return nil, errors.New("boom") }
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
	compute := func() ([]int64, error) {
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
