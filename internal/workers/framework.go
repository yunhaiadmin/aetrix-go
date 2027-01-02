// Package workers 是定格清单【第 3 步：后台工人】的框架层（规格见
// docs/go-migration/workers-spec.md §3）。
//
// 按 Go 惯用形态设计，不平移 Python 的线程＋信号量形态：
//
//   - 每类任务一个 Runner，Supervisor 统一托管（panic 隔离、异常退出
//     退避重启、优雅停机）；
//   - 每类任务一个有界 Pool（goroutine＋channel 派活，满队列背压）；
//   - 每个 job 带 context.Context，取消/超时/停机沿调用链传递；
//   - 结构化日志走 log/slog，计数走 Counters 原子计数器。
//
// 队列认领不在框架层写死：带状态列的业务表队列用 FOR UPDATE SKIP
// LOCKED（见 spec §3.2 的 SQL 形态），水位型任务用「水位＋按路径 CAS」
// （见 webpbackfill 试点）。框架不引入任何要求自建任务表的队列库。
package workers

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
)

// Runner 是一个后台任务的长运行循环。Run 必须在 ctx 取消时收尾返回；
// 返回 nil 表示正常结束（Supervisor 不再重启），返回 error 表示异常
// 退出（Supervisor 按退避策略重启）。
type Runner interface {
	Name() string
	Run(ctx context.Context) error
}

// Oncer 是支持「只跑一轮就退出」的 Runner（对拍/基准/运维手动消化用）。
type Oncer interface {
	RunOnce(ctx context.Context) error
}

// Countered 是带计数器的 Runner，Supervisor 周期汇总其快照打日志。
type Countered interface {
	Counters() *Counters
}

// Counters 是一组并发安全的原子计数器（键在首次使用时创建）。
type Counters struct {
	mu sync.Mutex
	m  map[string]*atomic.Int64
}

func NewCounters() *Counters { return &Counters{m: make(map[string]*atomic.Int64)} }

func (c *Counters) counter(key string) *atomic.Int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if v, ok := c.m[key]; ok {
		return v
	}
	v := &atomic.Int64{}
	c.m[key] = v
	return v
}

// Inc 给 key 加 1。
func (c *Counters) Inc(key string) { c.counter(key).Add(1) }

// Add 给 key 加 delta。
func (c *Counters) Add(key string, delta int64) { c.counter(key).Add(delta) }

// Snapshot 返回当前全部计数的一份拷贝。
func (c *Counters) Snapshot() map[string]int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]int64, len(c.m))
	for k, v := range c.m {
		out[k] = v.Load()
	}
	return out
}

// Supervisor 托管一组 Runner：逐个起 goroutine、panic 隔离、异常退避
// 重启、周期统计日志、ctx 取消后限时等待收尾。
type Supervisor struct {
	log             *slog.Logger
	shutdownTimeout time.Duration
	statsInterval   time.Duration

	mu       sync.Mutex
	runners  []Runner
	deferred []dbx.DeferredEnsure
}

// NewSupervisor 建一个托管器。shutdownTimeout<=0 时用默认 30s。
func NewSupervisor(log *slog.Logger, shutdownTimeout time.Duration) *Supervisor {
	if log == nil {
		log = slog.Default()
	}
	if shutdownTimeout <= 0 {
		shutdownTimeout = 30 * time.Second
	}
	return &Supervisor{
		log:             log,
		shutdownTimeout: shutdownTimeout,
		statsInterval:   60 * time.Second,
	}
}

// Register 登记一个 Runner（Run 之前调用）。
func (s *Supervisor) Register(r Runner) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runners = append(s.runners, r)
}

// RegisterDeferred 登记一项非阻塞启动期 DDL ensure（纯加速索引
// 一类，缺失期间查询最多慢一点）：Run 时在后台 goroutine 串行
// 逐个执行并记耗时，不挡 Runner 注册与启动（FYMS 借鉴③：先起
// 工人、索引后台建；单个索引重建可达分钟级，同步建会让扫库/
// 刮削/探测全停）。RunOnce 时同步跑完再跑一轮（无长驻进程兜底，
// 避免退出打断 CIC 留 invalid 残骸）。执行器与 biz 共用
// dbx.RunDeferredEnsures，横切只许一套。
func (s *Supervisor) RegisterDeferred(name string, fn func(context.Context) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deferred = append(s.deferred, dbx.DeferredEnsure{Name: name, Fn: fn})
}

// DeferredNames 返回已登记的非阻塞 ensure 名（启动日志用）。
func (s *Supervisor) DeferredNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.deferred))
	for _, en := range s.deferred {
		out = append(out, en.Name)
	}
	return out
}

// Names 返回已登记的 Runner 名。
func (s *Supervisor) Names() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.runners))
	for _, r := range s.runners {
		out = append(out, r.Name())
	}
	return out
}

// Run 启动全部 Runner 并阻塞，直到 ctx 取消且全部收尾（或超时）。
// 非阻塞 ensure 在后台 goroutine 串行跑，与 Runner 启动并行、
// 互不等待；ctx 取消后不再启动新项，正在跑的 CIC 随 ctx 中断
// （invalid 残骸由 dbx.EnsureIndex 下次启动识别重建）。
func (s *Supervisor) Run(ctx context.Context) error {
	s.mu.Lock()
	runners := append([]Runner(nil), s.runners...)
	deferred := append([]dbx.DeferredEnsure(nil), s.deferred...)
	s.mu.Unlock()

	go dbx.RunDeferredEnsures(ctx, s.log, "worker", deferred)

	var wg sync.WaitGroup
	for _, r := range runners {
		wg.Add(1)
		go func(r Runner) {
			defer wg.Done()
			s.supervise(ctx, r)
		}(r)
	}

	statsDone := make(chan struct{})
	go s.statsLoop(ctx, statsDone)

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()

	select {
	case <-done:
		close(statsDone)
		return nil
	case <-ctx.Done():
		select {
		case <-done:
		case <-time.After(s.shutdownTimeout):
			s.log.Warn("worker shutdown timeout, some runners still finishing",
				"timeout", s.shutdownTimeout.String())
		}
		close(statsDone)
		return nil
	}
}

// supervise 跑单个 Runner：panic 隔离＋异常退出退避重启。
func (s *Supervisor) supervise(ctx context.Context, r Runner) {
	bo := NewBackoff(time.Second, 5*time.Minute)
	for {
		err := runGuarded(ctx, r)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			s.log.Info("runner finished", "runner", r.Name())
			return
		}
		delay := bo.Next()
		s.log.Error("runner exited with error, restarting after backoff",
			"runner", r.Name(), "error", err, "backoff", delay.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

// runGuarded 调一次 Runner.Run，panic 转 error 返回（带堆栈日志）。
func runGuarded(ctx context.Context, r Runner) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			slog.Default().Error("runner panicked (recovered)",
				"runner", r.Name(), "panic", fmt.Sprint(rec),
				"stack", string(debug.Stack()))
			err = fmt.Errorf("panic: %v", rec)
		}
	}()
	return r.Run(ctx)
}

// RunOnce 对支持 Oncer 的 Runner 各跑一轮（按登记顺序串行）。
// 不支持的 Runner 跳过并记日志。任一轮出错返回该错误（已跑完的不回滚）。
// 非阻塞 ensure 在此同步先跑完：once 模式进程跑完即退出，后台
// goroutine 会被退出打断 CIC 留 invalid 残骸，且对拍口径要求
// 索引就绪后再跑一轮。
func (s *Supervisor) RunOnce(ctx context.Context) error {
	s.mu.Lock()
	runners := append([]Runner(nil), s.runners...)
	deferred := append([]dbx.DeferredEnsure(nil), s.deferred...)
	s.mu.Unlock()
	dbx.RunDeferredEnsures(ctx, s.log, "worker", deferred)
	for _, r := range runners {
		o, ok := r.(Oncer)
		if !ok {
			s.log.Info("runner does not support once mode, skipped", "runner", r.Name())
			continue
		}
		if err := func() (err error) {
			defer func() {
				if rec := recover(); rec != nil {
					err = fmt.Errorf("panic in once run: %v", rec)
				}
			}()
			return o.RunOnce(ctx)
		}(); err != nil {
			return fmt.Errorf("runner %s once run: %w", r.Name(), err)
		}
	}
	return nil
}

func (s *Supervisor) statsLoop(ctx context.Context, done chan struct{}) {
	t := time.NewTicker(s.statsInterval)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-ctx.Done():
			return
		case <-t.C:
			s.mu.Lock()
			runners := append([]Runner(nil), s.runners...)
			s.mu.Unlock()
			for _, r := range runners {
				if c, ok := r.(Countered); ok {
					s.log.Info("worker_stats", "runner", r.Name(),
						"counters", c.Counters().Snapshot())
				}
			}
		}
	}
}
