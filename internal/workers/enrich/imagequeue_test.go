package enrich

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"
)

func quietEnv() *Env {
	return &Env{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func freshImageItem() *Item {
	return NewItemFromRow(map[string]any{
		"id":                int64(42),
		"primary_image_url": "https://example.com/poster.jpg",
	})
}

// 队列满（无缓冲且无消费者）时 EnqueueItemImages 用调用方 ctx 的
// Done 退出背压等待并归还 WaitGroup 计数，不再派生无界 goroutine。
func TestImageQueueBackpressureHonorsCallerCtx(t *testing.T) {
	t.Setenv("EMBY_LOCALIZE_IMAGES", "1")
	env := quietEnv()
	qctx, qcancel := context.WithCancel(context.Background())
	defer qcancel()
	env.imgMu.Lock()
	env.imgStarted = true
	env.imgQ = make(chan int64) // 无缓冲、无 worker：发送必然阻塞
	env.imgQCtx = qctx
	env.imgQCancel = qcancel
	env.imgMu.Unlock()

	// 已取消的 ctx：立即放弃入队，不应阻塞。
	dead, deadCancel := context.WithCancel(context.Background())
	deadCancel()
	start := time.Now()
	env.EnqueueItemImages(dead, freshImageItem())
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("canceled ctx enqueue blocked %v", elapsed)
	}
	if !env.DrainImageQueue(200 * time.Millisecond) {
		t.Fatal("WaitGroup count leaked after canceled enqueue")
	}

	// 带超时的活 ctx：阻塞等待空位，直到 ctx 超时后降级丢弃。
	short, shortCancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer shortCancel()
	start = time.Now()
	env.EnqueueItemImages(short, freshImageItem())
	elapsed := time.Since(start)
	if elapsed < 40*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("backpressure wait = %v, want ~60ms then drop", elapsed)
	}
	if !env.DrainImageQueue(200 * time.Millisecond) {
		t.Fatal("WaitGroup count leaked after timed-out enqueue")
	}
}

// 队列停止（生命周期 ctx 取消）会唤醒被背压阻塞的入队方。
func TestImageQueueStopWakesBlockedEnqueue(t *testing.T) {
	t.Setenv("EMBY_LOCALIZE_IMAGES", "1")
	env := quietEnv()
	qctx, qcancel := context.WithCancel(context.Background())
	env.imgMu.Lock()
	env.imgStarted = true
	env.imgQ = make(chan int64)
	env.imgQCtx = qctx
	env.imgQCancel = qcancel
	env.imgMu.Unlock()

	done := make(chan struct{})
	go func() {
		env.EnqueueItemImages(context.Background(), freshImageItem())
		close(done)
	}()
	time.Sleep(30 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("enqueue returned before queue stop")
	default:
	}
	env.StopImageQueue()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("enqueue still blocked after StopImageQueue")
	}
	if !env.DrainImageQueue(200 * time.Millisecond) {
		t.Fatal("WaitGroup count leaked after stop")
	}
	// 停止后再次入队直接降级丢弃，不阻塞。
	start := time.Now()
	env.EnqueueItemImages(context.Background(), freshImageItem())
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("enqueue after stop blocked %v", elapsed)
	}
}

// worker 收到 ctx 取消后退出；停止后 Enqueue 不再堆积。
func TestImageQueueWorkerExitsOnCancel(t *testing.T) {
	t.Setenv("EMBY_LOCALIZE_IMAGES", "1")
	env := quietEnv()
	env.ensureImageQueue()
	env.imgMu.Lock()
	qctx := env.imgQCtx
	env.imgMu.Unlock()
	if qctx == nil {
		t.Fatal("queue ctx not initialized")
	}
	start := time.Now()
	env.StopImageQueue()
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("StopImageQueue took %v", elapsed)
	}
	if !env.DrainImageQueue(200 * time.Millisecond) {
		t.Fatal("pending count not reset after worker exit")
	}
}

// DrainImageQueue 有合理超时：任务卡住时到点返回 false，不无限阻塞。
func TestDrainImageQueueTimesOut(t *testing.T) {
	env := quietEnv()
	env.imgWg.Add(1) // 模拟一条迟迟不完成的任务
	start := time.Now()
	ok := env.DrainImageQueue(60 * time.Millisecond)
	elapsed := time.Since(start)
	env.imgWg.Done()
	if ok {
		t.Fatal("DrainImageQueue = true, want timeout false")
	}
	if elapsed < 40*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("DrainImageQueue elapsed = %v, want ~60ms", elapsed)
	}
	// 任务完成后再次排空应成功。
	if !env.DrainImageQueue(time.Second) {
		t.Fatal("DrainImageQueue after completion = false")
	}
}

// Stop 后再次入队应重建队列并被消费（Runner 重启/RunOnce 二次
// 调用回归：旧实现 imgStarted 不复位，入队永久丢弃）。
func TestImageQueueRestartsAfterStop(t *testing.T) {
	t.Setenv("EMBY_LOCALIZE_IMAGES", "1")
	env := quietEnv()
	env.ensureImageQueue()
	env.StopImageQueue()
	env.EnqueueItemImages(context.Background(), freshImageItem())
	if !env.DrainImageQueue(2 * time.Second) {
		t.Fatal("enqueue after stop+restart not consumed")
	}
	env.imgMu.Lock()
	qctx := env.imgQCtx
	env.imgMu.Unlock()
	if qctx == nil || qctx.Err() != nil {
		t.Fatal("queue not restarted after stop")
	}
	env.StopImageQueue()
}
