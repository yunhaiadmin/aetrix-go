// Package fswatcher 是 cedar-stack backend/emby_server/fs_watcher.py
// 的 Go 移植（第 4 步 S3-A4）：用 inotify 递归监听启用库的本机目录，
// 文件事件按库合并、防抖（1s）+ 限流（60s/库）后经 Redis 桥整库
// 入队增量扫描（trigger=fs-event）；监听集合每 15 分钟与库对账
// 自愈。FUSE/网络文件系统按 /proc/self/mountinfo 的 fstype 拒绝
// 监听并降级（原因写进 Status 的 degraded 面）。
//
// 与 Python 的形态差异（跨进程等价，见规格 S3 实现记录）：
//   - Python 的 watchdog Observer 是进程内对象，管理端同进程读
//     watcher_status()；Go 侧 watcher 在 worker 进程、管理端在 biz
//     进程——状态经 Redis 发布跨进程对齐：Runner 把 Status()
//     快照 JSON 以 5 秒节流 SETEX 到 workers.FSWatchStatusKey
//     （TTL 45 秒心跳），biz 的 fs-watch/status 端点读键组装；
//     键缺失/过期＝未运行（见 PublishStatus）。
//   - 入队走 Redis 桥整库四键载荷（worker 角色下 Python 走进程
//     内队列，跨进程等价为桥；与 D-S1-1/D-S1-2 同源）。
//   - inotify 用标准库 syscall 自建递归监听（新建子目录动态加
//     watch），不引第三方依赖。
package fswatcher

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/safego"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/libsrc"
)

const (
	defaultDebounceSec    = 1.0
	defaultMinIntervalSec = 60.0
	maxTriggersPerDrain   = 8
)

// WholeEnqueuer 是整库入队桥（drivechanges.RedisBridge 满足）。
type WholeEnqueuer interface {
	PushScanRequestWhole(ctx context.Context, libraryID int64, trigger string, forceFull bool) (bool, error)
}

// Config 是工人配置。Debounce/MinInterval 可由 env 覆盖
// （FS_EVENT_DEBOUNCE_SEC / FS_EVENT_MIN_INTERVAL_SEC，对拍夹具
// 用小值加速；生产缺省 = Python 常量）。
type Config struct {
	Getenv             func(string) string
	DebounceSec        float64
	MinIntervalSec     float64
	MaxSubdirs         int
	ReconcileIntervalSec float64
	Now                func() float64
}

// ConfigFromEnv 按 Python 常量口径组装（env 解析失败回落缺省、
// 下限钳制与 fs_watcher.py 一致）。
func ConfigFromEnv(getenv func(string) string) Config {
	cfg := Config{
		Getenv:               getenv,
		DebounceSec:          defaultDebounceSec,
		MinIntervalSec:       defaultMinIntervalSec,
		MaxSubdirs:           2000,
		ReconcileIntervalSec: 900,
	}
	if getenv != nil {
		if v := strings.TrimSpace(getenv("FS_WATCH_MAX_SUBDIRS")); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				cfg.MaxSubdirs = n
			}
		}
		if v := strings.TrimSpace(getenv("FS_RECONCILE_INTERVAL_SEC")); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				cfg.ReconcileIntervalSec = float64(n)
			}
		}
		if v := strings.TrimSpace(getenv("FS_EVENT_DEBOUNCE_SEC")); v != "" {
			if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
				cfg.DebounceSec = f
			}
		}
		if v := strings.TrimSpace(getenv("FS_EVENT_MIN_INTERVAL_SEC")); v != "" {
			if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 {
				cfg.MinIntervalSec = f
			}
		}
	}
	if cfg.MaxSubdirs < 100 {
		cfg.MaxSubdirs = 100
	}
	if cfg.ReconcileIntervalSec < 60 {
		cfg.ReconcileIntervalSec = 60
	}
	return cfg
}

// SyncStatus 对应 sync_from_db 的返回。
type SyncStatus struct {
	Watched   int
	Degraded  int
	Dirs      int
	Available bool
}

// Runner 是文件系统监听工人。
type Runner struct {
	pool     *pgxpool.Pool
	enq      WholeEnqueuer
	cfg      Config
	log      *slog.Logger
	counters *workers.Counters
	nowFunc  func() float64

	started time.Time

	syncMu sync.Mutex // _SYNC_LOCK

	mu            sync.Mutex
	running       bool
	syncRunning   bool
	libraryPaths  map[int64][]string
	libOrder      []int64
	watches       map[int64]map[string]struct{}
	degraded      map[int64]string
	pending       map[int64]float64
	pendingOrder  []int64
	lastTrigger   map[int64]float64
	retryAt       map[int64]float64
	lastReconcileAt      float64
	lastReconcileChanged *bool
	lastReconcileSet     bool

	inot *inotifySet

	// 状态发布（biz fs-watch/status 跨进程读）：statusRedis 为 nil
	// 时不发布（cmd/worker 按 REDIS_URL 装配时注入）。
	statusRedis   *workers.RedisMini
	lastStatusPub time.Time
}

// SetStatusRedis 注入状态发布的 Redis 客户端（cmd/worker 装配）。
func (r *Runner) SetStatusRedis(c *workers.RedisMini) { r.statusRedis = c }

// statusPublishTTL 是状态键 TTL：发布节流 5 秒、TTL 45 秒——
// watcher 停跑后最迟 45 秒键过期，biz 端回到「未运行」。
const statusPublishTTL = 45

// PublishStatus 把当前 Status() 快照发布到 Redis（5 秒节流；
// ts 为 wall clock 秒，供读方判新鲜度）。发布失败只记日志：
// 状态面是尽力而为，绝不影响监听主链路。
func (r *Runner) PublishStatus(ctx context.Context) {
	if r.statusRedis == nil {
		return
	}
	now := time.Now()
	r.mu.Lock()
	if now.Sub(r.lastStatusPub) < 5*time.Second {
		r.mu.Unlock()
		return
	}
	r.lastStatusPub = now
	r.mu.Unlock()
	snap := r.Status()
	snap["ts"] = now.Unix()
	raw, err := json.Marshal(snap)
	if err != nil {
		return
	}
	if err := r.statusRedis.SetEX(ctx, workers.FSWatchStatusKey, string(raw), statusPublishTTL); err != nil {
		r.log.Warn("fs-watch: 状态发布失败", "error", err)
	}
}

// New 建工人。
func New(pool *pgxpool.Pool, enq WholeEnqueuer, cfg Config, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	if cfg.DebounceSec <= 0 {
		cfg.DebounceSec = defaultDebounceSec
	}
	if cfg.MaxSubdirs <= 0 {
		cfg.MaxSubdirs = 2000
	}
	if cfg.ReconcileIntervalSec <= 0 {
		cfg.ReconcileIntervalSec = 900
	}
	r := &Runner{
		pool: pool, enq: enq, cfg: cfg,
		log:          log.With("runner", "fs_watcher"),
		counters:     workers.NewCounters(),
		started:      time.Now(),
		libraryPaths: map[int64][]string{},
		watches:      map[int64]map[string]struct{}{},
		degraded:     map[int64]string{},
		pending:      map[int64]float64{},
		lastTrigger:  map[int64]float64{},
		retryAt:      map[int64]float64{},
	}
	if cfg.Now != nil {
		r.nowFunc = cfg.Now
	} else {
		r.nowFunc = func() float64 { return time.Since(r.started).Seconds() }
	}
	return r
}

func (r *Runner) Name() string { return "fs_watcher" }

// Counters 是框架计数面（events/triggers/coalesced/errors）。
func (r *Runner) Counters() *workers.Counters { return r.counters }

func (r *Runner) now() float64 { return r.nowFunc() }

// ---- 配置小口（system_configs 直查，与 changewatcher 同口径） ----

func (r *Runner) getConfig(ctx context.Context, key, def string) (string, error) {
	var v *string
	err := r.pool.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = $1`, key).Scan(&v)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return def, nil
		}
		return "", err
	}
	if v == nil {
		return def, nil
	}
	return *v, nil
}

func (r *Runner) setConfig(ctx context.Context, key, value string) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO system_configs (key, value) VALUES ($1, $2)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, key, value)
	return err
}

func (r *Runner) configExists(ctx context.Context, key string) (bool, error) {
	var n int
	err := r.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM system_configs WHERE key = $1`, key).Scan(&n)
	return n > 0, err
}

func (r *Runner) resolveExcluded(ctx context.Context) ([]int64, error) {
	get := func(key, def string) (string, error) { return r.getConfig(ctx, key, def) }
	set := func(key, value string) error { return r.setConfig(ctx, key, value) }
	exists := func(key string) (bool, error) { return r.configExists(ctx, key) }
	enabledIDs := func() ([]int64, error) { return libsrc.EnabledLibraryIDs(ctx, r.pool) }
	return libsrc.ResolveExcluded(ctx, get, set, exists, enabledIDs)
}

// localPathsForLibrary 对应 local_paths_for_library（fs_watcher
// 口径：新表分支不验目录存在性）。
func (r *Runner) localPathsForLibrary(ctx context.Context, lib libsrc.Library) []string {
	rows, hasRows := libsrc.NewTableRows(ctx, r.pool, lib.ID)
	if hasRows {
		var out []string
		seen := map[string]bool{}
		for _, row := range rows {
			if row.MountID != nil || !row.IsEnabled {
				continue
			}
			sub := row.SubPath
			if !strings.HasPrefix(sub, "/") {
				continue
			}
			p := strings.TrimRight(sub, "/")
			if p == "" {
				p = "/"
			}
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
		return out
	}
	var out []string
	seen := map[string]bool{}
	for _, raw := range libsrc.SplitLibraryPaths(lib.Paths) {
		if _, _, ok := libsrc.ParseMountPath(raw); ok {
			continue
		}
		if !strings.HasPrefix(raw, "/") {
			continue
		}
		p := strings.TrimRight(raw, "/")
		if p == "" {
			p = "/"
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// SyncFromDB 对应 sync_from_db（串行）。
func (r *Runner) SyncFromDB(ctx context.Context) SyncStatus {
	r.syncMu.Lock()
	defer r.syncMu.Unlock()
	return r.syncFromDB(ctx)
}

func (r *Runner) syncFromDB(ctx context.Context) SyncStatus {
	status := SyncStatus{Available: true}
	excludedList, err := r.resolveExcluded(ctx)
	if err != nil {
		r.log.Warn("fs-watch: 读取排除清单失败，沿用当前监听", "error", err)
		return status
	}
	excluded := map[int64]bool{}
	for _, id := range excludedList {
		excluded[id] = true
	}
	libs, err := libsrc.EnabledLibraries(ctx, r.pool)
	if err != nil {
		r.log.Warn("fs-watch: 读取媒体库列表失败，沿用当前监听", "error", err)
		return status
	}
	wanted := map[int64][]string{}
	var wantedOrder []int64
	for _, lib := range libs {
		if lib.FsWatch != nil && !*lib.FsWatch {
			continue
		}
		if excluded[lib.ID] {
			continue
		}
		wanted[lib.ID] = r.localPathsForLibrary(ctx, lib)
		wantedOrder = append(wantedOrder, lib.ID)
	}
	// 移除不在 wanted 的库
	r.mu.Lock()
	var currentIDs []int64
	for id := range r.libraryPaths {
		currentIDs = append(currentIDs, id)
	}
	r.mu.Unlock()
	for _, libID := range currentIDs {
		if _, ok := wanted[libID]; ok {
			continue
		}
		r.removeWatches(libID)
		r.mu.Lock()
		delete(r.libraryPaths, libID)
		delete(r.degraded, libID)
		for i, id := range r.libOrder {
			if id == libID {
				r.libOrder = append(r.libOrder[:i], r.libOrder[i+1:]...)
				break
			}
		}
		r.mu.Unlock()
	}
	for _, libID := range wantedOrder {
		paths := wanted[libID]
		if len(paths) == 0 {
			continue
		}
		r.mu.Lock()
		if _, ok := r.libraryPaths[libID]; !ok {
			r.libOrder = append(r.libOrder, libID)
		}
		r.libraryPaths[libID] = paths
		r.mu.Unlock()
		status.Dirs += len(paths)
		r.watchNow(libID, paths)
	}
	r.mu.Lock()
	status.Watched = len(r.watches)
	status.Degraded = len(r.degraded)
	r.mu.Unlock()
	return status
}

// watchNow 对应 _watch_now。
func (r *Runner) watchNow(libID int64, paths []string) {
	r.removeWatches(libID)
	r.mu.Lock()
	delete(r.degraded, libID)
	running := r.running
	r.mu.Unlock()
	if !running {
		r.mu.Lock()
		r.degraded[libID] = "监听器已停止"
		r.mu.Unlock()
		return
	}
	var reasons []string
	watched := 0
	for _, p := range paths {
		ok, why := isWatchable(p)
		if !ok {
			reasons = append(reasons, p+"："+why)
			continue
		}
		if n := countSubdirsCapped(p, r.cfg.MaxSubdirs+1); n > r.cfg.MaxSubdirs {
			reasons = append(reasons, p+"：子目录过多（>"+strconv.Itoa(r.cfg.MaxSubdirs)+"），已降级为定时扫描")
			continue
		}
		if err := r.inot.addTree(r, libID, p); err != nil {
			reasons = append(reasons, p+"：监听失败（"+err.Error()+"）")
			continue
		}
		watched++
		r.mu.Lock()
		if r.watches[libID] == nil {
			r.watches[libID] = map[string]struct{}{}
		}
		r.watches[libID][p] = struct{}{}
		r.mu.Unlock()
	}
	if len(reasons) > 0 {
		if len(reasons) > 3 {
			reasons = reasons[:3]
		}
		r.mu.Lock()
		r.degraded[libID] = strings.Join(reasons, "；")
		r.mu.Unlock()
		r.log.Warn("fs-watch: 部分目录监听失败，已降级为定时扫描",
			"library_id", libID, "reason", strings.Join(reasons, "；"))
	}
}

func (r *Runner) removeWatches(libID int64) {
	if r.inot != nil {
		r.inot.removeLib(libID)
	}
	r.mu.Lock()
	delete(r.watches, libID)
	r.mu.Unlock()
}

// expectedLibraries 对应 _expected_libraries。
func (r *Runner) expectedLibraries(ctx context.Context) (map[int64][]string, error) {
	excludedList, err := r.resolveExcluded(ctx)
	if err != nil {
		return nil, err
	}
	excluded := map[int64]bool{}
	for _, id := range excludedList {
		excluded[id] = true
	}
	libs, err := libsrc.EnabledLibraries(ctx, r.pool)
	if err != nil {
		return nil, err
	}
	wanted := map[int64][]string{}
	for _, lib := range libs {
		if lib.FsWatch != nil && !*lib.FsWatch {
			continue
		}
		if excluded[lib.ID] {
			continue
		}
		paths := r.localPathsForLibrary(ctx, lib)
		if len(paths) == 0 {
			continue
		}
		wanted[lib.ID] = paths
	}
	return wanted, nil
}

// ReconcileOnce 对应 _reconcile_once。
func (r *Runner) ReconcileOnce(ctx context.Context) bool {
	now := r.now()
	r.mu.Lock()
	r.lastReconcileAt = now
	r.lastReconcileSet = true
	r.mu.Unlock()
	wanted, err := r.expectedLibraries(ctx)
	if err != nil {
		r.log.Debug("fs-watch: 对账读库失败，下轮重试", "error", err)
		r.mu.Lock()
		r.lastReconcileChanged = nil
		r.mu.Unlock()
		return false
	}
	r.mu.Lock()
	current := make(map[int64][]string, len(r.libraryPaths))
	for id, paths := range r.libraryPaths {
		current[id] = append([]string{}, paths...)
	}
	r.mu.Unlock()
	if pathsMapEqual(current, wanted) {
		r.mu.Lock()
		f := false
		r.lastReconcileChanged = &f
		r.mu.Unlock()
		return false
	}
	r.mu.Lock()
	t := true
	r.lastReconcileChanged = &t
	r.mu.Unlock()
	r.log.Info("fs-watch: 对账发现差异，重建监听")
	r.SyncFromDB(ctx)
	return true
}

func pathsMapEqual(a, b map[int64][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if av[i] != bv[i] {
				return false
			}
		}
	}
	return true
}

// triggerScan 对应 _trigger_scan。
func (r *Runner) triggerScan(ctx context.Context, libID int64) {
	now := r.now()
	r.mu.Lock()
	last := r.lastTrigger[libID]
	if now-last < r.cfg.MinIntervalSec {
		r.counters.Inc("coalesced")
		r.retryAt[libID] = last + r.cfg.MinIntervalSec
		r.mu.Unlock()
		return
	}
	r.lastTrigger[libID] = now
	r.mu.Unlock()

	lib, err := libsrc.LoadLibrary(ctx, r.pool, libID)
	if err != nil || lib == nil || !lib.IsEnabled ||
		(lib.FsWatch != nil && !*lib.FsWatch) {
		r.mu.Lock()
		delete(r.retryAt, libID)
		r.mu.Unlock()
		return
	}
	if r.enq == nil {
		r.counters.Inc("errors")
		return
	}
	if _, err := r.enq.PushScanRequestWhole(ctx, libID, "fs-event", false); err != nil {
		r.counters.Inc("errors")
		r.log.Warn("fs-watch: 触发扫描失败", "library_id", libID, "error", err)
		return
	}
	r.counters.Inc("triggers")
	r.mu.Lock()
	delete(r.retryAt, libID)
	r.mu.Unlock()
}

// DrainOnce 是 _drain_loop 的一拍（对账判定 + 到期 pending 触发 +
// 到期 retries 补发）。
func (r *Runner) DrainOnce(ctx context.Context) {
	now := r.now()
	r.mu.Lock()
	lastRec := r.lastReconcileAt
	if !r.lastReconcileSet {
		lastRec = now
		r.lastReconcileAt = now
		r.lastReconcileSet = true
	}
	r.mu.Unlock()
	if now-lastRec >= r.cfg.ReconcileIntervalSec {
		r.mu.Lock()
		r.lastReconcileAt = now
		r.mu.Unlock()
		r.ReconcileOnce(ctx)
		now = r.now()
	}
	r.mu.Lock()
	var ready []int64
	var keptOrder []int64
	for _, libID := range r.pendingOrder {
		seen, ok := r.pending[libID]
		if !ok {
			continue
		}
		if now-seen >= r.cfg.DebounceSec {
			delete(r.pending, libID)
			ready = append(ready, libID)
		} else {
			keptOrder = append(keptOrder, libID)
		}
	}
	r.pendingOrder = keptOrder
	r.mu.Unlock()
	if len(ready) > maxTriggersPerDrain {
		ready = ready[:maxTriggersPerDrain]
	}
	for _, libID := range ready {
		r.triggerScan(ctx, libID)
	}
	r.mu.Lock()
	var due []int64
	for libID, at := range r.retryAt {
		if now >= at {
			due = append(due, libID)
		}
	}
	r.mu.Unlock()
	sort.Slice(due, func(i, j int) bool { return due[i] < due[j] })
	if len(due) > maxTriggersPerDrain {
		due = due[:maxTriggersPerDrain]
	}
	for _, libID := range due {
		r.triggerScan(ctx, libID)
	}
	// 每拍顺手发布状态快照（内部 5 秒节流），供 biz 状态端点读。
	r.PublishStatus(ctx)
}

// onFileEvent 是 inotify 事件的记账入口（_CoalescingHandler.
func (r *Runner) onFileEvent(fullPath string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, libID := range r.libOrder {
		paths := r.libraryPaths[libID]
		for _, p := range paths {
			if strings.HasPrefix(fullPath, strings.TrimRight(p, "/")+"/") {
				if _, ok := r.pending[libID]; !ok {
					r.pendingOrder = append(r.pendingOrder, libID)
				}
				r.pending[libID] = r.now()
				r.counters.Inc("events")
				return
			}
		}
	}
}

// Status 对应 watcher_status（进程内口径）。
func (r *Runner) Status() map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	watched := make([]int64, 0, len(r.watches))
	for id := range r.watches {
		watched = append(watched, id)
	}
	sort.Slice(watched, func(i, j int) bool { return watched[i] < watched[j] })
	degraded := map[string]string{}
	for id, reason := range r.degraded {
		degraded[strconv.FormatInt(id, 10)] = reason
	}
	retries := make([]int64, 0, len(r.retryAt))
	for id := range r.retryAt {
		retries = append(retries, id)
	}
	sort.Slice(retries, func(i, j int) bool { return retries[i] < retries[j] })
	var lastAt any
	var lastChanged any
	if r.lastReconcileSet {
		lastAt = r.lastReconcileAt
	}
	if r.lastReconcileChanged != nil {
		lastChanged = *r.lastReconcileChanged
	}
	return map[string]any{
		"available":              true,
		"running":                r.running,
		"sync_running":           r.syncRunning,
		"debounce_sec":           r.cfg.DebounceSec,
		"min_interval_sec":       r.cfg.MinIntervalSec,
		"reconcile_interval_sec": r.cfg.ReconcileIntervalSec,
		"last_reconcile_at":      lastAt,
		"last_reconcile_changed": lastChanged,
		"watched_libraries":      watched,
		"degraded":               degraded,
		"pending_retries":        retries,
		"stats": r.counters.Snapshot(),
	}
}

// Run 守护：起 inotify + 后台初始同步 + drain 循环（周期 =
// debounce）。ctx 取消时清全部状态（stop_fs_watcher 口径）。
func (r *Runner) Run(ctx context.Context) error {
	inot, err := newInotifySet()
	if err != nil {
		r.log.Warn("fs-watch: 启动监听失败，已降级为定时扫描", "error", err)
	} else {
		r.inot = inot
	}
	r.mu.Lock()
	r.running = r.inot != nil
	r.mu.Unlock()
	if r.inot != nil {
		safego.Go(r.log, "fs-watcher-inotify", func() { r.inot.readLoop(r) })
	}
	r.mu.Lock()
	r.syncRunning = true
	r.mu.Unlock()
	safego.Go(r.log, "fs-watcher-initial-sync", func() {
		r.runInitialSync(func() SyncStatus { return r.SyncFromDB(ctx) })
	})
	// 对账起点（_drain_loop 的 last_reconcile 初值 = 循环开始时刻）
	r.mu.Lock()
	r.lastReconcileAt = r.now()
	r.lastReconcileSet = true
	r.mu.Unlock()

	interval := time.Duration(r.cfg.DebounceSec * float64(time.Second))
	if interval < 10*time.Millisecond {
		interval = 10 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	defer r.stopAll()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			r.DrainOnce(ctx)
		}
	}
}

// runInitialSync 执行初始同步并保证 syncRunning 必清：syncFn panic
// 时 defer 先清标记再让 panic 冒泡到 safego recover，否则
// sync_running 永久为 true、状态面误报同步中。
func (r *Runner) runInitialSync(syncFn func() SyncStatus) {
	defer func() {
		r.mu.Lock()
		r.syncRunning = false
		r.mu.Unlock()
	}()
	status := syncFn()
	r.log.Info("fs-watch: 初始同步完成",
		"watched", status.Watched, "dirs", status.Dirs, "degraded", status.Degraded)
}

// RunOnce 跑一次同步 + 一拍 drain（框架 Oncer；不启 inotify 时
// watchNow 会把库标记为「监听器已停止」降级，与 Python 在
// observer 已停时 sync 的口径一致）。
func (r *Runner) RunOnce(ctx context.Context) error {
	r.SyncFromDB(ctx)
	r.DrainOnce(ctx)
	return nil
}

func (r *Runner) stopAll() {
	if r.inot != nil {
		r.inot.close()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.running = false
	r.syncRunning = false
	r.watches = map[int64]map[string]struct{}{}
	r.libraryPaths = map[int64][]string{}
	r.libOrder = nil
	r.degraded = map[int64]string{}
	r.pending = map[int64]float64{}
	r.pendingOrder = nil
	r.retryAt = map[int64]float64{}
	r.inot = nil
}
