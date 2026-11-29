package probe

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// Runner 是 probe 工人本体（probe_worker 的调度器＋处理池）。
//
// 调度形态与 Python 的差异（规格 §10.6 偏差 D-6）：Python 用常驻
// 线程池＋本地缓冲队列（抢空闲槽位×2 的量进 buffer 等槽位），Go 用
// 「按轮认领一批 → FanOut 有界扇出」：认领量 = 有效并发 ×
// BacklogFactor，任务内等挂载槽位（等超 BufferMaxSec 放回
// pending），提交节流由 submitPacer 复刻。对外可观察的 DB 状态
// 流转与 Python 一致。
type Runner struct {
	cfg      Config
	store    *PgStore
	syscfg   *workers.SysConfig
	resolver *Resolver
	persist  *PersistLib
	breaker  *MountBreaker
	counters *workers.Counters
	log      *slog.Logger
	redis    *workers.RedisMini

	startedAt time.Time // _STREAMS_PERSISTED_SINCE 等价物（进程启动时刻）
	pacer     *submitPacer

	pauseMu       sync.Mutex
	pauseVal      bool
	pauseAt       time.Time
	playMu        sync.Mutex
	playVal       bool
	playAt        time.Time
	countsMu      sync.Mutex
	countsVal     map[string]int64
	countsAt      time.Time
	sems          sync.Map // mount key -> chan struct{}
	inflight      atomic.Int64
	running       atomic.Bool
	completionsMu sync.Mutex
	completions   []time.Time
	lastError     atomic.Value // string
	lastErrorAt   atomic.Value // string（ISO 秒）
	lastLoopAt    atomic.Value // string（ISO 秒）
	lastTriageMu  sync.Mutex
	lastTriage    map[string]any
	lastTriageAt  string
}

// New 建 Runner。store 与 syscfg 共用同一连接池（由 cmd/worker 注入）。
func New(cfg Config, store *PgStore, syscfg *workers.SysConfig, redis *workers.RedisMini, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	r := &Runner{
		cfg:       cfg,
		store:     store,
		syscfg:    syscfg,
		resolver:  NewResolver(store, cfg),
		breaker:   NewMountBreaker(cfg.BreakerThreshold, cfg.BreakerCooldownSec, cfg.BreakerMaxCooldownSec),
		counters:  workers.NewCounters(),
		log:       log.With("runner", "probe"),
		redis:     redis,
		startedAt: time.Now(),
		pacer:     newSubmitPacer(cfg.SubmitBurst, cfg.MinIntervalSec),
	}
	r.persist = NewPersistLib(cfg, store)
	r.lastError.Store("")
	r.lastErrorAt.Store("")
	r.lastLoopAt.Store("")
	return r
}

// Name 返回 Runner 名（Supervisor 登记用）。
func (r *Runner) Name() string { return "probe" }

// Counters 实现 workers.Countered。
func (r *Runner) Counters() *workers.Counters { return r.counters }

// setError 对应 _set_error：last_error 截断 300 字符＋时间戳。
func (r *Runner) setError(msg string) {
	if r := []rune(msg); len(r) > 300 {
		msg = string(r[:300])
	}
	r.lastError.Store(msg)
	r.lastErrorAt.Store(isoNow())
	r.counters.Inc("errors")
}

// isoNow 是 datetime.now().isoformat(timespec="seconds") 的等价格式。
func isoNow() string { return time.Now().Format("2006-01-02T15:04:05") }

// isPaused 对应 probe_worker.is_paused（10s 进程内缓存）。
func (r *Runner) isPaused(ctx context.Context) bool {
	r.pauseMu.Lock()
	if time.Since(r.pauseAt) < PauseCacheAge {
		v := r.pauseVal
		r.pauseMu.Unlock()
		return v
	}
	r.pauseMu.Unlock()
	v, err := r.syscfg.Get(ctx, PauseConfigKey, "")
	val := err == nil && trimSpaceEq(v, "1")
	r.pauseMu.Lock()
	r.pauseVal, r.pauseAt = val, time.Now()
	r.pauseMu.Unlock()
	return val
}

func trimSpaceEq(s, want string) bool {
	for len(s) > 0 && (s[0] == ' ' || s[0] == '\t' || s[0] == '\n' || s[0] == '\r') {
		s = s[1:]
	}
	for len(s) > 0 && (s[len(s)-1] == ' ' || s[len(s)-1] == '\t' || s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s == want
}

// hasActivePlayback 对应 _has_active_playback（PlaybackCheckSec 缓存）。
func (r *Runner) hasActivePlayback(ctx context.Context) bool {
	r.playMu.Lock()
	if time.Since(r.playAt) < time.Duration(r.cfg.PlaybackCheckSec*float64(time.Second)) && !r.playAt.IsZero() {
		v := r.playVal
		r.playMu.Unlock()
		return v
	}
	r.playMu.Unlock()
	v, err := r.store.HasActivePlayback(ctx)
	if err != nil {
		v = false
	}
	r.playMu.Lock()
	r.playVal, r.playAt = v, time.Now()
	r.playMu.Unlock()
	return v
}

// effectiveWorkers 计算本轮有效并发（播放中降并发）。
func (r *Runner) effectiveWorkers(ctx context.Context) int {
	eff := r.cfg.Workers
	if r.hasActivePlayback(ctx) && r.cfg.PlaybackWorkers < eff {
		eff = r.cfg.PlaybackWorkers
	}
	return eff
}

func (r *Runner) mountSem(key string) chan struct{} {
	capN := r.cfg.RemoteConcurrency
	if !r.resolver.IsRemoteKey(context.Background(), key) {
		capN = r.cfg.LocalConcurrency
	}
	if capN < 1 {
		capN = 1
	}
	if v, ok := r.sems.Load(key); ok {
		return v.(chan struct{})
	}
	ch := make(chan struct{}, capN)
	actual, _ := r.sems.LoadOrStore(key, ch)
	return actual.(chan struct{})
}

// idleBackoffSleep 对应 idle_backoff_sleep：base×2^rounds，封顶 cap
// （无抖动，与 Python 一致）。
func (r *Runner) idleBackoffSleep(rounds int) float64 {
	sleep := r.cfg.IdleSleepSec
	for i := 0; i < rounds; i++ {
		sleep *= 2
		if sleep >= r.cfg.IdleMaxSleepSec {
			return r.cfg.IdleMaxSleepSec
		}
	}
	return sleep
}

// processBatch 认领并处理一批；返回本批认领数。单批认领量 =
// min(PROBE_CLAIM_BATCH, 有效并发 × PROBE_BACKLOG_FACTOR)（Python
// 调度器的 want 口径在无常驻缓冲的批模型下等价于此上限）。
func (r *Runner) processBatch(ctx context.Context, effWorkers int) int {
	limit := effWorkers * r.cfg.BacklogFactor
	if limit > r.cfg.ClaimBatch {
		limit = r.cfg.ClaimBatch
	}
	if limit <= 0 {
		return 0
	}
	rows, err := r.store.ClaimRows(ctx, limit, r.breaker.OpenKeys(), r.startedAt)
	if err != nil {
		r.setError("认领失败: " + err.Error())
		r.log.Warn("probe claim failed", "error", err)
		return 0
	}
	if len(rows) == 0 {
		return 0
	}
	r.counters.Add("claimed", int64(len(rows)))
	tasks := make([]func(ctx context.Context) error, len(rows))
	for i, row := range rows {
		row := row
		tasks[i] = func(taskCtx context.Context) error {
			r.processClaimed(taskCtx, row)
			return nil
		}
	}
	workers.FanOut(ctx, effWorkers, tasks)
	return len(rows)
}

// processClaimed 处理一条已认领行：节流→熔断复核→挂载槽位→处理。
func (r *Runner) processClaimed(ctx context.Context, row ClaimedRow) {
	_ = r.pacer.Wait(ctx)
	key := MountKey(row.FilePath)
	if until := r.breaker.OpenUntil(key); until > float64(time.Now().UnixNano())/1e9 {
		rt := time.Unix(int64(until), 0)
		if n, err := r.store.Release(ctx, []int64{row.ID}, &rt); err == nil {
			r.counters.Add("released", n)
		}
		return
	}
	sem := r.mountSem(key)
	timer := time.NewTimer(time.Duration(r.cfg.BufferMaxSec * float64(time.Second)))
	defer timer.Stop()
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-timer.C:
		// 缓冲等待超时：放回 pending（不计失败、不设退避）。
		if n, err := r.store.Release(ctx, []int64{row.ID}, nil); err == nil {
			r.counters.Add("released", n)
		}
		return
	case <-ctx.Done():
		return
	}
	r.inflight.Add(1)
	result := r.processItem(ctx, row.ID, key)
	r.inflight.Add(-1)
	// 计数口径对齐 _record_outcome：processed +1；skip 记 skipped；
	// timeout 记 retry；错误文案进 last_error（见 processItem 的
	// setError 调用点）。
	r.counters.Inc("processed")
	switch result {
	case "ok", "failed", "retry":
		r.counters.Inc(result)
	case "skip":
		r.counters.Inc("skipped")
	case "timeout":
		r.counters.Inc("retry")
		r.setError(fmt.Sprintf("挂载 %s 探测超时", key))
	}
	r.completionsMu.Lock()
	r.completions = append(r.completions, time.Now())
	r.completionsMu.Unlock()
}

// RunOnce 跑一轮完整消化（对拍/基准/运维用）：回收→整理→配额复活
// →反复认领处理到队列见底→发布一次状态。
func (r *Runner) RunOnce(ctx context.Context) error {
	if !r.cfg.Enabled {
		r.log.Info("probe worker disabled by PROBE_ONDEMAND_ENABLED")
		return nil
	}
	if n, err := r.store.ReclaimStale(ctx, nil); err == nil && n > 0 {
		r.counters.Add("reclaimed", n)
		r.log.Info("probe reclaimed stale claims", "count", n)
	}
	if stats, err := r.store.Triage(ctx, TriageChunk, 0); err == nil {
		r.log.Info("probe triage", "skipped", stats.Skipped, "done", stats.Done,
			"queued", stats.Queued, "boosted", stats.Boosted)
	}
	if n, err := r.store.ReviveQuotaFailed(ctx, 1000); err == nil && n > 0 {
		r.log.Info("probe revived quota-failed", "count", n)
	}
	if r.isPaused(ctx) {
		r.log.Info("probe worker paused, once run skipped processing")
		r.publishStatus(ctx)
		return nil
	}
	eff := r.effectiveWorkers(ctx)
	if eff < 1 {
		eff = 1
	}
	for i := 0; i < 10000; i++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if r.processBatch(ctx, eff) == 0 {
			break
		}
	}
	r.publishStatus(ctx)
	return nil
}

// Run 是调度器主循环（对应 start()＋_dispatcher_loop＋_triage_loop）。
func (r *Runner) Run(ctx context.Context) error {
	if !r.cfg.Enabled {
		r.log.Info("probe worker disabled by PROBE_ONDEMAND_ENABLED")
		return nil
	}
	r.running.Store(true)
	defer r.running.Store(false)
	// 启动先全量回收崩溃残留（reclaim_stale(ttl=None)）。
	if n, err := r.store.ReclaimStale(ctx, nil); err == nil && n > 0 {
		r.counters.Add("reclaimed", n)
		r.log.Info("probe reclaimed stale claims at startup", "count", n)
	}
	// 整理定时器（独立 goroutine，与 Python _triage_loop 同形）。
	go r.triageLoop(ctx)

	idleRounds := 0
	lastReclaim := time.Now()
	lastRevive := time.Time{} // Python 初值 0：首轮即跑一次配额复活
	lastPublish := time.Time{}
	for {
		if ctx.Err() != nil {
			return nil
		}
		r.lastLoopAt.Store(isoNow())
		now := time.Now()
		if now.Sub(lastReclaim) >= ReclaimInterval {
			lastReclaim = now
			ttl := r.cfg.ClaimTTLSec
			if n, err := r.store.ReclaimStale(ctx, &ttl); err == nil && n > 0 {
				r.counters.Add("reclaimed", n)
			}
		}
		if now.Sub(lastRevive) >= QuotaReviveInterval {
			lastRevive = now
			_, _ = r.store.ReviveQuotaFailed(ctx, 1000)
		}
		if now.Sub(lastPublish) >= StatusPublishInterval {
			lastPublish = now
			r.publishStatus(ctx)
		}
		if r.isPaused(ctx) {
			if !sleepCtx(ctx, 5*time.Second) {
				return nil
			}
			continue
		}
		eff := r.effectiveWorkers(ctx)
		claimed := 0
		if eff > 0 {
			claimed = r.processBatch(ctx, eff)
		}
		if claimed == 0 {
			delay := time.Duration(r.idleBackoffSleep(idleRounds) * float64(time.Second))
			idleRounds++
			if !sleepCtx(ctx, delay) {
				return nil
			}
			continue
		}
		idleRounds = 0
		if eff == 1 && r.cfg.CooldownSec > 0 {
			if !sleepCtx(ctx, time.Duration(r.cfg.CooldownSec*float64(time.Second))) {
				return nil
			}
		}
	}
}

func (r *Runner) triageLoop(ctx context.Context) {
	r.runTriage(ctx)
	interval := time.Duration(r.cfg.TriageIntervalSec * float64(time.Second))
	if interval <= 0 {
		return
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.runTriage(ctx)
		}
	}
}

func (r *Runner) runTriage(ctx context.Context) {
	stats, err := r.store.Triage(ctx, TriageChunk, 50*time.Millisecond)
	if err != nil {
		r.setError("整理失败: " + err.Error())
		r.log.Warn("probe triage failed", "error", err)
		return
	}
	r.lastTriageMu.Lock()
	r.lastTriageAt = isoNow()
	r.lastTriage = map[string]any{
		"skipped": stats.Skipped, "done": stats.Done,
		"queued": stats.Queued, "boosted": stats.Boosted,
	}
	r.lastTriageMu.Unlock()
	if stats.Skipped+stats.Done+stats.Queued+stats.Boosted > 0 {
		r.log.Info("probe triage", "skipped", stats.Skipped, "done", stats.Done,
			"queued", stats.Queued, "boosted", stats.Boosted)
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// ---------------------------------------------------------------- 状态发布

// runtimeStatus 对应 probe_worker.runtime_status：进程内计数
// （processed/ok/retry/failed/skipped/last_error…）＋ running/paused/
// rate_per_min/breakers/abandoned/config/reported_at。Python 版不含
// DB 状态计数（那是管理端另一接口的口径），Go 版另附 statuses/total
// 两个附加键供观察，不替换任何 Python 键。
func (r *Runner) runtimeStatus(ctx context.Context) map[string]any {
	counts := r.statusCounts(ctx)
	var total int64
	for _, n := range counts {
		total += n
	}
	cutoff := time.Now().Add(-10 * time.Minute)
	r.completionsMu.Lock()
	kept := r.completions[:0]
	done10 := 0
	for _, t := range r.completions {
		if t.After(cutoff) {
			kept = append(kept, t)
			done10++
		}
	}
	r.completions = kept
	r.completionsMu.Unlock()
	snap := r.counters.Snapshot()
	out := map[string]any{}
	for k, v := range snap {
		out[k] = v
	}
	out["running"] = r.running.Load()
	out["paused"] = r.isPaused(ctx)
	out["rate_per_min"] = float64(done10) / 10.0
	out["breakers"] = r.breaker.Snapshot()
	out["abandoned"] = map[string]any{}
	out["in_flight"] = r.inflight.Load()
	out["buffered"] = int64(0)
	out["started_at"] = r.startedAt.Format("2006-01-02T15:04:05")
	out["last_error"] = r.lastError.Load()
	out["last_error_at"] = r.lastErrorAt.Load()
	out["last_loop_at"] = r.lastLoopAt.Load()
	r.lastTriageMu.Lock()
	if r.lastTriage != nil {
		out["last_triage"] = r.lastTriage
		out["last_triage_at"] = r.lastTriageAt
	}
	r.lastTriageMu.Unlock()
	out["config"] = map[string]any{
		"workers":             r.cfg.Workers,
		"remote_concurrency":  r.cfg.RemoteConcurrency,
		"local_concurrency":   r.cfg.LocalConcurrency,
		"min_interval_sec":    r.cfg.MinIntervalSec,
		"submit_burst":        r.cfg.SubmitBurst,
		"idle_max_sleep_sec":  r.cfg.IdleMaxSleepSec,
		"playback_workers":    r.cfg.PlaybackWorkers,
		"item_timeout_sec":    r.cfg.ItemTimeoutSec,
		"resolve_timeout_sec": r.cfg.ResolveTimeoutSec,
		"claim_ttl_sec":       r.cfg.ClaimTTLSec,
		"max_attempts":        r.cfg.MaxAttempts,
		"item_types":          r.cfg.ItemTypesSorted,
	}
	out["reported_at"] = isoNow()
	out["statuses"] = counts
	out["total"] = total
	return out
}

func (r *Runner) statusCounts(ctx context.Context) map[string]int64 {
	r.countsMu.Lock()
	if r.countsVal != nil && time.Since(r.countsAt) < 60*time.Second {
		v := r.countsVal
		r.countsMu.Unlock()
		return v
	}
	r.countsMu.Unlock()
	counts, err := r.store.StatusCounts(ctx)
	if err != nil {
		if r.countsVal != nil {
			return r.countsVal
		}
		return map[string]int64{}
	}
	r.countsMu.Lock()
	r.countsVal, r.countsAt = counts, time.Now()
	r.countsMu.Unlock()
	return counts
}

// publishStatus 把 runtime_status 写 Redis（键 rb:aetrix:probe:status，
// TTL 180s，与 Python CacheManager 的 rb: 前缀口径一致）。
func (r *Runner) publishStatus(ctx context.Context) {
	if r.redis == nil {
		return
	}
	data, err := json.Marshal(r.runtimeStatus(ctx))
	if err != nil {
		return
	}
	_ = r.redis.SetEX(ctx, "rb:"+StatusRedisKey, string(data), 180)
}

// ---------------------------------------------------------------- 提交节流

// submitPacer 对应 probe_worker.SubmitPacer：burst 内不等待，之后
// 每次提交至少间隔 minInterval。
type submitPacer struct {
	mu          sync.Mutex
	burst       int
	minInterval time.Duration
	used        int
	last        time.Time
}

func newSubmitPacer(burst int, minIntervalSec float64) *submitPacer {
	return &submitPacer{burst: burst,
		minInterval: time.Duration(minIntervalSec * float64(time.Second))}
}

// Wait 等到允许提交（ctx 取消则放弃等待返回其错误）。
func (p *submitPacer) Wait(ctx context.Context) error {
	if p.minInterval <= 0 {
		return nil
	}
	p.mu.Lock()
	if p.used < p.burst {
		p.used++
		p.last = time.Now()
		p.mu.Unlock()
		return nil
	}
	now := time.Now()
	next := p.last.Add(p.minInterval)
	wait := next.Sub(now)
	if wait < 0 {
		wait = 0
	}
	p.last = now.Add(wait)
	p.mu.Unlock()
	if wait == 0 {
		return nil
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
