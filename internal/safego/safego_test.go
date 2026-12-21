package safego

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func captureLogger() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})), &buf
}

// Go 里 fn panic 必须被 recover 并记录堆栈，进程/测试继续运行。
func TestGoRecoversPanic(t *testing.T) {
	log, buf := captureLogger()
	done := make(chan struct{})
	Go(log, "unit-test-go", func() {
		defer close(done)
		panic("boom-go")
	})
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("goroutine did not run")
	}
	// 等到日志落盘（recover 在 defer 链末端执行）。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		out := buf.String()
		if strings.Contains(out, "boom-go") {
			if !strings.Contains(out, "unit-test-go") {
				t.Fatalf("log missing label: %s", out)
			}
			if !strings.Contains(out, "goroutine") {
				t.Fatalf("log missing stack: %s", out)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("panic was not logged: %s", buf.String())
}

// Run 同步执行，panic 后正常返回（调用方后续代码照常执行）。
func TestRunRecoversPanic(t *testing.T) {
	log, buf := captureLogger()
	after := false
	Run(log, "unit-test-run", func() {
		panic("boom-run")
	})
	after = true
	if !after {
		t.Fatal("unreachable")
	}
	out := buf.String()
	if !strings.Contains(out, "boom-run") || !strings.Contains(out, "unit-test-run") {
		t.Fatalf("panic log missing: %s", out)
	}
}

// Recover 作为 defer 直接使用时能拦住 panic。
func TestRecoverDirectDefer(t *testing.T) {
	log, buf := captureLogger()
	func() {
		defer Recover(log, "unit-test-defer")
		panic("boom-defer")
	}()
	if !strings.Contains(buf.String(), "boom-defer") {
		t.Fatalf("panic log missing: %s", buf.String())
	}
}

// 正常函数照常执行；nil logger 走 slog.Default() 不报错。
func TestGoRunsNormallyAndNilLogger(t *testing.T) {
	log, _ := captureLogger()
	var ran atomic.Bool
	done := make(chan struct{})
	Go(log, "unit-test-ok", func() {
		ran.Store(true)
		close(done)
	})
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("goroutine did not run")
	}
	if !ran.Load() {
		t.Fatal("fn did not run")
	}

	// nil logger 的 recover 路径不得再 panic。
	var got atomic.Bool
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	Go(nil, "unit-test-nil-log", func() {
		defer got.Store(true)
		panic("boom-nil")
	})
	for !got.Load() {
		select {
		case <-ctx.Done():
			t.Fatal("nil-logger goroutine did not finish")
		case <-time.After(5 * time.Millisecond):
		}
	}
}
