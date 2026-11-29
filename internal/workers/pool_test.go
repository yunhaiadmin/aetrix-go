package workers

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestPoolBoundedConcurrency(t *testing.T) {
	p := NewPool(3)
	defer p.Close()
	var cur, maxSeen atomic.Int64
	job := func(ctx context.Context) error {
		n := cur.Add(1)
		for {
			m := maxSeen.Load()
			if n <= m || maxSeen.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		cur.Add(-1)
		return nil
	}
	errs := FanOut(context.Background(), 3, nil) // 占位确保 FanOut 空输入可用
	if len(errs) != 0 {
		t.Fatalf("FanOut(nil) = %v", errs)
	}
	done := make(chan error, 12)
	for i := 0; i < 12; i++ {
		go func() { done <- p.Submit(context.Background(), job) }()
	}
	for i := 0; i < 12; i++ {
		if err := <-done; err != nil {
			t.Fatalf("submit: %v", err)
		}
	}
	if got := maxSeen.Load(); got != 3 {
		t.Fatalf("max concurrency = %d, want 3", got)
	}
}

func TestPoolPanicIsolation(t *testing.T) {
	p := NewPool(2)
	defer p.Close()
	err := p.Submit(context.Background(), func(ctx context.Context) error {
		panic("boom")
	})
	if err == nil {
		t.Fatal("panic job should return error")
	}
	// 池仍可用
	if err := p.Submit(context.Background(), func(ctx context.Context) error { return nil }); err != nil {
		t.Fatalf("pool broken after panic: %v", err)
	}
}

func TestPoolSubmitAfterClose(t *testing.T) {
	p := NewPool(1)
	p.Close()
	err := p.Submit(context.Background(), func(ctx context.Context) error { return nil })
	if !errors.Is(err, ErrPoolClosed) {
		t.Fatalf("want ErrPoolClosed, got %v", err)
	}
	p.Close() // 重复 Close 无副作用
}

func TestFanOutResultsAlignedAndPanicSafe(t *testing.T) {
	want := errors.New("task failed")
	tasks := []func(ctx context.Context) error{
		func(ctx context.Context) error { return nil },
		func(ctx context.Context) error { return want },
		func(ctx context.Context) error { panic("x") },
		func(ctx context.Context) error { return nil },
	}
	errs := FanOut(context.Background(), 2, tasks)
	if len(errs) != 4 {
		t.Fatalf("len = %d", len(errs))
	}
	if errs[0] != nil || !errors.Is(errs[1], want) || errs[2] == nil || errs[3] != nil {
		t.Fatalf("misaligned results: %v", errs)
	}
}

func TestBackoffCapAndReset(t *testing.T) {
	b := NewBackoff(100*time.Millisecond, 400*time.Millisecond)
	for i := 0; i < 20; i++ {
		if d := b.Next(); d > 400*time.Millisecond {
			t.Fatalf("backoff %d exceeded cap: %v", i, d)
		}
	}
	b.Reset()
	if b.attempt != 0 {
		t.Fatal("reset failed")
	}
}
