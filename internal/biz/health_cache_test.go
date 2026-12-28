package biz

// /api/health 聚合缓存并发回归（2026-12-28 审查）：
// TTL 过期瞬间多个探针并发到达时，旧实现每个调用方都同步全量
// collectHealth（生产刷新 0.5–1.7s），过期窗口内 DB 扫描被成倍放大；
// 且每个探针都要等满一次刷新。口径改为：
//   - 有旧快照：过期也先回旧快照，后台单飞刷新（stale-while-revalidate）；
//   - 无快照（冷启动）：并发调用单飞合并，只 collect 一次。

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func resetHealthAggCache(t *testing.T) {
	t.Helper()
	healthAggCache.mu.Lock()
	healthAggCache.at = time.Time{}
	healthAggCache.result = nil
	healthAggCache.mu.Unlock()
	t.Cleanup(func() {
		healthAggCache.mu.Lock()
		healthAggCache.at = time.Time{}
		healthAggCache.result = nil
		healthAggCache.mu.Unlock()
	})
}

func TestHealthAggCacheStaleWhileRevalidateSingleFlight(t *testing.T) {
	t.Setenv("HEALTH_REPORT_TTL_SECONDS", "60")
	resetHealthAggCache(t)
	old := &healthAgg{Level: "ok", Status: "healthy", Issues: []*PyObj{}, Metrics: newPyObj()}
	healthAggCache.mu.Lock()
	healthAggCache.at = time.Now().Add(-2 * time.Minute) // 已过期
	healthAggCache.result = old
	healthAggCache.mu.Unlock()

	var calls atomic.Int64
	release := make(chan struct{})
	orig := healthCollect
	healthCollect = func(s *Server, ctx context.Context) *healthAgg {
		calls.Add(1)
		<-release
		return &healthAgg{Level: "ok", Status: "degraded", Issues: []*PyObj{}, Metrics: newPyObj()}
	}
	t.Cleanup(func() { healthCollect = orig })

	s := &Server{}
	// 过期但有旧快照：并发调用应立即回旧快照，不等后台刷新。
	done := make(chan *healthAgg, 8)
	for i := 0; i < 8; i++ {
		go func() { done <- s.collectHealthAgg(context.Background()) }()
	}
	for i := 0; i < 8; i++ {
		select {
		case agg := <-done:
			if agg != old {
				t.Fatalf("stale snapshot expected, got %+v", agg)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("collectHealthAgg blocked on refresh despite stale snapshot")
		}
	}
	close(release)
	// 后台刷新只跑一次，且最终把新快照写回缓存。
	deadline := time.Now().Add(2 * time.Second)
	for {
		healthAggCache.mu.Lock()
		cur := healthAggCache.result
		healthAggCache.mu.Unlock()
		if cur != nil && cur.Status == "degraded" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background refresh did not update cache")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("collect calls = %d, want 1 (single-flight)", got)
	}
}

func TestHealthAggCacheColdStartSingleFlight(t *testing.T) {
	t.Setenv("HEALTH_REPORT_TTL_SECONDS", "60")
	resetHealthAggCache(t)

	var calls atomic.Int64
	release := make(chan struct{})
	orig := healthCollect
	healthCollect = func(s *Server, ctx context.Context) *healthAgg {
		calls.Add(1)
		<-release
		return &healthAgg{Level: "ok", Status: "healthy", Issues: []*PyObj{}, Metrics: newPyObj()}
	}
	t.Cleanup(func() { healthCollect = orig })

	s := &Server{}
	var wg sync.WaitGroup
	results := make([]*healthAgg, 6)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = s.collectHealthAgg(context.Background())
		}(i)
	}
	// 等 leader 进入 collect 后放行；其余调用应合并到同一次结果。
	deadline := time.Now().Add(2 * time.Second)
	for calls.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("collect never started")
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("cold collect calls = %d, want 1 (single-flight)", got)
	}
	for i, agg := range results {
		if agg == nil || agg.Status != "healthy" {
			t.Fatalf("result[%d] = %+v, want healthy", i, agg)
		}
		if agg != results[0] {
			t.Fatalf("result[%d] is a different snapshot than result[0]", i)
		}
	}
}
