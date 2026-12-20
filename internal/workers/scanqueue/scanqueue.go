// Package scanqueue 是 scan_queue.py + scan_queue_redis.py 的 Go 移植
// （Go 迁移第 4 步 S4）：Redis 三键桥的消费端 + 进程内调度器。
//
// 跨进程契约（与 Python 生产者/消费者逐字对齐）：
//   - aetrix:scan:queue（list）：待消费载荷 JSON
//     {library_id, trigger, force_full, enqueued_at[, limit_prefixes,
//     targeted]}（后两键是 S1 桥的扩展，本消费者真正生效 → D-S1-1/
//     D-S1-2 在此结案）；
//   - aetrix:scan:processing（list）：BLMOVE 搬入的在途载荷，完成/
//     取消才 ACK（LREM 1 + SREM dedup）；
//   - aetrix:scan:dedup（set）：library_id 去重标记。
//
// 进程内调度（scan_queue.py 口径）：全局并行 EMBY_SCAN_MAX_PARALLEL
// （默认 2，钳 1–8）；同挂载串行（EMBY_SCAN_MOUNT_SERIAL 默认开）；
// 同库任务合并（QUEUED 并入快照、RUNNING 登记补扫，补扫连续失败
// 5 次死信）；进度 flusher 按 PROGRESS_COLUMN_KEYS 写
// Library.scan_progress（EMBY_SCAN_PROGRESS_FLUSH 默认 2s）。
//
// 与 Python 的已知差异见规格 §5.2 的 D-S4 清单（通知钩子未移植、
// cancel/API 读面仍在 Python 进程等）。
package scanqueue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/scan"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/drivechanges"
)

// Config 是 scan_queue 的 env 口径集合。
type Config struct {
	QueueEnabled  bool          // EMBY_SCAN_QUEUE（默认开）
	MaxParallel   int           // EMBY_SCAN_MAX_PARALLEL（默认 2，钳 1–8）
	MountSerial   bool          // EMBY_SCAN_MOUNT_SERIAL（默认开）
	HistorySize   int           // EMBY_SCAN_QUEUE_HISTORY（默认 12，钳 0–50）
	ProgressFlush time.Duration // EMBY_SCAN_PROGRESS_FLUSH（默认 2s，下限 0.5s）
	// StallTimeout 无进展看门狗（EMBY_SCAN_STALL_TIMEOUT_SEC，
	// 默认 1800 秒；0=关，正值钳 60–86400）。任何阶段真实产出
	// 长时间不动就取消本轮 ctx 并把流水落 interrupted——首版
	// 看门狗对 cleanup 阶段整体豁免，清理段僵死 6 小时无人管
	// （run 1604）；初版无看门狗时一轮 walk 僵死能挂 307 分钟
	// 直到人工重启 worker（run 1598）。
	StallTimeout time.Duration
}

// ConfigFromEnv 读配置。
func ConfigFromEnv(cfg *config.Config) Config {
	maxP := cfg.GetInt("EMBY_SCAN_MAX_PARALLEL", 2)
	if maxP < 1 {
		maxP = 1
	}
	if maxP > 8 {
		maxP = 8
	}
	hist := cfg.GetInt("EMBY_SCAN_QUEUE_HISTORY", 12)
	if hist < 0 {
		hist = 0
	}
	if hist > 50 {
		hist = 50
	}
	flush := 2 * time.Second
	if raw := strings.TrimSpace(cfg.Get("EMBY_SCAN_PROGRESS_FLUSH", "")); raw != "" {
		if f, err := strconv.ParseFloat(raw, 64); err == nil && f > 0 {
			flush = time.Duration(f * float64(time.Second))
		}
	}
	if flush < 500*time.Millisecond {
		flush = 500 * time.Millisecond
	}
	stallSec := cfg.GetInt("EMBY_SCAN_STALL_TIMEOUT_SEC", 1800)
	if stallSec < 0 {
		stallSec = 0
	}
	if stallSec > 0 && stallSec < 60 {
		stallSec = 60
	}
	if stallSec > 86400 {
		stallSec = 86400
	}
	return Config{
		QueueEnabled:  flag(cfg.Get("EMBY_SCAN_QUEUE", ""), true),
		MaxParallel:   maxP,
		MountSerial:   flag(cfg.Get("EMBY_SCAN_MOUNT_SERIAL", ""), true),
		HistorySize:   hist,
		ProgressFlush: flush,
		StallTimeout:  time.Duration(stallSec) * time.Second,
	}
}

func flag(raw string, def bool) bool {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return def
	}
	return raw != "0" && raw != "false" && raw != "no" && raw != "off"
}

// payload 是队列载荷（与桥/生产者逐字对齐）。
type payload struct {
	LibraryID     int64    `json:"library_id"`
	Trigger       string   `json:"trigger"`
	ForceFull     bool     `json:"force_full"`
	EnqueuedAt    float64  `json:"enqueued_at"`
	LimitPrefixes []string `json:"limit_prefixes"`
	Targeted      bool     `json:"targeted"`
	// ScrapePolicy 是 S5a 的载荷扩展：管理端库级重刮（rescrape）
	// 的本轮 policy 覆盖，缺省空 = 用库配置。
	ScrapePolicy string `json:"scrape_policy,omitempty"`
}

// task 是一条进程内扫描任务（QUEUED 或 RUNNING）。
type task struct {
	libID   int64
	snap    *scan.Snapshot
	trigger string
	raws    []string
	state   string // queued / running
	started time.Time
	prog    *progressState

	pendingRescan *rescanReq
}

type rescanReq struct {
	snap    *scan.Snapshot
	trigger string
	raws    []string
}

// progressState 是 flusher 的数据源（OnProgress 回调写入）。
type progressState struct {
	mu             sync.Mutex
	phase          string
	phaseChangedAt time.Time
	startedAt      time.Time
	enumerated     int64
	processed      int64
	current        string
	// lastProgressAt 最近一次「真实产出发生变化」的时刻，
	// 无进展看门狗的判定基准（见 update）。
	lastProgressAt time.Time
	// activity 真实产出总量（scan.ScanStats.ActivityCount）。
	activity int64
}

func (p *progressState) update(phase string, stats *scan.ScanStats) {
	en, pr, cur := stats.ProgressSnapshot()
	act := stats.ActivityCount()
	p.mu.Lock()
	defer p.mu.Unlock()
	if phase != "" && phase != p.phase {
		p.phase = phase
		p.phaseChangedAt = time.Now()
	}
	// 进展只认真实产出变化：阶段切换本身不是产出。旧口径阶段
	// 切换也刷 lastProgressAt、且看门狗对 cleanup 阶段整体
	// 豁免——清理段僵死 6 小时无人管（run 1604）。现在清理段
	// 靠 cleanup_walked 心跳证明在动，任何阶段无产出超时都
	// 会被看门狗中断。
	if act != p.activity {
		p.activity = act
		p.lastProgressAt = time.Now()
	}
	p.enumerated = en
	p.processed = pr
	p.current = cur
}

// historyEntry 是一条已完成任务记录（进程内保留，供日志/巡检）。
type historyEntry struct {
	LibraryID  int64
	Trigger    string
	Status     string // success / partial / failed
	Error      string
	StartedAt  time.Time
	FinishedAt time.Time
}

// Runner 是 scanqueue 的长运行体（消费 + 调度 + 进度刷写）。
type Runner struct {
	cfg     Config
	store   *scan.Store
	pool    *pgxpool.Pool
	redis   *workers.RedisMini
	scanner *scan.Scanner
	log     *slog.Logger

	counters *workers.Counters

	mu             sync.Mutex
	queued         []*task
	running        map[int64]*task
	byLibrary      map[int64]*task // queued + running 索引（合并用）
	rescanFailures map[int64]int
	history        []historyEntry

	enqueueCh chan *task
	doneCh    chan *task
	wakeCh    chan struct{}

	runCtx context.Context

	// OnScanSuccess 扫描成功（result=success）后的钩子（可空）：
	// 对齐 Python scan_queue 在任务成功收尾时调
	// proactive.maybe_sync_store_arrivals（求片到货联动扫尾）。
	// 由装配侧注入，钩子自己负责异步与异常隔离。
	OnScanSuccess func(ctx context.Context)

	// OnLibraryScanned 是新片入库播报钩子（可空，S4 接线）：
	// 对齐 Python scan_queue 在 result∈(success, partial) 时调
	// new_media_notify.maybe_notify_new_media(library_id,
	// library_name, started_at, added_count)。result 与库名在
	// 扫描收尾后回读 emby_libraries（与 Python 读 library 行同
	// 口径）；钩子内部起 goroutine，异常不拖扫描收尾。
	OnLibraryScanned func(ctx context.Context, libraryID int64, libraryName string, startedAt time.Time, addedCount int64)

	// stallTick 看门狗巡检间隔（0 = 默认 15 秒；测试注入小值）。
	stallTick time.Duration
}

// stallTickOrDefault 看门狗巡检间隔。
func (r *Runner) stallTickOrDefault() time.Duration {
	if r.stallTick > 0 {
		return r.stallTick
	}
	return 15 * time.Second
}

// New 建 Runner。redis 为 nil 时消费端不工作（Run 直接报错返回，
// 由 Supervisor 退避重启并打日志——不静默吞任务）。
func New(cfg Config, store *scan.Store, pool *pgxpool.Pool, redis *workers.RedisMini, scanner *scan.Scanner, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	r := &Runner{
		cfg: cfg, store: store, pool: pool, redis: redis, scanner: scanner,
		log: log, counters: workers.NewCounters(),
		running: map[int64]*task{}, byLibrary: map[int64]*task{},
		rescanFailures: map[int64]int{},
		enqueueCh:      make(chan *task, 64),
		doneCh:         make(chan *task, 64),
		wakeCh:         make(chan struct{}, 1),
	}
	scanner.OnProgress = r.onProgress
	return r
}

// Name 实现 workers.Runner。
func (r *Runner) Name() string { return "scanqueue" }

// Counters 实现 workers.Countered。
func (r *Runner) Counters() *workers.Counters { return r.counters }

// Run 主循环：恢复在途队列 → 起消费/刷写 goroutine → 调度循环。
func (r *Runner) Run(ctx context.Context) error {
	r.runCtx = ctx
	if !r.cfg.QueueEnabled {
		r.log.Info("scanqueue: EMBY_SCAN_QUEUE 关闭，消费端不启动")
		<-ctx.Done()
		return nil
	}
	if r.redis == nil {
		return errors.New("scanqueue: Redis 未配置，消费端无法工作")
	}
	if err := r.recoverProcessing(ctx); err != nil {
		r.log.Warn("scanqueue: 恢复在途队列失败（继续启动）", "err", err)
	}
	go r.consumeLoop(ctx)
	go r.flushLoop(ctx)
	for {
		select {
		case <-ctx.Done():
			return nil
		case t := <-r.enqueueCh:
			r.enqueue(t)
			r.dispatch()
		case t := <-r.doneCh:
			r.finishTask(t)
			r.dispatch()
		case <-r.wakeCh:
			r.dispatch()
		}
	}
}

// recoverProcessing 启动前把 processing 逐个搬回 queue 尾
// （recover_processing_queue）。
func (r *Runner) recoverProcessing(ctx context.Context) error {
	for {
		_, ok, err := r.redis.RPopLPush(ctx, drivechanges.ScanProcessingKey, drivechanges.ScanQueueKey)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		r.counters.Inc("recovered")
	}
}

// consumeLoop BLMOVE 消费循环（worker.py 的 _redis_consumer_loop）。
func (r *Runner) consumeLoop(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		raw, ok, err := r.redis.BLMove(ctx, drivechanges.ScanQueueKey, drivechanges.ScanProcessingKey, 5)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			r.log.Warn("scanqueue: BLMOVE 失败", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
			continue
		}
		if !ok {
			continue
		}
		t, err := r.taskFromPayload(ctx, raw)
		if err != nil {
			// 库不存在/载荷坏：ACK 跳过（Python 口径）。同时尽量带出
			// 载荷里的 library_id 做 SREM：否则 dedup 标记会残留到
			// EXPIRE（1 小时），期间该库的手动/自动扫描全被当成
			// 「已在队列」而静默跳过。
			r.skipBadPayload(ctx, raw, err)
			continue
		}
		if t == nil {
			r.skipBadPayload(ctx, raw, nil)
			continue
		}
		select {
		case r.enqueueCh <- t:
		case <-ctx.Done():
			return
		}
	}
}

// skipBadPayload 处理坏载荷/库缺失：记日志、ACK 丢弃，并把载荷里
// 能解析出的 library_id 一并 SREM 清掉 dedup 标记（防止锁 1 小时）。
func (r *Runner) skipBadPayload(ctx context.Context, raw string, cause error) {
	libID := payloadLibraryID(raw)
	if cause != nil {
		r.log.Warn("scanqueue: 载荷跳过并 ACK", "err", cause, "library_id", libID)
	}
	r.ack(ctx, []string{raw}, libID)
}

// payloadLibraryID 从原始载荷里尽力取出 library_id，供坏载荷 ACK
// 时清理 dedup 标记。兼容 JSON 整数与历史上被序列化成数字串的
// {"library_id": "14"} 形态；取不到/非法回 0（ack 不碰 dedup）。
func payloadLibraryID(raw string) int64 {
	var probe struct {
		LibraryID json.RawMessage `json:"library_id"`
	}
	if err := json.Unmarshal([]byte(raw), &probe); err != nil || len(probe.LibraryID) == 0 {
		return 0
	}
	text := strings.TrimSpace(string(probe.LibraryID))
	if text == "" || text == "null" {
		return 0
	}
	if text[0] == '"' {
		var s string
		if err := json.Unmarshal(probe.LibraryID, &s); err != nil {
			return 0
		}
		text = strings.TrimSpace(s)
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// taskFromPayload 载荷 → 任务（入队时刻拍快照，enqueue_local 口径）。
func (r *Runner) taskFromPayload(ctx context.Context, raw string) (*task, error) {
	var p payload
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return nil, fmt.Errorf("载荷 JSON 坏: %w", err)
	}
	if p.LibraryID <= 0 {
		return nil, fmt.Errorf("载荷 library_id 非法: %d", p.LibraryID)
	}
	lib, err := r.store.LoadLibrary(ctx, r.pool, p.LibraryID)
	if err != nil {
		return nil, err
	}
	if lib == nil {
		return nil, fmt.Errorf("库 %d 不存在", p.LibraryID)
	}
	snap := scan.SnapshotOf(lib, p.ForceFull)
	if p.ScrapePolicy != "" {
		snap.ScrapePolicy = scan.NormalizeScrapePolicy(p.ScrapePolicy)
	}
	if p.Targeted || len(p.LimitPrefixes) > 0 {
		snap.Targeted = true
		snap.LimitPrefixes = p.LimitPrefixes
	}
	return &task{
		libID: p.LibraryID, snap: snap,
		trigger: scan.NormalizeTrigger(p.Trigger),
		raws:    []string{raw}, state: "queued",
		prog: &progressState{phase: "enumerating", phaseChangedAt: time.Now(), lastProgressAt: time.Now()},
	}, nil
}

// enqueue 合并入队（scan_queue.enqueue_local 的合并口径）。
func (r *Runner) enqueue(t *task) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, ok := r.byLibrary[t.libID]; ok {
		if existing.state == "queued" {
			mergeSnapshots(existing.snap, t.snap)
			existing.raws = append(existing.raws, t.raws...)
			r.counters.Inc("merged_queued")
			return
		}
		// RUNNING：登记/合并补扫。
		if existing.pendingRescan == nil {
			existing.pendingRescan = &rescanReq{snap: t.snap, trigger: t.trigger, raws: t.raws}
		} else {
			mergeSnapshots(existing.pendingRescan.snap, t.snap)
			existing.pendingRescan.raws = append(existing.pendingRescan.raws, t.raws...)
		}
		r.counters.Inc("merged_rescan")
		return
	}
	r.queued = append(r.queued, t)
	r.byLibrary[t.libID] = t
}

// mergeSnapshots 快照合并：整库是超集、定向前缀并集、force_full 只升。
func mergeSnapshots(dst, src *scan.Snapshot) {
	if src.ForceFull {
		dst.ForceFull = true
	}
	// S5a：scrape_policy 先到先得（对齐 Redis dedup 的先入队优先）：
	// dst 未设（空）时取 src 的，已设则保留。
	if dst.ScrapePolicy == "" && src.ScrapePolicy != "" {
		dst.ScrapePolicy = src.ScrapePolicy
	}
	if !src.Targeted {
		dst.Targeted = false
		dst.LimitPrefixes = nil
		return
	}
	if !dst.Targeted {
		return // dst 已是整库，超集
	}
	seen := map[string]bool{}
	for _, p := range dst.LimitPrefixes {
		seen[p] = true
	}
	for _, p := range src.LimitPrefixes {
		if !seen[p] {
			dst.LimitPrefixes = append(dst.LimitPrefixes, p)
		}
	}
}

// prefixesCovered scope 是否覆盖 prefixes（带 "/" 边界）。
func prefixesCovered(scope *scan.Snapshot, prefixes []string) bool {
	if scope == nil || !scope.Targeted {
		return true
	}
	for _, want := range prefixes {
		covered := false
		for _, have := range scope.LimitPrefixes {
			if want == have || strings.HasPrefix(want, strings.TrimSuffix(have, "/")+"/") {
				covered = true
				break
			}
		}
		if !covered {
			return false
		}
	}
	return true
}

// dispatch 派发可运行任务（_pick_locked + _dispatch_locked）。
func (r *Runner) dispatch() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for len(r.running) < r.cfg.MaxParallel {
		idx := -1
		for i, t := range r.queued {
			if r.cfg.MountSerial && r.mountBlockedLocked(t) {
				continue
			}
			idx = i
			break
		}
		if idx < 0 {
			return
		}
		t := r.queued[idx]
		r.queued = append(r.queued[:idx], r.queued[idx+1:]...)
		t.state = "running"
		t.started = time.Now()
		t.prog.startedAt = t.started
		t.prog.phaseChangedAt = t.started
		t.prog.lastProgressAt = t.started
		r.running[t.libID] = t
		r.counters.Inc("dispatched")
		go r.runTask(t)
	}
}

// mountBlockedLocked 任务的挂载集与任一 RUNNING 任务相交 → 阻塞。
func (r *Runner) mountBlockedLocked(t *task) bool {
	mine := map[int64]bool{}
	for _, id := range t.snap.MountIDs {
		mine[id] = true
	}
	if len(mine) == 0 {
		return false
	}
	for _, other := range r.running {
		for _, id := range other.snap.MountIDs {
			if mine[id] {
				return true
			}
		}
	}
	return false
}

// taskOutcome 任务 history 终态推导（L-049）：与 runs 表同
// 口径——err 非空 failed；Scanner 已落 partial 的轮次透传
// partial＋摘要，不再被二值判定洗成 success。partial 仍走
// succeeded 计数与收尾钩子（对齐 Python scan_queue
// result∈(success, partial) 的口径，见 runTask 的钩子分支）。
func taskOutcome(scanStats *scan.ScanStats, err error) (string, string) {
	if err != nil {
		return "failed", err.Error()
	}
	if scanStats != nil && scanStats.FinalStatus == "partial" {
		return "partial", scanStats.FinalError
	}
	return "success", ""
}

// runTask 执行一条任务（_run_task 口径）。
func (r *Runner) runTask(t *task) {
	defer func() {
		if rec := recover(); rec != nil {
			r.log.Error("scanqueue: 任务 panic 已隔离", "library_id", t.libID, "panic", rec)
		}
		select {
		case r.doneCh <- t:
		default:
		}
	}()
	ctx := r.runCtx
	if ctx == nil {
		ctx = context.Background()
	}
	// 每任务派生可取消 ctx：无进展看门狗靠它把僵死的一轮拉回来
	// （取消后 walk 的 ctx 化列举/流式发送都会有界收束）。
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// 看门狗中断标记：watchdog 触发时先 Fire 再 cancel，Scanner
	// 收尾据此把流水落 interrupted＋错误文本而非 failed。
	stallTok := scan.NewStallToken()
	ctx = scan.WithStallToken(ctx, stallTok)
	if r.cfg.StallTimeout > 0 {
		go r.stallWatchdog(ctx, t, cancel, stallTok)
	}
	scanStats, err := r.scanner.ScanLibrarySync(ctx, t.libID, t.snap, t.trigger, nil)
	status, tErr := taskOutcome(scanStats, err)
	r.mu.Lock()
	t.state = "done"
	hist := historyEntry{LibraryID: t.libID, Trigger: t.trigger, Status: status,
		Error: tErr, StartedAt: t.started, FinishedAt: time.Now()}
	r.history = append(r.history, hist)
	if r.cfg.HistorySize == 0 {
		r.history = nil
	} else if len(r.history) > r.cfg.HistorySize {
		r.history = r.history[len(r.history)-r.cfg.HistorySize:]
	}
	r.mu.Unlock()
	if status == "failed" {
		r.counters.Inc("failed")
	} else {
		r.counters.Inc("succeeded")
		// 求片到货私聊联动（Python scan_queue 同位调用）：钩子
		// 内部起线程/查开关，异常不许拖扫描收尾。
		if r.OnScanSuccess != nil {
			func() {
				defer func() { _ = recover() }()
				r.OnScanSuccess(ctx)
			}()
		}
		// 新片入库播报（S4）：result 回读库行（success/partial
		// 才触发，与 Python task.result 口径一致）。
		if r.OnLibraryScanned != nil && scanStats != nil {
			func() {
				defer func() { _ = recover() }()
				var libName, libStatus string
				qerr := r.pool.QueryRow(ctx,
					`SELECT name, scan_status FROM emby_libraries WHERE id = $1`,
					t.libID).Scan(&libName, &libStatus)
				if qerr != nil {
					r.log.Debug("scanqueue: 入库播报库行回读失败", "library_id", t.libID, "err", qerr)
					return
				}
				if libStatus == "success" || libStatus == "partial" {
					r.OnLibraryScanned(ctx, t.libID, libName, t.started,
						scanStats.Get("added"))
				}
			}()
		}
	}
}

// stallExceeded 无进展判定（纯函数，供看门狗与测试共用）：
// 全阶段一视同仁——枚举/处理/清理都可能僵死（run 1604 就死
// 在清理段，旧实现却对 cleanup 整体豁免，理由是「清理耗时由
// 单次超时兜底」；但单次有界≠总量有界，逐行 ListDir 的清理
// 循环总量无界）。进展与否只看 lastProgress（真实产出最近
// 变化时刻，见 progressState.update）。timeout<=0 看门狗关闭。
func stallExceeded(lastProgress, now time.Time, timeout time.Duration) bool {
	if timeout <= 0 {
		return false
	}
	return now.Sub(lastProgress) > timeout
}

// stallWatchdog 无进展看门狗：周期看一眼任务进度，任何阶段
// 超过 StallTimeout 没有真实产出就先打中断标记、再取消本轮
// ctx（Scanner 收尾据标记把流水落 interrupted＋错误文本）。
// 正常慢扫靠枚举心跳、批次 flush 与清理查行心跳持续产出，
// 不会误杀。
func (r *Runner) stallWatchdog(ctx context.Context, t *task, cancel context.CancelFunc, tok *scan.StallToken) {
	tick := time.NewTicker(r.stallTickOrDefault())
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			t.prog.mu.Lock()
			phase, last := t.prog.phase, t.prog.lastProgressAt
			t.prog.mu.Unlock()
			if stallExceeded(last, now, r.cfg.StallTimeout) {
				r.log.Error("scanqueue: 扫描无进展超时，取消本轮",
					"library_id", t.libID, "phase", phase,
					"stall_for", now.Sub(last).Round(time.Second).String(),
					"timeout", r.cfg.StallTimeout.String())
				r.counters.Inc("stall_cancelled")
				tok.Fire()
				cancel()
				return
			}
		}
	}
}

// finishTask 任务收尾：ACK 口径 + 补扫登记处理（调度循环内执行）。
func (r *Runner) finishTask(t *task) {
	ctx := context.Background()
	r.mu.Lock()
	delete(r.running, t.libID)
	rescan := t.pendingRescan
	t.pendingRescan = nil
	if rescan == nil {
		delete(r.byLibrary, t.libID)
	}
	r.mu.Unlock()
	if rescan != nil {
		covered := false
		if rescan.snap.Targeted {
			covered = prefixesCovered(t.snap, rescan.snap.LimitPrefixes)
		} else {
			covered = !t.snap.Targeted
		}
		if covered {
			// 本轮范围已覆盖补扫请求：补扫直接完成、ACK 其 raws。
			r.ack(ctx, rescan.raws, t.libID)
			r.ack(ctx, t.raws, t.libID)
			r.mu.Lock()
			delete(r.byLibrary, t.libID)
			delete(r.rescanFailures, t.libID)
			r.mu.Unlock()
			return
		}
		// 补扫失败死信口径：本轮任务失败且有补扫待派，失败计数 +1；
		// 连续 5 次后补扫 raws 直接 ACK 丢弃（不再无限重投）。
		r.mu.Lock()
		failed := t.state == "done" && r.lastFailed(t.libID)
		if failed {
			r.rescanFailures[t.libID]++
		} else {
			delete(r.rescanFailures, t.libID)
		}
		strikes := r.rescanFailures[t.libID]
		r.mu.Unlock()
		if strikes >= 5 {
			r.log.Error("scanqueue: 补扫连续失败 5 次，死信丢弃", "library_id", t.libID)
			r.ack(ctx, rescan.raws, t.libID)
			r.ack(ctx, t.raws, t.libID)
			r.mu.Lock()
			delete(r.byLibrary, t.libID)
			delete(r.rescanFailures, t.libID)
			r.mu.Unlock()
			r.counters.Inc("rescan_deadletter")
			return
		}
		nt := &task{libID: t.libID, snap: rescan.snap, trigger: rescan.trigger,
			raws: rescan.raws, state: "queued",
			prog: &progressState{phase: "enumerating", phaseChangedAt: time.Now(), lastProgressAt: time.Now()}}
		r.mu.Lock()
		r.byLibrary[t.libID] = nt
		r.queued = append(r.queued, nt)
		r.mu.Unlock()
		r.counters.Inc("rescan_enqueued")
	}
	r.ack(ctx, t.raws, t.libID)
}

// lastFailed 最近一条历史是否为失败（finishTask 死信计数用）。
func (r *Runner) lastFailed(libID int64) bool {
	for i := len(r.history) - 1; i >= 0; i-- {
		if r.history[i].LibraryID == libID {
			return r.history[i].Status == "failed"
		}
	}
	return false
}

// ack ACK 一批 raw：逐条 LREM processing 1 条 + SREM dedup（按库）。
func (r *Runner) ack(ctx context.Context, raws []string, libID int64) {
	for _, raw := range raws {
		if _, err := r.redis.LRem(ctx, drivechanges.ScanProcessingKey, 1, raw); err != nil {
			r.log.Warn("scanqueue: ACK LREM 失败", "err", err)
		}
	}
	if libID > 0 {
		if _, err := r.redis.SRem(ctx, drivechanges.ScanDedupKey, strconv.FormatInt(libID, 10)); err != nil {
			r.log.Warn("scanqueue: ACK SREM 失败", "err", err)
		}
	}
}

// onProgress Scanner 进度回调 → 对应 RUNNING 任务的进度状态。
func (r *Runner) onProgress(libID int64, phase string, stats *scan.ScanStats) {
	r.mu.Lock()
	t := r.running[libID]
	r.mu.Unlock()
	if t != nil {
		t.prog.update(phase, stats)
	}
}

// flushLoop 进度刷写循环（_progress_flusher 口径）。
func (r *Runner) flushLoop(ctx context.Context) {
	tick := time.NewTicker(r.cfg.ProgressFlush)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			r.flushOnce(ctx)
		}
	}
}

// flushOnce 把各 RUNNING 任务的进度写 Library.scan_progress。
func (r *Runner) flushOnce(ctx context.Context) {
	r.mu.Lock()
	tasks := make([]*task, 0, len(r.running))
	for _, t := range r.running {
		tasks = append(tasks, t)
	}
	r.mu.Unlock()
	for _, t := range tasks {
		t.prog.mu.Lock()
		doc := map[string]any{
			"phase":            t.prog.phase,
			"phase_label":      scan.PhaseLabels[t.prog.phase],
			"enumerated":       t.prog.enumerated,
			"processed":        t.prog.processed,
			"current":          t.prog.current,
			"elapsed_ms":       time.Since(t.prog.startedAt).Milliseconds(),
			"started_at":       t.prog.startedAt.Format("2006-01-02T15:04:05"),
			"phase_changed_at": t.prog.phaseChangedAt.Format("2006-01-02T15:04:05"),
			"updated_at":       time.Now().Format("2006-01-02T15:04:05"),
			"remote_lists":     0,
			"remote_reused":    0,
			"remote_last_at":   nil,
		}
		t.prog.mu.Unlock()
		raw, err := json.Marshal(doc)
		if err != nil {
			continue
		}
		str := string(raw)
		if err := r.store.SetScanProgress(ctx, r.pool, t.libID, &str); err != nil {
			r.log.Warn("scanqueue: 写 scan_progress 失败", "library_id", t.libID, "err", err)
		}
	}
}

// WaitingDispatchable 当前可派发的 QUEUED 数（waiting_dispatchable_count
// 的进程内等价物，供巡检/日志）。
func (r *Runner) WaitingDispatchable() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, t := range r.queued {
		if r.cfg.MountSerial && r.mountBlockedLocked(t) {
			continue
		}
		n++
	}
	return n
}

// History 近期任务历史拷贝。
func (r *Runner) History() []historyEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]historyEntry, len(r.history))
	copy(out, r.history)
	return out
}

var _ workers.Runner = (*Runner)(nil)
var _ workers.Countered = (*Runner)(nil)
