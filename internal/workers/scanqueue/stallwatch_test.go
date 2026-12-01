package scanqueue

// stallwatch_test.go —— 2026-12-02 run 1604 看门狗失灵回归：
//   - 进展信号锚真实产出：只切阶段不刷新、产出变化才刷新；
//   - 看门狗在 cleanup 阶段照样触发：先打中断标记再取消 ctx；
//   - 有产出时不误杀。

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/scan"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

func TestProgressStateActivityAnchored(t *testing.T) {
	old := time.Now().Add(-time.Hour)
	p := &progressState{phase: "enumerating", lastProgressAt: old}
	st := scan.NewScanStats()

	// 只切阶段、无任何产出：不刷新（旧口径会刷新，等于给僵死续命）。
	p.update("cleanup", st)
	if !p.lastProgressAt.Equal(old) {
		t.Fatal("阶段切换不应刷新进展时刻")
	}
	if p.phase != "cleanup" {
		t.Fatal("阶段本身仍应记录（展示/日志用）")
	}

	// 清理查行产出：刷新。
	st.Inc("cleanup_walked", 5000)
	p.update("cleanup", st)
	if time.Since(p.lastProgressAt) > time.Minute {
		t.Fatal("清理产出应刷新进展时刻")
	}

	// 枚举产出同样刷新；无产出时保持不动。
	mid := p.lastProgressAt
	p.update("enumerating", st)
	if !p.lastProgressAt.Equal(mid) {
		t.Fatal("无新产出不应刷新")
	}
	st.NoteEnumerated(7, "mount://2/x.mkv")
	p.update("enumerating", st)
	if !p.lastProgressAt.After(mid) {
		t.Fatal("枚举产出应刷新进展时刻")
	}
}

func TestStallWatchdogFiresInCleanupPhase(t *testing.T) {
	r := &Runner{
		cfg:       Config{StallTimeout: time.Minute},
		stallTick: 5 * time.Millisecond,
		counters:  workers.NewCounters(),
		log:       slog.Default(),
	}
	// 事故形态：任务停在 cleanup 阶段、产出停在 2 分钟前。
	tk := &task{libID: 2, prog: &progressState{
		phase:          "cleanup",
		lastProgressAt: time.Now().Add(-2 * time.Minute),
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tok := scan.NewStallToken()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.stallWatchdog(ctx, tk, cancel, tok)
	}()
	select {
	case <-ctx.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("cleanup 阶段无产出超时，看门狗未取消本轮")
	}
	if !tok.Fired() {
		t.Fatal("看门狗取消前必须先打中断标记（Scanner 据此落 interrupted）")
	}
	<-done
}

func TestStallWatchdogQuietWhileProducing(t *testing.T) {
	r := &Runner{
		cfg:       Config{StallTimeout: time.Minute},
		stallTick: 5 * time.Millisecond,
		counters:  workers.NewCounters(),
		log:       slog.Default(),
	}
	tk := &task{libID: 2, prog: &progressState{
		phase:          "cleanup",
		lastProgressAt: time.Now(),
	}}
	ctx, cancel := context.WithCancel(context.Background())
	tok := scan.NewStallToken()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.stallWatchdog(ctx, tk, cancel, tok)
	}()
	select {
	case <-ctx.Done():
		t.Fatal("刚有产出不应被看门狗误杀")
	case <-time.After(80 * time.Millisecond):
	}
	if tok.Fired() {
		t.Fatal("未超时不应打中断标记")
	}
	cancel()
	<-done
}
