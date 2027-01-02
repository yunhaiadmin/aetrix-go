package dbx

// deferred.go —— 启动期非阻塞 DDL ensure 的共享执行器（FYMS
// 借鉴③：启动先监听/先起工人、索引后台逐个建并记耗时）。
//
// biz（listen 就绪后放行）与 worker（Runner 注册后后台跑）共用
// 同一套串行执行＋panic 回收＋逐项耗时日志，横切只许一套。
// 只有「纯加速、可降级」的 ensure 才许进这里：索引缺失期间相关
// 查询最多慢一点、结果不变。请求/认领 SQL 直接引用的列、影响
// 指纹口径的触发器仍留在各角色启动同步段（目录预检毫秒级）。

import (
	"context"
	"log/slog"
	"time"
)

// DeferredEnsure 是一项非阻塞启动期 DDL ensure（Name 用于结构化
// 日志，Fn 失败只记日志、不挡后续项与进程存活）。
type DeferredEnsure struct {
	Name string
	Fn   func(context.Context) error
}

// RunDeferredEnsures 串行逐个执行后台 DDL ensure（不并发 CIC
// 抢锁；跨进程与其它角色的 deferred DDL 并发时，靠 EnsureIndex /
// EnsureColumns 内部的启动期 advisory lock＋锁冲突重试串行化，
// try-lock 轮询不挂旧快照，不与持锁方 CIC 互等死锁，见
// startup_ddl.go 文件头）。
//
// 日志口径（label 为角色名，如 "biz" / "worker"）：开始与全部
// 完成各一条（带 ensures 总数），逐项 done/failed/panic/skipped
// 各一条并带 ensure 名与 elapsed_ms——worker 无 HTTP health，
// 这组日志就是它的 deferred 就绪语义，不撒谎。ctx 取消后不再
// 启动新项（停机期不新开 CIC），逐项记 skipped。空清单静默。
func RunDeferredEnsures(ctx context.Context, log *slog.Logger, label string, ensures []DeferredEnsure) {
	if len(ensures) == 0 {
		return
	}
	if log == nil {
		log = slog.Default()
	}
	log.Info(label+" deferred ddl started", "ensures", len(ensures))
	for _, en := range ensures {
		if err := ctx.Err(); err != nil {
			log.Warn(label+" deferred ddl ensure skipped",
				"ensure", en.Name, "error", err)
			continue
		}
		runDeferredEnsure(ctx, log, label, en)
	}
	log.Info(label+" deferred ddl finished", "ensures", len(ensures))
}

// runDeferredEnsure 执行单项后台 ensure：panic 回收＋结构化日志
// （成功 info、失败 warn、panic error，都带 ensure 名与耗时毫秒）。
func runDeferredEnsure(ctx context.Context, log *slog.Logger, label string, en DeferredEnsure) {
	start := time.Now()
	defer func() {
		if r := recover(); r != nil {
			log.Error(label+" deferred ddl panic",
				"ensure", en.Name, "panic", r,
				"elapsed_ms", time.Since(start).Milliseconds())
		}
	}()
	err := en.Fn(ctx)
	elapsed := time.Since(start).Milliseconds()
	if err != nil {
		log.Warn(label+" deferred ddl ensure failed",
			"ensure", en.Name, "error", err, "elapsed_ms", elapsed)
		return
	}
	log.Info(label+" deferred ddl ensure done",
		"ensure", en.Name, "elapsed_ms", elapsed)
}
