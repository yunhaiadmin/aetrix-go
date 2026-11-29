package workers

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

type fakeRunner struct {
	name string
	run  func(ctx context.Context) error
}

func (f fakeRunner) Name() string                  { return f.name }
func (f fakeRunner) Run(ctx context.Context) error { return f.run(ctx) }

func TestSupervisorRunsAndStops(t *testing.T) {
	var started atomic.Int64
	sup := NewSupervisor(nil, time.Second)
	sup.Register(fakeRunner{name: "a", run: func(ctx context.Context) error {
		started.Add(1)
		<-ctx.Done()
		return nil
	}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sup.Run(ctx) }()
	deadline := time.Now().Add(2 * time.Second)
	for started.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if started.Load() == 0 {
		t.Fatal("runner never started")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("supervisor: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("supervisor did not stop")
	}
}

func TestSupervisorRestartsAfterErrorAndPanic(t *testing.T) {
	var calls atomic.Int64
	sup := NewSupervisor(nil, time.Second)
	sup.Register(fakeRunner{name: "flaky", run: func(ctx context.Context) error {
		n := calls.Add(1)
		switch n {
		case 1:
			return errors.New("boom")
		case 2:
			panic("kaboom")
		default:
			<-ctx.Done()
			return nil
		}
	}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go sup.Run(ctx)
	deadline := time.Now().Add(15 * time.Second)
	for calls.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if calls.Load() < 3 {
		t.Fatalf("runner restarted only %d times", calls.Load())
	}
	cancel()
}

func TestCountersSnapshot(t *testing.T) {
	c := NewCounters()
	c.Inc("a")
	c.Add("a", 4)
	c.Add("b", 2)
	snap := c.Snapshot()
	if snap["a"] != 5 || snap["b"] != 2 {
		t.Fatalf("snapshot = %v", snap)
	}
}

func TestRedisFromURL(t *testing.T) {
	r, err := RedisFromURL("")
	if err != nil || r != nil {
		t.Fatalf("empty url: %v %v", r, err)
	}
	r, err = RedisFromURL("redis://:secret@redis.internal:6380/2")
	if err != nil {
		t.Fatal(err)
	}
	if r.addr != "redis.internal:6380" || r.pass != "secret" || r.db != 2 {
		t.Fatalf("parsed = %+v", r)
	}
	if _, err := RedisFromURL("http://x"); err == nil {
		t.Fatal("bad scheme should error")
	}
}
