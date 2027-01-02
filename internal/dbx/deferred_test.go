package dbx

// deferred_test.go — 启动期非阻塞 DDL ensure 的共享执行器（FYMS
// 借鉴③：先起后建、后台逐个建并记耗时）。biz（listen 后）与
// worker（Runner 注册后）共用同一套，横切只许一套。

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

type deferredLogBuf struct {
	mu sync.Mutex
	sb strings.Builder
}

func (b *deferredLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sb.Write(p)
}

func (b *deferredLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sb.String()
}

// 串行逐个执行、单项 panic/失败不挡后续、每项日志带 ensure 名与
// elapsed_ms，开始/全部完成各一条。
func TestRunDeferredEnsuresSerialRecoversAndLogs(t *testing.T) {
	var buf deferredLogBuf
	log := slog.New(slog.NewTextHandler(&buf, nil))
	var order []string
	var mu sync.Mutex
	record := func(name string) {
		mu.Lock()
		order = append(order, name)
		mu.Unlock()
	}
	ensures := []DeferredEnsure{
		{Name: "panic_one", Fn: func(context.Context) error { record("panic_one"); panic("boom") }},
		{Name: "fail_one", Fn: func(context.Context) error { record("fail_one"); return errors.New("ddl lock timeout") }},
		{Name: "slow_one", Fn: func(context.Context) error {
			record("slow_one")
			time.Sleep(20 * time.Millisecond)
			return nil
		}},
		{Name: "ok_one", Fn: func(context.Context) error { record("ok_one"); return nil }},
	}
	RunDeferredEnsures(context.Background(), log, "worker", ensures)
	if strings.Join(order, ",") != "panic_one,fail_one,slow_one,ok_one" {
		t.Fatalf("执行顺序 = %v, want 串行逐个且单项失败不挡后续", order)
	}
	logs := buf.String()
	for _, want := range []string{
		"worker deferred ddl started",
		"ensures=4",
		"worker deferred ddl panic",
		"ensure=panic_one",
		"worker deferred ddl ensure failed",
		"ensure=fail_one",
		"ddl lock timeout",
		"worker deferred ddl ensure done",
		"ensure=slow_one",
		"ensure=ok_one",
		"elapsed_ms=",
		"worker deferred ddl finished",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("结构化日志缺少 %q：\n%s", want, logs)
		}
	}
}

// ctx 已取消时不再启动新的 ensure（停机期不新开 CIC），逐项记
// skipped，全部完成日志照打（就绪语义不撒谎）。
func TestRunDeferredEnsuresCanceledSkipsRemaining(t *testing.T) {
	var buf deferredLogBuf
	log := slog.New(slog.NewTextHandler(&buf, nil))
	ctx, cancel := context.WithCancel(context.Background())
	ran := 0
	ensures := []DeferredEnsure{
		{Name: "first", Fn: func(context.Context) error { ran++; cancel(); return nil }},
		{Name: "second", Fn: func(context.Context) error { ran++; return nil }},
	}
	RunDeferredEnsures(ctx, log, "worker", ensures)
	if ran != 1 {
		t.Fatalf("ctx 取消后仍启动了新 ensure，ran=%d want 1", ran)
	}
	logs := buf.String()
	if !strings.Contains(logs, "worker deferred ddl ensure skipped") ||
		!strings.Contains(logs, "ensure=second") ||
		!strings.Contains(logs, "worker deferred ddl finished") {
		t.Fatalf("取消跳过日志不完整：\n%s", logs)
	}
}

// 空清单不打日志（无非阻塞 DDL 时启动日志不添噪音）。
func TestRunDeferredEnsuresEmptyIsSilent(t *testing.T) {
	var buf deferredLogBuf
	log := slog.New(slog.NewTextHandler(&buf, nil))
	RunDeferredEnsures(context.Background(), log, "worker", nil)
	if buf.String() != "" {
		t.Fatalf("空清单应静默，got %q", buf.String())
	}
}
