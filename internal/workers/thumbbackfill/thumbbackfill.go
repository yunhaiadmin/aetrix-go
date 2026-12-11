// Package thumbbackfill 是第 3 步第四个工人：缩略图补生成。
//
// 逐项对齐 Python image_store.backfill_thumbnails 的语义（规格
// docs/go-migration/workers-spec.md §12.1 对齐表）：水位
// system_configs.thumb_backfill_last_id 推进、按 id 分块取数、
// 每块一批后提交水位；每条目对 poster/backdrop 两路按
// EMBY_THUMB_WIDTHS 各档预生成 JPEG 缩略图（resized_variant 口径，
// 见 thumb.go），生成计数以条目计（任一变体落盘/已存在即 generated）。
//
// 与 Python 的明示差异见规格 §12.4：条间 0.05s 小睡不复刻（池并发
// 即上界，可选 rate 限速）、跨进程共享信号量的 busy 停批消失
// （FanOut 阻塞背压）、编码字节不承诺一致（CatmullRom＋标准库
// JPEG 基线 vs Lanczos＋Pillow 优化/隔行，判据＝变体文件集＋解码
// 尺寸＋计数一致）。
package thumbbackfill

import (
	"context"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/tokenbucket"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// WatermarkKey 是水位在 system_configs 里的键（与 Python 逐字一致）。
const WatermarkKey = "thumb_backfill_last_id"

// WatermarkDesc 是水位键的描述（与 Python write_values 逐字一致）。
const WatermarkDesc = "缩略图补生成水位（条目 id）"

// Config 是本工人的全部旋钮，键名与 Python env 逐字对齐。
type Config struct {
	LocalizeEnabled bool    // EMBY_LOCALIZE_IMAGES（默认关）
	ImageDir        string  // EMBY_IMAGE_DIR / EMBY_CACHE_DIR 派生
	Widths          []int   // EMBY_THUMB_WIDTHS，默认 160,320,600,640,1280
	MaxDim          int     // EMBY_THUMB_MAX_DIM，默认 4096
	MaxPixels       int64   // EMBY_THUMB_MAX_MEGAPIXELS（默认 25）×1e6
	Concurrency     int     // EMBY_THUMB_CONCURRENCY，默认 4（转换池大小）
	BatchSize       int     // GO_WORKER_THUMB_BACKFILL_BATCH，默认 200，钳 [1,2000]
	MaxSeconds      int     // GO_WORKER_THUMB_BACKFILL_MAX_SECONDS，默认 240
	PollSeconds     int     // GO_WORKER_THUMB_BACKFILL_POLL_SEC，默认 600
	ForegroundSec   float64 // FOREGROUND_ACTIVE_SECONDS，默认 60；<=0 关前台闸
	RatePerSec      float64 // GO_WORKER_THUMB_BACKFILL_RATE，默认 0=不限速
}

// envFlag 复刻 Python _env_flag：空→默认；不在 {0,false,no,off} 为真。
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

// envInt 复刻 Python env_int 的「缺省＋下限」再叠加本处上限钳制。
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
	if raw := strings.TrimSpace(cfg.Get(key, "")); raw != "" {
		if f, err := strconv.ParseFloat(raw, 64); err == nil {
			return f
		}
	}
	return def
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
	maxDim := envInt(cfg, "EMBY_THUMB_MAX_DIM", 4096, 64, 0)
	return Config{
		LocalizeEnabled: envFlag(cfg, "EMBY_LOCALIZE_IMAGES", false),
		ImageDir:        imageDir,
		Widths:          thumbWidths(cfg.Get("EMBY_THUMB_WIDTHS", ""), maxDim),
		MaxDim:          maxDim,
		MaxPixels:       int64(envInt(cfg, "EMBY_THUMB_MAX_MEGAPIXELS", 25, 1, 0)) * 1000000,
		Concurrency:     envInt(cfg, "EMBY_THUMB_CONCURRENCY", 4, 1, 0),
		BatchSize:       envInt(cfg, "GO_WORKER_THUMB_BACKFILL_BATCH", 200, 1, 2000),
		MaxSeconds:      envInt(cfg, "GO_WORKER_THUMB_BACKFILL_MAX_SECONDS", 240, 1, 0),
		PollSeconds:     envInt(cfg, "GO_WORKER_THUMB_BACKFILL_POLL_SEC", 600, 1, 0),
		ForegroundSec:   envFloat(cfg, "FOREGROUND_ACTIVE_SECONDS", 60),
		RatePerSec:      envFloat(cfg, "GO_WORKER_THUMB_BACKFILL_RATE", 0),
	}
}

// ItemRow 是一条待扫条目的图路径（NULL 已归一为空串）。
type ItemRow struct {
	ID       int64
	Poster   string
	Backdrop string
}

// Store 是本工人对 PG 的全部需求（接口隔离便于单测用假实现）。
type Store interface {
	// Watermark 读水位（缺失/非法按 0，与 Python 一致）。
	Watermark(ctx context.Context) (int64, error)
	// FetchBatch 取 id>after 的一批条目（id 升序）。
	FetchBatch(ctx context.Context, after int64, limit int) ([]ItemRow, error)
	// AnyScanning 是否有库正在扫描（让路闸）。
	AnyScanning(ctx context.Context) (bool, error)
	// SaveWatermark 提交水位（单键自带事务）。
	SaveWatermark(ctx context.Context, watermark int64) error
}

// Result 是一轮的计数（口径与 Python 返回 dict 一致）。
type Result struct {
	Processed int
	Generated int
	Skipped   int
	LastID    int64
	Done      bool
}

// Runner 是 thumb_backfill 工人。
type Runner struct {
	cfg      Config
	store    Store
	redis    *workers.RedisMini
	log      *slog.Logger
	counters *workers.Counters
	limiter  *tokenbucket.Limiter
	tmpSeq   atomic.Int64
	locks    sync.Map // map[string]*sync.Mutex：同一变体目标只生成一次
}

// New 建工人。redis 可为 nil（前台闸按不活跃降级）。
func New(cfg Config, store Store, redis *workers.RedisMini, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	r := &Runner{
		cfg:      cfg,
		store:    store,
		redis:    redis,
		log:      log.With("runner", "thumb_backfill"),
		counters: workers.NewCounters(),
	}
	if cfg.RatePerSec > 0 {
		r.limiter = tokenbucket.New(cfg.RatePerSec, 1)
	}
	return r
}

func (r *Runner) Name() string                { return "thumb_backfill" }
func (r *Runner) Counters() *workers.Counters { return r.counters }

// RunOnce 跑一轮（框架 Oncer）。
func (r *Runner) RunOnce(ctx context.Context) error {
	_, err := r.RunBatch(ctx)
	return err
}

// Run 是守护循环：先跑一轮，之后每 PollSeconds 一轮；轮次错误只记
// 日志不退出（与 janitor 周期里单钩子失败不拖累整轮的口径一致），
// ctx 取消即返回。
func (r *Runner) Run(ctx context.Context) error {
	for {
		if _, err := r.RunBatch(ctx); err != nil && ctx.Err() == nil {
			r.log.Error("thumb backfill round failed", "error", err)
			r.counters.Inc("round_errors")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Duration(r.cfg.PollSeconds) * time.Second):
		}
	}
}

// RunBatch 跑一轮批量补生成，返回本轮计数。
func (r *Runner) RunBatch(ctx context.Context) (Result, error) {
	var res Result
	r.counters.Inc("rounds")
	if !r.cfg.LocalizeEnabled {
		return res, nil
	}
	if scanning, err := r.store.AnyScanning(ctx); err != nil {
		return res, err
	} else if scanning {
		r.counters.Inc("yielded_scan")
		return res, nil
	}
	if r.cfg.ForegroundSec > 0 && workers.ForegroundActive(ctx, r.redis,
		time.Duration(r.cfg.ForegroundSec*float64(time.Second))) {
		r.counters.Inc("yielded_foreground")
		return res, nil
	}
	wm, err := r.store.Watermark(ctx)
	if err != nil {
		return res, err
	}
	res.LastID = wm
	deadline := time.Now().Add(time.Duration(r.cfg.MaxSeconds) * time.Second)
	for res.Processed < r.cfg.BatchSize && time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		rows, err := r.store.FetchBatch(ctx, wm, 500)
		if err != nil {
			return res, err
		}
		if len(rows) == 0 {
			res.Done = true
			break
		}
		lastID, err := r.processChunk(ctx, rows, &res, deadline)
		if err != nil {
			return res, err
		}
		wm = lastID
		res.LastID = wm
	}
	r.counters.Add("processed", int64(res.Processed))
	r.counters.Add("generated", int64(res.Generated))
	r.counters.Add("skipped", int64(res.Skipped))
	if res.Processed > 0 || res.Done {
		r.log.Info("thumb backfill round",
			"processed", res.Processed, "generated", res.Generated,
			"skipped", res.Skipped, "last_id", res.LastID, "done", res.Done)
	}
	return res, nil
}

// processChunk 处理一块（≤500 条）：先并行生成本块全部唯一
// （原图，宽度）变体，再按 id 顺序记账、提交水位。返回本块最后一条
// 已记账条目的 id（无记账时返回入参水位）。
func (r *Runner) processChunk(ctx context.Context, rows []ItemRow, res *Result, deadline time.Time) (int64, error) {
	// 收集唯一（原图，宽度）对：同图多条目只转一次；Python 靠变体
	// 已存在即复用达到同效，终态一致。
	type pair struct {
		path  string
		width int
	}
	slot := make(map[pair]int)
	var pairs []pair
	for _, row := range rows {
		for _, p := range [2]string{row.Poster, row.Backdrop} {
			if p == "" || !isCachedPath(r.cfg.ImageDir, p) {
				continue
			}
			for _, w := range r.cfg.Widths {
				pr := pair{path: p, width: w}
				if _, ok := slot[pr]; !ok {
					slot[pr] = len(pairs)
					pairs = append(pairs, pr)
				}
			}
		}
	}
	made := make([]bool, len(pairs))
	tasks := make([]func(ctx context.Context) error, len(pairs))
	for i, pr := range pairs {
		i, pr := i, pr
		tasks[i] = func(ctx context.Context) error {
			if r.limiter != nil {
				if err := r.limiter.Wait(ctx); err != nil {
					return err
				}
			}
			made[i] = r.resizedVariant(ctx, pr.path, pr.width) != ""
			return nil
		}
	}
	workers.FanOut(ctx, r.cfg.Concurrency, tasks)

	lastID := res.LastID
	advanced := false
	for _, row := range rows {
		if res.Processed >= r.cfg.BatchSize || time.Now().After(deadline) {
			break
		}
		got := false
		for _, p := range [2]string{row.Poster, row.Backdrop} {
			if p == "" || !isCachedPath(r.cfg.ImageDir, p) {
				continue
			}
			for _, w := range r.cfg.Widths {
				if made[slot[pair{path: p, width: w}]] {
					got = true
				}
			}
		}
		lastID = row.ID
		advanced = true
		res.Processed++
		if got {
			res.Generated++
		} else {
			res.Skipped++
		}
		res.LastID = lastID
	}
	if advanced {
		if err := r.store.SaveWatermark(ctx, lastID); err != nil {
			return lastID, err
		}
	}
	return lastID, nil
}
