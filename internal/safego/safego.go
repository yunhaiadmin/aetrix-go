// Package safego 提供后台 goroutine 的 panic 隔离小工具。
//
// Go 运行时里，任何一个 goroutine 未捕获的 panic 都会终止整个进程；
// 后台协程（图片队列、SWR 刷新、告警循环、探测扇出等）出错不应该
// 把同进程的其他角色一起带崩。这里统一 recover，并把 panic 值与
// 堆栈写入结构化日志，便于事后定位。
//
// 只依赖标准库，任何包都可以安全引用（不引入依赖环）。
package safego

import (
	"fmt"
	"log/slog"
	"runtime/debug"
)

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
	if log == nil {
		log = slog.Default()
	}
	log.Error("background goroutine panicked (recovered)",
		"label", label,
		"panic", fmt.Sprint(rec),
		"stack", string(debug.Stack()))
}
