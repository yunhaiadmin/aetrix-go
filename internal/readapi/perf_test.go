package readapi

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 第 2 步强化（规格 §20）的性能层单测：扇出与 TTL 缓存的语义
// 契约。DB 相关行为由对拍与生产抽查覆盖。

func TestFanoutRunsAllAndReturnsError(t *testing.T) {
	var ran atomic.Int64
	sentinel := errors.New("boom")
	err := fanout(context.Background(), 2,
		func(ctx context.Context) error { ran.Add(1); return nil },
		func(ctx context.Context) error { ran.Add(1); return sentinel },
		func(ctx context.Context) error { ran.Add(1); return nil },
	)
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected sentinel error, got %v", err)
	}
	if ran.Load() != 3 {
		t.Fatalf("expected all 3 tasks to run, ran %d", ran.Load())
	}
	if err := fanout(context.Background(), 0, func(ctx context.Context) error { return nil }); err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
}

func TestParallelForCoversAllIndicesOnce(t *testing.T) {
	const n = 100
	var counts [n]atomic.Int64
	parallelFor(n, 8, func(i int) { counts[i].Add(1) })
	for i := 0; i < n; i++ {
		if counts[i].Load() != 1 {
			t.Fatalf("index %d ran %d times", i, counts[i].Load())
		}
	}
	parallelFor(0, 8, func(i int) { t.Fatal("must not run") })
}

func TestTTLValueHitExpiryAndErrorNotCached(t *testing.T) {
	c := newTTLValue[int](40 * time.Millisecond)
	loads := 0
	load := func() (int, error) { loads++; return loads, nil }
	v, err := c.get(load)
	if err != nil || v != 1 {
		t.Fatalf("first get = %d, %v", v, err)
	}
	v, _ = c.get(load)
	if v != 1 || loads != 1 {
		t.Fatalf("cached get = %d loads=%d, want 1/1", v, loads)
	}
	time.Sleep(50 * time.Millisecond)
	v, _ = c.get(load)
	if v != 2 || loads != 2 {
		t.Fatalf("expired get = %d loads=%d, want 2/2", v, loads)
	}
	// 加载失败不写快照：下一次仍回源。
	c2 := newTTLValue[int](time.Minute)
	boom := errors.New("db down")
	if _, err := c2.get(func() (int, error) { return 0, boom }); !errors.Is(err, boom) {
		t.Fatalf("expected boom, got %v", err)
	}
	v, err = c2.get(func() (int, error) { return 7, nil })
	if err != nil || v != 7 {
		t.Fatalf("get after error = %d, %v; want 7, nil", v, err)
	}
}

func TestTTLMapPeekSetGet(t *testing.T) {
	c := newTTLMap[int64, string](40 * time.Millisecond)
	if _, ok := c.peek(1); ok {
		t.Fatal("peek on empty must miss")
	}
	c.set(1, "a")
	if v, ok := c.peek(1); !ok || v != "a" {
		t.Fatalf("peek = %q,%v", v, ok)
	}
	loads := 0
	v, err := c.get(2, func() (string, error) { loads++; return "b", nil })
	if err != nil || v != "b" || loads != 1 {
		t.Fatalf("get = %q,%v loads=%d", v, err, loads)
	}
	v, _ = c.get(2, func() (string, error) { loads++; return "x", nil })
	if v != "b" || loads != 1 {
		t.Fatalf("cached get = %q loads=%d", v, loads)
	}
	time.Sleep(50 * time.Millisecond)
	if _, ok := c.peek(1); ok {
		t.Fatal("peek after TTL must miss")
	}
}

// TestRelationConcurrentHits 并发读已预取关系行：relMu 保证懒加
// 载 map 的并发访问安全（以 -race 跑时为准）。
func TestRelationConcurrentHits(t *testing.T) {
	id := int64(7)
	dc := &dtoCtx{relations: map[int64]*Item{id: {ID: id}}}
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				if got := dc.relation(&id); got == nil || got.ID != id {
					t.Errorf("relation = %v", got)
					return
				}
			}
		}()
	}
	wg.Wait()
}
