// Package autoscan 是 cedar-stack backend/emby_server/auto_scan.py
// 的 Go 移植（第 4 步 S3-A3）：定时自动扫描触发。配置走
// system_configs（auto_scan_enabled / auto_scan_time /
// auto_scan_last_run），每 60 秒 tick，到点且当天未跑过时先写
// last_run 占位，再把本节点负责的启用库按 trigger="auto" 整库入队。
//
// 与 Python 的形态差异（跨进程等价）：Python 在 worker 进程内查
// scan_queue.snapshot() 的进程内队列判忙；Go 工人没有进程内扫描
// 队列，判忙改查 Redis 桥两列（queue 非空或 processing 非空），
// 这正是拆分部署下 snapshot 的跨进程合成口径。入队走 Redis 桥
// 整库形态（drivechanges.RedisBridge.PushScanRequestWhole），
// 与 Python 在 api 角色下 push_scan_request 的载荷逐字一致；
// Python 在 worker 角色下走进程内队列合并语义，桥的 per-library
// dedup 是其跨进程等价（D-S1-2 同源差异，见规格回填）。
package autoscan

import (
	"context"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/drivechanges"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/libsrc"
)

// 配置键（与 auto_scan.py 的 CONFIG_* 逐字一致）。
const (
	ConfigEnabled = "auto_scan_enabled"
	ConfigTime    = "auto_scan_time"
	ConfigLastRun = "auto_scan_last_run"

	DefaultTime   = "03:00"
	CheckInterval = 60 * time.Second
	lastRunDesc   = "定时扫描上次执行日期（防重复）"
	triggerAuto   = "auto"
)

// Enqueuer 是整库入队桥的最小接口（*drivechanges.RedisBridge 实现）。
type Enqueuer interface {
	PushScanRequestWhole(ctx context.Context, libraryID int64, trigger string, forceFull bool) (bool, error)
}

// Config 是工人配置。CheckInterval 缺省 60s（Python CHECK_INTERVAL
// 写死 60，非 env 可调；此处留字段供对拍夹具压缩时间）。
type Config struct {
	CheckInterval time.Duration
	// Getenv 读进程环境（NODE_KEY 解析用），缺省 os.Getenv 由
	// ConfigFromEnv 注入。
	Getenv func(string) string
}

// sysConfigStore 是 system_configs 读写的最小接口（*workers.SysConfig
// 实现；单测可注入内存实现）。
type sysConfigStore interface {
	Get(ctx context.Context, key, def string) (string, error)
	Set(ctx context.Context, key, value, description string) error
}

// Runner 是 auto_scan 工人。
type Runner struct {
	pool     *pgxpool.Pool
	sys      sysConfigStore
	enq      Enqueuer
	redis    *workers.RedisMini
	cfg      Config
	log      *slog.Logger
	counters *workers.Counters
	now      func() time.Time
	// enqueueAllFn 仅单测替换整轮入队（nil 时走 EnqueueAll）。
	enqueueAllFn func(ctx context.Context) (EnqueueSummary, error)
}

// New 建工人。enq 为 nil 时入队恒失败（如实记日志，与 Python
// enqueue 抛错时整轮失败同口径）；redis 为 nil 时判忙恒为不忙。
func New(pool *pgxpool.Pool, sys *workers.SysConfig, enq Enqueuer,
	redis *workers.RedisMini, cfg Config, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	if cfg.CheckInterval <= 0 {
		cfg.CheckInterval = CheckInterval
	}
	return &Runner{
		pool: pool, sys: sys, enq: enq, redis: redis, cfg: cfg,
		log: log.With("runner", "auto_scan"), counters: workers.NewCounters(),
		now: time.Now,
	}
}

func (r *Runner) Name() string                { return "auto_scan" }
func (r *Runner) Counters() *workers.Counters { return r.counters }

// Run 守护循环：先等一个检查间隔再 tick（与 Python _loop 的
// Event().wait(CHECK_INTERVAL) 先行同口径）。
func (r *Runner) Run(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(r.cfg.CheckInterval):
		}
		r.tickLogged(ctx)
	}
}

// RunOnce 跑一轮 tick（框架 Oncer）。
func (r *Runner) RunOnce(ctx context.Context) error {
	r.tickLogged(ctx)
	return nil
}

func (r *Runner) tickLogged(ctx context.Context) {
	r.counters.Inc("ticks")
	if err := r.Tick(ctx); err != nil {
		// Python _tick 的异常口径：只记日志，线程永不退出。
		r.log.Warn("定时扫描检查异常", "error", err)
		r.counters.Inc("tick_errors")
	}
}

var timeRe = regexp.MustCompile(`^([01]\d|2[0-3]):([0-5]\d)$`)

// ParseTime 对应 parse_time：合法返回规范化 "HH:MM"，否则 ""。
func ParseTime(value string) string {
	m := timeRe.FindStringSubmatch(strings.TrimSpace(value))
	if m == nil {
		return ""
	}
	return m[1] + ":" + m[2]
}

type autoConfig struct {
	enabled bool
	timeStr string
	lastRun string
}

// GetConfig 对应 get_config：read_values 三键（缺省 enabled="1"、
// time=DEFAULT_TIME、last_run=""），时间非法回落 DEFAULT_TIME。
func (r *Runner) GetConfig(ctx context.Context) (autoConfig, error) {
	enabledRaw, err := r.sys.Get(ctx, ConfigEnabled, "1")
	if err != nil {
		return autoConfig{}, err
	}
	timeRaw, err := r.sys.Get(ctx, ConfigTime, DefaultTime)
	if err != nil {
		return autoConfig{}, err
	}
	lastRun, err := r.sys.Get(ctx, ConfigLastRun, "")
	if err != nil {
		return autoConfig{}, err
	}
	ts := ParseTime(timeRaw)
	if ts == "" {
		ts = DefaultTime
	}
	return autoConfig{
		enabled: isOn(enabledRaw),
		timeStr: ts,
		lastRun: strings.TrimSpace(lastRun),
	}, nil
}

func isOn(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// ShouldRunToday 对应 _should_run_today。
func ShouldRunToday(now time.Time, timeStr, lastRun string) bool {
	if lastRun == now.Format("2006-01-02") {
		return false
	}
	if len(timeStr) < 5 {
		return false
	}
	var hour, minute int
	if _, err := time.Parse("15:04", timeStr[:5]); err != nil {
		return false
	}
	hour = int(timeStr[0]-'0')*10 + int(timeStr[1]-'0')
	minute = int(timeStr[3]-'0')*10 + int(timeStr[4]-'0')
	target := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, now.Location())
	return !now.Before(target)
}

// Tick 对应 _tick：到点整轮入队；审计 M-8 修复：旧实现先写
// last_run 占位再入队，入队瞬时失败（Redis 抖动/DB 超时）也会把当天
// 标为已跑，当天永久跳过。现改为：EnqueueAll 成功（含忙跳过/无需
// 入队）或已至少成功入队一个库后再写 last_run；失败不写日期，下
// 一分钟 tick 可重试。忙时仍写日期（保持 Python「忙时占位不回滚」
// 不让出占位的口径）。
func (r *Runner) Tick(ctx context.Context) error {
	cfg, err := r.GetConfig(ctx)
	if err != nil {
		return err
	}
	if !cfg.enabled {
		return nil
	}
	now := r.now()
	if !ShouldRunToday(now, cfg.timeStr, cfg.lastRun) {
		return nil
	}
	var summary EnqueueSummary
	if r.enqueueAllFn != nil {
		summary, err = r.enqueueAllFn(ctx)
	} else {
		summary, err = r.EnqueueAll(ctx)
	}
	if err != nil && summary.Enqueued == 0 {
		return err
	}
	if serr := r.sys.Set(ctx, ConfigLastRun, now.Format("2006-01-02"), lastRunDesc); serr != nil {
		return serr
	}
	if err != nil {
		return err
	}
	if summary.SkippedBusy {
		r.log.Info("定时扫描跳过：已有扫描正在进行或排队")
		r.counters.Inc("skipped_busy")
		return nil
	}
	r.log.Info("定时扫描已触发",
		"time", cfg.timeStr, "enqueued", summary.Enqueued,
		"skipped_remote", summary.SkippedRemote)
	r.counters.Add("enqueued", int64(summary.Enqueued))
	r.counters.Add("skipped_remote", int64(summary.SkippedRemote))
	return nil
}

// EnqueueSummary 对应 _enqueue_all 的返回。
type EnqueueSummary struct {
	Enqueued      int
	SkippedRemote int
	SkippedBusy   bool
}

// EnqueueAll 对应 _enqueue_all：忙则整轮跳过；否则按 id 序遍历
// 启用库，归属其它节点的跳过，其余 trigger="auto" 入队。
func (r *Runner) EnqueueAll(ctx context.Context) (EnqueueSummary, error) {
	var sum EnqueueSummary
	busy, err := r.queueBusy(ctx)
	if err != nil {
		return sum, err
	}
	if busy {
		sum.SkippedBusy = true
		return sum, nil
	}
	selfID, err := libsrc.SelfNodeID(ctx, r.pool, r.cfg.Getenv)
	if err != nil {
		return sum, err
	}
	serverIDs, err := r.remoteServerIDs(ctx)
	if err != nil {
		return sum, err
	}
	libs, err := libsrc.EnabledLibraries(ctx, r.pool)
	if err != nil {
		return sum, err
	}
	for _, lib := range libs {
		if lib.NodeID != nil {
			if _, ok := serverIDs[*lib.NodeID]; ok && *lib.NodeID != selfID {
				sum.SkippedRemote++
				continue
			}
		}
		if r.enq == nil {
			return sum, errNoEnqueuer
		}
		created, err := r.enq.PushScanRequestWhole(ctx, lib.ID, triggerAuto, false)
		if err != nil {
			return sum, err
		}
		if created {
			sum.Enqueued++
		}
	}
	return sum, nil
}

// queueBusy 跨进程判忙：Redis 桥 queue 或 processing 任一非空。
// redis 未配时按不忙处理（入队会在桥上如实失败）。
func (r *Runner) queueBusy(ctx context.Context) (bool, error) {
	if r.redis == nil {
		return false, nil
	}
	n, err := r.redis.LLen(ctx, drivechanges.ScanQueueKey)
	if err != nil {
		return false, err
	}
	if n > 0 {
		return true, nil
	}
	n, err = r.redis.LLen(ctx, drivechanges.ScanProcessingKey)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (r *Runner) remoteServerIDs(ctx context.Context) (map[int64]bool, error) {
	rows, err := r.pool.Query(ctx, `SELECT id FROM remote_servers`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

type autoscanError string

func (e autoscanError) Error() string { return string(e) }

const errNoEnqueuer = autoscanError("scan enqueuer not configured")

// ConfigFromEnv 组装工人配置（auto_scan 无 env 旋钮，间隔写死 60s）。
func ConfigFromEnv(getenv func(string) string) Config {
	return Config{CheckInterval: CheckInterval, Getenv: getenv}
}
