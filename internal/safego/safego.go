// Package safego 提供后台 goroutine 的 panic 隔离小工具。
//
// Go 运行时里，任何一个 goroutine 未捕获的 panic 都会终止整个进程；
// 后台协程（图片队列、SWR 刷新、告警循环、探测扇出等）出错不应该
// 把同进程的其他角色一起带崩。这里统一 recover，并把 panic 值与
// 堆栈写入结构化日志，便于事后定位。
//
// panic 值落日志前经 redact.Secrets 脱敏并截断；同 label 的重复
// panic 在节流窗口内只打一条堆栈、其余计数抑制——高频循环（如
// webauth 吊销同步 200ms 一轮）确定性 panic 时不许刷出堆栈洪水。
//
// 只依赖标准库与 internal/redact，任何包都可以安全引用（不引入依赖环）。
package safego

import (
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/redact"
)

// panicLogInterval 是同 label panic 堆栈的最小打日志间隔。
const panicLogInterval = time.Minute

// maxPanicValueBytes 是 panic 值落日志的截断上限（脱敏后）。
const maxPanicValueBytes = 512

type panicThrottleState struct {
	last       time.Time
	suppressed int64
}

var panicThrottle = struct {
	sync.Mutex
	byLabel map[string]*panicThrottleState
}{byLabel: map[string]*panicThrottleState{}}

// shouldLogPanic 判定本次 panic 是否打堆栈；打时返回此前被抑制的
// 条数并清零。label 均为代码内静态字符串，map 规模有界。
func shouldLogPanic(label string, now time.Time) (bool, int64) {
	panicThrottle.Lock()
	defer panicThrottle.Unlock()
	st := panicThrottle.byLabel[label]
	if st == nil {
		st = &panicThrottleState{}
		panicThrottle.byLabel[label] = st
	}
	if !st.last.IsZero() && now.Sub(st.last) < panicLogInterval {
		st.suppressed++
		return false, 0
	}
	suppressed := st.suppressed
	st.suppressed = 0
	st.last = now
	return true, suppressed
}

// Recover 在 defer 中隔离当前 goroutine 的 panic（必须直接 defer）：
//
//	defer safego.Recover(log, "label")
//
// panic 发生时记录 panic 值与堆栈，随后函数正常返回（goroutine 不退出）。
// log 为 nil 时使用 slog.Default()。
func Recover(log *slog.Logger, label string) {
	if rec := recover(); rec != nil {
		logPanic(log, label, rec)
	}
}

// Run 同步执行 fn 并隔离其中的 panic（记录日志后正常返回）。
func Run(log *slog.Logger, label string, fn func()) {
	defer Recover(log, label)
	fn()
}

// Go 启动一个带 panic 隔离的后台 goroutine；fn 内 panic 会被记录，
// 不会终止进程。log 为 nil 时使用 slog.Default()。
func Go(log *slog.Logger, label string, fn func()) {
	go Run(log, label, fn)
}

func logPanic(log *slog.Logger, label string, rec any) {
	ok, suppressed := shouldLogPanic(label, time.Now())
	if !ok {
		return
	}
	if log == nil {
		log = slog.Default()
	}
	value := redact.Secrets(fmt.Sprint(rec))
	if len(value) > maxPanicValueBytes {
		value = value[:maxPanicValueBytes] + "…(truncated)"
	}
	attrs := []any{
		"label", label,
		"panic", value,
		"stack", string(debug.Stack()),
	}
	if suppressed > 0 {
		attrs = append(attrs, "suppressed_since_last", suppressed)
	}
	log.Error("background goroutine panicked (recovered)", attrs...)
}
