// Command worker 是定格清单第 3 步的后台工人进程（规格见
// docs/go-migration/workers-spec.md）：一个进程托管多类任务，每类
// 任务一个 Runner，各有独立有界池与独立小连接池；任务级开关
// GO_WORKER_<NAME>_ENABLED 默认全关，无任务点亮时进程零启用驻留。
//
// 配置：AETRIX_GO_ENV_FILE 指向 .env（可选），进程环境变量优先；
// DATABASE_URL 必需（同一个 PostgreSQL，表结构不动）。
// GO_WORKER_ONCE=1 时对点亮的 Runner 各跑一轮即退出（对拍/基准用）。
package main

import (
	"context"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/dbtrace"
	"github.com/yunhaiadmin/aetrix-go/internal/driveauth"
	"github.com/yunhaiadmin/aetrix-go/internal/logging"
	"github.com/yunhaiadmin/aetrix-go/internal/metasources"
	"github.com/yunhaiadmin/aetrix-go/internal/notify"
	"github.com/yunhaiadmin/aetrix-go/internal/plugins"
	"github.com/yunhaiadmin/aetrix-go/internal/plugins/builtin"
	"github.com/yunhaiadmin/aetrix-go/internal/scan"
	"github.com/yunhaiadmin/aetrix-go/internal/tgbot"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/autoscan"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/changewatcher"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/covermirror"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/coverrotation"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/douban"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/drivechanges"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/dynamiclibrary"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/enrich"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/episodestill"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/fswatcher"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/itemproj"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/janitor"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/listprojection"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/mergeversions"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/missingepisodes"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/nodehealth"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/prefetch"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/probe"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/projchange"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/refreshperson"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/scanqueue"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/startupscan"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/subtitlescan"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/thumbbackfill"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/variantprobe"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/webpbackfill"
)

func taskEnabled(cfg *config.Config, name string) bool {
	raw := strings.ToLower(strings.TrimSpace(cfg.Get("GO_WORKER_"+name+"_ENABLED", "")))
	switch raw {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// runnerPool 给单个 Runner 建独立小连接池（默认 MaxConns=2）。
func runnerPool(ctx context.Context, dbURL string, cfg *config.Config, name string) (*pgxpool.Pool, error) {
	return runnerPoolMax(ctx, dbURL, cfg, name, 2)
}

// runnerPoolMax 同 runnerPool，默认上限可调（deferred DDL 专用池
// 只需 1 条：串行执行，CIC 在持锁连接上跑）。
func runnerPoolMax(ctx context.Context, dbURL string, cfg *config.Config, name string, defMax int) (*pgxpool.Pool, error) {
	poolCfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		return nil, err
	}
	maxConns := defMax
	if v := cfg.Get("GO_WORKER_"+name+"_POOL_MAX_CONNS", ""); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			maxConns = n
		}
	}
	poolCfg.MaxConns = int32(maxConns)
	poolCfg.MinConns = 0
	poolCfg.MaxConnLifetime = 30 * time.Minute
	poolCfg.MaxConnIdleTime = 5 * time.Minute
	poolCfg.ConnConfig.Tracer = dbtrace.FromEnv(nil)
	return pgxpool.NewWithConfig(ctx, poolCfg)
}

func main() {
	log := logging.Setup("worker")

	cfg, err := config.Load(os.Getenv("AETRIX_GO_ENV_FILE"))
	if err != nil {
		log.Error("load config failed", "error", err)
		os.Exit(1)
	}
	dbURL := cfg.DatabaseURL()
	if dbURL == "" {
		log.Error("DATABASE_URL is required")
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(),
		syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	sup := workers.NewSupervisor(log, 30*time.Second)
	var pools []*pgxpool.Pool
	defer func() {
		for _, p := range pools {
			p.Close()
		}
	}()

	// Redis（前台闸/状态发布共用）：地址非法只降级，不拦工人启动
	// （与 Python Redis 不可用时降级同口径）。
	redis, err := workers.RedisFromURL(cfg.Get("REDIS_URL", ""))
	if err != nil {
		log.Warn("REDIS_URL invalid, redis features degraded", "error", err)
		redis = nil
	}

	// 非阻塞索引 ensure 的专用小池（FYMS 借鉴③：先起工人、索引
	// 后台逐个建）：串行执行只需 1 条连接，CIC 重建可达分钟级，
	// 不占各 Runner 自己的池。首个 deferred 登记时才建。
	var deferredPool *pgxpool.Pool
	deferredIndexPool := func() *pgxpool.Pool {
		if deferredPool != nil {
			return deferredPool
		}
		pool, err := runnerPoolMax(ctx, dbURL, cfg, "DEFERRED_DDL", 1)
		if err != nil {
			log.Error("deferred_ddl pool config failed", "error", err)
			os.Exit(1)
		}
		pools = append(pools, pool)
		deferredPool = pool
		return pool
	}

	// 投影相关列变更版本触发器（list/item 两投影共用）保留启动
	// 同步段：它决定指纹口径——序列已存在但触发器缺失时指纹会
	// 停在旧值、投影误判无变更（不是纯加速）；哈希门未变时只是
	// 目录核实毫秒级。两工人只建一次（此前各调一次、第二次是
	// 哈希门空转）。失败只记日志，指纹回落整表写计数口径。
	projChangeEnsured := false
	ensureProjChange := func(pool *pgxpool.Pool) {
		if projChangeEnsured {
			return
		}
		projChangeEnsured = true
		if err := projchange.Ensure(ctx, pool); err != nil {
			log.Warn("worker projchange ensure failed", "error", err)
		}
	}

	// 试点工人：WebP 存量转换（规格 §4）。
	if taskEnabled(cfg, "WEBP_BACKFILL") {
		pool, err := runnerPool(ctx, dbURL, cfg, "WEBP_BACKFILL")
		if err != nil {
			log.Error("webp_backfill pool config failed", "error", err)
			os.Exit(1)
		}
		pools = append(pools, pool)
		sup.Register(webpbackfill.New(
			webpbackfill.ConfigFromEnv(cfg),
			webpbackfill.NewPgStore(pool),
			redis, log))
	}

	// 第 4 步 S0 凭据地基（internal/driveauth）：PROBE / VARIANT_PROBE /
	// EPISODE_STILL / DRIVE_CHANGES 任一点亮时建全进程共享的 SA 池
	// （E1），并挂 premint 启动钩子（E2）。QPS 配置来源用一个独立
	// 小连接池读 system_configs。
	var driveAuth probe.DriveAuth
	var driveAuthPool *driveauth.Pool
	if taskEnabled(cfg, "PROBE") || taskEnabled(cfg, "VARIANT_PROBE") || taskEnabled(cfg, "EPISODE_STILL") || taskEnabled(cfg, "DRIVE_CHANGES") || taskEnabled(cfg, "CHANGE_WATCHER") {
		pool, err := runnerPool(ctx, dbURL, cfg, "DRIVEAUTH")
		if err != nil {
			log.Error("driveauth pool config failed", "error", err)
			os.Exit(1)
		}
		pools = append(pools, pool)
		driveAuth, driveAuthPool = buildDriveAuth(ctx,
			func(k string) string { return cfg.Get(k, "") },
			workers.NewSysConfig(pool))
	}

	// 第二个工人：媒体信息探测（规格 §10），含变体可用性探活。
	if taskEnabled(cfg, "PROBE") {
		pool, err := runnerPool(ctx, dbURL, cfg, "PROBE")
		if err != nil {
			log.Error("probe pool config failed", "error", err)
			os.Exit(1)
		}
		pools = append(pools, pool)
		// 2026-12-12 杜比参数全链：流表杜比/色彩列幂等建回
		// （probe/scan 写这些列，须在探测流量前存在；失败只记
		// 日志不挡启动，与 readapi/biz 侧 ensure 同口径）。
		if err := probe.EnsureStreamMetaColumns(ctx, pool); err != nil {
			log.Warn("worker stream dolby columns ensure failed", "error", err)
		}
		pcfg := probe.ConfigFromEnv(cfg)
		pcfg.DriveAuth = driveAuth
		sup.Register(probe.New(
			pcfg,
			probe.NewPgStore(pool, pcfg, log),
			workers.NewSysConfig(pool),
			redis, log))
	}
	if taskEnabled(cfg, "VARIANT_PROBE") {
		pool, err := runnerPool(ctx, dbURL, cfg, "VARIANT_PROBE")
		if err != nil {
			log.Error("variant_probe pool config failed", "error", err)
			os.Exit(1)
		}
		pools = append(pools, pool)
		vcfg := variantprobe.ConfigFromEnv(cfg)
		pcfg := probe.ConfigFromEnv(cfg)
		pcfg.DriveAuth = driveAuth
		pstore := probe.NewPgStore(pool, pcfg, log)
		sup.Register(variantprobe.New(
			vcfg,
			variantprobe.NewPgStore(pool, vcfg.FailureThreshold),
			probe.NewResolver(pstore, pcfg),
			driveAuth,
			log))
	}

	// 第三个工人：截图补剧照（规格 §11，含落图时 blurhash 移植）。
	if taskEnabled(cfg, "EPISODE_STILL") {
		pool, err := runnerPool(ctx, dbURL, cfg, "EPISODE_STILL")
		if err != nil {
			log.Error("episode_still pool config failed", "error", err)
			os.Exit(1)
		}
		pools = append(pools, pool)
		pcfg := probe.ConfigFromEnv(cfg)
		pcfg.DriveAuth = driveAuth
		pstore := probe.NewPgStore(pool, pcfg, log)
		sup.Register(episodestill.New(
			episodestill.ConfigFromEnv(cfg),
			episodestill.NewPgStore(pool),
			workers.NewSysConfig(pool),
			probe.NewResolver(pstore, pcfg),
			redis, log))
	}

	// 第四个工人：缩略图补生成（规格 §12）。
	if taskEnabled(cfg, "THUMB_BACKFILL") {
		pool, err := runnerPool(ctx, dbURL, cfg, "THUMB_BACKFILL")
		if err != nil {
			log.Error("thumb_backfill pool config failed", "error", err)
			os.Exit(1)
		}
		pools = append(pools, pool)
		sup.Register(thumbbackfill.New(
			thumbbackfill.ConfigFromEnv(cfg),
			thumbbackfill.NewPgStore(pool),
			redis, log))
	}

	// 第五批工人：轻工人族（规格 §13）。

	// 轻工人族共用的 TMDB/豆瓣客户端（Python tmdb_client 单例的 Go
	// 对应物；缺集检查与人物刷新共用同一份密钥轮询/缓存/熔断状态）。
	// 只在任一使用者点亮时才建。
	var tmdbClient *tmdb.Client
	var doubanClient *douban.Client
	var sharedSys *workers.SysConfig
	if taskEnabled(cfg, "MISSING_EPISODES") || taskEnabled(cfg, "REFRESH_PERSON") || taskEnabled(cfg, "DYNAMIC_LIBRARY") || taskEnabled(cfg, "MERGE_VERSIONS") || taskEnabled(cfg, "ENRICH") {
		pool, err := runnerPool(ctx, dbURL, cfg, "SHARED_CLIENTS")
		if err != nil {
			log.Error("shared clients pool config failed", "error", err)
			os.Exit(1)
		}
		pools = append(pools, pool)
		sharedSys = workers.NewSysConfig(pool)
		tmdbClient = tmdb.New(cfg, sharedSys, nil)
		doubanClient = douban.NewFromEnv(cfg.Get).WithSysConfig(sharedSys)
	}

	// 字幕扫描游标（规格 §13.7）。
	if taskEnabled(cfg, "SUBTITLE_SCAN") {
		pool, err := runnerPool(ctx, dbURL, cfg, "SUBTITLE_SCAN")
		if err != nil {
			log.Error("subtitle_scan pool config failed", "error", err)
			os.Exit(1)
		}
		pools = append(pools, pool)
		sup.Register(subtitlescan.New(
			subtitlescan.ConfigFromEnv(cfg),
			subtitlescan.NewPgStore(pool),
			nil, log))
	}

	// 缺集检查（规格 §13.1）。
	if taskEnabled(cfg, "MISSING_EPISODES") {
		pool, err := runnerPool(ctx, dbURL, cfg, "MISSING_EPISODES")
		if err != nil {
			log.Error("missing_episodes pool config failed", "error", err)
			os.Exit(1)
		}
		pools = append(pools, pool)
		sup.Register(missingepisodes.New(
			missingepisodes.ConfigFromEnv(cfg),
			missingepisodes.NewPgStore(pool, sharedSys),
			tmdbClient, redis, log))
	}

	// 信号预存（预见层第三层）：闲时经 proto 内部口把预测要播的
	// 条目头部/续播窗提前取进 relay 热缓存。令牌与 proto 侧
	// PROTO_PREFETCH_TOKEN 同值，未配时内部口恒 404、本工人只会
	// 记 proto_http_404 的空转日志——启用前先配令牌。
	if taskEnabled(cfg, "PREFETCH") {
		pool, err := runnerPool(ctx, dbURL, cfg, "PREFETCH")
		if err != nil {
			log.Error("prefetch pool config failed", "error", err)
			os.Exit(1)
		}
		pools = append(pools, pool)
		sup.Register(prefetch.New(
			prefetch.ConfigFromEnv(cfg),
			prefetch.NewPgStore(pool, workers.NewSysConfig(pool)),
			log))
	}

	// 人物刷新（规格 §13.3）。
	if taskEnabled(cfg, "REFRESH_PERSON") {
		pool, err := runnerPool(ctx, dbURL, cfg, "REFRESH_PERSON")
		if err != nil {
			log.Error("refresh_person pool config failed", "error", err)
			os.Exit(1)
		}
		pools = append(pools, pool)
		sup.Register(refreshperson.New(
			refreshperson.ConfigFromEnv(cfg),
			refreshperson.NewPgStore(pool),
			tmdbClient, doubanClient, log))
	}

	// 图床镜像（规格 §13.4）。
	if taskEnabled(cfg, "COVER_MIRROR") {
		pool, err := runnerPool(ctx, dbURL, cfg, "COVER_MIRROR")
		if err != nil {
			log.Error("cover_mirror pool config failed", "error", err)
			os.Exit(1)
		}
		pools = append(pools, pool)
		mcfg := covermirror.ConfigFromEnv(cfg)
		sup.Register(covermirror.New(
			mcfg,
			covermirror.NewPgStore(pool, mcfg.ImageDir, mcfg.RetryMax, nil),
			log))
	}

	// 媒体库列表投影（规格 §13.5）。
	if taskEnabled(cfg, "LIST_PROJECTION") {
		pool, err := runnerPool(ctx, dbURL, cfg, "LIST_PROJECTION")
		if err != nil {
			log.Error("list_projection pool config failed", "error", err)
			os.Exit(1)
		}
		pools = append(pools, pool)
		// 列表投影 MIN(date_added) 部分索引是纯加速索引：登记为
		// 非阻塞 deferred ensure，Runner 先起、后台串行建并记耗时
		// （索引缺失期间重建只是慢、结果不变）。
		dp := deferredIndexPool()
		sup.RegisterDeferred("list_projection_index", func(ctx context.Context) error {
			return listprojection.EnsureIndexes(ctx, dp)
		})
		ensureProjChange(pool)
		lcfg := listprojection.ConfigFromEnv(cfg)
		sup.Register(listprojection.New(
			lcfg,
			listprojection.NewPgStore(pool, lcfg.ImageDir),
			log))
	}

	// 条目排序投影（规格 §13.6）。
	if taskEnabled(cfg, "ITEM_SORT_PROJECTION") {
		pool, err := runnerPool(ctx, dbURL, cfg, "ITEM_SORT_PROJECTION")
		if err != nil {
			log.Error("item_sort_projection pool config failed", "error", err)
			os.Exit(1)
		}
		pools = append(pools, pool)
		// 剧集排序投影候选部分索引同为纯加速索引：deferred 后台建。
		dp := deferredIndexPool()
		sup.RegisterDeferred("item_sort_projection_index", func(ctx context.Context) error {
			return itemproj.EnsureIndexes(ctx, dp)
		})
		// list_projection 未启用时也须建触发器（ensureProjChange
		// 内部去重，只建一次）。
		ensureProjChange(pool)
		sup.Register(itemproj.New(
			itemproj.ConfigFromEnv(cfg),
			itemproj.NewPgStore(pool),
			log))
	}

	// 封面每日换组（规格 §21）：调度＋渲染整套在 Go 侧重写，不再
	// 依赖 Python 进程内封面队列。
	if taskEnabled(cfg, "COVER_DAILY_ROTATION") {
		pool, err := runnerPool(ctx, dbURL, cfg, "COVER_DAILY_ROTATION")
		if err != nil {
			log.Error("cover_daily_rotation pool config failed", "error", err)
			os.Exit(1)
		}
		pools = append(pools, pool)
		// hero 指纹列幂等建回，保留同步：coverrotation 的
		// libraryCols SELECT 直接引用该列（dbx.EnsureColumns 预检
		// 到已存在时不执行 DDL；失败只记日志、不挡启动）。
		if err := coverrotation.EnsureSchema(ctx, pool); err != nil {
			log.Warn("worker cover_daily_rotation schema ensure failed", "error", err)
		}
		rcfg := coverrotation.ConfigFromEnv(cfg)
		sup.Register(coverrotation.New(
			rcfg,
			coverrotation.NewPgStore(pool),
			coverrotation.NewFileRenderer(rcfg),
			log))
	}

	// janitor 本体（规格 §22，第 3 步收口）：维护 tick 全套分项。
	if taskEnabled(cfg, "JANITOR") {
		pool, err := runnerPool(ctx, dbURL, cfg, "JANITOR")
		if err != nil {
			log.Error("janitor pool config failed", "error", err)
			os.Exit(1)
		}
		pools = append(pools, pool)
		jcfg := janitor.ConfigFromEnv(cfg)
		sup.Register(janitor.New(
			jcfg,
			janitor.NewPgStore(pool, jcfg.ImageDir),
			log))
	}

	// 第 4 步 S1：Drive Changes 增量同步（规格 scan-scrape-spec §4
	// S1）。凭据走 S0 的共享 SA 池（driveAuthPool）；入队走 Redis
	// 扫描桥（与 Python scan_queue_redis.push_scan_request 同一跨
	// 进程契约）；redis 未配时桥为 nil，入队恒失败、page token 不
	// 推进（不静默丢变化）。
	var dcRunner *drivechanges.Runner
	if taskEnabled(cfg, "DRIVE_CHANGES") {
		pool, err := runnerPool(ctx, dbURL, cfg, "DRIVE_CHANGES")
		if err != nil {
			log.Error("drive_changes pool config failed", "error", err)
			os.Exit(1)
		}
		pools = append(pools, pool)
		var enq drivechanges.Enqueuer
		if redis != nil {
			enq = drivechanges.NewRedisBridge(redis)
		}
		dccfg := drivechanges.ConfigFromEnv(cfg,
			driveauth.ConfigFromEnv(func(k string) string { return cfg.Get(k, "") }).RcloneConf)
		dcRunner = drivechanges.New(
			dccfg,
			drivechanges.NewPgStore(pool, log),
			driveAuthPool,
			enq,
			log)
		sup.Register(dcRunner)
	}

	// 第 4 步 S3：触发与日级五件（规格 scan-scrape-spec S3）。
	getenv := func(k string) string { return cfg.Get(k, "") }

	// A3 定时自动扫描触发：到点把启用库整库入队（Redis 桥）。
	if taskEnabled(cfg, "AUTO_SCAN") {
		pool, err := runnerPool(ctx, dbURL, cfg, "AUTO_SCAN")
		if err != nil {
			log.Error("auto_scan pool config failed", "error", err)
			os.Exit(1)
		}
		pools = append(pools, pool)
		var enq autoscan.Enqueuer
		if redis != nil {
			enq = drivechanges.NewRedisBridge(redis)
		}
		sup.Register(autoscan.New(
			pool, workers.NewSysConfig(pool), enq, redis,
			autoscan.ConfigFromEnv(getenv), log))
	}

	// A4 文件系统监听：inotify 事件防抖+限流后整库入队。
	if taskEnabled(cfg, "FS_WATCHER") {
		pool, err := runnerPool(ctx, dbURL, cfg, "FS_WATCHER")
		if err != nil {
			log.Error("fs_watcher pool config failed", "error", err)
			os.Exit(1)
		}
		pools = append(pools, pool)
		var enq fswatcher.WholeEnqueuer
		if redis != nil {
			enq = drivechanges.NewRedisBridge(redis)
		}
		fsRunner := fswatcher.New(
			pool, enq, fswatcher.ConfigFromEnv(getenv), log)
		// 状态发布：biz 的 fs-watch/status 端点跨进程读真状态。
		fsRunner.SetStatusRedis(redis)
		sup.Register(fsRunner)
	}

	// A5 追新变更监听：快照 diff 发现新增/变更后定向入队。
	if taskEnabled(cfg, "CHANGE_WATCHER") {
		pool, err := runnerPool(ctx, dbURL, cfg, "CHANGE_WATCHER")
		if err != nil {
			log.Error("change_watcher pool config failed", "error", err)
			os.Exit(1)
		}
		pools = append(pools, pool)
		var enq drivechanges.Enqueuer
		if redis != nil {
			enq = drivechanges.NewRedisBridge(redis)
		}
		dcActive := func() bool {
			return dcRunner != nil && dcRunner.Running()
		}
		sup.Register(changewatcher.New(
			pool, enq, driveAuthPool,
			changewatcher.Config{Getenv: getenv}, log, dcActive))
	}

	// B1 版本合并（日级）：严格/宽松/按季折叠/单集版本五段。
	if taskEnabled(cfg, "MERGE_VERSIONS") {
		pool, err := runnerPool(ctx, dbURL, cfg, "MERGE_VERSIONS")
		if err != nil {
			log.Error("merge_versions pool config failed", "error", err)
			os.Exit(1)
		}
		pools = append(pools, pool)
		sup.Register(mergeversions.New(
			pool, tmdbClient, redis,
			mergeversions.Config{Getenv: getenv}, log))
	}

	// 节点探活（node_health.py 移植）：每 30 秒探 stream_nodes 的
	// /api/health 并把健康表发布到 Redis，供 biz 的 stream-nodes
	// healthy 与 proto 的节点改写读真状态。无 Redis 时发布无处落，
	// 不注册（读方回落默认健康，与 Python 从未检查过时一致）。
	if taskEnabled(cfg, "NODE_HEALTH") && redis != nil {
		pool, err := runnerPool(ctx, dbURL, cfg, "NODE_HEALTH")
		if err != nil {
			log.Error("node_health pool config failed", "error", err)
			os.Exit(1)
		}
		pools = append(pools, pool)
		sup.Register(nodehealth.New(pool, redis, log))
	}

	// D1 动态库刷新：到期动态库按规则重算成员并原子换代。
	if taskEnabled(cfg, "DYNAMIC_LIBRARY") {
		pool, err := runnerPool(ctx, dbURL, cfg, "DYNAMIC_LIBRARY")
		if err != nil {
			log.Error("dynamic_library pool config failed", "error", err)
			os.Exit(1)
		}
		pools = append(pools, pool)
		sup.Register(dynamiclibrary.New(
			pool, tmdbClient,
			dynamiclibrary.ConfigFromEnv(getenv), log))
	}

	// 第 4 步 S2：enrich 刮削族（规格 scan-scrape-spec §4 S2）。
	// 双队列认领 + janitor 巡检环；metasources 引擎在此装配
	// （Frodo 线按定版关闭，豆瓣开关/封禁状态接 douban 客户端）。
	if taskEnabled(cfg, "ENRICH") {
		pool, err := runnerPool(ctx, dbURL, cfg, "ENRICH")
		if err != nil {
			log.Error("enrich pool config failed", "error", err)
			os.Exit(1)
		}
		pools = append(pools, pool)
		msDeps := &metasources.Deps{
			TMDB:  tmdbClient,
			Frodo: metasources.DisabledFrodo{},
			DoubanEnabled: func(ctx context.Context) bool {
				return doubanClient.Enabled(ctx)
			},
			DoubanBanned: func() bool {
				return doubanClient.BanRemaining() > 0
			},
		}
		// 封面补全巡检部分索引是纯加速索引：deferred 后台建，
		// 不再在 enrich startup 同步挡认领循环（认领列 ensure
		// 仍在 startup 同步段，认领 SELECT 直接引用）。
		dp := deferredIndexPool()
		sup.RegisterDeferred("enrich_image_backfill_index", func(ctx context.Context) error {
			return enrich.EnsureImageBackfillIndex(ctx, dp)
		})
		sup.Register(enrich.New(
			enrich.NewEnv(pool, tmdbClient, doubanClient, msDeps, sharedSys, log),
			log))
	}

	// 第 4 步 S4：扫描队列消费端 + 启动维护三件套（规格
	// scan-scrape-spec §5.2）。scanner 本体归 scan 包；消费端接
	// Redis 三键桥（D-S1-1/D-S1-2 在此结案）；三件套只跑一轮。
	if taskEnabled(cfg, "SCANQUEUE") || taskEnabled(cfg, "STARTUP_SCAN") {
		pool, err := runnerPool(ctx, dbURL, cfg, "SCANQUEUE")
		if err != nil {
			log.Error("scanqueue pool config failed", "error", err)
			os.Exit(1)
		}
		pools = append(pools, pool)
		scanStore := &scan.Store{Pool: pool}
		scanSys := workers.NewSysConfig(pool)
		scanner := scan.NewScanner(scanStore, pool, scan.LoadConfig(),
			&scan.TmdbRunner{Client: tmdb.New(cfg, scanSys, nil)},
			probe.ConfigFromEnv(cfg))
		if taskEnabled(cfg, "SCANQUEUE") {
			sq := scanqueue.New(
				scanqueue.ConfigFromEnv(cfg),
				scanStore, pool, redis, scanner, log)
			// 求片到货联动（S3 落地）：扫描成功后触发 proactive
			// 扫尾，与 Python scan_queue 的同位调用对齐。
			registry := plugins.NewRegistry(pool, builtin.Entries)
			proact := &tgbot.Proactive{
				Pool: pool,
				Cfg:  bizcfg.New(pool),
				Log:  log,
				PluginActive: func(ctx context.Context, q tgbot.Querier) bool {
					return registry.IsEnabled(ctx, q, tgbot.PluginID)
				},
				SeekFaceActive: func(ctx context.Context, q tgbot.Querier) bool {
					return registry.PluginFaceEnabled(ctx, q, plugins.SeekCenterPluginID)
				},
			}
			sq.OnScanSuccess = func(ctx context.Context) {
				proact.MaybeSyncStoreArrivals()
			}
			// 新片入库播报（S4，E3）：扫描成功/部分成功且有新增
			// 时经 notify 中枢发 TG（开关缺省关，函数内自查）。
			notifySvc := &notify.Service{
				Pool: pool, Cfg: bizcfg.New(pool), Log: log,
			}
			sq.OnLibraryScanned = func(ctx context.Context, libraryID int64, libraryName string, startedAt time.Time, addedCount int64) {
				started := startedAt
				notifySvc.MaybeNotifyNewMedia(libraryID, libraryName, &started, int(addedCount))
			}
			sup.Register(sq)
		}
		if taskEnabled(cfg, "STARTUP_SCAN") {
			sup.Register(startupscan.New(
				startupscan.ConfigFromEnv(cfg),
				scanStore, pool, redis, scanner, log))
		}
	}

	if len(sup.Names()) == 0 {
		log.Info("no worker tasks enabled (GO_WORKER_<NAME>_ENABLED all off), idling")
	} else {
		log.Info("worker starting", "runners", sup.Names(),
			"deferred_ensures", sup.DeferredNames())
	}

	if cfg.Get("GO_WORKER_ONCE", "") == "1" {
		if err := sup.RunOnce(ctx); err != nil {
			log.Error("once run failed", "error", err)
			os.Exit(1)
		}
		log.Info("once run finished")
		return
	}

	// 进程心跳（2026-12-17 线上巡检修复）：管理端顶栏「aetrix-worker 无心跳」
	// 与健康页后台线程灯的真源。以前 Go 工人从不写 aetrix:worker:heartbeat，
	// 顶栏只能报无心跳；零启用驻留时也要发——灯说的是「工人进程在不在」，
	// 不是「有没有任务在跑」（任务数由心跳里的 runners 名单带出去）。
	workers.StartHeartbeat(ctx, redis, sup.Names(), time.Now(), log)

	// 零启用驻留：Supervisor.Run 在无 Runner 时会立即返回（WaitGroup
	// 为空），而零启用落地（部署先行、任务后切）要求进程只驻留不
	// 退出——否则容器陷入重启循环。此处直接等停机信号。
	if len(sup.Names()) == 0 {
		<-ctx.Done()
		log.Info("worker stopped")
		return
	}
	if err := sup.Run(ctx); err != nil {
		log.Error("supervisor exited", "error", err)
		os.Exit(1)
	}
	log.Info("worker stopped")
}
