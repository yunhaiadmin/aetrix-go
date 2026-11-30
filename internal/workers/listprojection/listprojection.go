// Package listprojection 是第 3 步轻工人族的列表投影重建工人。
//
// 逐项对齐 Python backend/emby_server/list_projection.py 的
// rebuild_projection / refresh_now / run_rebuild_loop（规格 §13.5）：
// 目标库 = 启用非虚拟库；条目数 = lib.item_count 有值直接用、否则
// 实时计数（movie/series、未合并、未软删）；最早入库 = 每库
// min(date_added)；封面 tag = 无封面 "1"、有封面取文件 mtime、
// 读不到 "1"；整库重建走 staging 切换（build → 校验覆盖 → 删 +
// 插替换 live，覆盖不全抛错、live 原样保留）；computed_at 同批一致；
// 连续失败 ≥3 次日志升 ERROR。
//
// 与 Python 的明示差异（见规格 §13.8）：重建全程一事务（Go 用单 tx
// 替代 SQLAlchemy 会话的两次显式 flush；staging 删 + 插同 tx 内
// 顺序执行，唯一约束不冲突）；读口（load_projection /
// projection_health）属 API 层，不在本批。
package listprojection

import (
	"context"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// Config 是本工人的全部旋钮，键名与 Python env 逐字对齐。
type Config struct {
	Enabled     bool   // LIST_PROJECTION_ENABLED，默认开
	RefreshSec  int    // LIST_PROJECTION_REFRESH_SEC，默认 120，钳 10-3600
	MaxStaleSec int    // LIST_PROJECTION_MAX_STALE_SEC，默认 900，钳 60-86400
	ImageDir    string // EMBY_IMAGE_DIR / EMBY_CACHE_DIR 派生（封面 tag 用）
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

// ConfigFromEnv 按 Python 口径从配置层组装 Config。
func ConfigFromEnv(cfg *config.Config) Config {
	imageDir := strings.TrimSpace(cfg.Get("EMBY_IMAGE_DIR", ""))
	if imageDir == "" {
		base := strings.TrimSpace(cfg.Get("EMBY_CACHE_DIR", ""))
		if base == "" {
			base = "/tmp/aetrix_cache"
		}
		imageDir = filepath.Join(base, "images")
	}
	return Config{
		Enabled:     envInt(cfg, "LIST_PROJECTION_ENABLED", 1, 0, 1) == 1,
		RefreshSec:  envInt(cfg, "LIST_PROJECTION_REFRESH_SEC", 120, 10, 3600),
		MaxStaleSec: envInt(cfg, "LIST_PROJECTION_MAX_STALE_SEC", 900, 60, 86400),
		ImageDir:    imageDir,
	}
}

// Stats 是重建统计（与 Python rebuild_projection 的返回同键）。
type Stats struct {
	Libraries int
	Updated   int
	Deleted   int
}

// Store 是本工人对 PG 的全部需求。
type Store interface {
	// Rebuild 整库重建一次（build_staging → switch_to_staging，
	// 一事务；失败回滚、live 原样保留）。
	Rebuild(ctx context.Context) (Stats, error)
}

// FailureSnapshot 是当前连续失败态（运维/测试观察口；进程内计数，重启清零）。
type FailureSnapshot struct {
	ConsecutiveFailures int
	LastError           string
	LastFailedAt        time.Time
}

// Runner 是 list_projection 工人。
type Runner struct {
	cfg      Config
	store    Store
	imageDir string
	log      *slog.Logger
	counters *workers.Counters

	failMu   atomic.Int64
	lastErr  atomic.Value // string
	lastFail atomic.Value // time.Time
}

// New 建工人。
func New(cfg Config, store Store, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	return &Runner{
		cfg:      cfg,
		store:    store,
		imageDir: cfg.ImageDir,
		log:      log.With("runner", "list_projection"),
		counters: workers.NewCounters(),
	}
}

func (r *Runner) Name() string                { return "list_projection" }
func (r *Runner) Counters() *workers.Counters { return r.counters }

// FailureSnapshot 返回当前连续失败态。
func (r *Runner) FailureSnapshot() FailureSnapshot {
	var lastErr string
	if v := r.lastErr.Load(); v != nil {
		lastErr, _ = v.(string)
	}
	var lastFail time.Time
	if v := r.lastFail.Load(); v != nil {
		lastFail, _ = v.(time.Time)
	}
	return FailureSnapshot{
		ConsecutiveFailures: int(r.failMu.Load()),
		LastError:           lastErr,
		LastFailedAt:        lastFail,
	}
}

// RunOnce 跑一轮（框架 Oncer）。
func (r *Runner) RunOnce(ctx context.Context) error {
	_, err := r.RunBatch(ctx)
	return err
}

// Run 是守护循环：先跑一轮，之后每 RefreshSec 一轮。
func (r *Runner) Run(ctx context.Context) error {
	for {
		if _, err := r.RunBatch(ctx); err != nil && ctx.Err() == nil {
			r.log.Error("list projection round failed", "error", err)
			r.counters.Inc("round_errors")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Duration(r.cfg.RefreshSec) * time.Second):
		}
	}
}

// RunBatch 跑一轮重建；失败只记日志、不抛（与 Python refresh_now 同口径）。
func (r *Runner) RunBatch(ctx context.Context) (Stats, error) {
	var res Stats
	r.counters.Inc("rounds")
	if !r.cfg.Enabled {
		return res, nil
	}
	stats, err := r.store.Rebuild(ctx)
	if err != nil {
		n := r.failMu.Add(1)
		msg := err.Error()
		if len(msg) > 300 {
			msg = msg[:300]
		}
		r.lastErr.Store(msg)
		r.lastFail.Store(time.Now())
		if n >= 3 {
			r.log.Error("list projection rebuild failed repeatedly",
				"consecutive_failures", n, "error", err)
		} else {
			r.log.Warn("list projection rebuild failed", "error", err)
		}
		return res, nil
	}
	r.failMu.Store(0)
	r.lastErr.Store("")
	r.counters.Add("libraries", int64(stats.Libraries))
	r.counters.Add("updated", int64(stats.Updated))
	r.counters.Add("deleted", int64(stats.Deleted))
	r.log.Info("list projection round",
		"libraries", stats.Libraries, "updated", stats.Updated, "deleted", stats.Deleted)
	return stats, nil
}
