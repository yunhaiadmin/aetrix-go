// Package changewatcher 是 cedar-stack backend/emby_server
// /change_watcher.py 的 Go 移植（第 4 步 S3-A5）：每 interval 分钟
// 轮询各启用库的本地目录与远程挂载，用 find -newermt + 文件级
// 快照 diff 发现新增/变更的视频文件，命中后经 Redis 桥定向入队
// 扫描（trigger=chase-new）。单例靠 PG advisory lock 20261010。
//
// 与 Python 的形态差异（跨进程等价，见规格 S3 实现记录）：
//   - Python worker 角色下 enqueue_targeted 走进程内队列；Go 侧
//     跨进程等价 = Redis 桥（与 S1 drivechanges 同一契约，载荷
//     limit_prefixes/targeted 扩展键，偏差与 D-S1-1/D-S1-2 同源）。
//   - _drive_changes_active 在 Python 里看本进程的 drive_changes
//     线程；Go 侧由 cmd/worker 注入同进程 drivechanges Runner 的
//     运行状态（两工人同进程部署时语义一致）。
//   - Pan115 提供者未移植（构造失败跳过该源）：115 供给已于
//     2026-11 下线，生产无此挂载。
package changewatcher

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/drivechanges"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/libsrc"
)

const (
	advisoryLockID            = 20261010
	defaultIntervalMin        = 10
	remoteSnapshotMinInterval = time.Hour
	remoteSnapshotMaxEntries  = 100000
)

// videoExts 对应 VIDEO_EXTS（_tracked_exts 恒等于它）。
var videoExts = map[string]bool{
	".mp4": true, ".mkv": true, ".avi": true, ".ts": true,
	".m2ts": true, ".wmv": true, ".flv": true, ".mov": true,
	".rmvb": true, ".mpg": true, ".mpeg": true, ".webm": true,
	".iso": true,
}

// Config 是工人配置。
type Config struct {
	Getenv       func(string) string
	DriveAPIBase string // Drive files API 基址（夹具/灰度覆盖）
}

// Runner 是追新变更监听工人。
type Runner struct {
	pool     *pgxpool.Pool
	enq      drivechanges.Enqueuer
	drive    driveClient
	cfg      Config
	log      *slog.Logger
	counters *workers.Counters

	httpClient         *http.Client
	driveChangesActive func() bool
	walkDepth          int

	localMu sync.Mutex
}

// New 建工人。driveChangesActive 可为 nil（视为不活跃）。
func New(pool *pgxpool.Pool, enq drivechanges.Enqueuer, drive driveClient,
	cfg Config, log *slog.Logger, driveChangesActive func() bool) *Runner {
	if log == nil {
		log = slog.Default()
	}
	r := &Runner{
		pool: pool, enq: enq, drive: drive, cfg: cfg,
		log: log.With("runner", "change_watcher"), counters: workers.NewCounters(),
		httpClient:         &http.Client{Timeout: 120 * time.Second},
		driveChangesActive: driveChangesActive,
	}
	depth := 3
	if cfg.Getenv != nil {
		if v := strings.TrimSpace(cfg.Getenv("CHASE_MAX_DEPTH")); v != "" {
			if n, err := atoiLoose(v); err == nil {
				depth = n
			}
		}
	}
	if depth < 1 {
		depth = 1
	}
	r.walkDepth = depth + 2
	return r
}

func (r *Runner) Name() string                { return "change_watcher" }
func (r *Runner) Counters() *workers.Counters { return r.counters }

// ---- 配置（store 直查口径：无 TTL 缓存） ----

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

func (r *Runner) configExists(ctx context.Context, key string) (bool, error) {
	var n int
	err := r.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM system_configs WHERE key = $1`, key).Scan(&n)
	return n > 0, err
}

func (r *Runner) setConfig(ctx context.Context, key, value string) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO system_configs (key, value) VALUES ($1, $2)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, key, value)
	return err
}

func parseInterval(raw string) int {
	n, err := atoiLoose(strings.TrimSpace(raw))
	if err != nil {
		return defaultIntervalMin
	}
	if n < 5 {
		n = 5
	}
	if n > 120 {
		n = 120
	}
	return n
}

func (r *Runner) resolveExcluded(ctx context.Context) ([]int64, error) {
	get := func(key, def string) (string, error) { return r.getConfig(ctx, key, def) }
	set := func(key, value string) error { return r.setConfig(ctx, key, value) }
	exists := func(key string) (bool, error) { return r.configExists(ctx, key) }
	enabledIDs := func() ([]int64, error) { return libsrc.EnabledLibraryIDs(ctx, r.pool) }
	return libsrc.ResolveExcluded(ctx, get, set, exists, enabledIDs)
}

// Stats 是一轮 _check_once 的统计。
type Stats struct {
	Libs       int
	Listed     int
	New        int
	Scans      int
	Errors     int
	Status     string
	Ran        bool
	FatalError string
}

// CheckOnce 对应 _check_once（不含 advisory 锁；MaybeCheckOnce 包锁）。
func (r *Runner) CheckOnce(ctx context.Context) Stats {
	stats := Stats{Status: "ok"}
	started := time.Now().UTC()
	ran := false
	defer func() {
		if ran {
			stats.Ran = true
			if err := r.recordRun(ctx, started, stats); err != nil {
				r.log.Warn("[chase-new] 写运行历史失败", "error", err)
			}
		}
	}()
	enabledRaw, err := r.getConfig(ctx, "chase_new_enabled", "1")
	if err != nil {
		stats.Status = "fail"
		return stats
	}
	if !truthyFlag(enabledRaw) {
		return stats
	}
	ran = true

	intervalRaw, err := r.getConfig(ctx, "chase_new_interval", strconv.Itoa(defaultIntervalMin))
	if err != nil {
		stats.Status = "fail"
		stats.FatalError = truncateRunes(err.Error(), 500)
		return stats
	}
	interval := parseInterval(intervalRaw)
	fallbackSince := float64(time.Now().Unix()) - float64(interval*2*60)

	excludedList, err := r.resolveExcluded(ctx)
	if err != nil {
		stats.Status = "fail"
		stats.FatalError = truncateRunes(err.Error(), 500)
		r.log.Warn("[chase-new] 排除清单解析失败", "error", err)
		return stats
	}
	excluded := map[int64]bool{}
	for _, id := range excludedList {
		excluded[id] = true
	}
	libraries, err := libsrc.EnabledLibraries(ctx, r.pool)
	if err != nil {
		stats.Status = "fail"
		stats.FatalError = truncateRunes(err.Error(), 500)
		return stats
	}
	for _, lib := range libraries {
		if excluded[lib.ID] {
			continue
		}
		stats.Libs++
		r.checkLibrary(ctx, lib, fallbackSince, &stats)
	}
	nowISO := time.Now().UTC().Format("2006-01-02T15:04:05.999999-07:00")
	if err := r.setConfig(ctx, "chase_new_last_check", nowISO); err != nil {
		stats.Status = "fail"
		stats.FatalError = truncateRunes(err.Error(), 500)
		return stats
	}
	if err := r.setConfig(ctx, "chase_new_last_found", strconv.Itoa(stats.New)); err != nil {
		stats.Status = "fail"
		stats.FatalError = truncateRunes(err.Error(), 500)
		return stats
	}
	if stats.Errors > 0 {
		if stats.New > 0 || stats.Scans > 0 {
			stats.Status = "partial"
		} else {
			stats.Status = "fail"
		}
	}
	r.counters.Add("listed", int64(stats.Listed))
	r.counters.Add("new_found", int64(stats.New))
	r.counters.Add("scans", int64(stats.Scans))
	return stats
}

func truncateRunes(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n])
}

func truthyFlag(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// checkLibrary 是 _check_once 的单库段（源级异常计数、库级兜底）。
func (r *Runner) checkLibrary(ctx context.Context, lib libsrc.Library, fallbackSince float64, stats *Stats) {
	defer func() {
		if rec := recover(); rec != nil {
			stats.Errors++
			r.log.Warn("[chase-new] 库检查 panic 已隔离", "library_id", lib.ID, "error", rec)
		}
	}()
	var found []string
	localPaths, err := r.libraryLocalPaths(ctx, lib)
	if err != nil {
		stats.Errors++
		r.log.Warn("[chase-new] 库本地源枚举失败", "library_id", lib.ID, "error", err)
		return
	}
	for _, base := range localPaths {
		paths, n, err := r.findNewVideosLocal(ctx, lib.ID, base, fallbackSince, videoExts)
		if err != nil {
			stats.Errors++
			r.log.Warn("[chase-new] 库本地源检查失败", "library_id", lib.ID, "base", base, "error", err)
			continue
		}
		stats.Listed += n
		found = append(found, paths...)
	}
	mountSources, err := r.libraryMountSources(ctx, lib)
	if err != nil {
		stats.Errors++
		r.log.Warn("[chase-new] 库远程源枚举失败", "library_id", lib.ID, "error", err)
		return
	}
	for _, src := range mountSources {
		paths, n, err := r.findNewVideosRemote(ctx, lib.ID, src.MountID, src.Rel, videoExts)
		if err != nil {
			stats.Errors++
			r.log.Warn("[chase-new] 库远程挂载检查失败", "library_id", lib.ID, "mount_id", src.MountID, "error", err)
			continue
		}
		stats.Listed += n
		found = append(found, paths...)
	}
	if len(found) == 0 {
		return
	}
	stats.New += len(found)
	prefixSet := map[string]bool{}
	for _, p := range found {
		prefixSet[parentPrefix(p)] = true
	}
	prefixes := make([]string, 0, len(prefixSet))
	for p := range prefixSet {
		prefixes = append(prefixes, p)
	}
	sort.Strings(prefixes)
	if r.enq == nil {
		stats.Errors++
		r.log.Warn("[chase-new] 入队桥不可用", "library_id", lib.ID)
		return
	}
	if _, err := r.enq.PushScanRequest(ctx, lib.ID, "chase-new", prefixes); err != nil {
		stats.Errors++
		r.log.Warn("[chase-new] 定向入队失败", "library_id", lib.ID, "error", err)
		return
	}
	stats.Scans++
}

// recordRun 对应 record_chase_run（source=poll）。
func (r *Runner) recordRun(ctx context.Context, started time.Time, stats Stats) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO chase_run
			(started_at, finished_at, source, libs_checked, files_listed,
			 new_found, scans_triggered, status, error)
		VALUES ($1, $2, 'poll', $3, $4, $5, $6, $7, $8)`,
		started, time.Now().UTC(), stats.Libs, stats.Listed, stats.New,
		stats.Scans, stats.Status, stats.FatalError)
	return err
}

// MaybeCheckOnce 对应 _maybe_check_once：advisory 锁拿不到整轮跳过。
func (r *Runner) MaybeCheckOnce(ctx context.Context) Stats {
	conn, err := r.pool.Acquire(ctx)
	if err != nil {
		// 降级进程内锁（Python 的 advisory 失败降级同口径）。
		if !r.localMu.TryLock() {
			return Stats{}
		}
		defer r.localMu.Unlock()
		return r.CheckOnce(ctx)
	}
	defer conn.Release()
	var locked bool
	if err := conn.QueryRow(ctx,
		`SELECT pg_try_advisory_lock($1)`, advisoryLockID).Scan(&locked); err != nil || !locked {
		if err != nil {
			if !r.localMu.TryLock() {
				return Stats{}
			}
			defer r.localMu.Unlock()
			return r.CheckOnce(ctx)
		}
		r.log.Debug("[chase-new] 未拿到 advisory lock，本轮跳过")
		return Stats{}
	}
	defer func() {
		_, _ = conn.Exec(ctx, `SELECT pg_advisory_unlock($1)`, advisoryLockID)
	}()
	return r.CheckOnce(ctx)
}

// Run 守护循环（_watcher_loop）：首轮立即跑，之后睡 interval 分钟；
// 异常睡 60 秒。
func (r *Runner) Run(ctx context.Context) error {
	for {
		sleep := time.Duration(defaultIntervalMin) * time.Minute
		func() {
			defer func() {
				if rec := recover(); rec != nil {
					r.log.Warn("[chase-new] 轮询 panic 已隔离", "error", rec)
					sleep = time.Minute
				}
			}()
			enabledRaw, err := r.getConfig(ctx, "chase_new_enabled", "1")
			if err != nil {
				sleep = time.Minute
				return
			}
			intervalRaw, err := r.getConfig(ctx, "chase_new_interval", strconv.Itoa(defaultIntervalMin))
			if err != nil {
				sleep = time.Minute
				return
			}
			sleep = time.Duration(parseInterval(intervalRaw)) * time.Minute
			if truthyFlag(enabledRaw) {
				r.MaybeCheckOnce(ctx)
			}
		}()
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(sleep):
		}
	}
}

// RunOnce 跑一轮（框架 Oncer，走 advisory 锁）。
func (r *Runner) RunOnce(ctx context.Context) error {
	r.MaybeCheckOnce(ctx)
	return nil
}
