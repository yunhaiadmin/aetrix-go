// Package coverrotation 是第 3 步第十一个工人：封面每日换组
// （调度＋渲染整套在 Go 侧从零重写，规格 §21）。
//
// Python 侧形态（cedar-stack）：cover_rotation.py 的调度线程只把
// 任务塞进 API 进程的内存队列（api/library_cover.py 的
// _COVER_PENDING/_COVER_WAKE），同进程的 _cover_worker 线程再用
// library_cover_render.py（613 行 PIL）渲染。Go 是独立进程，塞不进
// 那个内存队列——本包按用户 2026-11-30 亲令整套重写：调度判定、
// 选库口径、渲染、落盘、写回都在本进程内完成，不再依赖 Python
// 进程内队列。
//
// 语义对齐（逐项核对 cedar-tip 源码，规格 §21.1）：
//   - 到期判定：本地时间 hour >= ROTATION_HOUR（默认 5）且
//     system_configs 的 library_cover_daily_rotation_last_date
//     != 今天（ISO 日期）；跑完（哪怕 0 个库）必写日期标记；
//   - 选库：全部库按 id 升序，cover_refresh_mode == daily（显式档位
//     优先，NULL 按 cover_auto_regen 现推 on_new/off）＋
//     cover_template 非空 ＋ 非手传封面（cover_source 推导：显式
//     generated/upload 优先；NULL 时无 cover_path → 无来源、有
//     template → generated、无 template 有图 → upload）；单轮上限
//     MAX_LIBS_PER_RUN（默认 200，只数成功入选的库）；
//   - 渲染前第二道闸：任务执行时重读库行再判手传/样式（与 Python
//     队列 worker 的二次判据同口径）；
//   - 渲染失败（无可用海报/拼不出图）不动旧封面、不写库，只计数；
//   - 落盘：library-covers/<guid>.<8 位随机十六进制>.webp 版本化
//     文件，tmp＋fsync＋rename 原子发布；DB 提交后清理旧图：生成
//     封面的相对路径直接按 imageDir 定位并真删（审计 M-4 修复，
//     旧实现照 Python local_path 哈希成不存在路径导致旧图永久
//     泄漏；路径经穿越校验），其余历史值仍按 image_store.local_path
//     口径（见 render.go 的 cleanupOldCover 注释）。
//
// 与 Python 的明示差异见规格 §21.5（渲染像素不逐字一致、首检时点、
// 跨进程互斥、队列状态字典不复刻等）。
package coverrotation

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/tokenbucket"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// 与 Python 同名同值的常量/键。
const (
	// LastRunKey 是 system_configs 里上次运行日期的键（ISO 日期）。
	LastRunKey = "library_cover_daily_rotation_last_date"

	// ModeDaily 等是 cover_refresh_mode 的档位值。
	ModeOff   = "off"
	ModeOnNew = "on_new"
	ModeDaily = "daily"

	// SourceGenerated / SourceUpload 是 cover_source 的来源值。
	SourceGenerated = "generated"
	SourceUpload    = "upload"
)

// Config 是本工人的全部旋钮。键名与 Python env 逐字对齐的用 Python
// 名；Go 侧独有的用 GO_WORKER_COVER_ROTATION_ 前缀。
type Config struct {
	CheckInterval  time.Duration // COVER_ROTATION_CHECK_SECONDS，默认 1800，钳 >=60
	RotationHour   int           // COVER_DAILY_ROTATION_HOUR，默认 5，钳 0-23
	MaxLibsPerRun  int           // COVER_DAILY_ROTATION_MAX_LIBS，默认 200，钳 >=1
	MinIntervalSec float64       // COVER_MIN_INTERVAL_SEC，默认 2.0，钳 >=0（渲染间限速）
	Concurrency    int           // GO_WORKER_COVER_ROTATION_CONCURRENCY，默认 4，钳 1-4
	ImageDir       string        // EMBY_IMAGE_DIR / EMBY_CACHE_DIR 派生
	FontDir        string        // GO_WORKER_COVER_ROTATION_FONT_DIR；空 = 默认搜索路径
	FakeNow        time.Time     // GO_WORKER_COVER_ROTATION_FAKE_NOW（RFC3339）；对拍/测试用，零值 = 真实时间
}

// imageDirFromEnv 复刻 image_store.image_dir() 的派生口径。
func imageDirFromEnv(cfg *config.Config) string {
	root := strings.TrimSpace(cfg.Get("EMBY_IMAGE_DIR", ""))
	if root != "" {
		return root
	}
	base := strings.TrimSpace(cfg.Get("EMBY_CACHE_DIR", ""))
	if base == "" {
		base = "/tmp/aetrix_cache"
	}
	return base + "/images"
}

// ConfigFromEnv 按 Python 口径从配置层组装 Config。
func ConfigFromEnv(cfg *config.Config) Config {
	c := Config{
		CheckInterval:  time.Duration(envx.FloatMinClampDef(cfg.Get("COVER_ROTATION_CHECK_SECONDS", ""), 1800, 60) * float64(time.Second)),
		RotationHour:   envx.IntClampDef(cfg.Get("COVER_DAILY_ROTATION_HOUR", ""), 5, 0, 23),
		MaxLibsPerRun:  envx.IntClampDef(cfg.Get("COVER_DAILY_ROTATION_MAX_LIBS", ""), 200, 1, 0),
		MinIntervalSec: envx.FloatMinClampDef(cfg.Get("COVER_MIN_INTERVAL_SEC", ""), 2.0, 0),
		Concurrency:    envx.IntClampDef(cfg.Get("GO_WORKER_COVER_ROTATION_CONCURRENCY", ""), 4, 1, 4),
		ImageDir:       imageDirFromEnv(cfg),
		FontDir:        strings.TrimSpace(cfg.Get("GO_WORKER_COVER_ROTATION_FONT_DIR", "")),
	}
	if raw := strings.TrimSpace(cfg.Get("GO_WORKER_COVER_ROTATION_FAKE_NOW", "")); raw != "" {
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			c.FakeNow = t
		}
	}
	return c
}

// Library 是 emby_libraries 里本工人用到的列。
type Library struct {
	ID               int64
	GUID             string
	Name             string
	CollectionType   *string
	Kind             *string
	CoverPath        *string
	CoverTemplate    *string
	CoverTitle       *string
	CoverSubtitle    *string
	CoverSource      *string
	CoverRefreshMode *string
	CoverAutoRegen   bool
	// CoverHeroFingerprint 是上次轮换成功出图时的 hero 指纹（可为空：
	// 老数据/手动写入未录）；与本轮候选指纹一致且封面文件仍在 → 跳过。
	CoverHeroFingerprint *string
}

func strVal(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// CoverSourceOf 复刻 library_covers.cover_source_of：显式标记（trim
// 后）优先；没标记按现状现推——无封面 → ""；有样式 → generated；
// 无样式有图 → upload。
func CoverSourceOf(lib Library) string {
	raw := strings.TrimSpace(strVal(lib.CoverSource))
	if raw == SourceGenerated || raw == SourceUpload {
		return raw
	}
	if strVal(lib.CoverPath) == "" {
		return ""
	}
	if strVal(lib.CoverTemplate) != "" {
		return SourceGenerated
	}
	return SourceUpload
}

// HasManualCover 复刻 library_covers.has_manual_cover：有封面且来源
// 为 upload（自动路径的跳过判据，唯一口径）。
func HasManualCover(lib Library) bool {
	return strVal(lib.CoverPath) != "" && CoverSourceOf(lib) == SourceUpload
}

// CoverRefreshModeOf 复刻 library_covers.cover_refresh_mode_of：
// 显式档位（trim 后）优先；没标记按 cover_auto_regen 现推。
func CoverRefreshModeOf(lib Library) string {
	raw := strings.TrimSpace(strVal(lib.CoverRefreshMode))
	switch raw {
	case ModeOff, ModeOnNew, ModeDaily:
		return raw
	}
	if lib.CoverAutoRegen {
		return ModeOnNew
	}
	return ModeOff
}

// Store 是本工人对 PG 的全部需求（渲染对文件/HTTP 的需求在
// Renderer 一侧）。
type Store interface {
	// LastRunDate 读 system_configs 的上次运行日期；无行/空 → ""。
	LastRunDate(ctx context.Context) (string, error)
	// SetLastRunDate 写上次运行日期（upsert）。
	SetLastRunDate(ctx context.Context, day string) error
	// ListLibraries 按 id 升序读全部库。
	ListLibraries(ctx context.Context) ([]Library, error)
	// GetLibrary 按 id 读一个库；不存在返回 (nil, nil)。
	GetLibrary(ctx context.Context, id int64) (*Library, error)
	// PickPosters 取该库可用的海报来源（本地路径或 http(s) URL），
	// 静态库按 last_scraped_at 倒序、动态库按成员 rank 序。
	PickPosters(ctx context.Context, lib Library, limit int) ([]string, error)
	// PickPosterCandidates 取该库可用的海报候选（带条目 id，顺序与
	// PickPosters 一致）；hero 打不开回退海报时靠它保留真实 ItemID，
	// 避免指纹里 hero_item=0 导致下一轮必然失配。
	PickPosterCandidates(ctx context.Context, lib Library, limit int) ([]HeroCandidate, error)
	// PickBackdrop 取该库可用的横图来源；无 → ""。
	PickBackdrop(ctx context.Context, lib Library) (string, error)
	// PickHeroCandidates 取该库本轮可用作拼贴 hero 的有序候选：有横图
	// 则全为横图（按优先序），无横图时回落海报；每项带条目 id 与
	// 图源，供 RunBatch 同轮跨库去重与 hero 指纹使用。
	PickHeroCandidates(ctx context.Context, lib Library, limit int) ([]HeroCandidate, error)
	// SaveCover 条件写回 cover_path/cover_source/hero 指纹：仅当库上
	// 当前 cover_path 仍等于 expectedOld（渲染开始前读到的旧值）且
	// 来源不是手传 upload 时才更新。渲染窗口内管理员手传/重绘/删除
	// 封面会让条件不成立——此时 saved=false、库上新封面原封不动，
	// 调用方负责删掉刚落盘的新文件。saved=true 时返回旧 cover_path
	// （"" = 原来没有）供调用方清理旧图。
	SaveCover(ctx context.Context, id int64, relPath, heroFingerprint string, expectedOld *string) (old string, saved bool, err error)
}

// Renderer 是渲染一侧的全部需求（便于单测替换）。
type Renderer interface {
	// RenderCover 按拼贴模板渲染封面（已存模板只作“已启用自动
	// 生成”门禁，不决定版式）；无图库走纯文字兜底，不返回 nil。
	RenderCover(ctx context.Context, store Store, lib Library) ([]byte, error)
	// RenderCoverWithHero 是轮换路径：用 RunBatch 已按同轮去重选定
	// 的 hero 渲染拼贴封面，并返回实际用上的 hero（hero 打不开回落
	// 海报/纯文字兜底时给实际来源，无图时为零值）。
	RenderCoverWithHero(ctx context.Context, store Store, lib Library, hero HeroCandidate) ([]byte, HeroCandidate, error)
	// HeroFingerprint 计算渲染输入指纹（hero 图源＋大小/mtime＋标题/
	// 模板/几何与字体版本）；与库上记录的指纹一致且封面文件仍在时，
	// 轮换直接跳过重绘（不写新文件、不改 cover_path、不动 mtime）。
	HeroFingerprint(lib Library, hero HeroCandidate) string
}

// Stats 是一轮的计数（与日志行同键）。
type Stats struct {
	Due      bool
	Selected int
	Rendered int
	Failed   int
	Skipped  int
}

// Runner 是 cover_daily_rotation 工人。
type Runner struct {
	cfg      Config
	store    Store
	renderer Renderer
	log      *slog.Logger
	counters *workers.Counters
	now      func() time.Time
}

// New 建工人。renderer 为 nil 时用默认文件渲染器（NewFileRenderer）。
func New(cfg Config, store Store, renderer Renderer, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	r := &Runner{
		cfg:      cfg,
		store:    store,
		renderer: renderer,
		log:      log.With("runner", "cover_daily_rotation"),
		counters: workers.NewCounters(),
	}
	r.now = func() time.Time {
		if !cfg.FakeNow.IsZero() {
			return cfg.FakeNow
		}
		return time.Now()
	}
	if r.renderer == nil {
		r.renderer = NewFileRenderer(cfg)
	}
	return r
}

func (r *Runner) Name() string                { return "cover_daily_rotation" }
func (r *Runner) Counters() *workers.Counters { return r.counters }

// RunOnce 跑一轮（框架 Oncer；对拍/基准用）。
func (r *Runner) RunOnce(ctx context.Context) error {
	_, err := r.RunBatch(ctx, r.now())
	return err
}

// Run 是守护循环：立即首检，其后每 CheckInterval 一轮（Python 调度
// 线程是先等一个间隔再首检——首检时点差见规格 §21.5；到期判定由
// 日期标记兜底，多检一次不会重复跑）。
func (r *Runner) Run(ctx context.Context) error {
	for {
		if _, err := r.RunBatch(ctx, r.now()); err != nil && ctx.Err() == nil {
			r.log.Error("cover rotation round failed", "error", err)
			r.counters.Inc("round_errors")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(r.cfg.CheckInterval):
		}
	}
}

// rotationDue 复刻 cover_rotation.rotation_due：到点且今天没跑过。
func rotationDue(lastRun string, now time.Time, hour int) bool {
	if now.Hour() < hour {
		return false
	}
	return strings.TrimSpace(lastRun) != now.Format("2006-01-02")
}

// selectLibraries 复刻 run_daily_rotation 的选库循环：id 升序、
// daily 档＋已选样式＋非手传；上限只数成功入选的库。
func selectLibraries(libs []Library, maxLibs int) []Library {
	var out []Library
	for _, lib := range libs {
		if len(out) >= maxLibs {
			break
		}
		if CoverRefreshModeOf(lib) != ModeDaily {
			continue
		}
		if strVal(lib.CoverTemplate) == "" {
			continue
		}
		if HasManualCover(lib) {
			continue
		}
		out = append(out, lib)
	}
	return out
}

// RunBatch 跑一轮每日换组。未到期 → Due=false 直接返回；到期则选库、
// 按 id 升序顺序规划每库 hero（同轮跨库去重）、并发渲染、写回，最后
// （哪怕 0 个库入选）写日期标记——与 Python run_daily_rotation 的顺序
// 逐项一致。
func (r *Runner) RunBatch(ctx context.Context, now time.Time) (Stats, error) {
	var res Stats
	r.counters.Inc("rounds")
	last, err := r.store.LastRunDate(ctx)
	if err != nil {
		return res, fmt.Errorf("read last run date: %w", err)
	}
	if !rotationDue(last, now, r.cfg.RotationHour) {
		r.log.Debug("cover rotation not due", "last_run", last)
		return res, nil
	}
	res.Due = true
	r.counters.Inc("due_runs")

	libs, err := r.store.ListLibraries(ctx)
	if err != nil {
		return res, fmt.Errorf("list libraries: %w", err)
	}
	selected := selectLibraries(libs, r.cfg.MaxLibsPerRun)
	res.Selected = len(selected)

	// 同轮 hero 去重：按选库顺序（id 升序）顺序取候选并分配，保证多个
	// 库碰到同一条目时确定性顺延（第一个库拿首选，第二个库拿下一个
	// 不同条目），不因并发顺序而飘。取候选出错只让该库计 failed，不
	// 阻断其它库。
	type plannedTask struct {
		lib  Library
		hero HeroCandidate
		err  error
	}
	plans := make([]plannedTask, len(selected))
	used := newHeroUsage()
	for i, lib := range selected {
		cands, perr := r.store.PickHeroCandidates(ctx, lib, heroCandidatesPerLib)
		if perr != nil {
			plans[i] = plannedTask{lib: lib, err: fmt.Errorf("pick hero candidates: %w", perr)}
			continue
		}
		plans[i] = plannedTask{lib: lib, hero: pickRoundHero(cands, used)}
	}

	var limiter *tokenbucket.Limiter
	if r.cfg.MinIntervalSec > 0 {
		limiter = tokenbucket.New(1/r.cfg.MinIntervalSec, 1)
	}
	tasks := make([]func(ctx context.Context) error, len(selected))
	outcomes := make([]string, len(selected))
	for i := range plans {
		i := i
		tasks[i] = func(ctx context.Context) error {
			if limiter != nil {
				if err := limiter.Wait(ctx); err != nil {
					outcomes[i] = "skipped"
					return nil
				}
			}
			if plans[i].err != nil {
				r.log.Warn("cover rotation plan failed",
					"library_id", plans[i].lib.ID, "error", plans[i].err)
				outcomes[i] = "failed"
				return nil
			}
			outcomes[i] = r.processLibrary(ctx, plans[i].lib.ID, plans[i].hero)
			return nil
		}
	}
	errs := workers.FanOut(ctx, r.cfg.Concurrency, tasks)
	for i, o := range outcomes {
		if o == "" {
			// 任务 panic 被框架 recover 进 errs、结果位落空：按失败
			// 计并把栈打进日志，不许静默丢库（2026-11-30 并发压测
			// 抓到的真实缺陷：30 个库偶发只渲染 29 个且无任何日志）。
			o = "failed"
			if i < len(errs) && errs[i] != nil {
				r.log.Warn("cover rotation task error",
					"library_id", selected[i].ID, "error", errs[i])
			} else {
				r.log.Warn("cover rotation task produced no outcome",
					"library_id", selected[i].ID)
			}
		}
		switch o {
		case "rendered":
			res.Rendered++
		case "failed":
			res.Failed++
		case "skipped":
			res.Skipped++
		}
	}

	// 孤儿旧图清扫：轮换后现读全部库的 cover_path 作引用集（本轮
	// 新图已写回、旧图多已被 cleanupOldCover 删掉，漏删的在这里
	// 收口）。现读失败或清扫失败只记日志不阻断本轮——宁可这轮不
	// 清，也不能凭过期引用集误删在用封面；mtime 1 小时保护防与
	// 管理端手动生成竞态（见 sweepOrphanLibraryCovers）。
	if fresh, lerr := r.store.ListLibraries(ctx); lerr != nil {
		r.log.Warn("cover orphan sweep skipped: list libraries failed", "error", lerr)
	} else if removed, serr := sweepOrphanLibraryCovers(r.cfg.ImageDir, fresh, now); serr != nil {
		r.log.Warn("cover orphan sweep failed", "error", serr)
	} else if removed > 0 {
		r.counters.Add("orphan_covers_removed", int64(removed))
		r.log.Info("cover orphan sweep", "removed", removed)
	}

	// 跑完必写日期标记（哪怕 0 个库入队、哪怕个别渲染失败）：
	// 保证一天只跑一轮，与 Python _mark_ran 的位置一致。
	day := now.Format("2006-01-02")
	if err := r.store.SetLastRunDate(ctx, day); err != nil {
		return res, fmt.Errorf("mark ran: %w", err)
	}
	r.counters.Add("selected", int64(res.Selected))
	r.counters.Add("rendered", int64(res.Rendered))
	r.counters.Add("failed", int64(res.Failed))
	r.counters.Add("skipped", int64(res.Skipped))
	r.log.Info("cover rotation round",
		"due", res.Due, "selected", res.Selected,
		"rendered", res.Rendered, "failed", res.Failed,
		"skipped", res.Skipped)
	return res, nil
}

// processLibrary 渲染并写回一个库，返回 rendered / failed / skipped。
// 执行时重读库行再判一次（Python 队列 worker 的第二道闸）：库没了、
// 自动生成被关、手传封面后来居上 → skipped，不动任何东西。
//
// 指纹跳过：本轮 hero 指纹与库上记录的 cover_hero_fingerprint 一致、
// 且 cover_path 文件仍在 → skipped，不写新随机文件名、不更新
// cover_path、不动文件 mtime（Views ETag 不变，Emby 客户端零重拉）。
// 管理端手动强制生成走 RenderCoverCustom/RenderCoverWithHero，不经过
// 这里，不受跳过逻辑影响。
func (r *Runner) processLibrary(ctx context.Context, id int64, hero HeroCandidate) string {
	lib, err := r.store.GetLibrary(ctx, id)
	if err != nil {
		r.log.Warn("cover rotation reload library failed", "library_id", id, "error", err)
		return "failed"
	}
	if lib == nil || strVal(lib.CoverTemplate) == "" || HasManualCover(*lib) {
		return "skipped"
	}

	wantFP := r.renderer.HeroFingerprint(*lib, hero)
	if strVal(lib.CoverHeroFingerprint) == wantFP &&
		coverFileExists(r.cfg.ImageDir, strVal(lib.CoverPath)) {
		r.log.Debug("cover rotation skipped: hero fingerprint unchanged",
			"library_id", id, "hero_item", hero.ItemID, "hero_kind", hero.Kind)
		return "skipped"
	}

	data, used, err := r.renderer.RenderCoverWithHero(ctx, r.store, *lib, hero)
	if err != nil {
		r.log.Warn("cover rotation render failed", "library_id", id, "error", err)
		return "failed"
	}
	if data == nil {
		// 拼不出图（无可用海报等）：失败保旧，旧封面原封不动。
		r.log.Info("cover rotation render produced nothing", "library_id", id)
		return "failed"
	}
	rel, err := writeCoverFile(r.cfg.ImageDir, lib.GUID, data)
	if err != nil {
		r.log.Warn("cover rotation write file failed", "library_id", id, "error", err)
		return "failed"
	}
	fp := wantFP
	if used != hero {
		// hero 打不开、实际用了海报兜底/纯文字：记实际用上的来源指纹，
		// 下一轮候选不一样会再试一次（失败源恢复或海报变了都能跟上）。
		fp = r.renderer.HeroFingerprint(*lib, used)
	}
	old, saved, err := r.store.SaveCover(ctx, id, rel, fp, lib.CoverPath)
	if err != nil {
		// 与 Python 同口径：文件已落盘、DB 提交失败 → 新文件成孤儿，
		// 不回删（Python _write_generated_cover 后 commit 失败亦然；
		// 提交结果不确定时回删可能删掉已生效的新封面，孤儿由轮后
		// 清扫收口）。
		r.log.Warn("cover rotation save cover failed", "library_id", id, "error", err)
		return "failed"
	}
	if !saved {
		// 渲染窗口内封面已被改动（管理员手传/重绘/删除）：条件更新
		// 0 行，库上现封面一个字节不动；刚落盘的新文件确定未被引用，
		// 立即真删，不留孤儿。本库按 skipped 计，下一轮按新现状再判。
		cleanupOldCover(r.cfg.ImageDir, rel)
		r.log.Info("cover rotation skipped: cover changed during render",
			"library_id", id)
		return "skipped"
	}
	cleanupOldCover(r.cfg.ImageDir, old)
	return "rendered"
}
