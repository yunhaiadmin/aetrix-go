package workers

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"

	"github.com/yunhaiadmin/aetrix-go/internal/errgroup"
)

// ErrPoolClosed 在 Pool 关闭后 Submit 时返回。
var ErrPoolClosed = errors.New("workers: pool closed")

type poolJob struct {
	ctx  context.Context
	fn   func(ctx context.Context) error
	done chan error
}

// Pool 是有界 goroutine 池：固定 N 个 worker 消费一个有界 channel。
// 队列满时 Submit 阻塞（背压），提交方 ctx 取消则放弃排队。每个 job
// 独立 recover，panic 不带崩池与同池其他 job。
type Pool struct {
	jobs   chan poolJob
	wg     sync.WaitGroup
	mu     sync.Mutex
	closed bool
}

// NewPool 起 n 个 worker（n<1 按 1），队列缓冲为 2n。
func NewPool(n int) *Pool {
	if n < 1 {
		n = 1
	}
	p := &Pool{jobs: make(chan poolJob, 2*n)}
	for i := 0; i < n; i++ {
		p.wg.Add(1)
		go p.work()
	}
	return p
}

func (p *Pool) work() {
	defer p.wg.Done()
	for j := range p.jobs {
		j.done <- runJob(j.ctx, j.fn)
	}
}

func runJob(ctx context.Context, fn func(ctx context.Context) error) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("job panic: %v\n%s", rec, debug.Stack())
		}
	}()
	return fn(ctx)
}

// Submit 把 fn 派进池并等其结果。队列满时阻塞等待（背压）；ctx 取消
// 时若尚未入队返回 ctx 错误，已入队则等结果或 ctx 取消先到者。
func (p *Pool) Submit(ctx context.Context, fn func(ctx context.Context) error) error {
	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	if closed {
		return ErrPoolClosed
	}
	j := poolJob{ctx: ctx, fn: fn, done: make(chan error, 1)}
	select {
	case p.jobs <- j:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-j.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close 停止接收新 job，等已入队 job 全部跑完。重复调用无副作用。
func (p *Pool) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.mu.Unlock()
	close(p.jobs)
	p.wg.Wait()
}

// FanOut 用 errgroup＋SetLimit 对 tasks 做有界扇出：同时运行至多
// limit 个，其余排队等待（errgroup 的 SetLimit 语义即背压）。返回与
// tasks 等长的结果切片（nil 表示成功），单个 task 的 panic 转 error。
// 适用于「一轮内对一批条目并行处理」的场景（与 Pool 的常驻派活互补）。
func FanOut(ctx context.Context, limit int, tasks []func(ctx context.Context) error) []error {
	errs := make([]error, len(tasks))
	if len(tasks) == 0 {
		return errs
	}
	g, gctx := errgroup.WithContext(ctx)
	if limit > 0 {
		g.SetLimit(limit)
	}
	for i, t := range tasks {
		i, t := i, t
		g.Go(func() error {
			errs[i] = runJob(gctx, t)
			return nil // 结果按位回收，不让单个错误取消其余任务
		})
	}
	_ = g.Wait()
	return errs
}
