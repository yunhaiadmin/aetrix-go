package probe

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/safego"
)

// KillGraceSec 是子进程组被 SIGKILL 后等待收尸的宽限（proc_util.KILL_GRACE_SEC）。
const KillGraceSec = 2.0

// Budget 是 proc_util.deadline 的等价物：单条目探测的总预算截止时刻
// ＋子进程超时计数。Python 用线程局部变量携带，Go 显式传递——同一
// 条目的探测全程只在一个 goroutine 上跑，计数无需加锁，但子进程
// 等待可能与放弃逻辑并发触碰，故用原子量。
type Budget struct {
	deadline  time.Time // 零值 = 无总预算
	raw       atomic.Int64
	discarded atomic.Int64
	abandoned atomic.Int64
}

// NewBudget 建一个总预算（d<=0 表示无截止）。
func NewBudget(d time.Duration) *Budget {
	b := &Budget{}
	if d > 0 {
		b.deadline = time.Now().Add(d)
	}
	return b
}

// Remaining 返回距总预算截止的剩余时长；无截止返回 -1。
func (b *Budget) Remaining() time.Duration {
	if b == nil || b.deadline.IsZero() {
		return -1
	}
	return time.Until(b.deadline)
}

// TimeoutCount 返回（未被摘除的）子进程超时次数，
// 对应 proc_util.timeout_count()。
func (b *Budget) TimeoutCount() int64 {
	if b == nil {
		return 0
	}
	return b.raw.Load() - b.discarded.Load()
}

// DiscardTimeouts 摘除 n 次超时计数（proc_util.discard_timeouts，
// L-045 头尾探测超时不计挂载熔断用）。
func (b *Budget) DiscardTimeouts(n int64) {
	if b == nil || n <= 0 {
		return
	}
	b.discarded.Add(n)
}

// Abandoned 返回被放弃收尸的子进程数（proc_util 的 abandoned 计数）。
func (b *Budget) Abandoned() int64 {
	if b == nil {
		return 0
	}
	return b.abandoned.Load()
}

// ErrCallTimeout 对应 proc_util.CallTimeout（守护线程跑同步调用超时）。
var ErrCallTimeout = errors.New("probe: call timeout")

// callWithTimeout 在独立 goroutine 里跑 fn，超时返回 ErrCallTimeout
// 并放弃等待（goroutine 自生自灭，对应 proc_util.call_with_timeout；
// fn 收到派生 ctx，超时即取消，其子进程会被 BoundedRun 整组杀掉）。
func callWithTimeout[T any](ctx context.Context, timeout time.Duration, fn func(ctx context.Context) (T, error)) (T, error) {
	var zero T
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	type res struct {
		v   T
		err error
	}
	done := make(chan res, 1)
	safego.Go(nil, "probe-call-with-timeout", func() {
		r := res{err: errors.New("probe: call panicked")}
		defer func() { done <- r }()
		defer safego.Recover(nil, "probe-call-with-timeout")
		r.v, r.err = fn(cctx)
	})
	select {
	case r := <-done:
		return r.v, r.err
	case <-cctx.Done():
		if errors.Is(cctx.Err(), context.DeadlineExceeded) {
			return zero, ErrCallTimeout
		}
		return zero, cctx.Err()
	}
}

// cmdResult 是 BoundedRun 的产出（对应 subprocess.CompletedProcess
// 的 stdout/stderr/returncode 子集）。
type cmdResult struct {
	Stdout    []byte
	Stderr    []byte
	ReturnErr error // 进程非零退出等（Python 侧 check=False 时不抛，仅记录）
	TimedOut  bool
}

// BoundedRun 跑一个子进程并收全输出，对应 proc_util.bounded_run：
//   - 独立进程组启动（Setpgid），超时 SIGKILL 整组；
//   - 实际超时取 min(自身 timeout, Budget 剩余)，剩余下限 0.05s；
//   - SIGKILL 后再等 KillGraceSec 收尸，收不回计数 abandoned 并放弃
//     等待（后台的 Wait goroutine 自行收尾，不阻塞调用方）。
func BoundedRun(ctx context.Context, b *Budget, argv []string, timeout float64) cmdResult {
	eff := timeout
	if b != nil {
		if rem := b.Remaining(); rem >= 0 {
			if r := rem.Seconds(); r < eff {
				eff = r
			}
		}
	}
	if eff < 0.05 {
		eff = 0.05
	}
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(eff*float64(time.Second)))
	defer cancel()

	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return cmdResult{ReturnErr: err}
	}
	done := make(chan error, 1)
	safego.Go(nil, "probe-cmd-wait", func() {
		var werr error
		defer func() { done <- werr }()
		defer safego.Recover(nil, "probe-cmd-wait")
		werr = cmd.Wait()
	})

	select {
	case err := <-done:
		return cmdResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), ReturnErr: err}
	case <-runCtx.Done():
	}
	// 超时或外层取消：整组 SIGKILL。
	timedOut := errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	select {
	case err := <-done:
		if timedOut && b != nil {
			b.raw.Add(1)
		}
		return cmdResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), ReturnErr: err, TimedOut: timedOut}
	case <-time.After(time.Duration(KillGraceSec * float64(time.Second))):
		if b != nil {
			b.abandoned.Add(1)
			if timedOut {
				b.raw.Add(1)
			}
		}
		return cmdResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), TimedOut: timedOut,
			ReturnErr: errors.New("probe: subprocess abandoned after kill grace")}
	}
}
