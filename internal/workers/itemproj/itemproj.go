// Package itemproj 是第 3 步轻工人族的条目排序投影重建工人。
//
// 逐项对齐 Python backend/emby_server/item_sort_projection.py 的
// rebuild_projection / refresh_now / run_rebuild_loop（规格 §13.6）：
// 目标库 = 启用非虚拟库；活条目 = movie/series、未软删、未合并、
// 未隐藏；title_key = pinyin_full(name)，year_key =
// production_year（空 = NULL）；增量重建：缺行补、键变化重算、
// 失效行删；脏检查只认键比较（MediaItem 无 updated_at）；
// computed_at 同批一致；失败只记警告、不抛。
//
// 与 Python 的明示差异（见规格 §13.8）：重建全程一事务（Go 用单 tx
// 替代 SQLAlchemy 会话；upsert 在 Go 侧先比后写，updated 计数与
// Python 的脏检查同口径）；读口（游标分页 _projection_page /
// live_page / load_page）属 API 层，不在本批。
//
// 剧集扩展（2026-12-05 后端长期优化第二步）：同一轮重建里另行
// 维护 emby_episode_sort_projection（见 episodes.go 与
// deploy/migrations/20261205_episode_sort_projection.sql）——
// 把 readapi 递归剧集列表的去重主记录序物化，供 readapi 投影
// 读法分页。与 emby_item_sort_projection 分表是刻意的兼容
// 隔离：biz 的覆盖计数查询不带类型过滤，episode 行进同表会
// 令 biz 投影路径恒回落。
//
// movie/series 扩展（2026-12-14 投影程序 C1）：同一轮重建里
// 另行维护 emby_movie_series_sort_projection（见 movieseries.go
// 与 deploy/migrations/20261214_movie_series_sort_projection.sql）
// ——全库 movie/series SortName 序的成员行物化，覆盖纯 C 与
// 近 C 变体（provider/用户态过滤）；C1 只写影子＋readapi
// 影子对拍，不切读路径。
package itemproj

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/pinyin"
)

// idleForceRefreshWindow 是无变更空转跳过的兜底强制重刷窗口：即使
// 源表写计数指纹与基线相同，距上次成功重建满这么久也强制整轮重建。
// 用于兜住 pg_stat 探针反映不到的变化（TRUNCATE 不计入 n_tup_del、
// 不经过表写计数的外部改写等）；正常 DB 写入由指纹逐轮探测。
const idleForceRefreshWindow = 30 * time.Minute

// Config 是本工人的全部旋钮，键名与 Python env 逐字对齐。
type Config struct {
	Enabled     bool // ITEM_CURSOR_PAGINATION_ENABLED，默认关
	RefreshSec  int  // ITEM_SORT_PROJECTION_REFRESH_SEC，默认 300，钳 10-3600
	MaxStaleSec int  // ITEM_SORT_PROJECTION_MAX_STALE_SEC，默认 900，钳 60-86400
	// ShelfGate 是 IDENTITY_SHELF_GATE（默认开，与 readapi 同键
	// 同口径）：剧集投影的候选集按此模式构建，模式随状态行落库，
	// readapi 只在与自身模式一致时才用投影。movie/series 成员
	// 投影不按此开关过滤候选（has_identity 随行落库），只用它
	// 算 is_winner 与状态行模式；biz 的 item 投影不受影响。
	ShelfGate bool
}

// ConfigFromEnv 按 Python 口径从配置层组装 Config。
func ConfigFromEnv(cfg *config.Config) Config {
	return Config{
		Enabled:     envx.IntClampDef(cfg.Get("ITEM_CURSOR_PAGINATION_ENABLED", ""), 0, 0, 1) == 1,
		RefreshSec:  envx.IntClampDef(cfg.Get("ITEM_SORT_PROJECTION_REFRESH_SEC", ""), 300, 10, 3600),
		MaxStaleSec: envx.IntClampDef(cfg.Get("ITEM_SORT_PROJECTION_MAX_STALE_SEC", ""), 900, 60, 86400),
		ShelfGate:   envx.IntClampDef(cfg.Get("IDENTITY_SHELF_GATE", ""), 1, 0, 1) == 1,
	}
}

// Stats 是重建统计（与 Python rebuild_projection 的返回同键）。
type Stats struct {
	Libraries       int
	Updated         int
	Deleted         int
	EpisodesUpdated int // 剧集投影本轮新增+更新行数
	EpisodesDeleted int // 剧集投影本轮删除行数
	// MovieSeriesUpdated/Deleted 是 movie/series 成员投影
	// （C1 写侧影子）本轮新增+更新 / 删除行数。
	MovieSeriesUpdated int
	MovieSeriesDeleted int
}

// LiveItem 是一条活条目（重建输入）。
type LiveItem struct {
	ID             int64
	LibraryID      int64
	Name           string
	ProductionYear *int
}

// ExistingRow 是一行现存投影。
type ExistingRow struct {
	ItemID    int64
	LibraryID int64
	TitleKey  string
	YearKey   *int
}

// ComputeKeys 复刻 compute_keys：title_key = pinyin_full(name)，
// year_key = production_year（空 = NULL）。
func ComputeKeys(item LiveItem) (string, *int) {
	return pinyin.Full(item.Name), item.ProductionYear
}

// Store 是本工人对 PG 的全部需求。
type Store interface {
	// Rebuild 增量重建一次（一事务；失败回滚、旧行原样保留）。
	// shelfGate 是本轮剧集投影候选集的货架门模式。
	Rebuild(ctx context.Context, shelfGate bool) (Stats, error)
	// ChangeFingerprint 返回源表（emby_items / emby_libraries）的
	// 轻量变更指纹（projchange 相关列变更版本；未就绪时回落
	// pg_stat_all_tables 整表写计数）。
	// 只读系统视图，不取表锁、不扫源表。
	ChangeFingerprint(ctx context.Context) (string, error)
	// TouchFreshness 在无变更空转轮只推进投影状态行的 computed_at，
	// 不扫源表、不重写投影行，保持读侧新鲜度门通过。
	TouchFreshness(ctx context.Context) error
}

// Runner 是 item_sort_projection 工人。
type Runner struct {
	cfg      Config
	store    Store
	log      *slog.Logger
	counters *workers.Counters

	mu              sync.Mutex
	hasBaseline     bool
	lastFingerprint string
	lastRebuild     time.Time
	now             func() time.Time // 测试注入时钟；nil = time.Now
}

// New 建工人。
func New(cfg Config, store Store, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	return &Runner{
		cfg:      cfg,
		store:    store,
		log:      log.With("runner", "item_sort_projection"),
		counters: workers.NewCounters(),
		now:      time.Now,
	}
}

func (r *Runner) Name() string                { return "item_sort_projection" }
func (r *Runner) Counters() *workers.Counters { return r.counters }

// RunOnce 跑一轮（框架 Oncer）。
func (r *Runner) RunOnce(ctx context.Context) error {
	_, err := r.RunBatch(ctx)
	return err
}

// Run 是守护循环：先跑一轮，之后每 RefreshSec 一轮。
func (r *Runner) Run(ctx context.Context) error {
	for {
		if _, err := r.RunBatch(ctx); err != nil && ctx.Err() == nil {
			r.log.Error("item sort projection round failed", "error", err)
			r.counters.Inc("round_errors")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Duration(r.cfg.RefreshSec) * time.Second):
		}
	}
}

func (r *Runner) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// canSkipIdle 判断本轮能否跳过全量重建：探针成功、存在上次成功
// 重建记下的基线、指纹与基线相同、且距上次成功重建未满兜底窗口。
// 首次运行／进程重启（无基线）、指纹变化、探针失败、超过兜底
// 窗口一律整轮重建。
func (r *Runner) canSkipIdle(fp string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.hasBaseline || fp != r.lastFingerprint {
		return false
	}
	return r.clock().Sub(r.lastRebuild) < idleForceRefreshWindow
}

// recordRebuild 在整轮重建成功后推进基线与时刻。指纹是重建开始前
// 读到的快照：重建期间发生的新写入会让下一轮指纹偏离基线，必然
// 触发重建，不会漏刷。探针失败时清掉基线，探针恢复后先补一轮重建。
func (r *Runner) recordRebuild(fp string, probeOK bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !probeOK {
		r.hasBaseline = false
		return
	}
	r.hasBaseline = true
	r.lastFingerprint = fp
	r.lastRebuild = r.clock()
}

// RunBatch 跑一轮重建；失败只记警告、不抛（与 Python refresh_now 同口径）。
//
// 每轮先读一次轻量源表变更指纹（projchange 相关列版本，不扫表）：
// 指纹与上次成功重建前的基线相同且未超过兜底窗口时，跳过整轮
// 重建，只把投影状态行 computed_at 推到当前时刻（读侧新鲜度门
// 照常通过）。探针失败按「疑似有变」回落整轮重建。
func (r *Runner) RunBatch(ctx context.Context) (Stats, error) {
	var res Stats
	r.counters.Inc("rounds")
	if !r.cfg.Enabled {
		return res, nil
	}
	fp, probeErr := r.store.ChangeFingerprint(ctx)
	if probeErr != nil {
		r.log.Warn("item sort projection change probe failed; rebuilding", "error", probeErr)
	}
	if probeErr == nil && r.canSkipIdle(fp) {
		if err := r.store.TouchFreshness(ctx); err == nil {
			r.counters.Inc("rounds_skipped")
			r.log.Debug("item sort projection unchanged; rebuild skipped")
			return res, nil
		} else {
			r.log.Warn("item sort projection freshness touch failed; rebuilding", "error", err)
		}
	}
	stats, err := r.store.Rebuild(ctx, r.cfg.ShelfGate)
	if err != nil {
		r.log.Warn("item sort projection rebuild failed", "error", err)
		return res, nil
	}
	r.recordRebuild(fp, probeErr == nil)
	r.counters.Add("libraries", int64(stats.Libraries))
	r.counters.Add("updated", int64(stats.Updated))
	r.counters.Add("deleted", int64(stats.Deleted))
	r.counters.Add("episodes_updated", int64(stats.EpisodesUpdated))
	r.counters.Add("episodes_deleted", int64(stats.EpisodesDeleted))
	r.counters.Add("movie_series_updated", int64(stats.MovieSeriesUpdated))
	r.counters.Add("movie_series_deleted", int64(stats.MovieSeriesDeleted))
	r.log.Info("item sort projection round",
		"libraries", stats.Libraries, "updated", stats.Updated, "deleted", stats.Deleted,
		"episodes_updated", stats.EpisodesUpdated, "episodes_deleted", stats.EpisodesDeleted,
		"movie_series_updated", stats.MovieSeriesUpdated, "movie_series_deleted", stats.MovieSeriesDeleted)
	return stats, nil
}
