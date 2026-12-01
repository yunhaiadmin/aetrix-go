package notify

import (
	"context"
	"sync"
)

// fanoutPool 是通知扇出的有界 goroutine 池（规格 §8 S4 强化行）：
// 固定 worker 数 + 有界任务 channel 背压；单任务 panic 被 recover
// 隔离，不许拖垮整批扇出。不用重型队列框架。
type fanoutPool struct {
	jobs chan func()
	wg   sync.WaitGroup
}

func newFanoutPool(workers int) *fanoutPool {
	if workers <= 0 {
		workers = 8
	}
	p := &fanoutPool{jobs: make(chan func(), workers*4)}
	for i := 0; i < workers; i++ {
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			for job := range p.jobs {
				func() {
					defer func() { _ = recover() }()
					job()
				}()
			}
		}()
	}
	return p
}

// fanoutPool 取服务级扇出池（懒初始化：Service 允许字面构造）。
func (s *Service) fanoutPool() *fanoutPool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fanout == nil {
		s.fanout = newFanoutPool(8)
	}
	return s.fanout
}

// runAll 把 tasks 扇出到池里执行并等全部完成；ctx 取消时未投递
// 的任务直接放弃（已投递的跑完）。tasks 的内部顺序结果由调用方
// 用索引回填保证确定性。
func (p *fanoutPool) runAll(ctx context.Context, tasks []func()) {
	if len(tasks) == 0 {
		return
	}
	var done sync.WaitGroup
	done.Add(len(tasks))
	for _, t := range tasks {
		task := t
		select {
		case p.jobs <- func() { defer done.Done(); task() }:
		case <-ctx.Done():
			done.Done()
		}
	}
	done.Wait()
}
