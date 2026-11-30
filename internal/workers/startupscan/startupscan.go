// Package startupscan 是 maintenance.py 启动维护里的扫描三件套移植
// （Go 迁移第 4 步 S4，A7）：进程启动时收口上一进程留下的扫描状态。
//
// 顺序（run_startup_maintenance 的 scan_owner 块）：
//  1. reset_stale_scan_flags：is_scanning=true 且本进程无活跃扫描者
//     （启动时恒真）的库全量复位（is_scanning=false、scan_started_at=
//     清空、scan_progress 清空；原 scan_status=running 的追加置
//     interrupted + scan_error「进程重启，本轮扫描未完成」），被复位
//     的库构成 forced 集；
//  2. close_stale_scan_runs：emby_scan_runs 里 status=running 的流水，
//     跳过 started_at 在 SCAN_STALE_HOURS（默认 6h）内的（forced 集
//     不受阈值限制），置 interrupted + finished_at + error 截 500；
//  3. resume_interrupted_scans：scan_status=interrupted 且
//     is_scanning=false 的库，读最近 interrupted 流水的 resume_scope
//     （state_json 优先、回退 stats），定向的带前缀、整库的直接以
//     trigger=resume 入队（经 Redis 桥三键，由 scanqueue 消费端或
//     Python 消费端接走——同进程/跨进程同契约）。
//
// 三件套只搬扫描部分；maintenance 里其余收口（播放会话回收、facets
// 回填、字幕缓存清理、tmdb 缓存清理）不在本批范围（janitor 已有对应
// 分项或另行立项）。Runner 只跑一轮即退出（Run 返回 nil）。
package startupscan

import (
	"context"
	"encoding/json"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/scan"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/drivechanges"
)

const restartError = "进程重启，本轮扫描未完成"

// Config 是三件套的 env 口径。
type Config struct {
	StaleHours float64 // SCAN_STALE_HOURS（默认 6）
}

// ConfigFromEnv 读配置。
func ConfigFromEnv(cfg *config.Config) Config {
	h := 6.0
	if raw := strings.TrimSpace(cfg.Get("SCAN_STALE_HOURS", "")); raw != "" {
		if f, err := strconv.ParseFloat(raw, 64); err == nil && f > 0 {
			h = f
		}
	}
	return Config{StaleHours: h}
}

// Runner 是一次性启动收口 Runner。
type Runner struct {
	cfg     Config
	store   *scan.Store
	pool    *pgxpool.Pool
	redis   *workers.RedisMini
	scanner *scan.Scanner
	log     *slog.Logger

	counters *workers.Counters
}

// New 建 Runner。redis 为 nil 时 resume 只打日志不入队（其余两件照跑）。
func New(cfg Config, store *scan.Store, pool *pgxpool.Pool, redis *workers.RedisMini, scanner *scan.Scanner, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	return &Runner{cfg: cfg, store: store, pool: pool, redis: redis, scanner: scanner,
		log: log, counters: workers.NewCounters()}
}

// Name 实现 workers.Runner。
func (r *Runner) Name() string { return "startup_scan" }

// Counters 实现 workers.Countered。
func (r *Runner) Counters() *workers.Counters { return r.counters }

// Run 执行三件套一轮（永不抛：单项失败只记日志，照 maintenance 的
// 「启动维护不许把进程带崩」口径）。
func (r *Runner) Run(ctx context.Context) error {
	forced, err := r.resetStaleScanFlags(ctx)
	if err != nil {
		r.log.Warn("startupscan: reset_stale_scan_flags 失败", "err", err)
	}
	if err := r.closeStaleScanRuns(ctx, forced); err != nil {
		r.log.Warn("startupscan: close_stale_scan_runs 失败", "err", err)
	}
	if err := r.resumeInterruptedScans(ctx); err != nil {
		r.log.Warn("startupscan: resume_interrupted_scans 失败", "err", err)
	}
	r.log.Info("startupscan: 启动扫描收口完成", "counters", r.counters.Snapshot())
	return nil
}

// RunOnce 同 Run（对拍/手动触发用）。
func (r *Runner) RunOnce(ctx context.Context) error { return r.Run(ctx) }

// resetStaleScanFlags 复位残留扫描标志，返回 forced 集（原 status=
// running 的库 id）。
func (r *Runner) resetStaleScanFlags(ctx context.Context) (map[int64]bool, error) {
	rows, err := r.pool.Query(ctx, `SELECT id, scan_status FROM emby_libraries WHERE is_scanning = true`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type entry struct {
		id     int64
		status string
	}
	var libs []entry
	for rows.Next() {
		var e entry
		var st *string
		if err := rows.Scan(&e.id, &st); err != nil {
			return nil, err
		}
		e.status = strVal(st)
		libs = append(libs, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	forced := map[int64]bool{}
	for _, e := range libs {
		if e.status == "running" {
			forced[e.id] = true
			_, err := r.pool.Exec(ctx, `UPDATE emby_libraries SET is_scanning=false,
				scan_started_at=NULL, scan_progress=NULL,
				scan_status='interrupted', scan_error=$2 WHERE id=$1`, e.id, restartError)
			if err != nil {
				return forced, err
			}
		} else {
			_, err := r.pool.Exec(ctx, `UPDATE emby_libraries SET is_scanning=false,
				scan_started_at=NULL, scan_progress=NULL WHERE id=$1`, e.id)
			if err != nil {
				return forced, err
			}
		}
		r.counters.Inc("flags_reset")
	}
	return forced, nil
}

// closeStaleScanRuns 收口残留 running 流水。
func (r *Runner) closeStaleScanRuns(ctx context.Context, forced map[int64]bool) error {
	cutoff := time.Now().Add(-time.Duration(r.cfg.StaleHours * float64(time.Hour)))
	rows, err := r.pool.Query(ctx, `SELECT id, library_id, started_at FROM emby_scan_runs WHERE status='running'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	type runRow struct {
		id, libID int64
		startedAt *time.Time
	}
	var runs []runRow
	for rows.Next() {
		var rr runRow
		if err := rows.Scan(&rr.id, &rr.libID, &rr.startedAt); err != nil {
			return err
		}
		runs = append(runs, rr)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	errText := restartError
	if len(errText) > 500 {
		errText = errText[:500]
	}
	for _, rr := range runs {
		if !forced[rr.libID] && rr.startedAt != nil && rr.startedAt.After(cutoff) {
			continue // 还在阈值内的 running 流水不动（可能真在别的进程跑）
		}
		if _, err := r.pool.Exec(ctx, `UPDATE emby_scan_runs SET status='interrupted',
			finished_at=now(), error=$2 WHERE id=$1`, rr.id, errText); err != nil {
			return err
		}
		r.counters.Inc("runs_closed")
	}
	return nil
}

// resumeInterruptedScans 续跑被打断的库。
func (r *Runner) resumeInterruptedScans(ctx context.Context) error {
	rows, err := r.pool.Query(ctx, `SELECT id FROM emby_libraries
		WHERE scan_status='interrupted' AND is_scanning=false ORDER BY id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var libIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		libIDs = append(libIDs, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, libID := range libIDs {
		prefixes, targeted, err := r.scanner.InterruptedResumePrefixes(ctx, libID)
		if err != nil {
			r.log.Warn("startupscan: 读 resume_scope 失败", "library_id", libID, "err", err)
			continue
		}
		if err := r.enqueueResume(ctx, libID, prefixes, targeted); err != nil {
			r.log.Warn("startupscan: resume 入队失败", "library_id", libID, "err", err)
			continue
		}
		r.counters.Inc("resumed")
	}
	return nil
}

// enqueueResume 经 Redis 三键入队（trigger=resume；定向带前缀）。
// dedup 已在集内（已有待扫请求）时不重复推。
func (r *Runner) enqueueResume(ctx context.Context, libID int64, prefixes []string, targeted bool) error {
	if r.redis == nil {
		r.log.Info("startupscan: Redis 未配置，resume 只记录不入队", "library_id", libID)
		return nil
	}
	added, err := r.redis.SAdd(ctx, drivechanges.ScanDedupKey, strconv.FormatInt(libID, 10))
	if err != nil {
		return err
	}
	if added == 0 {
		return nil
	}
	p := map[string]any{
		"library_id":  libID,
		"trigger":     "resume",
		"force_full":  false,
		"enqueued_at": float64(time.Now().UnixNano()) / 1e9,
	}
	if targeted {
		p["targeted"] = true
		if prefixes == nil {
			prefixes = []string{}
		}
		p["limit_prefixes"] = prefixes
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if _, err := r.redis.RPush(ctx, drivechanges.ScanQueueKey, string(raw)); err != nil {
		return err
	}
	_, err = r.redis.Expire(ctx, drivechanges.ScanDedupKey, drivechanges.DedupTTLSeconds)
	return err
}

func strVal(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

var _ workers.Runner = (*Runner)(nil)
var _ workers.Oncer = (*Runner)(nil)
var _ workers.Countered = (*Runner)(nil)
