package enrich

// enrich.go：Runner 装配（框架 Runner/Oncer/Countered 三接口）。
// 对应 enrich_worker.start()：启动恢复 crashed + suppress_flood 各一次；
// worker 主循环认领→处理；janitor 独立 goroutine 按间隔跑巡检环。
// 开关 GO_WORKER_ENRICH_ENABLED（cmd/worker 的 taskEnabled 口径，默认关）。

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/safego"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// Runner 是 enrich 工人装配体。
type Runner struct {
	env   *Env
	log   *slog.Logger
	round int64
}

// New 构造 Runner。
func New(env *Env, log *slog.Logger) *Runner {
	return &Runner{env: env, log: log}
}

// Name 工人名（日志/计数前缀）。
func (r *Runner) Name() string { return "enrich" }

// Counters 框架计数接口。
func (r *Runner) Counters() *workers.Counters { return r.env.Counters }

func (r *Runner) startup(ctx context.Context) {
	// 2026-12-09 播出平台 PR-2：networks 列幂等建回（本二进制
	// 启动时建一次——认领 SELECT（itemSelectCols）含 networks，
	// 列未建时认领整轮报错；建列后首轮认领即通。失败只记日志，
	// readapi 启动 ensure 与回填 ensure 是同列的另两处建回）。
	r.env.ensureNetworksColumn(ctx)
	// 2026-12-09 播出平台 PR-3：studios_logos / networks_logos
	// 列幂等建回（与 networks 列同口径：认领 SELECT 含两列，
	// 三处 ensure 同列）。
	r.env.ensureLogosColumns(ctx)
	// 2026-12-11 TVDB 真查到：tvdb_id 列幂等建回（认领 SELECT
	// 含 tvdb_id，列未建时认领整轮报错；与 networks 列同口径）。
	r.env.ensureTvdbIDColumn(ctx)
	// 2027-01-01 多音字变体列幂等建回（认领 SELECT 含
	// pinyin_initials_variants，列未建时认领整轮报错；同上口径）。
	r.env.ensurePinyinVariantsColumn(ctx)
	// 封面补全巡检部分索引（idx_item_image_backfill）是纯加速
	// 索引，不在此同步建：cmd/worker 登记为 deferred ensure 后台
	// 建（FYMS 借鉴③），索引缺失期间巡检只是慢、结果不变。上面
	// 四组列 ensure 保留同步：认领 SELECT 直接引用这些列。
	if n, err := r.env.RecoverCrashed(ctx); err != nil {
		r.log.Warn("enrich 启动恢复 crashed 失败", "err", err)
	} else if n > 0 {
		r.log.Info("enrich 启动恢复 crashed 租约", "n", n)
	}
	if n := r.env.SuppressFlood(ctx); n > 0 {
		r.log.Info("enrich suppress_flood 翻 done", "n", n)
	}
}

// workRound 认领并处理一批，返回处理条数。
func (r *Runner) workRound(ctx context.Context) int {
	limit := r.env.Tuning.BatchSize(ctx)
	if limit < 1 {
		limit = 1
	}
	total := 0
	if TwoQueueEnabled() {
		items, err := r.env.ClaimBatch(ctx, limit, "identify")
		if err != nil {
			r.log.Warn("enrich 识别队列认领失败", "err", err)
			return 0
		}
		if len(items) > 0 {
			r.env.ProcessBatch(ctx, items, "identify")
			total += len(items)
		}
		if rem := limit - len(items); rem > 0 {
			fills, err := r.env.ClaimBatch(ctx, rem, "fill")
			if err != nil {
				r.log.Warn("enrich 刮削队列认领失败", "err", err)
				return total
			}
			if len(fills) > 0 {
				r.env.ProcessBatch(ctx, fills, "fill")
				total += len(fills)
			}
		}
		return total
	}
	items, err := r.env.ClaimBatch(ctx, limit, "")
	if err != nil {
		r.log.Warn("enrich 认领失败", "err", err)
		return 0
	}
	if len(items) > 0 {
		r.env.ProcessBatch(ctx, items, "")
		total += len(items)
	}
	return total
}

// RunOnce 单轮模式（对拍夹具/手动触发）：启动恢复 + 处理至队列排空
// （上限 10 轮）+ 一轮全量 janitor（1440 轮口径：每轮项与 30/1440
// 周期项一并执行，便于单次触发做全量巡检）。
func (r *Runner) RunOnce(ctx context.Context) error {
	r.startup(ctx)
	for i := 0; i < 10; i++ {
		if r.workRound(ctx) == 0 {
			break
		}
	}
	r.env.DrainImageQueue(imageQueueDrainTimeout)
	r.env.StopImageQueue()
	r.env.JanitorRound(ctx, 1440)
	return nil
}

// Run 常驻模式：worker 主循环 + janitor goroutine。
func (r *Runner) Run(ctx context.Context) error {
	r.startup(ctx)
	defer r.env.StopImageQueue()
	safego.Go(r.log, "enrich-janitor", func() {
		interval := time.Duration(envx.IntPlain(os.Getenv("ENRICH_JANITOR_INTERVAL_SEC"), 60)) * time.Second
		if interval <= 0 {
			interval = 60 * time.Second
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(interval):
				r.round++
				safego.Run(r.log, "enrich-janitor-round", func() {
					r.env.JanitorRound(ctx, r.round)
				})
			}
		}
	})
	idle := workers.NewBackoff(500*time.Millisecond, 5*time.Second)
	for {
		if ctx.Err() != nil {
			return nil
		}
		n := r.workRound(ctx)
		if n == 0 {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(idle.Next()):
			}
		} else {
			idle.Reset()
		}
	}
}
