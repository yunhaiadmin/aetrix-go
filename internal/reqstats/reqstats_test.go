package reqstats

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestCounterAccumulates(t *testing.T) {
	ctx, c := WithCounter(context.Background())
	AddDB(ctx, 1500*time.Microsecond)
	AddDB(ctx, 2500*time.Microsecond)
	AddRedisOp(ctx)
	snap := c.Snapshot()
	if snap.DBRoundTrips != 2 || snap.RedisOps != 1 {
		t.Fatalf("计数不符：%+v", snap)
	}
	if snap.DBTotalMs != 4.0 {
		t.Fatalf("db_total_ms = %v, want 4", snap.DBTotalMs)
	}
}

func TestNoCounterIsNoop(t *testing.T) {
	ctx := context.Background()
	AddDB(ctx, time.Second) // 不 panic
	AddRedisOp(ctx)
	AddDB(nil, time.Second)
	AddRedisOp(nil)
	var c *Counter
	if snap := c.Snapshot(); snap != (Snapshot{}) {
		t.Fatalf("nil 计数器快照应全零：%+v", snap)
	}
	if FromContext(ctx) != nil || FromContext(nil) != nil {
		t.Fatal("无计数器 ctx 应回 nil")
	}
}

func TestWithCounterReusesExisting(t *testing.T) {
	ctx, c1 := WithCounter(context.Background())
	AddDB(ctx, time.Millisecond)
	ctx2, c2 := WithCounter(ctx)
	if c1 != c2 || ctx2 != ctx {
		t.Fatal("已有计数器时应复用，不重置")
	}
	if got := c2.Snapshot().DBRoundTrips; got != 1 {
		t.Fatalf("复用后计数丢失：%d", got)
	}
}

func TestCounterConcurrent(t *testing.T) {
	ctx, c := WithCounter(context.Background())
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 1000; j++ {
				AddDB(ctx, time.Microsecond)
				AddRedisOp(ctx)
			}
		}()
	}
	wg.Wait()
	snap := c.Snapshot()
	if snap.DBRoundTrips != 8000 || snap.RedisOps != 8000 || snap.DBTotalMs != 8.0 {
		t.Fatalf("并发累加不符：%+v", snap)
	}
}
