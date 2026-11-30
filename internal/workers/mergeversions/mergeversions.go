// Package mergeversions 是 cedar-stack backend/emby_server
// /merge_versions_worker.py 的 Go 移植（第 4 步 S3-B1）：日级一轮
// 五段——严格同 TMDB 合并 → 宽松同剧合并 + TMDB 补齐 → 按季折叠
// → 单集多版本合并 → 去重缓存版本 bump。
//
// 与 Python 的形态差异（跨进程等价，见规格 S3 实现记录）：
//   - Python 的 nudge() 是同进程 scanner 的内存事件；Go 侧改由
//     Redis 桥 processing 列表的「非空→空」边沿触发（ack_scan_
//     request 在扫描完成时才移除 processing 并清 dedup，语义等价
//     于「一轮扫描结束」），另保留 Wake() 供同进程调用方直唤。
//   - 心跳沿用 worker_registry 的 Redis 契约：SETEX
//     worker:heartbeat:merge_versions / worker:alive:merge_versions
//     （TTL 3600、写节流 15s），API 侧 health 口径不变。
package mergeversions

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/dedupcache"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/drivechanges"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

const candidateMultiplier = 10

// searcher 是 TMDB 搜索面（tmdb.Client 满足）。
type searcher interface {
	Search(ctx context.Context, name string, year *int, kind string, opts tmdb.SearchOptions) (map[string]any, error)
}

func tmdbSearchOptions() tmdb.SearchOptions { return tmdb.SearchOptions{LooseOK: true} }

// pyStrValue 复刻 Python str()（JSON 值域，TMDB id 用）。
func pyStrValue(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'g', -1, 64)
	case json.Number:
		return t.String()
	default:
		return fmt.Sprintf("%v", t)
	}
}

// Config 是工人配置。
type Config struct {
	Getenv func(string) string
}

// Runner 是版本合并工人。
type Runner struct {
	pool     *pgxpool.Pool
	tmdb     searcher
	redis    *workers.RedisMini
	cfg      Config
	log      *slog.Logger
	counters *workers.Counters

	phase3 bool
	wake   chan struct{}

	cfgMu     sync.Mutex
	cfgCache  *mergeConfig
	cfgCached time.Time

	hbMu       sync.Mutex
	hbLastWrite time.Time
}

// New 建工人。phase3 口径（identity_gate.phase3_enabled）在构造
// 时读 env 一次（Python 模块加载时读一次，同口径）。
func New(pool *pgxpool.Pool, tmdbClient searcher, redis *workers.RedisMini, cfg Config, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	r := &Runner{
		pool: pool, tmdb: tmdbClient, redis: redis, cfg: cfg,
		log: log.With("runner", "merge_versions"), counters: workers.NewCounters(),
		wake: make(chan struct{}, 1),
	}
	gate := envIntOr(cfg.Getenv, "IDENTITY_SHELF_GATE", 1)
	phase3 := envIntOr(cfg.Getenv, "IDENTITY_SHELF_PHASE3_ENABLED", 1)
	r.phase3 = gate > 0 && phase3 > 0
	return r
}

func (r *Runner) Name() string                { return "merge_versions" }
func (r *Runner) Counters() *workers.Counters { return r.counters }

// Wake 提前唤醒一轮（nudge 的同进程等价入口）。
func (r *Runner) Wake() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func envIntOr(getenv func(string) string, key string, def int) int {
	if getenv == nil {
		return def
	}
	v := strings.TrimSpace(getenv(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}

func envFlag(getenv func(string) string, key, def string, offSet ...string) bool {
	v := def
	if getenv != nil {
		if got := getenv(key); got != "" {
			v = got
		}
	}
	lv := strings.ToLower(strings.TrimSpace(v))
	for _, off := range offSet {
		if lv == off {
			return false
		}
	}
	return true
}

// moduleEnabled 对应 MERGE_VERSIONS_ENABLED（模块加载时读一次的
// env 开关；Go 侧在 Run/RunOnce 入口判定）。
func (r *Runner) moduleEnabled() bool {
	return envFlag(r.cfg.Getenv, "MERGE_VERSIONS_ENABLED", "1", "0", "false", "no")
}

// episodeVersionsEnabled 对应 EPISODE_VERSIONS_ENABLED（_env_flag）。
func (r *Runner) episodeVersionsEnabled() bool {
	return envFlag(r.cfg.Getenv, "EPISODE_VERSIONS_ENABLED", "1", "0", "false", "no", "off")
}

// strictLimit 对应 MERGE_VERSIONS_BATCH_LIMIT（env_int 钳制）。
func (r *Runner) strictLimit() int {
	n := envIntOr(r.cfg.Getenv, "MERGE_VERSIONS_BATCH_LIMIT", 1000)
	if n < 10 {
		n = 10
	}
	if n > 100000 {
		n = 100000
	}
	return n
}

// mergeConfig 是 series_merge_config 的解析结果。
type mergeConfig struct {
	Enabled           bool
	LooseEnabled      bool
	RequireYear       bool
	SeasonFoldEnabled bool
	IntervalSec       float64
	BatchLimit        int
}

var switchEnvKeys = map[string]string{
	"series_merge_enabled":           "SERIES_MERGE_ENABLED",
	"series_merge_loose_enabled":     "SERIES_MERGE_LOOSE_ENABLED",
	"series_merge_require_year":      "SERIES_MERGE_REQUIRE_YEAR",
	"series_merge_season_fold_enabled": "SERIES_MERGE_SEASON_FOLD_ENABLED",
}

var configKeys = []string{
	"series_merge_enabled", "series_merge_loose_enabled",
	"series_merge_require_year", "series_merge_season_fold_enabled",
	"series_merge_interval_sec", "series_merge_batch_limit",
}

// seriesMergeConfig 对应 series_merge_config：store.get_values 的
// 60s 进程缓存 + 开关 env 覆盖 + DB>env>缺省 的 _pick 口径。
func (r *Runner) seriesMergeConfig(ctx context.Context) *mergeConfig {
	r.cfgMu.Lock()
	defer r.cfgMu.Unlock()
	if r.cfgCache != nil && time.Since(r.cfgCached) < 60*time.Second {
		return r.cfgCache
	}
	vals := map[string]string{}
	rows, err := r.pool.Query(ctx,
		`SELECT key, value FROM system_configs WHERE key = ANY($1)`, configKeys)
	if err == nil {
		for rows.Next() {
			var k string
			var v *string
			if err := rows.Scan(&k, &v); err == nil && v != nil {
				vals[k] = *v
			}
		}
		rows.Close()
	} else {
		r.log.Warn("合并配置读取失败，用缺省", "error", err)
	}
	for key, envKey := range switchEnvKeys {
		if r.cfg.Getenv != nil {
			if ev := r.cfg.Getenv(envKey); ev != "" {
				vals[key] = ev
			}
		}
	}
	pick := func(key, envKey, def string) string {
		if v := vals[key]; v != "" {
			return v
		}
		if r.cfg.Getenv != nil {
			if ev := r.cfg.Getenv(envKey); ev != "" {
				return ev
			}
		}
		return def
	}
	b := func(s string) bool {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "0", "false", "no":
			return false
		}
		return true
	}
	cfg := &mergeConfig{}
	cfg.Enabled = b(pick("series_merge_enabled", "SERIES_MERGE_ENABLED", "1"))
	cfg.LooseEnabled = b(pick("series_merge_loose_enabled", "SERIES_MERGE_LOOSE_ENABLED", "1"))
	cfg.RequireYear = b(pick("series_merge_require_year", "SERIES_MERGE_REQUIRE_YEAR", "1"))
	cfg.SeasonFoldEnabled = b(pick("series_merge_season_fold_enabled", "SERIES_MERGE_SEASON_FOLD_ENABLED", "1"))
	intervalRaw := pick("series_merge_interval_sec", "SERIES_MERGE_INTERVAL_SEC", "86400")
	if f, err := strconv.ParseFloat(strings.TrimSpace(intervalRaw), 64); err == nil {
		cfg.IntervalSec = f
	} else {
		cfg.IntervalSec = 86400
	}
	if cfg.IntervalSec < 3600 {
		cfg.IntervalSec = 3600
	}
	batchRaw := pick("series_merge_batch_limit", "SERIES_MERGE_BATCH_LIMIT", "1000")
	if n, err := strconv.Atoi(strings.TrimSpace(batchRaw)); err == nil {
		cfg.BatchLimit = n
	} else {
		cfg.BatchLimit = 1000
	}
	if cfg.BatchLimit < 10 {
		cfg.BatchLimit = 10
	}
	if cfg.BatchLimit > 100000 {
		cfg.BatchLimit = 100000
	}
	r.cfgCache = cfg
	r.cfgCached = time.Now()
	return cfg
}

// MergeOnce 对应 _merge_once：一轮五段，段间独立兜底。
// 返回 (严格通道组数, 本轮合并总数)。
func (r *Runner) MergeOnce(ctx context.Context) (int, int) {
	r.counters.Inc("rounds")
	cfg := r.seriesMergeConfig(ctx)
	totalMerged := 0
	touched := map[int64]bool{}
	strictCount := 0

	// 1) 严格通道
	func() {
		limit := r.strictLimit()
		groups, err := r.findDuplicateGroups(ctx, limit)
		if err != nil {
			r.log.Warn("版本合并主通道失败", "error", err)
			return
		}
		if len(groups) > limit {
			groups = groups[:limit]
		}
		strictCount = len(groups)
		for _, group := range groups {
			n, err := r.mergeGroupTx(ctx, group)
			if err != nil {
				r.log.Warn("版本合并单组失败，已回滚", "error", err)
				continue
			}
			if n > 0 {
				totalMerged += n
				touched[group[0].LibraryID] = true
			}
		}
	}()

	// 2) 宽松通道
	if cfg.Enabled && cfg.LooseEnabled {
		func() {
			groups, err := r.findSeriesLooseGroups(ctx, cfg)
			if err != nil {
				r.log.Warn("宽松同剧候选扫描失败", "error", err)
				return
			}
			if len(groups) > cfg.BatchLimit {
				groups = groups[:cfg.BatchLimit]
			}
			for _, group := range groups {
				n, err := r.mergeGroupTx(ctx, group)
				if err != nil {
					r.log.Warn("宽松同剧合并单组失败，已回滚", "error", err)
					continue
				}
				if n > 0 {
					totalMerged += n
					touched[group[0].LibraryID] = true
				}
			}
			tx, err := r.pool.Begin(ctx)
			if err != nil {
				r.log.Warn("宽松补齐事务开启失败", "error", err)
				return
			}
			defer tx.Rollback(ctx)
			repaired, err := r.repairSeriesTMDBLoose(ctx, tx, cfg)
			if err != nil {
				r.log.Warn("宽松补齐 TMDB 失败，已回滚", "error", err)
				return
			}
			if repaired > 0 {
				if err := tx.Commit(ctx); err != nil {
					r.log.Warn("宽松补齐提交失败", "error", err)
				}
			}
		}()
	}

	// 3) 按季折叠
	if cfg.Enabled && cfg.SeasonFoldEnabled {
		stats, err := r.foldSeasonGroups(ctx, cfg)
		if err != nil {
			r.log.Warn("按季折叠失败", "error", err)
		} else if stats.Folded > 0 {
			totalMerged += stats.Folded
			for _, lib := range stats.Libraries {
				touched[lib] = true
			}
		}
	}

	// 4) 单集版本
	if r.episodeVersionsEnabled() {
		func() {
			tx, err := r.pool.Begin(ctx)
			if err != nil {
				r.log.Warn("单集版本事务开启失败", "error", err)
				return
			}
			defer tx.Rollback(ctx)
			stats, err := r.mergeEpisodeVersions(ctx, tx, 0)
			if err != nil {
				r.log.Warn("单集多版本合并失败，已回滚", "error", err)
				return
			}
			if stats.Groups != 0 || stats.Merged != 0 || stats.Promoted != 0 ||
				stats.UnmergedOrphans != 0 || stats.RepointedOrphans != 0 {
				if err := tx.Commit(ctx); err != nil {
					r.log.Warn("单集多版本合并提交失败", "error", err)
					return
				}
				totalMerged += stats.Merged
			}
		}()
	}

	// 5) 缓存 bump
	if totalMerged > 0 {
		func() {
			libs := sortedIDs(touched)
			if len(libs) == 0 {
				var err error
				libs, err = r.enabledLibraryIDs(ctx)
				if err != nil {
					r.log.Warn("版本合并后缓存失效查库失败", "error", err)
					return
				}
			}
			tx, err := r.pool.Begin(ctx)
			if err != nil {
				r.log.Warn("缓存 bump 事务开启失败", "error", err)
				return
			}
			defer tx.Rollback(ctx)
			if _, err := dedupcache.BumpTx(ctx, tx, libs, time.Now()); err != nil {
				r.log.Warn("版本合并后缓存失效失败", "error", err)
				return
			}
			if err := tx.Commit(ctx); err != nil {
				r.log.Warn("缓存 bump 提交失败", "error", err)
			}
		}()
	}
	if totalMerged > 0 {
		r.counters.Add("merged", int64(totalMerged))
	}
	return strictCount, totalMerged
}

func (r *Runner) mergeGroupTx(ctx context.Context, group []*item) (int, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	// 组内行在事务内重读（与 Python 同会话读到最新状态等价）。
	ids := make([]int64, len(group))
	for i, it := range group {
		ids[i] = it.ID
	}
	fresh, err := queryItems(ctx, tx, `
		SELECT `+itemCols+` FROM emby_items WHERE id = ANY($1) ORDER BY id`, ids)
	if err != nil {
		return 0, err
	}
	n, err := r.mergeGroup(ctx, tx, fresh)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return n, nil
}

func (r *Runner) enabledLibraryIDs(ctx context.Context) ([]int64, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT id FROM emby_libraries WHERE is_enabled ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// heartbeat 沿用 worker_registry 的 Redis 心跳契约（15s 节流）。
func (r *Runner) heartbeat(ctx context.Context) {
	if r.redis == nil {
		return
	}
	r.hbMu.Lock()
	if time.Since(r.hbLastWrite) < 15*time.Second {
		r.hbMu.Unlock()
		return
	}
	r.hbLastWrite = time.Now()
	r.hbMu.Unlock()
	_ = r.redis.SetEX(ctx, "worker:heartbeat:merge_versions",
		strconv.FormatInt(time.Now().Unix(), 10), 3600)
	_ = r.redis.SetEX(ctx, "worker:alive:merge_versions", "1", 3600)
}

// Run 守护循环：启动先跑一轮，之后按配置间隔或 nudge 唤醒。
func (r *Runner) Run(ctx context.Context) error {
	if !r.moduleEnabled() {
		r.log.Info("版本合并工人已被 MERGE_VERSIONS_ENABLED 关闭")
		return nil
	}
	go r.watchScanDrain(ctx)
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				r.log.Warn("版本合并首轮异常", "error", rec)
			}
		}()
		r.MergeOnce(ctx)
	}()
	for {
		cfg := r.seriesMergeConfig(ctx)
		interval := time.Duration(cfg.IntervalSec * float64(time.Second))
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-r.wake:
			timer.Stop()
		case <-timer.C:
		}
		// 唤醒后清掉残留信号（Python wait 后 clear 同口径）。
		select {
		case <-r.wake:
		default:
		}
		func() {
			defer func() { r.heartbeat(ctx) }()
			defer func() {
				if rec := recover(); rec != nil {
					r.log.Warn("版本合并单轮异常", "error", rec)
				}
			}()
			r.MergeOnce(ctx)
		}()
		if ctx.Err() != nil {
			return nil
		}
	}
}

// RunOnce 跑一轮（框架 Oncer；模块开关关时空转）。
func (r *Runner) RunOnce(ctx context.Context) error {
	if !r.moduleEnabled() {
		return nil
	}
	r.MergeOnce(ctx)
	return nil
}

// watchScanDrain 是 nudge 的跨进程等价：Redis 桥 processing 列表
// 由非空变空 = 一轮扫描被 ack 完成 → 唤醒提前合并。
func (r *Runner) watchScanDrain(ctx context.Context) {
	if r.redis == nil {
		return
	}
	prev := int64(0)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		n, err := r.redis.LLen(ctx, drivechanges.ScanProcessingKey)
		if err != nil {
			continue
		}
		if prev > 0 && n == 0 {
			r.Wake()
		}
		prev = n
	}
}
