package scan

// stall.go —— 无进展看门狗的中断标记（scanqueue 装配、Scanner
// 收尾消费）：看门狗判定僵死后先 Fire 再取消任务 ctx；Scanner
// 收尾时读到标记，把本轮流水落成 interrupted 而非 failed，
// 与启动恢复的 interrupted 口径及 InterruptedResumePrefixes
// 的续扫读法对齐。

import (
	"context"
	"sync/atomic"
	"time"
)

// StallToken 是一次扫描任务的看门狗中断标记槽（并发安全）。
type StallToken struct{ fired atomic.Bool }

// NewStallToken 构造。
func NewStallToken() *StallToken { return &StallToken{} }

// Fire 记录看门狗已触发（必须在取消任务 ctx 之前调用，Scanner
// 收尾读 Fired 时才不会漏检）。
func (t *StallToken) Fire() { t.fired.Store(true) }

// Fired 看门狗是否触发过（nil 安全）。
func (t *StallToken) Fired() bool { return t != nil && t.fired.Load() }

type stallTokenKey struct{}

// WithStallToken 把标记槽挂进 ctx。
func WithStallToken(ctx context.Context, tok *StallToken) context.Context {
	return context.WithValue(ctx, stallTokenKey{}, tok)
}

// StallTokenFrom 从 ctx 取标记槽（未装配时 nil）。
func StallTokenFrom(ctx context.Context) *StallToken {
	if ctx == nil {
		return nil
	}
	tok, _ := ctx.Value(stallTokenKey{}).(*StallToken)
	return tok
}

// detachedWriteCtx 终态落库专用 ctx：剥离取消（WithoutCancel）
// 再套短超时。failScan 若沿用已被看门狗取消的任务 ctx，
// Pool.Begin 第一步就因 ctx 已取消而失败、终态永远写不进去
// ——run 1604 的流水只能等进程重启由 startup 标 interrupted，
// 正是这条断裂。本函数保证取消之后终态（failed/interrupted
// ＋错误文本）必落库。
func detachedWriteCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
}
