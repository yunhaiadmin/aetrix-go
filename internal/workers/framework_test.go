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

// FYMS 借鉴③：慢的非阻塞索引 ensure（假 ensure 阻塞）不许挡住
// Runner 启动——Supervisor.Run 先把 Runner 拉起来，deferred 在
// 后台串行跑；ctx 取消后 Run 正常收尾。
func TestSupervisorDeferredDoesNotBlockRunnerStart(t *testing.T) {
	sup := NewSupervisor(nil, time.Second)
	release := make(chan struct{})
	deferredStarted := make(chan struct{})
	sup.RegisterDeferred("slow_index", func(ctx context.Context) error {
		close(deferredStarted)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil
	})
	runnerStarted := make(chan struct{})
	sup.Register(fakeRunner{name: "a", run: func(ctx context.Context) error {
		close(runnerStarted)
		<-ctx.Done()
		return nil
	}})
	if got := sup.DeferredNames(); len(got) != 1 || got[0] != "slow_index" {
		t.Fatalf("DeferredNames = %v, want [slow_index]", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sup.Run(ctx) }()
	select {
	case <-runnerStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("deferred ensure 阻塞时 Runner 未启动（启动被慢索引挡住）")
	}
	select {
	case <-deferredStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("deferred ensure 未在后台启动")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run err = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ctx 取消后 Run 未收尾")
	}
	close(release)
}

// RunOnce（对拍/手动消化）没有长驻进程兜底：deferred ensure 同步
// 跑完才跑 Runner 的一轮，避免进程退出打断 CIC 留 invalid 残骸。
func TestSupervisorRunOnceRunsDeferredFirst(t *testing.T) {
	sup := NewSupervisor(nil, time.Second)
	var order []string
	sup.RegisterDeferred("idx", func(ctx context.Context) error {
		order = append(order, "deferred")
		return nil
	})
	sup.Register(fakeOnceRunner{name: "a", runOnce: func(ctx context.Context) error {
		order = append(order, "runner")
		return nil
	}})
	if err := sup.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce err = %v", err)
	}
	if len(order) != 2 || order[0] != "deferred" || order[1] != "runner" {
		t.Fatalf("RunOnce 顺序 = %v, want [deferred runner]", order)
	}
}

type fakeOnceRunner struct {
	name    string
	runOnce func(ctx context.Context) error
}

func (f fakeOnceRunner) Name() string                  { return f.name }
func (f fakeOnceRunner) Run(ctx context.Context) error { return nil }
func (f fakeOnceRunner) RunOnce(ctx context.Context) error {
	return f.runOnce(ctx)
}
