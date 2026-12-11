// Package janitor 是第 3 步收口工人：Python 运行期维护（janitor）本体。
//
// 逐项对齐 Python backend/emby_server/maintenance.py 的 janitor_tick
// (heavy=True)（规格 §22）：播放会话回收/裁剪、过期 token 清理、分类
// 关联表回填与孤儿清理、DateLastContentAdded 物化列回填、扫描目录
// 指纹/流水回收、三类事件留痕按保留期清理、图片缓存清理、AI 用量
// 清理、字幕缓存淘汰、TMDB 磁盘缓存巡检、空闲内存回收。
//
// 不在本工人范围（规格 §22.1 盘点表写明归属）：
//   - 启动维护的扫描三件套（复位残留标志/收尾中断流水/自动续扫）与
//     1 分钟阈值启动回收——与 scanner 进程内状态绑死，归第 4 步；
//   - 缩略图补生成与 WebP 存量转换两个 janitor 内钩子——已先行迁出
//     （§12/§4），tick 里恒为 0/false，与 Python 关闸后口径一致；
//   - resource_report / active_scan_count 是健康检查只读口，非职责。
//
// 与 Python 的形态差异（发挥 Go 优势，终态不变）：Python tick 是单
// 线程顺序跑完所有分项；Go 把互不依赖的分项用 errgroup 有界扇出
// （SetLimit 4），分项失败各自隔离（记日志＋计数、该项归 0），与
// Python「分项抛、tick 记 warning 继续」同口径。图片引用集沿用
// C-05 的快照＋增量合并（进程内缓存，水位推进），不每轮全表扫。
package janitor

import (
	"context"
	"log/slog"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/errgroup"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// Config 是本工人的全部旋钮，键名与 Python env 逐字对齐。
type Config struct {
	IntervalSec         int     // MAINTENANCE_INTERVAL，默认 600，下限 60
	StaleSessionMinutes int     // SESSION_STALE_MINUTES，默认 10
	SessionRetentionDay float64 // SESSION_RETENTION_DAYS，默认 0（不裁剪）
	SubCacheDir         string  // EMBY_SUBTITLE_DIR / EMBY_CACHE_DIR 派生
	SubCacheMaxFiles    int     // SUB_CACHE_MAX_FILES，默认 2000
	SubCacheMaxDays     float64 // SUB_CACHE_MAX_DAYS，默认 7
	ImageDir            string  // EMBY_IMAGE_DIR / EMBY_CACHE_DIR 派生
	LocalizeImages      bool    // EMBY_LOCALIZE_IMAGES，默认关（图片清理总闸）
	ImageGraceSeconds   int     // EMBY_IMAGE_GRACE_SECONDS，默认 3600，下限 0
	ImageCacheMB        int     // EMBY_IMAGE_CACHE_MB，默认 2048，下限 0
	ImageRefTTLSeconds  int     // EMBY_IMAGE_REF_CACHE_TTL_SECONDS，默认 21600，下限 0
	ThumbWidths         []int   // EMBY_THUMB_WIDTHS，默认 160,320,600,640,1280
	TmdbCacheDir        string  // EMBY_TMDB_CACHE_DIR / EMBY_CACHE_DIR 派生
	TmdbCacheEnabled    bool    // EMBY_TMDB_CACHE，默认开
	TmdbCacheMB         int     // EMBY_TMDB_CACHE_MB，默认 256，下限 0
	TmdbMaxTTLSeconds   int     // max(TTL_SEARCH, TTL_NEGATIVE, TTL_DETAILS)，各有下限 60
	ScanRunKeep         int     // EMBY_SCAN_HISTORY，默认 20，钳 [1,10000]
	FacetsBatch         int     // ITEM_FACETS_BACKFILL_BATCH，默认 2000
	AIUsageKeepDays     int     // prune_ai_usage 固定 90（Python 签名默认，tick 不改）
}

func envInt(cfg *config.Config, key string, def, min, max int) int {
	v := def
	if raw := strings.TrimSpace(cfg.Get(key, "")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			v = n
		}
	}
	if v < min {
		v = min
	}
	if max > 0 && v > max {
		v = max
	}
	return v
}

func envFloat(cfg *config.Config, key string, def float64) float64 {
	v := def
	if raw := strings.TrimSpace(cfg.Get(key, "")); raw != "" {
		if f, err := strconv.ParseFloat(raw, 64); err == nil {
			v = f
		}
	}
	return v
}

func envFlag(cfg *config.Config, key string, def bool) bool {
	raw := strings.ToLower(strings.TrimSpace(cfg.Get(key, "")))
	if raw == "" {
		return def
	}
	switch raw {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// thumbWidths 复刻 Python image_store.thumb_widths：逗号分隔、非法跳过、
// 钳 [1,4096]、去重保序、空回落 [320]。
func thumbWidths(cfg *config.Config) []int {
	raw := strings.TrimSpace(cfg.Get("EMBY_THUMB_WIDTHS", ""))
	if raw == "" {
		raw = "160,320,600,640,1280"
	}
	var out []int
	seen := map[int]bool{}
	for _, part := range strings.Split(raw, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || n < 1 || n > 4096 || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	if len(out) == 0 {
		return []int{320}
	}
	return out
}

func cacheBase(cfg *config.Config) string {
	base := strings.TrimSpace(cfg.Get("EMBY_CACHE_DIR", ""))
	if base == "" {
		base = "/tmp/aetrix_cache"
	}
	return base
}

func deriveDir(cfg *config.Config, key, sub string) string {
	if v := strings.TrimSpace(cfg.Get(key, "")); v != "" {
		return v
	}
	return filepath.Join(cacheBase(cfg), sub)
}

// ConfigFromEnv 按 Python 口径从配置层组装 Config。
func ConfigFromEnv(cfg *config.Config) Config {
	ttlSearch := envInt(cfg, "EMBY_TMDB_TTL_SEARCH", 7*86400, 60, 0)
	ttlNegative := envInt(cfg, "EMBY_TMDB_TTL_NEGATIVE", 86400, 60, 0)
	ttlDetails := envInt(cfg, "EMBY_TMDB_TTL_DETAILS", 30*86400, 60, 0)
	maxTTL := ttlSearch
	if ttlNegative > maxTTL {
		maxTTL = ttlNegative
	}
	if ttlDetails > maxTTL {
		maxTTL = ttlDetails
	}
	return Config{
		IntervalSec:         envInt(cfg, "MAINTENANCE_INTERVAL", 600, 60, 0),
		StaleSessionMinutes: envInt(cfg, "SESSION_STALE_MINUTES", 10, 0, 0),
		SessionRetentionDay: envFloat(cfg, "SESSION_RETENTION_DAYS", 0),
		SubCacheDir:         deriveDir(cfg, "EMBY_SUBTITLE_DIR", "subs"),
		SubCacheMaxFiles:    envInt(cfg, "SUB_CACHE_MAX_FILES", 2000, 0, 0),
		SubCacheMaxDays:     envFloat(cfg, "SUB_CACHE_MAX_DAYS", 7),
		ImageDir:            deriveDir(cfg, "EMBY_IMAGE_DIR", "images"),
		LocalizeImages:      envFlag(cfg, "EMBY_LOCALIZE_IMAGES", false),
		ImageGraceSeconds:   envInt(cfg, "EMBY_IMAGE_GRACE_SECONDS", 3600, 0, 0),
		ImageCacheMB:        envInt(cfg, "EMBY_IMAGE_CACHE_MB", 2048, 0, 0),
		ImageRefTTLSeconds:  envInt(cfg, "EMBY_IMAGE_REF_CACHE_TTL_SECONDS", 21600, 0, 0),
		ThumbWidths:         thumbWidths(cfg),
		TmdbCacheDir:        deriveDir(cfg, "EMBY_TMDB_CACHE_DIR", "tmdb"),
		TmdbCacheEnabled:    envFlag(cfg, "EMBY_TMDB_CACHE", true),
		TmdbCacheMB:         envInt(cfg, "EMBY_TMDB_CACHE_MB", 256, 0, 0),
		TmdbMaxTTLSeconds:   maxTTL,
		ScanRunKeep:         envInt(cfg, "EMBY_SCAN_HISTORY", 20, 1, 10000),
		FacetsBatch:         envInt(cfg, "ITEM_FACETS_BACKFILL_BATCH", 2000, 1, 0),
		AIUsageKeepDays:     90,
	}
}

// Result 是一轮 tick 的全部分项计数，键与 Python janitor_tick 返回
// 字典对齐（thumbs_* 两键是已迁出钩子的占位，恒 0/false；
// query_plans_optimized 在 PG 下恒 false；idle_gc_done 见 §22.5）。
// last_content 回填数不进 Result（Python 该项只记日志），单独返回。
type Result struct {
	SessionsReaped        int
	SessionsPruned        int
	SubtitleCachePruned   int
	TmdbCachePruned       int
	ItemFacetsBackfilled  int
	ItemFacetsOrphans     int
	ScanDirStatesPruned   int
	ScanRunsPruned        int
	DecisionRoundsPruned  int
	DriveErrorEventsPrune int
	PlayAccessEventsPrune int
	EmbyTokensPurged      int
	ImagesPruned          int
	ImagesFreedBytes      int64
	AIUsagePruned         int
	ThumbsBackfilled      int
	ThumbsBackfillDone    bool
	QueryPlansOptimized   bool
	IdleGC                bool
}

// Store 是本工人对 PG 的全部需求。
type Store interface {
	ReapStaleSessions(ctx context.Context, staleMinutes int) (reaped, settled int, err error)
	PruneSessions(ctx context.Context, retentionDays float64) (int, error)
	PurgeExpiredTokens(ctx context.Context) (int, error)
	FacetsBackfill(ctx context.Context, batch int) (int, error)
	FacetsResyncModified(ctx context.Context, batch int) (int, error)
	FacetsPruneOrphans(ctx context.Context) (int, error)
	LastContentBackfill(ctx context.Context, batch int) (int, error)
	PruneScanDirStates(ctx context.Context) (int, error)
	PruneScanRuns(ctx context.Context, keep int) (int, error)
	PurgeByRetention(ctx context.Context, table, configKey string, defDays int) (int, error)
	PruneAIUsage(ctx context.Context, keepDays int) (int, error)
	AnyScanRunning(ctx context.Context) (bool, error)
	// 引用集构建（图片清理用）：与 Python _scan_referenced_basenames
	// 同口径，按 id 上界分批扫，把引用名并入 into。
	ScanReferenced(ctx context.Context, itemCap, peopleCap int64, into map[string]bool) error
	MergeReferenced(ctx context.Context, itemFrom, itemCap, peopleFrom, peopleCap int64, into map[string]bool) error
	MaxIDs(ctx context.Context) (itemMax, peopleMax int64, err error)
}

// Runner 是 janitor 工人。
type Runner struct {
	cfg      Config
	store    Store
	log      *slog.Logger
	counters *workers.Counters

	refMu    sync.Mutex
	refState *refState
}

type refState struct {
	builtAt  time.Time
	names    map[string]bool
	itemWM   int64
	peopleWM int64
}

// New 建工人。
func New(cfg Config, store Store, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	return &Runner{
		cfg:      cfg,
		store:    store,
		log:      log.With("runner", "janitor"),
		counters: workers.NewCounters(),
	}
}

func (r *Runner) Name() string                { return "janitor" }
func (r *Runner) Counters() *workers.Counters { return r.counters }

// RunOnce 跑一轮（框架 Oncer）。
func (r *Runner) RunOnce(ctx context.Context) error {
	_, err := r.RunBatch(ctx)
	return err
}

// Run 是守护循环：启动即跑一轮，之后每 IntervalSec 一轮（与 Python
// start_janitor「首拍不等」同口径）。
func (r *Runner) Run(ctx context.Context) error {
	for {
		if _, err := r.RunBatch(ctx); err != nil && ctx.Err() == nil {
			r.log.Error("janitor round failed", "error", err)
			r.counters.Inc("round_errors")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Duration(r.cfg.IntervalSec) * time.Second):
		}
	}
}

// subDuty 是一个可隔离失败的分项：返回 error 时该项计数归 0、记
// warning 后继续（Python tick 同口径）。
func (r *Runner) subDuty(name string, fn func() error) {
	if err := fn(); err != nil {
		r.log.Warn("janitor sub-duty failed", "duty", name, "error", err)
		r.counters.Inc("sub_errors")
	}
}

// lastContentBatch 是 DateLastContentAdded 回填的单批条数（Python
// last_content.BACKFILL_BATCH 固定 2000，无 env 旋钮）。
const lastContentBatch = 2000

// RunBatch 跑一轮 tick。分项编排：会话组与 token 顺序跑（Python
// 前两块）；其余 DB 分项 errgroup 有界扇出（互不依赖、表互不重
// 叠）；文件分项（图片/字幕/TMDB 缓存）在扇出后跑；空闲 GC 最后。
func (r *Runner) RunBatch(ctx context.Context) (Result, error) {
	var res Result
	var lastContent int
	r.counters.Inc("rounds")

	// ---- 会话组（Python tick 第一块）----
	r.subDuty("sessions", func() error {
		reaped, settled, err := r.store.ReapStaleSessions(ctx, r.cfg.StaleSessionMinutes)
		if err != nil {
			return err
		}
		res.SessionsReaped = reaped
		r.counters.Add("sessions_reaped", int64(reaped))
		r.counters.Add("sessions_settled", int64(settled))
		pruned, err := r.store.PruneSessions(ctx, r.cfg.SessionRetentionDay)
		if err != nil {
			return err
		}
		res.SessionsPruned = pruned
		r.counters.Add("sessions_pruned", int64(pruned))
		return nil
	})
	r.subDuty("emby_tokens", func() error {
		n, err := r.store.PurgeExpiredTokens(ctx)
		if err != nil {
			return err
		}
		res.EmbyTokensPurged = n
		r.counters.Add("emby_tokens_purged", int64(n))
		return nil
	})

	// ---- DB 分项扇出（表互不重叠，SetLimit 4 有界并发）----
	g, _ := errgroup.WithContext(ctx)
	g.SetLimit(4)
	var mu sync.Mutex
	set := func(dst *int, key string, n int) {
		mu.Lock()
		*dst = n
		mu.Unlock()
		r.counters.Add(key, int64(n))
	}
	duty := func(name string, fn func() (int, error), dst *int, key string) {
		g.Go(func() error {
			r.subDuty(name, func() error {
				n, err := fn()
				if err != nil {
					return err
				}
				set(dst, key, n)
				return nil
			})
			return nil
		})
	}
	// facets 回填与孤儿清理同组顺序（Python 同一块内先后调用）；
	// 其后接 date_modified 重扫（MB-15，计数只进计数器/日志、
	// 不进 Result，与 last_content 同口径）。
	var facetsResynced int
	g.Go(func() error {
		r.subDuty("item_facets", func() error {
			n, err := r.store.FacetsBackfill(ctx, r.cfg.FacetsBatch)
			if err != nil {
				return err
			}
			set(&res.ItemFacetsBackfilled, "item_facets_backfilled", n)
			m, err := r.store.FacetsPruneOrphans(ctx)
			if err != nil {
				return err
			}
			set(&res.ItemFacetsOrphans, "item_facets_orphans", m)
			k, err := r.store.FacetsResyncModified(ctx, r.cfg.FacetsBatch)
			if err != nil {
				return err
			}
			facetsResynced = k
			r.counters.Add("item_facets_resynced", int64(k))
			return nil
		})
		return nil
	})
	duty("last_content", func() (int, error) {
		return r.store.LastContentBackfill(ctx, lastContentBatch)
	}, &lastContent, "last_content_backfilled")
	duty("scan_dir_states", func() (int, error) {
		return r.store.PruneScanDirStates(ctx)
	}, &res.ScanDirStatesPruned, "scan_dir_states_pruned")
	duty("scan_runs", func() (int, error) {
		return r.store.PruneScanRuns(ctx, r.cfg.ScanRunKeep)
	}, &res.ScanRunsPruned, "scan_runs_pruned")
	duty("decision_rounds", func() (int, error) {
		return r.store.PurgeByRetention(ctx, "transfer_decision_rounds",
			"transfer_decision_rounds_retention_days", 30)
	}, &res.DecisionRoundsPruned, "decision_rounds_pruned")
	duty("drive_error_events", func() (int, error) {
		return r.store.PurgeByRetention(ctx, "drive_api_error_events",
			"drive_api_error_events_retention_days", 14)
	}, &res.DriveErrorEventsPrune, "drive_error_events_pruned")
	duty("play_access_events", func() (int, error) {
		return r.store.PurgeByRetention(ctx, "drive_play_access_events",
			"play_access_events_retention_days", 30)
	}, &res.PlayAccessEventsPrune, "play_access_events_pruned")
	duty("ai_usage", func() (int, error) {
		return r.store.PruneAIUsage(ctx, r.cfg.AIUsageKeepDays)
	}, &res.AIUsagePruned, "ai_usage_pruned")
	_ = g.Wait()

	// last_content 计数只进日志/计数器，不进 Result（Python tick
	// 的 result 键集合被冒烟契约钉死，该项只记日志——同口径）。
	if lastContent > 0 {
		r.log.Info("janitor last_content backfilled", "rows", lastContent)
	}
	if facetsResynced > 0 {
		r.log.Info("janitor item_facets resynced (modified)", "rows", facetsResynced)
	}

	// ---- 文件分项 ----
	r.subDuty("images", func() error {
		removed, freed, err := r.pruneImages(ctx)
		if err != nil {
			return err
		}
		res.ImagesPruned = removed
		res.ImagesFreedBytes = freed
		r.counters.Add("images_pruned", int64(removed))
		r.counters.Add("images_freed_bytes", freed)
		return nil
	})
	r.subDuty("subtitle_cache", func() error {
		n := pruneSubtitleCache(r.cfg.SubCacheDir, r.cfg.SubCacheMaxFiles,
			r.cfg.SubCacheMaxDays, time.Now())
		res.SubtitleCachePruned = n
		r.counters.Add("subtitle_cache_pruned", int64(n))
		return nil
	})
	r.subDuty("tmdb_cache", func() error {
		expired, evicted := pruneTmdbCache(r.cfg.TmdbCacheDir,
			r.cfg.TmdbCacheEnabled, int64(r.cfg.TmdbCacheMB)*1024*1024,
			r.cfg.TmdbMaxTTLSeconds, time.Now())
		res.TmdbCachePruned = expired + evicted
		r.counters.Add("tmdb_cache_pruned", int64(expired+evicted))
		return nil
	})

	// ---- 空闲 GC（Go 等价：无扫描在跑时回收并把空闲页还给 OS）----
	r.subDuty("idle_gc", func() error {
		running, err := r.store.AnyScanRunning(ctx)
		if err != nil {
			return err
		}
		if !running {
			runtime.GC()
			debug.FreeOSMemory()
			res.IdleGC = true
			r.counters.Inc("idle_gc_done")
		}
		return nil
	})

	r.log.Info("janitor round",
		"sessions_reaped", res.SessionsReaped,
		"sessions_pruned", res.SessionsPruned,
		"subtitle_cache_pruned", res.SubtitleCachePruned,
		"tmdb_cache_pruned", res.TmdbCachePruned,
		"item_facets_backfilled", res.ItemFacetsBackfilled,
		"item_facets_orphans", res.ItemFacetsOrphans,
		"scan_dir_states_pruned", res.ScanDirStatesPruned,
		"scan_runs_pruned", res.ScanRunsPruned,
		"decision_rounds_pruned", res.DecisionRoundsPruned,
		"drive_error_events_pruned", res.DriveErrorEventsPrune,
		"play_access_events_pruned", res.PlayAccessEventsPrune,
		"emby_tokens_purged", res.EmbyTokensPurged,
		"images_pruned", res.ImagesPruned,
		"images_freed_bytes", res.ImagesFreedBytes,
		"ai_usage_pruned", res.AIUsagePruned,
		"thumbs_backfilled", res.ThumbsBackfilled,
		"thumbs_backfill_done", res.ThumbsBackfillDone,
		"query_plans_optimized", res.QueryPlansOptimized,
		"idle_gc_done", res.IdleGC)
	return res, nil
}
