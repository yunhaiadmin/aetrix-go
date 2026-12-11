package errgroup

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestWaitReturnsFirstErrorAndCancelsContext(t *testing.T) {
	g, ctx := WithContext(context.Background())
	boom := errors.New("boom")
	g.Go(func() error { return boom })
	g.Go(func() error {
		<-ctx.Done()
		return ctx.Err()
	})
	if err := g.Wait(); !errors.Is(err, boom) {
		t.Fatalf("Wait = %v, want first error boom", err)
	}
	if ctx.Err() == nil {
		t.Fatal("derived ctx should be cancelled after Wait")
	}
}

func TestZeroGroupAndNoError(t *testing.T) {
	var g Group
	var n atomic.Int64
	for i := 0; i < 5; i++ {
		g.Go(func() error { n.Add(1); return nil })
	}
	if err := g.Wait(); err != nil {
		t.Fatal(err)
	}
	if n.Load() != 5 {
		t.Fatalf("ran %d tasks, want 5", n.Load())
	}
}

func TestSetLimitBoundsConcurrency(t *testing.T) {
	g, _ := WithContext(context.Background())
	g.SetLimit(2)
	var cur, peak atomic.Int64
	release := make(chan struct{})
	go func() { time.Sleep(50 * time.Millisecond); close(release) }()
	for i := 0; i < 6; i++ {
		g.Go(func() error {
			c := cur.Add(1)
			for {
				p := peak.Load()
				if c <= p || peak.CompareAndSwap(p, c) {
					break
				}
			}
			<-release
			cur.Add(-1)
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		t.Fatal(err)
	}
	if peak.Load() > 2 {
		t.Fatalf("peak concurrency %d > limit 2", peak.Load())
	}
}

func TestSetLimitBlocksGoCaller(t *testing.T) {
	g, _ := WithContext(context.Background())
	g.SetLimit(1)
	started := make(chan struct{})
	unblock := make(chan struct{})
	g.Go(func() error { close(started); <-unblock; return nil })
	<-started
	done := make(chan struct{})
	go func() {
		g.Go(func() error { return nil })
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("second Go should block while limit=1 slot is taken")
	case <-time.After(50 * time.Millisecond):
	}
	close(unblock)
	<-done
	if err := g.Wait(); err != nil {
		t.Fatal(err)
	}
}
