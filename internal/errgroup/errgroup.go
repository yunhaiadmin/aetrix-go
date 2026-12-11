// Package errgroup 是标准库手写的有界扇出组（工程攻坚批 14
// 剥离 golang.org/x/sync/errgroup）。语义对齐原用法的子集：
// WithContext 派生 ctx（首个错误或 Wait 完成时取消）、SetLimit
// 有界并发（Go 在槽位满时阻塞调用方，即背压）、Wait 返回首个
// 错误。任务 panic 不 recover，与原库一致（进程级暴露）。
package errgroup

import (
	"context"
	"sync"
)

// Group 是一组并发任务。零值可用（无 ctx 派生、无并发上限）。
// Group 不可复制，Wait 之后不可复用。
type Group struct {
	cancel context.CancelFunc

	wg  sync.WaitGroup
	sem chan struct{}

	mu      sync.Mutex
	err     error
	started bool
}

// WithContext 建组并派生 ctx：任一任务返回首个非 nil 错误时
// 取消，Wait 返回时亦取消。
func WithContext(ctx context.Context) (*Group, context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	return &Group{cancel: cancel}, ctx
}

// SetLimit 设同时运行的任务上限（n<0 表示不限）。必须在首个
// Go 之前调用，之后调用 panic（错误用法第一步暴露）。
func (g *Group) SetLimit(n int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.started {
		panic("errgroup: SetLimit called after Go")
	}
	if n < 0 {
		g.sem = nil
		return
	}
	if n == 0 {
		n = 1
	}
	g.sem = make(chan struct{}, n)
}

// Go 在新 goroutine 里跑 f。已达 SetLimit 上限时阻塞调用方
// 直到有槽位空出（背压语义与原库一致）。
func (g *Group) Go(f func() error) {
	g.mu.Lock()
	g.started = true
	sem := g.sem
	g.mu.Unlock()
	if sem != nil {
		sem <- struct{}{}
	}
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		if sem != nil {
			defer func() { <-sem }()
		}
		if err := f(); err != nil {
			g.mu.Lock()
			if g.err == nil {
				g.err = err
				if g.cancel != nil {
					g.cancel()
				}
			}
			g.mu.Unlock()
		}
	}()
}

// Wait 等全部任务结束，返回首个非 nil 错误（无错误返回 nil）。
func (g *Group) Wait() error {
	g.wg.Wait()
	if g.cancel != nil {
		g.cancel()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.err
}
