package plugins

import (
	"context"
	"log/slog"
	"sort"
	"sync"
	"time"
)

// 本文件移植 cedar backend/plugins/scheduler.py：插件计划任务调度
// （契约四）。核心统一托管触发：插件只登记（interval + 入口），
// 调度器负责到点调用、防重入、失败计数；触发前再查一次启停状态。

// TaskFunc 任务入口：无参、返回值忽略（回 error 仅供调度器记错，
// 对齐 Python 入口抛异常的口径）；插件自开会话。
type TaskFunc func(ctx context.Context) error

type schedTask struct {
	pluginID string
	taskID   string
	interval time.Duration
	fn       TaskFunc
	nextRun  time.Time
	running  bool
}

// Scheduler 插件计划任务调度器。
type Scheduler struct {
	mu             sync.Mutex
	tasks          map[[2]string]*schedTask
	stopCh         chan struct{}
	stopped        chan struct{}
	running        bool
	enabledChecker func(pluginID string) bool
	errorHook      func(pluginID, component string, err error)
	log            *slog.Logger
}

// NewScheduler 构造调度器。
func NewScheduler(log *slog.Logger) *Scheduler {
	if log == nil {
		log = slog.Default()
	}
	return &Scheduler{tasks: map[[2]string]*schedTask{}, log: log}
}

// SetEnabledChecker 宿主注入启停判定。
func (s *Scheduler) SetEnabledChecker(fn func(pluginID string) bool) { s.enabledChecker = fn }

// SetErrorHook 宿主注入错误计数钩子。
func (s *Scheduler) SetErrorHook(fn func(pluginID, component string, err error)) {
	s.errorHook = fn
}

// Register 登记周期任务（interval 下限钳 0.2 秒；run_immediately
// 时首次立即到期）。
func (s *Scheduler) Register(pluginID, taskID string, intervalSeconds float64, fn TaskFunc, runImmediately bool) {
	interval := intervalSeconds
	if interval < 0.2 {
		interval = 0.2
	}
	now := time.Now()
	next := now.Add(time.Duration(interval * float64(time.Second)))
	if runImmediately {
		next = now
	}
	s.mu.Lock()
	s.tasks[[2]string{pluginID, taskID}] = &schedTask{
		pluginID: pluginID, taskID: taskID,
		interval: time.Duration(interval * float64(time.Second)),
		fn:       fn, nextRun: next,
	}
	s.mu.Unlock()
}

// UnregisterPlugin 注销一个插件的全部任务。
func (s *Scheduler) UnregisterPlugin(pluginID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.tasks {
		if k[0] == pluginID {
			delete(s.tasks, k)
		}
	}
}

// RequestRun 把已登记任务的下次运行提前到现在（唤醒语义），返回
// 命中数。taskID 为空表示该插件全部任务。
func (s *Scheduler) RequestRun(pluginID, taskID string) int {
	now := time.Now()
	hit := 0
	s.mu.Lock()
	for k, task := range s.tasks {
		if k[0] == pluginID && (taskID == "" || k[1] == taskID) {
			if task.nextRun.After(now) {
				task.nextRun = now
			}
			hit++
		}
	}
	s.mu.Unlock()
	return hit
}

// Registered 已登记任务的 (plugin_id, task_id) 排序列表。
func (s *Scheduler) Registered() [][2]string {
	s.mu.Lock()
	out := make([][2]string, 0, len(s.tasks))
	for k := range s.tasks {
		out = append(out, k)
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i][0] != out[j][0] {
			return out[i][0] < out[j][0]
		}
		return out[i][1] < out[j][1]
	})
	return out
}

// Start 起调度主循环（重复调用回 false）。
func (s *Scheduler) Start() bool {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return false
	}
	s.running = true
	s.stopCh = make(chan struct{})
	s.stopped = make(chan struct{})
	stopCh, stopped := s.stopCh, s.stopped
	s.mu.Unlock()
	go s.loop(stopCh, stopped)
	return true
}

// Stop 停调度主循环。
func (s *Scheduler) Stop() {
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return
	}
	s.running = false
	close(s.stopCh)
	stopped := s.stopped
	s.mu.Unlock()
	<-stopped
}

func (s *Scheduler) loop(stopCh chan struct{}, stopped chan struct{}) {
	defer close(stopped)
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			func() {
				defer func() { _ = recover() }()
				s.tick()
			}()
		}
	}
}

func (s *Scheduler) tick() {
	now := time.Now()
	var due []*schedTask
	s.mu.Lock()
	for _, task := range s.tasks {
		if task.running || task.nextRun.After(now) {
			continue
		}
		task.running = true
		task.nextRun = now.Add(task.interval)
		due = append(due, task)
	}
	s.mu.Unlock()
	for _, task := range due {
		go s.runOne(task)
	}
}

func (s *Scheduler) runOne(task *schedTask) {
	defer func() {
		s.mu.Lock()
		task.running = false
		s.mu.Unlock()
	}()
	defer func() { _ = recover() }()
	if s.enabledChecker != nil {
		if !s.enabledChecker(task.pluginID) {
			return
		}
	}
	if err := callTask(task.fn); err != nil {
		s.log.Warn("插件任务失败", "plugin", task.pluginID, "task", task.taskID, "error", err)
		if s.errorHook != nil {
			func() {
				defer func() { _ = recover() }()
				s.errorHook(task.pluginID, task.taskID, err)
			}()
		}
	}
}

func callTask(fn TaskFunc) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errFromPanic(r)
		}
	}()
	return fn(context.Background())
}

func errFromPanic(r any) error {
	return &panicError{v: r}
}

type panicError struct{ v any }

func (e *panicError) Error() string {
	if err, ok := e.v.(error); ok {
		return err.Error()
	}
	return "panic"
}
