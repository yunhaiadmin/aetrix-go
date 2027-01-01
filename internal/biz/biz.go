// Package biz 是第 6 步业务面的 HTTP 框架与装配（S1 起，后续
// S2–S7 共用）。形态对齐第 5 步 proto 的既定口径：标准库 net/http
// ＋显式路由表（router.go），响应 JSON 为 Starlette 形状。
//
// 与 proto 的一处刻意差异（DV-37 / parent 裁定）：只登记了 GET 的
// 路由收到 HEAD 时回 405，而不是 Go ServeMux 默认的 200——方法
// 语义按 Python/FastAPI 实测对齐。proto 侧同口径对齐另开小 PR，
// 不在本片范围。
//
// 领域子包（拆分方向）：与 Server 无关的基础能力/领域逐个搬到
// internal/biz/ 下的子包，biz 只留装配、端点与 Server 方法集；历史
// 调用点经同义类型别名与薄封装过渡（别名是同一个类型，不存在两套
// 实现），新代码直接 import 子包。
//
//	internal/biz/pyjson       Python 形状的 JSON：保序对象、数字字面保真、
//	                          CPython 兼容解析（叶子包）
//	internal/biz/errlex       错误文本 → 人话解释（error_lexicon 全表）
//	internal/biz/webauthn     WebAuthn 凭据校验（py_webauthn 3.0.1 移植）
//	internal/biz/geoip        IP 归属地（geoip.py 移植，Config 接口注入）
//	internal/biz/pyvalidate   pydantic v2 / FastAPI 请求校验器（422 形状唯一实现）
//	internal/biz/watchtogether 一起看房间引擎（房间状态 / 存储 / 同步协议）
//	internal/biz/acctsec      账号安全域（TOTP / Passkey / 平台 API Key / 重验证令牌）
//	internal/biz/ledgershadow 账本影子比对管线（差分与脱敏）
//
// 领域子包对宿主（连接池 / 日志 / 密钥 / 当前用户等）一律用显式
// Deps 结构 + 回调注入（见 watchtogether.Deps / acctsec.Deps），子包
// 不 import biz；biz 侧只留路由挂载、历史方法名的薄转发与兼容别名。
// 待办：census_*/econ*/accessguard 等端点簇仍是 Server 方法集，按同
// 一模式逐个收编。
package biz

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yunhaiadmin/aetrix-go/internal/singleflight"

	"github.com/yunhaiadmin/aetrix-go/internal/biz/acctsec"
	"github.com/yunhaiadmin/aetrix-go/internal/biz/watchtogether"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcore"
	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/countsagg"
	"github.com/yunhaiadmin/aetrix-go/internal/dbtrace"
	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
	"github.com/yunhaiadmin/aetrix-go/internal/notify"
	"github.com/yunhaiadmin/aetrix-go/internal/plugins"
	"github.com/yunhaiadmin/aetrix-go/internal/plugins/builtin"
	"github.com/yunhaiadmin/aetrix-go/internal/seeksvc"
	"github.com/yunhaiadmin/aetrix-go/internal/tgbot"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/enrich"
)

// Server 是 biz 进程的装配根：连接池、门户密钥、配置 reader、
// 插件注册表与宿主、ctx.core 门面。
type Server struct {
	pool   *pgxpool.Pool
	log    *slog.Logger
	secret []byte

	cfg      *bizcfg.Reader
	core     *bizcore.Facade
	registry *plugins.Registry
	host     *plugins.Host
	proact   *tgbot.Proactive

	// S4（E 簇）：tg_bot 本体与通知中枢。bot 供插件 tick 本体与
	// 后续管理端公告端点（S5b）共用；notify 是五渠道发送面。
	bot    *tgbot.Bot
	notify *notify.Service

	revokedJTI *revokedSet
	revokedFam *revokedSet

	// validator 是 JWT 校验的唯一实现（internal/webauth，与
	// readapi/proto 收敛共用）；吊销集与上面两字段同体。
	validator *webauth.Validator
	// limiter / lockout 是登录横切的唯一实现（webauth，与 proto
	// S6 收敛共用）。
	limiter *webauth.SlidingLimiter
	lockout *webauth.LockoutGuard

	parity bool // 对拍内省端点开关（env BIZ_PARITY=1，缺省关）

	// listenReady / listenOnce：Bootstrap 排队的非阻塞启动期 DDL
	// ensure（CONCURRENTLY 索引 / 触发器）等 MarkListening（cmd/biz
	// 监听就绪）后才在后台 goroutine 执行，不再挡 listen 关键路径
	// （2026-12-30 step179 40P01 死锁后把 biz 启动拖慢 34 秒）。
	listenReady chan struct{}
	listenOnce  sync.Once

	// S3 求片面：进程配置（SetEnvConfig 注入）与 seeksvc 端点集
	// 懒构造。
	envCfg   *config.Config
	seekOnce sync.Once
	seekH    *seeksvc.Handlers

	// WS 长连（G1）：连接管理器与一起看 hub 懒初始化（进程级
	// 单例，与 Python 模块级单例同形态）。
	wsOnce sync.Once
	wsMgr  *connManager
	wtHub  *watchtogether.Hub

	// topupOrderFlight 合并充值下单的同键并发创建（批 10 第 6 项）：
	// 同一用户同一 idempotency_key 的两次并发请求只执行一次创建，
	// 后到的共享首个结果。零值可用。
	// acctsec 是账号安全域（TOTP / Passkey / 平台 API Key / 重验证令牌）。
	acctsec *acctsec.Service

	topupOrderFlight singleflight.Group

	// topupBonusColsOK/Mu：赠金快照列懒建状态（ensureTopupBonusColumns）。
	topupBonusColsMu sync.Mutex
	topupBonusColsOK bool

	// promoColsOK/Mu：跨年活动列与发放表懒建状态（ensurePromoColumns）。
	promoColsMu sync.Mutex
	promoColsOK bool

	// lineCatColsOK/Mu：线路大类列懒建状态（ensureLineCategoryColumns）。
	lineCatColsMu sync.Mutex
	lineCatColsOK bool

	// 批 12b 可观测性：慢查询 tracer（cmd 装配注入，metrics
	// 读计数）与告警求值引擎进程内状态。
	dbTracer   *dbtrace.Tracer
	alertState alertEngineState

	// probe_status / enrich_status 状态分布计数的进程内短 TTL 缓存
	// （见 adminenrich.go loadCachedStatusCounts；零值可用）。
	statusCountsCacheMu      sync.Mutex
	statusCountsCacheEntries map[string]statusCountsCacheEntry
	// statusCountsRefreshing 是 SWR 后台刷新单飞标记（per key）；
	// statusCountsInflight 是冷启动单飞的等待通道（per key，
	// leader 完成后 close）。
	statusCountsRefreshing map[string]bool
	statusCountsInflight   map[string]chan struct{}
}

// New 组装全部组件。secret 为门户 JWT 的 SECRET_KEY（与 Python 同值）。
func New(pool *pgxpool.Pool, log *slog.Logger, secret string) *Server {
	if log == nil {
		log = slog.Default()
	}
	s := &Server{
		pool:        pool,
		log:         log,
		secret:      []byte(secret),
		revokedJTI:  newRevokedSet(),
		revokedFam:  newRevokedSet(),
		limiter:     webauth.NewSlidingLimiter(),
		lockout:     webauth.NewLockoutGuard(),
		parity:      os.Getenv("BIZ_PARITY") == "1",
		listenReady: make(chan struct{}),
	}
	s.validator = &webauth.Validator{
		Secret:     s.secret,
		Pool:       pool,
		Log:        log,
		RevokedJTI: s.revokedJTI,
		RevokedFam: s.revokedFam,
	}
	s.acctsec = acctsec.New(acctsec.Deps{
		Pool:    pool,
		Log:     log,
		Secret:  s.secret,
		Limiter: s.limiter,
		CurrentUser: func(ctx context.Context, r *http.Request) (*acctsec.User, *httpx.HTTPError) {
			u, herr := s.currentFullUser(ctx, r)
			if herr != nil {
				return nil, herr
			}
			return toAcctsecUser(u), nil
		},
		UserByID: func(ctx context.Context, id int64) (*acctsec.User, error) {
			u, err := s.fullUserByID(ctx, s.pool, id)
			if err != nil || u == nil {
				return nil, err
			}
			return toAcctsecUser(u), nil
		},
		JWTDecode: s.jwtDecode,
	})
	s.cfg = bizcfg.New(pool)
	s.core = bizcore.New(pool, log, "")
	s.registry = plugins.NewRegistry(pool, builtin.Entries)
	s.host = plugins.NewHost(pool, log, s.registry, s.core)

	// 对拍/自托管场景可把 TG API 出口改到桩（缺省官方地址）。
	if v := os.Getenv("TG_API_BASE"); v != "" {
		tgbot.APIBase = v
	}
	sender := tgbot.NewSender(s.cfg)
	s.proact = &tgbot.Proactive{
		Pool:   pool,
		Cfg:    s.cfg,
		Sender: sender,
		Log:    log,
		PluginActive: func(ctx context.Context, q tgbot.Querier) bool {
			return s.registry.IsEnabled(ctx, q, tgbot.PluginID)
		},
		SeekFaceActive: func(ctx context.Context, q tgbot.Querier) bool {
			return s.registry.PluginFaceEnabled(ctx, q, plugins.SeekCenterPluginID)
		},
		Wake: func() { s.host.Scheduler.RequestRun(tgbot.PluginID, "flush") },
	}
	// S4：tg_bot 本体组装（E5）。注入面：插件状态门走 registry、
	// 求片走 seeksvc（懒构造，与 HTTP 面同一实例）、图片本地化
	// 走 enrich.Localize（env 门与 Python image_store 同口径）。
	s.bot = &tgbot.Bot{Pool: pool, Cfg: s.cfg, Log: log, Sender: sender}
	s.bot.PluginFaceEnabled = func(ctx context.Context, pluginID string) bool {
		return s.registry.PluginFaceEnabled(ctx, pool, pluginID)
	}
	s.bot.SeekEnabled = func(ctx context.Context) bool {
		return s.seekHandlers().S.SeekEnabled(ctx, pool)
	}
	s.bot.SeekCreate = func(ctx context.Context, user *tgbot.BotUser, name string, year, note *string) (int64, error) {
		out, serr := s.seekHandlers().S.CreateSeek(ctx, &seeksvc.UserRef{
			ID: user.ID, Username: user.Username, IsStaff: user.IsStaff,
			IsActive: user.IsActive, ParentUserID: user.ParentUserID,
		}, seeksvc.SeekCreateInput{Name: name, Year: year, Note: note})
		if serr != nil {
			return 0, &tgbot.SeekError{StatusCode: serr.Status, Detail: serr.Detail}
		}
		return out.RequestID, nil
	}
	s.bot.LocalizeImage = func(ctx context.Context, url string) string {
		return enrich.Localize(ctx, url, true, 1)
	}
	// S4：通知中枢（E1/E6）。站内信 in_app 通道已退役，WS 实时连接
	// 不再由通知中枢代推（长连本体与 /api/notifications/* 保持原样）。
	s.notify = &notify.Service{
		Pool: pool, Cfg: s.cfg, Log: log,
		TGBase:     os.Getenv("TG_API_BASE"),
		SeekLiBase: os.Getenv("SEEKLI_API_BASE"),
	}
	// 管理员通知（插件工单、防共享告警等）收敛到实际在用的 Telegram
	// 私聊；站内信已下线，不再落 station_messages。
	s.core.Notify.StaffFn = s.notifyStaffTelegram
	// S5b（DV-63）：治理终审/复核结果通知注入 bizcore 单点实现
	// （对齐 governance_report._notify_report_result 的 quiet 口径，
	// event_type=governance.report_decided；in_app 退役后只走 telegram）。
	s.core.Governance.Notify = func(ctx context.Context, userID int64, title, content string, relatedID, fromAdminID *int64) {
		s.notify.NotifyAdminEventQuiet(ctx, notify.EventReportDecided,
			"report_result", userID, title, content, notify.AdminEventOptions{
				RelatedID: relatedID, FromAdminID: fromAdminID,
				Channels: []string{"telegram"},
			})
	}

	deps := &builtin.Deps{Pool: pool, Cfg: s.cfg, Proactive: s.proact, Bot: s.bot}
	s.host.Builtins = builtin.Modules(deps)
	s.registry.SetPendingHook(builtin.PendingCounts(deps))
	return s
}

// Bootstrap 对齐 main.py 的插件装配：API 角色 startTasks=false
// （任务执行归 worker 角色），失败只记日志不拦启动。同时启动
// JWT 吊销增量同步（S2 强化，见 webauth.Validator）。
func (s *Server) Bootstrap(ctx context.Context, startTasks bool) {
	s.validator.StartRevocationSync(ctx)
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("biz bootstrap panic", "panic", r)
		}
	}()
	// S5a（R-18）：配置自愈补种——只补缺失行、永不改写存量，
	// 失败只记日志不挡启动（对齐 heal_system_config 的尽力口径）。
	if _, err := s.cfg.SeedMissing(ctx, nil, bizcfg.S5aSeedDefaults()); err != nil {
		s.log.Warn("biz config seed failed", "error", err)
	}
	// L-063：搜索字元函数族 schema 限定（internal/biz/searchgram.go）——
	// 刷回仓库版本，失败只记日志不挡启动（同上尽力口径）。
	if err := s.ensureSearchGramFunctions(ctx); err != nil {
		s.log.Warn("biz search gram functions ensure failed", "error", err)
	}
	// 2026-12-09 日历数据落地 W4（ensureCalendarPremiereIndex）、
	// 2026-12-26 探针计数索引（ensureProbeCountsIndex）、2026-12-30
	// enrich 状态分布索引（ensureEnrichCountsIndex）、人物读路径索引
	// （ensurePeopleIndexes）、tvdb_id 索引与 /Items/Counts 物化触发器
	// （countsagg.Ensure）属于非阻塞必需的 CONCURRENTLY 索引/触发器
	// ensure：全部挪到 listen 就绪后的后台 goroutine（见
	// deferredDDLEnsures），Bootstrap 同步段只留请求 SQL 直接依赖的
	// 列/表 ensure（目录预检，毫秒级）。
	// 2026-12-09 日历数据落地 W5：未播出集占位行标记列幂等建回
	// （同上尽力口径；本列被 biz/readapi/worker/scan 多处 SQL
	// 引用，列须在新代码运行前存在——各二进制启动时各自建回）。
	if err := s.ensureAnnouncedColumn(ctx); err != nil {
		s.log.Warn("biz announced column ensure failed", "error", err)
	}
	// 2027-01-01 多音字变体列：搜索/写入 SQL 直接引用，同步段
	// 建回（trigram 索引与存量回填在 deferred DDL 后台跑）。
	if err := s.ensurePinyinVariantsColumn(ctx); err != nil {
		s.log.Warn("biz pinyin variants column ensure failed", "error", err)
	}
	// 2026-12-11 充值赠金：订单赠金快照列幂等建回（同上尽力口径）。
	if err := s.ensureTopupBonusColumns(ctx); err != nil {
		s.log.Warn("biz topup bonus columns ensure failed", "error", err)
	}
	// 2026-12-24 跨年年卡季：活动列与发放记录表幂等建回。
	if err := s.ensurePromoColumns(ctx); err != nil {
		s.log.Warn("biz promo columns ensure failed", "error", err)
	}
	// 2026-12-30 线路权益分开：订阅/订单线路大类列幂等建回。
	if err := s.ensureLineCategoryColumns(ctx); err != nil {
		s.log.Warn("biz line category columns ensure failed", "error", err)
	}
	// 2026-12-12 杜比参数全链：流表杜比/色彩列幂等建回
	// （biz 侧 scan 写这些列；同上尽力口径）。
	if err := s.ensureStreamDolbyColumns(ctx); err != nil {
		s.log.Warn("biz stream dolby columns ensure failed", "error", err)
	}
	// 2026-12-09 列表投影 PR-1：浏览投影四张表＋算法版本键幂等建回
	// （同上尽力口径；本单影子投影，建表不接读路径）。
	if err := s.ensureBrowseProjectionTables(ctx); err != nil {
		s.log.Warn("biz browse projection tables ensure failed", "error", err)
	}
	// 2026-12-09 账号安全收尾：Passkey 重验证 token 表幂等建回
	// （同上尽力口径；verify-web 持 token 免密的凭证表）。
	if err := s.ensureUserReauthTokens(ctx); err != nil {
		s.log.Warn("biz user reauth tokens ensure failed", "error", err)
	}
	synced, loaded := s.host.Bootstrap(ctx, startTasks)
	s.log.Info("biz plugins bootstrapped",
		"synced", synced, "loaded", loaded, "start_tasks", startTasks)
	// 非阻塞启动期 DDL ensure 进后台排队：等 cmd/biz 监听就绪
	// （MarkListening）后逐项执行（各自 recover＋结构化日志）。
	go s.runDeferredDDL(ctx, s.deferredDDLEnsures())
	// S4：TG poller 随任务角色启动（对齐 Python scheduler 的
	// start_tg_bot_poller：进程内只启一次、token 未配置不启）。
	// API 角色（startTasks=false）不拉 poller，避免双进程双拉
	// getUpdates 冲突。
	// S7：账本调度线（到期提醒＋券预订清理＋自动续费）随任务
	// 角色启动，对齐 reminders.start_reminder_scheduler。
	if startTasks {
		s.startLedgerScheduler(ctx)
		// 批 12b：系统告警求值引擎随任务角色启动（总开关缺省
		// 关，关着时空转不触发）。
		s.startAlertEngine(ctx)
		s.startTopupOrderSweeper(ctx)
	}
	if startTasks && s.bot != nil {
		if s.bot.StartPoller(ctx) {
			s.log.Info("tg bot poller started")
		}
	}
}

// Shutdown 停调度器（worker 角色）。
func (s *Server) Shutdown() { s.host.Scheduler.Stop() }

// startupEnsure 是一项启动期 DDL ensure（name 用于结构化日志）。
type startupEnsure struct {
	name string
	fn   func(context.Context) error
}

// deferredDDLEnsures 列出非阻塞必需的启动期 DDL：CONCURRENTLY 索引与
// 触发器 ensure。它们在 listen 就绪前不会被执行（读侧在索引就绪前
// 最多慢一点，/api/health 与正常请求不受影响）；列/表 ensure 仍留在
// Bootstrap 同步段，因为请求 SQL 直接引用它们。
func (s *Server) deferredDDLEnsures() []startupEnsure {
	return []startupEnsure{
		{"calendar_premiere_index", s.ensureCalendarPremiereIndex},
		{"probe_counts_index", s.ensureProbeCountsIndex},
		{"enrich_counts_index", s.ensureEnrichCountsIndex},
		{"enrich_recent_done_index", s.ensureEnrichRecentDoneIndex},
		// tvdb_id 列本身由 readapi / worker enrich 启动 ensure（同列级
		// 幂等建回）；biz 这侧顺带建的 btree 索引是纯加速的
		// CONCURRENTLY 索引，与列一起挪到 listen 之后。
		{"tvdb_id_column_and_index", s.ensureTvdbIDColumn},
		// 多音字变体存量回填＋trigram 索引（分批有界、advisory
		// lock 单跑；回填清 NULL 前变体搜索只命中新写行）。先
		// 回填后建索引：索引一次建在终值上，避免回填逐批 UPDATE
		// 往 gin 索引里塞条目＋留死元组、建完还要再清理；索引
		// 已存在时 ensure 是目录预检空转，顺序无代价。单项失败
		// 不挡后续项（回填失败索引照建，下次启动续填）。
		{"pinyin_variants_backfill", s.backfillPinyinVariants},
		{"pinyin_variants_index", s.ensurePinyinVariantsIndex},
		{"people_indexes", s.ensurePeopleIndexes},
		// /Items/Counts 物化聚合表＋语句级触发器（哈希门未变时只做
		// 系统目录核实，完全跳过 DROP/CREATE TRIGGER）。
		{"counts_agg_triggers", func(ctx context.Context) error { return countsagg.Ensure(ctx, s.pool) }},
	}
}

// MarkListening 标记 HTTP 监听已就绪：放行 Bootstrap 排队的后台
// 非阻塞 DDL ensure。可重复调用（幂等）。
func (s *Server) MarkListening() {
	s.listenOnce.Do(func() {
		if s.listenReady != nil {
			close(s.listenReady)
		}
	})
}

// runDeferredDDL 等 listen 就绪（或 ctx 取消）后依次执行后台 DDL
// ensure。单项失败只记结构化日志（尽力口径与原来一致），不影响
// 其余项与进程存活。
func (s *Server) runDeferredDDL(ctx context.Context, ensures []startupEnsure) {
	select {
	case <-s.listenReady:
	case <-ctx.Done():
		s.log.Warn("biz deferred ddl skipped before listen ready", "error", ctx.Err())
		return
	}
	s.log.Info("biz deferred ddl started", "ensures", len(ensures))
	for _, en := range ensures {
		s.runDeferredEnsure(ctx, en)
	}
	s.log.Info("biz deferred ddl finished", "ensures", len(ensures))
}

// runDeferredEnsure 执行单项后台 ensure：panic 回收＋结构化日志
// （成功 info、失败 warn、panic error，都带 ensure 名与耗时毫秒）。
func (s *Server) runDeferredEnsure(ctx context.Context, en startupEnsure) {
	start := time.Now()
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("biz deferred ddl panic",
				"ensure", en.name, "panic", r,
				"elapsed_ms", time.Since(start).Milliseconds())
		}
	}()
	err := en.fn(ctx)
	elapsed := time.Since(start).Milliseconds()
	if err != nil {
		s.log.Warn("biz deferred ddl ensure failed",
			"ensure", en.name, "error", err, "elapsed_ms", elapsed)
		return
	}
	s.log.Info("biz deferred ddl ensure done",
		"ensure", en.name, "elapsed_ms", elapsed)
}

// Handler 返回全部 biz 路由。
func (s *Server) Handler() http.Handler {
	r := &Router{}
	r.Handle([]string{"GET"}, "/api/health", s.handleHealth)
	// 第 7 步第 0 批补缺口：main.py 独占的两条（healthdetail.go /
	// speedtest.go），nginx 直达切换前补齐。
	r.Handle([]string{"GET"}, "/api/health/detailed", s.handleHealthDetailed)
	r.Handle([]string{"GET"}, "/speedtest/bin", s.handleSpeedtestBin)
	r.Handle([]string{"OPTIONS"}, "/speedtest/bin", s.handleSpeedtestPreflight)

	methods := []string{"GET", "POST", "PUT", "PATCH", "DELETE"}
	r.Handle(methods, "/api/plugins/{plugin_id}/{path:path}", s.dispatchUser)
	r.Handle(methods, "/api/admin/plugins/{plugin_id}/ext/{path:path}", s.dispatchAdmin)

	r.Handle([]string{"GET"}, "/api/admin/plugins", s.adminList)
	r.Handle([]string{"GET"}, "/api/admin/plugins/{plugin_id}", s.adminGet)
	r.Handle([]string{"POST"}, "/api/admin/plugins/{plugin_id}/enable", s.adminEnable)
	r.Handle([]string{"POST"}, "/api/admin/plugins/{plugin_id}/disable", s.adminDisable)
	r.Handle([]string{"PUT"}, "/api/admin/plugins/{plugin_id}/config", s.adminSaveConfig)
	r.Handle([]string{"POST"}, "/api/admin/plugins/install", s.adminInstall)
	r.Handle([]string{"DELETE"}, "/api/admin/plugins/{plugin_id}", s.adminUninstall)
	r.Handle([]string{"POST"}, "/api/admin/plugins/{plugin_id}/reinstall", s.adminReinstall)
	r.Handle([]string{"GET"}, "/api/admin/plugins/{plugin_id}/purge-preview", s.adminPurgePreview)
	r.Handle([]string{"POST"}, "/api/admin/plugins/{plugin_id}/purge-data", s.adminPurgeData)

	// ---- 第 6 步 S2：账号与门户会话 ----
	// A1 门户鉴权（emby_portal auth_router）+ A10 找回密码。
	r.Handle([]string{"GET"}, "/api/user/auth/register-config", s.hRegisterConfig)
	r.Handle([]string{"POST"}, "/api/user/auth/register", s.hRegister)
	r.Handle([]string{"POST"}, "/api/user/auth/login", s.hLogin)
	r.Handle([]string{"POST"}, "/api/user/auth/refresh", s.hRefresh)
	r.Handle([]string{"GET"}, "/api/user/auth/me", s.hMe)
	r.Handle([]string{"POST"}, "/api/user/auth/admin-handoff", s.hAdminHandoff)
	r.Handle([]string{"POST"}, "/api/user/auth/logout", s.hLogout)
	r.Handle([]string{"POST"}, "/api/user/auth/tg-login", s.hTgLogin)
	r.Handle([]string{"GET"}, "/api/user/auth/login-factors", s.hLoginFactors)
	r.Handle([]string{"POST"}, "/api/user/auth/passkey/login/options", s.hPasskeyLoginOptions)
	r.Handle([]string{"POST"}, "/api/user/auth/passkey/login/verify", s.hPasskeyLoginVerify)
	r.Handle([]string{"POST"}, "/api/user/auth/change-password/send-code", s.hChangePasswordSendCode)
	r.Handle([]string{"POST"}, "/api/user/auth/change-password", s.hChangePassword)
	r.Handle([]string{"POST"}, "/api/user/auth/change-email/send-code", s.hChangeEmailSendCode)
	r.Handle([]string{"POST"}, "/api/user/auth/change-email", s.hChangeEmail)
	r.Handle([]string{"GET"}, "/api/user/auth/login-history", s.hLoginHistory)
	r.Handle([]string{"POST"}, "/api/auth/password-reset/request", s.hPasswordResetRequest)
	r.Handle([]string{"POST"}, "/api/auth/password-reset/confirm", s.hPasswordResetConfirm)

	// A3 账号安全面 + platform API key 自验面。
	r.Handle([]string{"GET"}, "/api/user/security/overview", s.acctsec.HandleSecurityOverview)
	r.Handle([]string{"POST"}, "/api/user/security/totp/setup", s.acctsec.HandleTOTPSetup)
	r.Handle([]string{"POST"}, "/api/user/security/totp/enable", s.acctsec.HandleTOTPEnable)
	r.Handle([]string{"POST"}, "/api/user/security/totp/disable", s.acctsec.HandleTOTPDisable)
	r.Handle([]string{"POST"}, "/api/user/security/passkeys/register/options", s.acctsec.HandlePasskeyRegisterOptions)
	r.Handle([]string{"POST"}, "/api/user/security/passkeys/register/verify", s.acctsec.HandlePasskeyRegisterVerify)
	r.Handle([]string{"POST"}, "/api/user/security/reauth/passkey/options", s.acctsec.HandleReauthPasskeyOptions)
	r.Handle([]string{"POST"}, "/api/user/security/reauth/passkey/verify", s.acctsec.HandleReauthPasskeyVerify)
	r.Handle([]string{"DELETE"}, "/api/user/security/passkeys/{passkey_id}", s.acctsec.HandlePasskeyDelete)
	r.Handle([]string{"POST"}, "/api/user/security/api-keys", s.acctsec.HandleAPIKeyCreate)
	r.Handle([]string{"GET"}, "/api/user/security/api-keys", s.acctsec.HandleAPIKeyList)
	r.Handle([]string{"DELETE"}, "/api/user/security/api-keys/{key_row_id}", s.acctsec.HandleAPIKeyRevoke)
	r.Handle([]string{"GET"}, "/api/user/security/sessions", s.hSessionsList)
	r.Handle([]string{"POST"}, "/api/user/security/sessions/{session_id}/lock", s.hSessionLock)
	r.Handle([]string{"PATCH"}, "/api/user/security/sessions/{session_id}", s.hSessionRename)
	r.Handle([]string{"DELETE"}, "/api/user/security/sessions/{session_id}", s.hSessionRevoke)
	r.Handle([]string{"GET"}, "/api/platform/me", s.acctsec.HandlePlatformMe)

	// A8 子账号 + A7 TG 绑定 + G2 设备/网络 + G10 偏好。
	r.Handle([]string{"GET"}, "/api/user/sub-accounts", s.handleGetSubAccounts)
	r.Handle([]string{"POST"}, "/api/user/sub-accounts", s.handleCreateSubAccount)
	r.Handle([]string{"DELETE"}, "/api/user/sub-accounts/{sub_user_id}", s.handleDeleteSubAccount)
	r.Handle([]string{"POST"}, "/api/user/telegram/bind-code", s.hTgBindCode)
	r.Handle([]string{"POST"}, "/api/user/telegram/bind/send-code", s.hTgBindSendCode)
	r.Handle([]string{"POST"}, "/api/user/telegram/bind/verify-web", s.hTgBindVerifyWeb)
	r.Handle([]string{"POST"}, "/api/user/telegram/verify", s.hTgVerify)
	r.Handle([]string{"GET"}, "/api/user/telegram/status", s.hTgStatus)
	r.Handle([]string{"DELETE"}, "/api/user/telegram/unbind", s.hTgUnbind)
	r.Handle([]string{"GET"}, "/api/user/emby/devices", s.hEmbyDevices)
	r.Handle([]string{"DELETE"}, "/api/user/emby/devices/{device_id}", s.hEmbyDeviceDelete)
	r.Handle([]string{"GET"}, "/api/user/emby/stream-ranges", s.hStreamRanges)
	// portal user_emby_router 移植（useremby.go / userbindings.go）。
	r.Handle([]string{"GET"}, "/api/user/emby/server", s.hUserEmbyServer)
	r.Handle([]string{"POST"}, "/api/user/emby/unlock-view", s.hUserEmbyUnlockView)
	r.Handle([]string{"GET"}, "/api/user/emby/play-line", s.hUserEmbyPlayLine)
	r.Handle([]string{"PUT"}, "/api/user/emby/play-line", s.hUserEmbyPlayLine)
	r.Handle([]string{"GET"}, "/api/user/emby/storage-bindings/providers", s.hUserEmbyStorageBindingProviders)
	r.Handle([]string{"GET"}, "/api/user/emby/storage-bindings", s.hUserEmbyStorageBindings)
	r.Handle([]string{"DELETE"}, "/api/user/emby/storage-bindings/{binding_id}", s.hUserEmbyStorageBindingDelete)
	r.Handle([]string{"POST"}, "/api/user/emby/storage-bindings/{binding_id}/verify", s.hUserEmbyStorageBindingVerify)
	r.Handle([]string{"GET"}, "/api/user/emby/resume", s.hUserEmbyResume)
	r.Handle([]string{"GET"}, "/api/user/emby/favorites", s.hUserEmbyFavorites)
	r.Handle([]string{"POST"}, "/api/user/emby/favorites/{item_id}", s.hUserEmbyFavoriteToggle)
	r.Handle([]string{"GET"}, "/api/user/emby/people/favorites", s.hUserEmbyPeopleFavorites)
	r.Handle([]string{"POST"}, "/api/user/emby/people/favorites", s.hUserEmbyPeopleFavoriteToggle)
	r.Handle([]string{"GET"}, "/api/user/emby/people/detail", s.hUserEmbyPeopleDetail)
	r.Handle([]string{"GET"}, "/api/user/emby/calendar", s.hUserEmbyCalendar)
	r.Handle([]string{"GET"}, "/api/user/emby/stats", s.hUserEmbyStats)
	r.Handle([]string{"GET"}, "/api/user/emby/sessions", s.hUserEmbySessions)
	r.Handle([]string{"DELETE"}, "/api/user/emby/sessions/{session_key}", s.hUserEmbySessionStop)
	r.Handle([]string{"GET"}, "/api/user/emby/history", s.hUserEmbyHistory)
	// api/media_library.py 移植（usermedialib.go）。
	r.Handle([]string{"GET"}, "/api/user/media-library/libraries/{library_id}/items", s.hMediaLibraryItems)
	r.Handle([]string{"GET"}, "/api/user/media-library/libraries/{library_id}/cover/{kind}", s.hMediaLibraryCover)
	r.Handle([]string{"GET"}, "/api/user/media-library/libraries/{library_id}/cover-placeholder.svg", s.hMediaLibraryCoverPlaceholder)
	r.Handle([]string{"GET"}, "/api/user/media-library/home/sections", s.hMediaLibraryHomeSections)
	r.Handle([]string{"GET"}, "/api/user/media-library/settings", s.hLibrarySettingsGet)
	r.Handle([]string{"PUT"}, "/api/user/media-library/settings", s.hLibrarySettingsPut)
	r.Handle([]string{"POST"}, "/api/user/media-library/resume/{item_guid}/hide", s.hMediaLibraryResumeHide)
	r.Handle([]string{"POST"}, "/api/user/media-library/resume/{item_guid}/unhide", s.hMediaLibraryResumeUnhide)
	r.Handle([]string{"GET"}, "/api/user/media-library/resume/hidden", s.hMediaLibraryResumeHidden)
	r.Handle([]string{"POST"}, "/api/user/media-library/next-up/{episode_guid}/hide", s.hMediaLibraryNextUpHide)
	r.Handle([]string{"POST"}, "/api/user/media-library/next-up/{episode_guid}/unhide", s.hMediaLibraryNextUpUnhide)
	r.Handle([]string{"GET"}, "/api/user/media-library/next-up/hidden", s.hMediaLibraryNextUpHidden)
	r.Handle([]string{"GET"}, "/api/user/media-library/search/hot", s.hMediaLibrarySearchHot)
	r.Handle([]string{"GET"}, "/cdn/covers/{source_hash}", s.hCoverMirrorServe)
	r.Handle([]string{"GET"}, "/api/user/network-info", s.hNetworkInfo)
	r.Handle([]string{"GET"}, "/api/user/player-preferences", s.hPlayerPrefsGet)
	r.Handle([]string{"PUT"}, "/api/user/player-preferences", s.hPlayerPrefsPut)
	// 网页播放器客户端失败诊断上报（仅一条结构化 slog.Warn + 204，零 DB 写入；见 player_client_error.go）。
	r.Handle([]string{"POST"}, "/api/user/player/client-error", s.hPlayerClientError)
	r.Handle([]string{"GET"}, "/api/play/items/{item_id}/status", s.hPlayStatus)

	// A4 管理端登录 + A5 免登录链接 + A6 锁定配置 + admins。
	r.Handle([]string{"POST"}, "/api/admin/auth/login", s.hAdminLogin)
	r.Handle([]string{"GET"}, "/api/admin/auth/me", s.hAdminMe)
	r.Handle([]string{"POST"}, "/api/admin/auth/change-password", s.hAdminChangePassword)
	r.Handle([]string{"POST"}, "/api/admin/auth/logout", s.hAdminLogout)
	r.Handle([]string{"GET"}, "/api/admin/magic-login", s.hMagicLogin)
	r.Handle([]string{"POST"}, "/api/admin/auth/magic-exchange", s.hMagicExchange)
	r.Handle([]string{"GET"}, "/api/admin/auth/magic-link", s.hMagicLinkStatus)
	r.Handle([]string{"POST"}, "/api/admin/auth/magic-link/generate", s.hMagicLinkGenerate)
	r.Handle([]string{"POST"}, "/api/admin/auth/magic-link/disable", s.hMagicLinkDisable)
	r.Handle([]string{"GET"}, "/api/admin/login-lockout/config", s.hLoginLockoutGet)
	r.Handle([]string{"PUT"}, "/api/admin/login-lockout/config", s.hLoginLockoutPut)
	r.Handle([]string{"GET"}, "/api/admin/admins", s.hAdminsList)
	r.Handle([]string{"POST"}, "/api/admin/admins", s.hAdminsCreate)
	r.Handle([]string{"PATCH"}, "/api/admin/admins/{user_id}", s.hAdminsUpdate)
	r.Handle([]string{"DELETE"}, "/api/admin/admins/{user_id}", s.hAdminsDelete)
	// A9 管理员直发授权卡片（只读面，账目落点归 S7）。
	r.Handle([]string{"GET"}, "/api/admin/user-grants/{user_id}", s.hUserGrants)

	// ---- 第 6 步 S3：求片与外部服务（C 簇） ----
	// 用户端求片（api/user.py media-seek 段）。
	r.Handle([]string{"GET"}, "/api/user/media-seek/search", s.hSeekSearch)
	r.Handle([]string{"GET"}, "/api/user/media-seek/seasons", s.hSeekSeasons)
	r.Handle([]string{"GET"}, "/api/user/media-seek/lookup", s.hSeekLookup)
	r.Handle([]string{"GET"}, "/api/user/media-seek/missing", s.hSeekMissingInfo)
	r.Handle([]string{"POST"}, "/api/user/media-seek/missing-request", s.hSeekMissingRequest)
	r.Handle([]string{"POST"}, "/api/user/media-seek/chase", s.hSeekChase)
	r.Handle([]string{"POST"}, "/api/user/media-seek", s.hSeekCreate)
	r.Handle([]string{"DELETE"}, "/api/user/media-seek/{request_id}", s.hSeekDelete)
	r.Handle([]string{"GET"}, "/api/user/media-seek/hot", s.hSeekHot)
	r.Handle([]string{"GET"}, "/api/user/media-seek/plaza", s.hSeekPlaza)
	r.Handle([]string{"GET"}, "/api/user/media-seek/work", s.hSeekWork)
	r.Handle([]string{"POST"}, "/api/user/media-seek/{request_id}/supplement", s.hSeekSupplement)
	r.Handle([]string{"POST"}, "/api/user/media-seek/{request_id}/vote", s.hSeekVote)
	r.Handle([]string{"GET"}, "/api/user/media-seek", s.hSeekMyList)
	// 想看商店面（api/store_requests.py；面闸在 handler 内先行）。
	r.Handle([]string{"POST"}, "/api/user/store/requests", s.hStoreCreate)
	r.Handle([]string{"GET"}, "/api/user/store/requests/board", s.hStoreBoard)
	r.Handle([]string{"GET"}, "/api/user/store/requests", s.hStoreMyList)
	r.Handle([]string{"GET"}, "/api/admin/store/requests", s.hStoreAdminList)
	// 管理端求片（api/admin.py media-seek 段）。
	r.Handle([]string{"GET"}, "/api/admin/media-seek", s.hAdminSeekList)
	r.Handle([]string{"GET"}, "/api/admin/media-seek/user-quota/{user_id}", s.hAdminSeekUserQuota)
	r.Handle([]string{"POST"}, "/api/admin/media-seek/{request_id}/push", s.hAdminSeekPush)
	r.Handle([]string{"PUT"}, "/api/admin/media-seek/{request_id}", s.hAdminSeekReview)
	r.Handle([]string{"POST"}, "/api/admin/media-seek/batch-approve", s.hAdminSeekBatchApprove)
	r.Handle([]string{"POST"}, "/api/admin/media-seek/approve-all-pending", s.hAdminSeekApproveAll)
	r.Handle([]string{"POST"}, "/api/admin/media-seek/{request_id}/mark-in-library", s.hAdminSeekMark)
	// 外部服务管理（api/servers.py；字面路径先于 {server_id}）。
	r.Handle([]string{"GET"}, "/api/admin/servers", s.hServersList)
	r.Handle([]string{"GET"}, "/api/admin/servers/overview", s.hServersOverview)
	r.Handle([]string{"GET"}, "/api/admin/servers/summary", s.hServersSummary)
	r.Handle([]string{"POST"}, "/api/admin/servers", s.hServerCreate)
	r.Handle([]string{"PUT"}, "/api/admin/servers/{server_id}", s.hServerUpdate)
	r.Handle([]string{"POST"}, "/api/admin/servers/test", s.hServerTestPayload)
	r.Handle([]string{"POST"}, "/api/admin/servers/{server_id}/test", s.hServerTestStored)
	r.Handle([]string{"POST"}, "/api/admin/servers/{server_id}/activate", s.hServerActivate)
	r.Handle([]string{"POST"}, "/api/admin/servers/{server_id}/toggle", s.hServerToggle)
	r.Handle([]string{"DELETE"}, "/api/admin/servers/{server_id}", s.hServerDelete)
	r.Handle([]string{"GET"}, "/api/admin/servers/{server_id}/rclone-conf", s.hServerRcloneGet)
	r.Handle([]string{"POST"}, "/api/admin/servers/{server_id}/rclone-conf", s.hServerRcloneSave)
	r.Handle([]string{"POST"}, "/api/admin/servers/mounts/health", s.hServersMountsHealth)
	r.Handle([]string{"GET"}, "/api/admin/servers/{server_id}/ops", s.hServerOps)
	r.Handle([]string{"POST"}, "/api/admin/servers/{server_id}/ops/scan", s.hServerOpsScan)
	// 缺集管理面（api/admin_missing_episodes.py）。
	r.Handle([]string{"GET"}, "/api/admin/missing-episodes", s.hMissingList)
	r.Handle([]string{"GET"}, "/api/admin/missing-episodes/summary", s.hMissingSummary)
	r.Handle([]string{"GET"}, "/api/admin/missing-episodes/fill-config", s.hFillConfigGet)
	r.Handle([]string{"PUT"}, "/api/admin/missing-episodes/fill-config", s.hFillConfigPut)

	// ---- 第 6 步 S5a：管理端非经济面（F1/F4/F5/F6 + panel/server） ----
	// 服务状态（api/admin_services.py，get_current_admin）。
	r.Handle([]string{"GET"}, "/api/admin/services/status", s.hServicesStatus)
	r.Handle([]string{"GET"}, "/api/admin/emby/libraries", s.hListLibraries)
	// 4K 探针结果（api/admin_probe_4k.py，get_current_admin）。
	r.Handle([]string{"GET"}, "/api/admin/probe-4k/results", s.hProbe4kList)
	r.Handle([]string{"GET"}, "/api/admin/probe-4k/results/{result_id}", s.hProbe4kGet)
	// 片头片尾手动标记（api/admin_segments.py，require_staff）。
	r.Handle([]string{"GET"}, "/api/admin/media-segments/items/{guid_or_id}/segments", s.hSegmentsList)
	r.Handle([]string{"POST"}, "/api/admin/media-segments/items/{guid_or_id}/segments", s.hSegmentsCreate)
	r.Handle([]string{"DELETE"}, "/api/admin/media-segments/segments/{segment_id}", s.hSegmentsDelete)
	r.Handle([]string{"POST"}, "/api/admin/media-segments/segments/{segment_id}/suppress", s.hSegmentsSuppress)
	// 播放器黑名单（api/admin_player_blacklist.py，get_current_admin）。
	r.Handle([]string{"GET"}, "/api/admin/player-blacklist/config", s.hBlacklistGet)
	r.Handle([]string{"PUT"}, "/api/admin/player-blacklist/config", s.hBlacklistPut)
	// 播放治理（api/playback_admin.py，get_current_admin）。
	r.Handle([]string{"GET"}, "/api/admin/playback/lines", s.hPlaybackLines)
	r.Handle([]string{"GET"}, "/api/admin/playback/risk", s.hPlaybackRisk)
	r.Handle([]string{"GET"}, "/api/admin/playback/policy", s.hPlaybackPolicyGet)
	r.Handle([]string{"PUT"}, "/api/admin/playback/policy", s.hPlaybackPolicyPut)
	r.Handle([]string{"POST"}, "/api/admin/playback/stream-path-policies/import", s.hStreamPathImport)
	r.Handle([]string{"POST"}, "/api/admin/playback/stream-path-policies/seed-templates", s.hStreamPathSeedTemplates)
	r.Handle([]string{"POST"}, "/api/admin/playback/transfer-variants/{item_id}/transfer", s.hTransferVariantTransfer)
	r.Handle([]string{"POST"}, "/api/admin/playback/transfer-variants/{item_id}/unbind", s.hTransferVariantUnbind)
	r.Handle([]string{"GET"}, "/api/admin/playback/transfer-variants", s.hTransferVariantsList)
	r.Handle([]string{"GET"}, "/api/admin/playback/transfer-variants/jobs", s.hTransferJobsList)
	r.Handle([]string{"GET"}, "/api/admin/playback/direct-issue-logs", s.hDirectIssueLogs)

	// 字幕盘点（api/admin_subtitles.py，get_current_admin）。
	r.Handle([]string{"GET"}, "/api/admin/subtitles/items", s.hSubtitlesList)
	r.Handle([]string{"GET"}, "/api/admin/subtitles/items/{item_id}", s.hSubtitlesGet)
	// 一起看管理（api/admin_watch_together.py，get_current_admin）。
	r.Handle([]string{"GET"}, "/api/admin/watch-together/rooms", s.hWTAdminList)
	r.Handle([]string{"GET"}, "/api/admin/watch-together/rooms/{code}", s.hWTAdminGet)
	r.Handle([]string{"POST"}, "/api/admin/watch-together/rooms/{code}/close", s.hWTAdminClose)

	// 热搜管理（api/admin_search.py，get_current_admin）。
	r.Handle([]string{"GET"}, "/api/admin/search/ranking", s.hSearchRanking)
	r.Handle([]string{"GET"}, "/api/admin/search/terms", s.hSearchTerms)
	r.Handle([]string{"GET"}, "/api/admin/search/overrides", s.hSearchOverridesList)
	r.Handle([]string{"POST"}, "/api/admin/search/overrides", s.hSearchOverrideSet)
	r.Handle([]string{"POST"}, "/api/admin/search/overrides/reorder", s.hSearchOverrideReorder)
	r.Handle([]string{"DELETE"}, "/api/admin/search/overrides", s.hSearchOverrideRemove)
	r.Handle([]string{"DELETE"}, "/api/admin/search/terms", s.hSearchTermDelete)
	// 任务面（api/admin_tasks.py，get_current_admin；overview 在
	// admintaskoverview.go 单独登记）。
	r.Handle([]string{"GET"}, "/api/admin/tasks/overview", s.hTasksOverview)
	r.Handle([]string{"GET"}, "/api/admin/media-library/artwork-overrides", s.hArtworkOverridesList)
	r.Handle([]string{"POST"}, "/api/admin/media-library/artwork-overrides", s.hArtworkOverrideSet)
	r.Handle([]string{"DELETE"}, "/api/admin/media-library/artwork-overrides/{item_id}/{kind}", s.hArtworkOverrideDelete)
	r.Handle([]string{"GET"}, "/api/admin/media-library/cover-strategy", s.hCoverStrategyGet)
	r.Handle([]string{"PUT"}, "/api/admin/media-library/cover-strategy", s.hCoverStrategyPut)
	r.Handle([]string{"GET"}, "/api/admin/media-library/cover-mirrors", s.hCoverMirrorsGet)
	r.Handle([]string{"POST"}, "/api/admin/media-library/cover-mirrors/retry", s.hCoverMirrorRetry)
	r.Handle([]string{"POST"}, "/api/admin/emby/libraries/{lib_id}/cover/preview", s.hCoverPreview)
	r.Handle([]string{"POST"}, "/api/admin/emby/libraries/{lib_id}/cover/render", s.hCoverRender)
	r.Handle([]string{"POST"}, "/api/admin/emby/libraries/{lib_id}/cover/regenerate", s.hCoverRegenerate)
	r.Handle([]string{"GET"}, "/api/admin/tasks/transfer-jobs", s.hTasksTransferJobs)
	r.Handle([]string{"POST"}, "/api/admin/tasks/transfer-jobs/{job_id}/cancel", s.hTasksTransferJobCancel)
	r.Handle([]string{"GET"}, "/api/admin/tasks/transfer-decision-rounds", s.hTasksDecisionRounds)
	r.Handle([]string{"GET"}, "/api/admin/tasks/drive-error-summary", s.hTasksDriveErrorSummary)

	// 可见性治理 + 库扫描预设（api/admin_media_governance.py，
	// require_staff；写审计走 emby 中间件）。
	r.Handle([]string{"GET"}, "/api/admin/emby/visibility-governance/tasks", s.hVGTasksList)
	r.Handle([]string{"POST"}, "/api/admin/emby/visibility-governance/tasks/{task_id}/approve", s.hVGTaskReview(true))
	r.Handle([]string{"POST"}, "/api/admin/emby/visibility-governance/tasks/{task_id}/reject", s.hVGTaskReview(false))
	r.Handle([]string{"GET"}, "/api/admin/emby/visibility-governance/events", s.hVGEventsList)
	r.Handle([]string{"GET"}, "/api/admin/emby/library-scan-presets/{library_id}", s.hScanPresetGet)
	r.Handle([]string{"PUT"}, "/api/admin/emby/library-scan-presets/{library_id}", s.hScanPresetPut)

	// TMDB 密钥池/镜像/语言/冷却（api/admin_scrape.py TMDB 段，
	// require_staff）。
	r.Handle([]string{"GET"}, "/api/admin/emby/scrape/tmdb-keys", s.hTmdbKeysGet)
	r.Handle([]string{"PUT"}, "/api/admin/emby/scrape/tmdb-keys", s.hTmdbKeysSave)
	r.Handle([]string{"POST"}, "/api/admin/emby/scrape/tmdb-test", s.hTmdbKeysTest)
	r.Handle([]string{"POST"}, "/api/admin/emby/scrape/tmdb-keys/add", s.hTmdbKeyAdd)
	r.Handle([]string{"DELETE"}, "/api/admin/emby/scrape/tmdb-keys/{index}", s.hTmdbKeyDelete)
	r.Handle([]string{"POST"}, "/api/admin/emby/scrape/tmdb-keys/cooldown/reset", s.hTmdbCooldownReset)
	r.Handle([]string{"GET"}, "/api/admin/emby/scrape/tmdb-mirror", s.hTmdbMirrorGet)
	r.Handle([]string{"PUT"}, "/api/admin/emby/scrape/tmdb-mirror", s.hTmdbMirrorSave)
	r.Handle([]string{"GET"}, "/api/admin/emby/scrape/tmdb-language", s.hTmdbLanguageGet)
	r.Handle([]string{"PUT"}, "/api/admin/emby/scrape/tmdb-language", s.hTmdbLanguageSave)
	r.Handle([]string{"GET"}, "/api/admin/emby/scrape/tmdb-poster-language", s.hTmdbPosterLanguageGet)
	r.Handle([]string{"PUT"}, "/api/admin/emby/scrape/tmdb-poster-language", s.hTmdbPosterLanguageSave)
	r.Handle([]string{"GET"}, "/api/admin/emby/scrape/tmdb-key-cooldowns", s.hTmdbCooldownsGet)
	r.Handle([]string{"PUT"}, "/api/admin/emby/scrape/tmdb-key-cooldowns", s.hTmdbCooldownsSave)

	// 多源元数据（meta-sources）：GET 本体不在 super-only 前缀内
	// （前缀带尾斜杠只罩 /{source_id}/ 子树），与 Python 同口径。
	r.Handle([]string{"GET"}, "/api/admin/emby/scrape/meta-sources", s.hMetaSourcesGet)
	r.Handle([]string{"PUT"}, "/api/admin/emby/scrape/meta-sources", s.hMetaSourcesSave)
	r.Handle([]string{"POST"}, "/api/admin/emby/scrape/meta-sources/test", s.hMetaSourcesProbe)
	r.Handle([]string{"POST"}, "/api/admin/emby/scrape/meta-sources/{source_id}/keys", s.hMetaSourceKeyAdd)
	r.Handle([]string{"DELETE"}, "/api/admin/emby/scrape/meta-sources/{source_id}/keys/{index}", s.hMetaSourceKeyDelete)
	r.Handle([]string{"POST"}, "/api/admin/emby/scrape/meta-sources/{source_id}/keys/reset", s.hMetaSourceKeyReset)
	r.Handle([]string{"POST"}, "/api/admin/emby/scrape/meta-sources/{source_id}/test", s.hMetaSourceTest)

	// 扫描/刮削治理（api/admin_scrape.py 其余段，require_staff）。
	r.Handle([]string{"GET"}, "/api/admin/emby/scrape/chase-new", s.hChaseNewGet)
	r.Handle([]string{"PUT"}, "/api/admin/emby/scrape/chase-new", s.hChaseNewSave)
	r.Handle([]string{"GET"}, "/api/admin/emby/scrape/auto-scan", s.hAutoScanGet)
	r.Handle([]string{"PUT"}, "/api/admin/emby/scrape/auto-scan", s.hAutoScanSave)
	r.Handle([]string{"GET"}, "/api/admin/emby/scrape/enrich-none-stats", s.hEnrichNoneStats)
	r.Handle([]string{"GET"}, "/api/admin/emby/scrape/enrich-field-stats", s.hEnrichFieldStats)
	r.Handle([]string{"GET"}, "/api/admin/emby/scrape/enrich-progress", s.hEnrichProgress)
	r.Handle([]string{"GET"}, "/api/admin/emby/scrape/enrich-episode-night", s.hEnrichEpisodeNightGet)
	r.Handle([]string{"PUT"}, "/api/admin/emby/scrape/enrich-episode-night", s.hEnrichEpisodeNightSave)
	r.Handle([]string{"GET"}, "/api/admin/emby/scrape/enrich-episode-fields", s.hEnrichEpisodeFieldsGet)
	r.Handle([]string{"PUT"}, "/api/admin/emby/scrape/enrich-episode-fields", s.hEnrichEpisodeFieldsSave)
	r.Handle([]string{"GET"}, "/api/admin/emby/scrape/enrich-tuning", s.hEnrichTuningGet)
	r.Handle([]string{"PUT"}, "/api/admin/emby/scrape/enrich-tuning", s.hEnrichTuningSave)
	r.Handle([]string{"POST"}, "/api/admin/emby/scrape/probe/reset", s.hProbeReset)
	r.Handle([]string{"POST"}, "/api/admin/emby/scrape/probe/pause", s.hProbePause)
	r.Handle([]string{"POST"}, "/api/admin/emby/scrape/probe/resume", s.hProbeResume)
	r.Handle([]string{"GET"}, "/api/admin/emby/items/search", s.hItemsSearch)
	r.Handle([]string{"GET"}, "/api/admin/emby/libraries/{library_id}/unidentified", s.hLibraryUnidentified)
	r.Handle([]string{"GET"}, "/api/admin/emby/scrape/items/{item_id}/tmdb-preview", s.hTmdbPreview)
	r.Handle([]string{"POST"}, "/api/admin/emby/scrape/items/{item_id}/bind-tmdb", s.hTmdbBind)
	r.Handle([]string{"GET"}, "/api/admin/emby/scrape/items/{item_id}", s.hScrapeItemGet)
	r.Handle([]string{"POST"}, "/api/admin/emby/scrape/items/{item_id}/lock", s.hScrapeItemLock)
	r.Handle([]string{"POST"}, "/api/admin/emby/scrape/items/{item_id}/unlock", s.hScrapeItemUnlock)
	r.Handle([]string{"GET"}, "/api/admin/emby/scrape/tmdb/search", s.hTmdbSearch)
	r.Handle([]string{"GET"}, "/api/admin/emby/scrape/douban-config", s.hDoubanConfigGet)
	r.Handle([]string{"PUT"}, "/api/admin/emby/scrape/douban-config", s.hDoubanConfigSave)
	r.Handle([]string{"GET"}, "/api/admin/emby/scrape/altmeta-rates", s.hAltmetaRatesGet)
	r.Handle([]string{"PUT"}, "/api/admin/emby/scrape/altmeta-rates", s.hAltmetaRatesSave)
	r.Handle([]string{"GET"}, "/api/admin/emby/scrape/douban-ban-downgrade", s.hDoubanBanDowngradeGet)
	r.Handle([]string{"PUT"}, "/api/admin/emby/scrape/douban-ban-downgrade", s.hDoubanBanDowngradeSave)
	r.Handle([]string{"GET"}, "/api/admin/emby/scrape/unified-fallback", s.hUnifiedFallbackGet)
	r.Handle([]string{"PUT"}, "/api/admin/emby/scrape/unified-fallback", s.hUnifiedFallbackSave)
	r.Handle([]string{"POST"}, "/api/admin/emby/scrape/missing-metadata/requeue", s.hMissingRequeue)

	// 人工认亲审查（identify-review，require_staff）。
	r.Handle([]string{"GET"}, "/api/admin/emby/identify-review/tasks", s.hIrevList)
	r.Handle([]string{"GET"}, "/api/admin/emby/identify-review/tasks/{task_id}", s.hIrevGet)
	r.Handle([]string{"POST"}, "/api/admin/emby/identify-review/tasks/{task_id}/bind", s.hIrevBind)
	r.Handle([]string{"POST"}, "/api/admin/emby/identify-review/tasks/{task_id}/ignore", s.hIrevIgnore)
	r.Handle([]string{"POST"}, "/api/admin/emby/identify-review/tasks/{task_id}/rerun", s.hIrevRerun)

	// 扫描队列读面/取消 + 库实时状态 + 重刮（D-S4-10）。
	r.Handle([]string{"GET"}, "/api/admin/emby/scan-queue", s.hScanQueueGet)
	r.Handle([]string{"DELETE"}, "/api/admin/emby/scan-queue/{lib_id}", s.hScanQueueCancel)
	r.Handle([]string{"GET"}, "/api/admin/emby/libraries/{lib_id}/scan-live", s.hLibraryScanLive)
	r.Handle([]string{"POST"}, "/api/admin/emby/scrape/libraries/{library_id}/rescrape", s.hRescrape)

	// ---- 第 6 步 S5b：管理端非经济面后半 + 站点公开面 ----
	// F2 用户与账号（api/admin.py 用户段 + passkeys/totp/
	// favorites/people；写审计走 emby 中间件与端点内 Audit 双轨，
	// 与 Python 同口径）。
	r.Handle([]string{"GET"}, "/api/admin/users", s.hAdminUsersList)
	r.Handle([]string{"PUT"}, "/api/admin/users/{user_id}", s.hAdminUserUpdate)
	r.Handle([]string{"POST"}, "/api/admin/users/{user_id}/reset-password", s.hAdminUserResetPassword)
	r.Handle([]string{"GET"}, "/api/admin/users/{user_id}/passkeys", s.hAdminUserPasskeys)
	r.Handle([]string{"DELETE"}, "/api/admin/users/{user_id}/passkeys/{passkey_id}", s.hAdminUserPasskeyRevoke)
	r.Handle([]string{"GET"}, "/api/admin/users/{user_id}/totp", s.hAdminUserTOTP)
	r.Handle([]string{"POST"}, "/api/admin/users/{user_id}/totp/reset", s.hAdminUserTOTPReset)
	r.Handle([]string{"GET"}, "/api/admin/users/{user_id}/favorites", s.hAdminUserFavorites)
	r.Handle([]string{"GET"}, "/api/admin/people", s.hAdminPeopleList)
	r.Handle([]string{"POST"}, "/api/admin/people/rename", s.hAdminPeopleRename)
	r.Handle([]string{"GET"}, "/api/admin/people/merge-preview", s.hAdminPeopleMergePreview)
	r.Handle([]string{"POST"}, "/api/admin/people/merge", s.hAdminPeopleMerge)
	// DV-61 公告端点本体（api/admin.py 公告段）。
	r.Handle([]string{"GET"}, "/api/admin/announcements", s.hAdminAnnouncementsList)
	r.Handle([]string{"POST"}, "/api/admin/announcements", s.hAdminAnnouncementCreate)
	r.Handle([]string{"PUT"}, "/api/admin/announcements/{announcement_id}", s.hAdminAnnouncementUpdate)
	r.Handle([]string{"DELETE"}, "/api/admin/announcements/{announcement_id}", s.hAdminAnnouncementDelete)
	r.Handle([]string{"GET"}, "/api/admin/logs", s.hAdminLogs)
	r.Handle([]string{"GET"}, "/api/admin/settings/registration", s.hAdminRegistrationGet)
	r.Handle([]string{"PUT"}, "/api/admin/settings/registration", s.hAdminRegistrationPut)

	// F7 配置与站点本体：能力中心（capabilities_admin）+ 落地页/
	// 抽屉/隐私/软解独立配置面 + 首页板块排序。
	r.Handle([]string{"GET"}, "/api/admin/capabilities", s.hAdminCapabilitiesList)
	r.Handle([]string{"GET"}, "/api/admin/capabilities/{slug}", s.hAdminCapabilityGet)
	r.Handle([]string{"PUT"}, "/api/admin/capabilities/{slug}", s.hAdminCapabilitySave)
	r.Handle([]string{"POST"}, "/api/admin/capabilities/{slug}/test", s.hAdminCapabilityTest)
	r.Handle([]string{"GET"}, "/api/admin/landing/content", s.hAdminLandingGet)
	r.Handle([]string{"PUT"}, "/api/admin/landing/content", s.hAdminLandingPut)
	r.Handle([]string{"DELETE"}, "/api/admin/landing/content", s.hAdminLandingDelete)
	r.Handle([]string{"GET"}, "/api/admin/site-drawer/config", s.hAdminDrawerGet)
	r.Handle([]string{"PUT"}, "/api/admin/site-drawer/config", s.hAdminDrawerPut)
	r.Handle([]string{"GET"}, "/api/admin/privacy-policy/content", s.hAdminPrivacyGet)
	r.Handle([]string{"PUT"}, "/api/admin/privacy-policy/content", s.hAdminPrivacyPut)
	r.Handle([]string{"GET"}, "/api/admin/softdecode/config", s.hAdminSoftdecodeGet)
	r.Handle([]string{"PUT"}, "/api/admin/softdecode/config", s.hAdminSoftdecodePut)
	r.Handle([]string{"GET"}, "/api/admin/remux/config", s.hAdminRemuxGet)
	r.Handle([]string{"PUT"}, "/api/admin/remux/config", s.hAdminRemuxPut)
	r.Handle([]string{"GET"}, "/api/homepage/sections/order", s.hHomepageOrderGet)
	r.Handle([]string{"PUT"}, "/api/homepage/sections/order", s.hHomepageOrderPut)

	// F10 外部服务/节点（服与线路 + emby 连接 + license）。2026-12
	// 单服收口：建服/改名/删服/切换当前服四个写口恒 410 下线
	// （hAdminRealmWriteGone），其余读口与线路、节点体检保留。
	r.Handle([]string{"GET"}, "/api/admin/realms", s.hAdminRealmsList)
	r.Handle([]string{"GET"}, "/api/admin/realms/overview", s.hAdminRealmsOverview)
	r.Handle([]string{"POST"}, "/api/admin/realms", s.hAdminRealmWriteGone)
	r.Handle([]string{"GET"}, "/api/admin/realms/{realm_id}/subscriptions", s.hAdminRealmSubscriptions)
	r.Handle([]string{"PUT"}, "/api/admin/realms/{realm_id}", s.hAdminRealmWriteGone)
	r.Handle([]string{"GET"}, "/api/admin/realms/{realm_id}/lines", s.hAdminRealmLinesList)
	r.Handle([]string{"POST"}, "/api/admin/realms/{realm_id}/lines", s.hAdminRealmLineCreate)
	r.Handle([]string{"PUT"}, "/api/admin/realms/{realm_id}/lines/{line_id}", s.hAdminRealmLineUpdate)
	r.Handle([]string{"DELETE"}, "/api/admin/realms/{realm_id}/lines/{line_id}", s.hAdminRealmLineDelete)
	r.Handle([]string{"POST"}, "/api/admin/realms/{realm_id}/lines/{line_id}/reset-traffic", s.hAdminRealmLineResetTraffic)
	r.Handle([]string{"POST"}, "/api/admin/realms/{realm_id}/activate", s.hAdminRealmWriteGone)
	r.Handle([]string{"POST"}, "/api/admin/realms/{realm_id}/sync", s.hAdminRealmSync)
	r.Handle([]string{"DELETE"}, "/api/admin/realms/{realm_id}", s.hAdminRealmWriteGone)
	r.Handle([]string{"GET"}, "/api/admin/emby/servers", s.hAdminEmbyServersGet)
	r.Handle([]string{"PUT"}, "/api/admin/emby/servers", s.hAdminEmbyServersPut)
	r.Handle([]string{"PUT"}, "/api/admin/emby/server-name", s.hAdminEmbyServerNamePut)
	r.Handle([]string{"POST"}, "/api/admin/emby/servers/mounts/refresh", s.hAdminEmbyMountsRefresh)
	r.Handle([]string{"POST"}, "/api/admin/emby/servers/test", s.hAdminEmbyServersTest)
	r.Handle([]string{"GET"}, "/api/admin/license/status", s.hAdminLicenseStatus)
	r.Handle([]string{"PUT"}, "/api/admin/license/config", s.hAdminLicenseConfigPut)
	r.Handle([]string{"POST"}, "/api/admin/license/verify", s.hAdminLicenseVerify)

	// F12 审计与治理（admin_ops 卡码/设备/守卫面 + admin_audit
	// 事件流 + governance 双侧，DV-63 收敛 bizcore）。
	r.Handle([]string{"GET"}, "/api/admin/registration-codes/list", s.hAdminCodesList)
	r.Handle([]string{"GET"}, "/api/admin/registration-codes/{code_id}/redemptions", s.hAdminCodeRedemptions)
	r.Handle([]string{"GET"}, "/api/admin/registration-codes/stats", s.hAdminCodesStats)
	r.Handle([]string{"GET"}, "/api/admin/registration-codes/batches", s.hAdminCodeBatches)
	r.Handle([]string{"POST"}, "/api/admin/registration-codes/batches/{batch_id}/disable", s.hAdminCodeBatchDisable)
	r.Handle([]string{"GET"}, "/api/admin/registration-codes/batches/{batch_id}/export", s.hAdminCodeBatchExport)
	r.Handle([]string{"POST"}, "/api/admin/registration-codes/generate", s.hAdminCodesGenerate)
	r.Handle([]string{"PATCH"}, "/api/admin/registration-codes/{code_id}", s.hAdminCodeUpdate)
	r.Handle([]string{"DELETE"}, "/api/admin/registration-codes/{code_id}", s.hAdminCodeDelete)
	r.Handle([]string{"GET"}, "/api/admin/registration-codes/whitelist-accounts", s.hAdminWhitelistList)
	r.Handle([]string{"POST"}, "/api/admin/registration-codes/whitelist-accounts/{user_id}/revoke", s.hAdminWhitelistRevoke)
	r.Handle([]string{"GET"}, "/api/admin/devices/stats", s.hAdminDevicesStats)
	r.Handle([]string{"GET"}, "/api/admin/devices", s.hAdminDevicesList)
	r.Handle([]string{"PUT"}, "/api/admin/devices/{device_id}", s.hAdminDeviceUpdate)
	r.Handle([]string{"DELETE"}, "/api/admin/devices/{device_id}", s.hAdminDeviceDelete)
	r.Handle([]string{"DELETE"}, "/api/admin/emby-tokens/{token_id}", s.hAdminEmbyTokenRevoke)
	r.Handle([]string{"GET"}, "/api/admin/login-logs", s.hAdminLoginLogs)
	r.Handle([]string{"POST"}, "/api/admin/login-logs/purge", s.hAdminLoginLogsPurge)
	r.Handle([]string{"GET"}, "/api/admin/share-guard", s.hAdminShareGuardGet)
	r.Handle([]string{"PUT"}, "/api/admin/share-guard/policy", s.hAdminShareGuardPolicyPut)
	r.Handle([]string{"POST"}, "/api/admin/share-guard/purge", s.hAdminShareGuardPurge)
	r.Handle([]string{"GET"}, "/api/admin/access-guard", s.hAdminAccessGuardGet)
	r.Handle([]string{"PUT"}, "/api/admin/access-guard/policy", s.hAdminAccessGuardPolicyPut)
	r.Handle([]string{"POST"}, "/api/admin/access-guard/preview", s.hAdminAccessGuardPreview)
	r.Handle([]string{"GET"}, "/api/admin/library-scope", s.hAdminLibraryScopeGet)
	r.Handle([]string{"PUT"}, "/api/admin/library-scope", s.hAdminLibraryScopePut)
	r.Handle([]string{"PUT"}, "/api/admin/library-scope/users/{user_id}", s.hAdminLibraryScopeUserPut)
	r.Handle([]string{"DELETE"}, "/api/admin/library-scope/users/{user_id}", s.hAdminLibraryScopeUserDelete)
	r.Handle([]string{"POST"}, "/api/admin/invitation-codes", s.hAdminInvitationCreate)
	r.Handle([]string{"PUT"}, "/api/admin/invitation-codes/{code_id}", s.hAdminInvitationUpdate)
	r.Handle([]string{"POST"}, "/api/admin/invitation-codes/revoke", s.hAdminInvitationRevoke)
	r.Handle([]string{"GET"}, "/api/admin/invitation-codes", s.hAdminInvitationList)
	r.Handle([]string{"GET"}, "/api/admin/audit/events", s.hAdminAuditEvents)
	r.Handle([]string{"GET"}, "/api/admin/storage-bindings", s.hAdminStorageBindings)
	r.Handle([]string{"GET"}, "/api/admin/governance/audit-logs", s.hAdminGovAuditLogs)
	r.Handle([]string{"GET"}, "/api/admin/governance/freezes", s.hAdminGovFreezes)
	r.Handle([]string{"POST"}, "/api/admin/governance/freeze", s.hAdminGovFreeze)
	r.Handle([]string{"POST"}, "/api/admin/governance/freeze/release", s.hAdminGovFreezeRelease)
	r.Handle([]string{"GET"}, "/api/admin/governance/reports/queue", s.hAdminGovReportQueue)
	r.Handle([]string{"GET"}, "/api/admin/governance/reports/{report_id}", s.hAdminGovReportGet)
	r.Handle([]string{"POST"}, "/api/admin/governance/reports/{report_id}/decide", s.hAdminGovReportDecide)
	r.Handle([]string{"GET"}, "/api/admin/governance/suspensions", s.hAdminGovSuspensionsList)
	r.Handle([]string{"POST"}, "/api/admin/governance/suspensions", s.hAdminGovSuspensionCreate)
	r.Handle([]string{"POST"}, "/api/admin/governance/suspensions/{suspension_id}/revoke", s.hAdminGovSuspensionRevoke)
	r.Handle([]string{"POST"}, "/api/user/governance/reports", s.hUserGovReportCreate)
	r.Handle([]string{"GET"}, "/api/user/governance/reports", s.hUserGovReportsList)
	r.Handle([]string{"GET"}, "/api/user/governance/reports/{report_id}", s.hUserGovReportGet)
	r.Handle([]string{"POST"}, "/api/user/governance/reports/{report_id}/review-votes", s.hUserGovReviewVote)

	// F13 杂项：弹幕双侧（R-12）+ danmu_api（含公开 token 面）+
	// install_app + 首次设置向导。
	r.Handle([]string{"GET"}, "/api/admin/danmaku/config", s.hAdminDanmakuConfigGet)
	r.Handle([]string{"PUT"}, "/api/admin/danmaku/config", s.hAdminDanmakuConfigPut)
	r.Handle([]string{"GET"}, "/api/admin/danmaku/comments", s.hAdminDanmakuComments)
	r.Handle([]string{"DELETE"}, "/api/admin/danmaku/comments/{comment_id}", s.hAdminDanmakuCommentDelete)
	r.Handle([]string{"GET"}, "/api/admin/danmaku/mutes", s.hAdminDanmakuMutes)
	r.Handle([]string{"POST"}, "/api/admin/danmaku/mutes", s.hAdminDanmakuMuteCreate)
	r.Handle([]string{"DELETE"}, "/api/admin/danmaku/mutes/{user_id}", s.hAdminDanmakuMuteDelete)
	r.Handle([]string{"GET"}, "/api/user/danmaku/{item_guid}", s.hUserDanmakuList)
	r.Handle([]string{"POST"}, "/api/user/danmaku/{item_guid}", s.hUserDanmakuPost)
	r.Handle([]string{"GET"}, "/api/admin/danmu-api/config", s.hAdminDanmuConfigGet)
	r.Handle([]string{"PUT"}, "/api/admin/danmu-api/config", s.hAdminDanmuConfigPut)
	r.Handle([]string{"GET"}, "/api/user/danmu/token", s.hUserDanmuTokenGet)
	r.Handle([]string{"POST"}, "/api/user/danmu/token", s.hUserDanmuTokenPost)
	r.Handle([]string{"DELETE"}, "/api/user/danmu/token", s.hUserDanmuTokenDelete)
	r.Handle([]string{"GET"}, "/api/user/danmu/lines", s.hUserDanmuLines)
	r.Handle([]string{"GET"}, "/api/user/danmu/address", s.hUserDanmuAddress)
	r.Handle([]string{"GET"}, "/api/v1/danmu/{token}", s.hDanmuPublicServe)
	r.Handle([]string{"GET"}, "/api/v1/danmu/{token}/", s.hDanmuPublicServe)
	r.Handle([]string{"GET"}, "/api/v1/danmu/{token}/{item_ref}", s.hDanmuPublicServe)
	r.Handle([]string{"GET"}, "/api/v1/danmu/{token}/{item_ref}/raw", s.hDanmuPublicServe)
	// 弹弹play 兼容后缀：用户把下发地址填进第三方客户端后，客户端
	// 按 api/v2/* 拼路径；第三方口已停服（2026-12-18 定版），回
	// 200 空结果而非 404（生产 96% 404 噪音 + 客户端重试）。
	r.Handle([]string{"GET", "POST"}, "/api/v1/danmu/{token}/api/v2/{rest:path}", s.hDanmuV2Empty)
	r.Handle([]string{"GET"}, "/api/user/install-app", s.hUserInstallApp)
	r.Handle([]string{"GET"}, "/api/admin/install-app/config", s.hAdminInstallAppGet)
	r.Handle([]string{"PUT"}, "/api/admin/install-app/config", s.hAdminInstallAppPut)
	r.Handle([]string{"GET"}, "/api/admin/setup/status", s.hAdminSetupStatus)
	r.Handle([]string{"POST"}, "/api/admin/setup", s.hAdminSetupPost)

	// 批 12b：Prometheus 指标出口（管理员鉴权）。
	r.Handle([]string{"GET"}, "/api/admin/metrics", s.hAdminMetrics)

	// F14 系统告警（admin_alerts；总开关缺省关，R-6 保关）。
	r.Handle([]string{"GET"}, "/api/admin/alerts/rules", s.hAdminAlertRulesGet)
	r.Handle([]string{"PUT"}, "/api/admin/alerts/rules/{rule_id}", s.hAdminAlertRuleUpdate)
	r.Handle([]string{"GET"}, "/api/admin/alerts/settings", s.hAdminAlertSettingsGet)
	r.Handle([]string{"PUT"}, "/api/admin/alerts/settings", s.hAdminAlertSettingsPut)
	r.Handle([]string{"GET"}, "/api/admin/alerts", s.hAdminAlertsList)
	r.Handle([]string{"POST"}, "/api/admin/alerts/{alert_id}/ack", s.hAdminAlertAck)
	r.Handle([]string{"POST"}, "/api/admin/alerts/test", s.hAdminAlertTest)

	// G3 站点公开面（api/site.py + guide 服务器地址）。
	r.Handle([]string{"GET"}, "/api/site/branding", s.hSiteBranding)
	r.Handle([]string{"GET"}, "/api/site/plugins", s.hSitePlugins)
	r.Handle([]string{"GET"}, "/api/site/web-softdecode", s.hSiteWebSoftdecode)
	r.Handle([]string{"GET"}, "/api/site/web-remux", s.hSiteWebRemux)
	r.Handle([]string{"GET"}, "/api/site/drawer", s.hSiteDrawer)
	r.Handle([]string{"GET"}, "/api/site/privacy-policy", s.hSitePrivacyPolicy)
	r.Handle([]string{"GET"}, "/api/site/landing", s.hSiteLanding)
	r.Handle([]string{"GET"}, "/api/site/community", s.hSiteCommunity)
	r.Handle([]string{"GET"}, "/api/site/tg-login-entry", s.hSiteTGLoginEntry)
	r.Handle([]string{"GET"}, "/api/site/library-stats", s.hSiteLibraryStats)
	r.Handle([]string{"GET"}, "/api/site/login-posters", s.hSiteLoginPosters)
	r.Handle([]string{"GET"}, "/api/user/guide/server-address", s.hUserGuideServerAddress)

	// R-13：GET /api/panel/server（用户端服务器页）。
	r.Handle([]string{"GET"}, "/api/panel/server", s.hPanelServer)

	// F1 仪表盘聚合。
	r.Handle([]string{"GET"}, "/api/admin/dashboard/overview", s.hDashboardOverview)

	// DV-87 补迁：panel 通知偏好（api/panel.py；TG 私聊开关）。
	// 站内信 in_app 通道已于 2026-12-19 退役，原 /api/user/messages
	// 四条 HTTP 面一并删除。
	r.Handle([]string{"GET"}, "/api/panel/notify-prefs", s.hPanelNotifyPrefsGet)
	r.Handle([]string{"PUT"}, "/api/panel/notify-prefs", s.hPanelNotifyPrefsPut)

	// G1 长连与通知。
	r.Handle([]string{"GET"}, "/ws/{user_id}", s.hWS)
	r.Handle([]string{"POST"}, "/api/notifications/send", s.hNotificationSend)
	r.Handle([]string{"POST"}, "/api/notifications/broadcast", s.hNotificationBroadcast)
	r.Handle([]string{"GET"}, "/api/notifications/online-users", s.hNotificationOnline)

	// ---- 第 6 步 S6：经济读面＋配置写（B1–B10/B13/F8/F9） ----
	// 用户经济面（economy.py / wallet.py 读面）。
	r.Handle([]string{"GET"}, "/api/user/economy/exchange/discount-credit", s.hEconDiscountCredit)
	r.Handle([]string{"GET"}, "/api/user/economy/payment/methods", s.hEconPaymentMethods)
	r.Handle([]string{"GET"}, "/api/user/economy/payment/plans", s.hEconPaymentPlans)
	r.Handle([]string{"GET"}, "/api/user/economy/payment/coupon/config", s.hEconCouponConfig)
	r.Handle([]string{"POST"}, "/api/user/economy/payment/coupon/quote", s.hEconCouponQuote)
	r.Handle([]string{"GET"}, "/api/user/economy/payment/orders", s.hEconMyOrders)
	r.Handle([]string{"GET"}, "/api/user/wallet", s.hWalletGet)
	r.Handle([]string{"GET"}, "/api/user/wallet/ledger", s.hWalletLedger)
	r.Handle([]string{"GET"}, "/api/user/wallet/gift-codes", s.hWalletGiftCodes)
	r.Handle([]string{"GET"}, "/api/user/wallet/topup/orders/{order_no}", s.hWalletTopupOrder)
	// 邀请返利（invitation.py 读面）。
	r.Handle([]string{"GET"}, "/api/user/invite/config", s.hInviteConfig)
	r.Handle([]string{"GET"}, "/api/user/invite/my-code", s.hInviteMyCode)
	r.Handle([]string{"GET"}, "/api/user/invite/records", s.hInviteRecords)
	r.Handle([]string{"GET"}, "/api/user/invite/rebates", s.hInviteRebates)
	r.Handle([]string{"GET"}, "/api/user/invite/trial-codes", s.hInviteTrialCodes)
	// 团队（teams.py 读面＋preview 试算）。
	r.Handle([]string{"GET"}, "/api/user/teams", s.hTeamsDetail)
	r.Handle([]string{"GET"}, "/api/user/teams/members", s.hTeamsMembers)
	r.Handle([]string{"POST"}, "/api/user/teams/preview", s.hTeamsPreview)
	// 流量（traffic.py 读面）。
	r.Handle([]string{"GET"}, "/api/user/traffic", s.hTrafficGet)
	// 管理端经济面（admin_economy.py / admin_wallet.py / coupons_admin.py /
	// orders_admin.py 读面＋B13 配置 PUT 族）。
	r.Handle([]string{"GET"}, "/api/admin/economy/invitations", s.hAdminEconomyInvitations)
	r.Handle([]string{"GET"}, "/api/admin/economy/settings", s.hAdminEconomySettingsGet)
	r.Handle([]string{"PUT"}, "/api/admin/economy/settings", s.hAdminEconomySettingsPut)
	r.Handle([]string{"GET"}, "/api/admin/hotlink-config", s.hAdminHotlinkGet)
	r.Handle([]string{"PUT"}, "/api/admin/hotlink-config", s.hAdminHotlinkPut)
	r.Handle([]string{"GET"}, "/api/admin/items-dedup-cache-config", s.hAdminItemsCacheGet)
	r.Handle([]string{"PUT"}, "/api/admin/items-dedup-cache-config", s.hAdminItemsCachePut)
	r.Handle([]string{"GET"}, "/api/admin/transfer-config", s.hAdminTransferGet)
	r.Handle([]string{"PUT"}, "/api/admin/transfer-config", s.hAdminTransferPut)
	r.Handle([]string{"GET"}, "/api/admin/mount-serving-config", s.hAdminMountServingGet)
	r.Handle([]string{"PUT"}, "/api/admin/mount-serving-config", s.hAdminMountServingPut)
	r.Handle([]string{"GET"}, "/api/admin/delivery-plan-config", s.hAdminDeliveryPlanGet)
	r.Handle([]string{"PUT"}, "/api/admin/delivery-plan-config", s.hAdminDeliveryPlanPut)
	r.Handle([]string{"GET"}, "/api/admin/drive-api-config", s.hAdminDriveAPIGet)
	r.Handle([]string{"PUT"}, "/api/admin/drive-api-config", s.hAdminDriveAPIPut)
	r.Handle([]string{"GET"}, "/api/admin/economy/stats", s.hAdminEconomyStats)
	r.Handle([]string{"GET"}, "/api/admin/economy/subscriptions", s.hAdminEconomySubscriptions)
	r.Handle([]string{"GET"}, "/api/admin/economy/plans", s.hAdminEconomyPlans)
	r.Handle([]string{"GET"}, "/api/admin/economy/orders", s.hAdminEconomyOrders)
	r.Handle([]string{"GET"}, "/api/admin/economy/wallet/balance", s.hAdminWalletBalance)
	r.Handle([]string{"GET"}, "/api/admin/economy/wallet/ledger", s.hAdminWalletLedger)
	r.Handle([]string{"GET"}, "/api/admin/economy/wallet/settings", s.hAdminWalletSettingsGet)
	r.Handle([]string{"POST"}, "/api/admin/economy/wallet/settings", s.hAdminWalletSettingsPost)
	r.Handle([]string{"GET"}, "/api/admin/economy/wallet/rebate-reversals", s.hAdminWalletRebateReversals)
	r.Handle([]string{"GET"}, "/api/admin/economy/coupons/settings", s.hAdminCouponSettingsGet)
	r.Handle([]string{"PUT"}, "/api/admin/economy/coupons/settings", s.hAdminCouponSettingsPut)
	r.Handle([]string{"GET"}, "/api/admin/economy/coupons/usages", s.hAdminCouponUsages)
	r.Handle([]string{"GET"}, "/api/admin/economy/coupons/{coupon_id}/usages", s.hAdminCouponUsagesByID)
	r.Handle([]string{"GET"}, "/api/admin/economy/coupons", s.hAdminCouponsList)
	r.Handle([]string{"GET"}, "/api/admin/economy/refunds", s.hAdminRefunds)
	r.Handle([]string{"GET"}, "/api/admin/economy/expiry-reminders", s.hAdminExpiryReminders)
	r.Handle([]string{"GET"}, "/api/admin/users/{user_id}", s.hAdminUserDetail)
	r.Handle([]string{"GET"}, "/api/admin/stats/trend", s.hAdminStatsTrend)
	// 邀请管理（admin_invitation.py 读面）。
	r.Handle([]string{"GET"}, "/api/admin/invite/overview", s.hAdminInviteOverview)
	r.Handle([]string{"GET"}, "/api/admin/invite/rebates", s.hAdminInviteRebates)
	r.Handle([]string{"GET"}, "/api/admin/invite/promoters", s.hAdminInvitePromoters)
	r.Handle([]string{"GET"}, "/api/admin/invite/promoters/export", s.hAdminInvitePromotersExport)
	r.Handle([]string{"GET"}, "/api/admin/invite/trial-codes", s.hAdminInviteTrialCodes)
	r.Handle([]string{"GET"}, "/api/admin/invite/trial-policy", s.hAdminInviteTrialPolicy)
	// 福利配置（welfare_admin.py，B13 族）。
	r.Handle([]string{"GET"}, "/api/admin/welfare/config", s.hAdminWelfareConfigGet)
	r.Handle([]string{"PUT"}, "/api/admin/welfare/config", s.hAdminWelfareConfigPut)
	// 追剧订阅（admin_series_follows.py 读面）。
	r.Handle([]string{"GET"}, "/api/admin/series-follows", s.hAdminSeriesFollows)
	// 管理端团队（admin_teams.py 读面）。
	r.Handle([]string{"GET"}, "/api/admin/teams/config", s.hAdminTeamsConfig)
	r.Handle([]string{"GET"}, "/api/admin/teams", s.hAdminTeamsList)
	r.Handle([]string{"GET"}, "/api/admin/teams/{team_id}", s.hAdminTeamDetail)
	// 观测读面（parent 追加归组）。
	r.Handle([]string{"GET"}, "/api/admin/quota-dashboard", s.hAdminQuotaDashboard)
	r.Handle([]string{"GET"}, "/api/admin/stats/overview", s.hAdminStatsOverview)
	r.Handle([]string{"GET"}, "/api/admin/stats/playback", s.hAdminStatsPlayback)
	r.Handle([]string{"GET"}, "/api/admin/stats/now-playing", s.hAdminNowPlaying)
	r.Handle([]string{"GET"}, "/api/admin/gdrive/sa-status", s.hAdminSAStatus)

	// ---- 第 6 步 S7：账本核心写面（动钱全量＋边界五件） ----
	// 用户支付与钱包写面（economy.py / wallet.py / wallet_topup.py）。
	r.Handle([]string{"POST"}, "/api/user/economy/payment/order", s.hPaymentCreateOrder)
	r.Handle([]string{"GET", "POST"}, "/api/user/economy/payment/notify", s.hPaymentNotify)
	r.Handle([]string{"GET"}, "/api/user/economy/payment/return", s.hPaymentReturn)
	r.Handle([]string{"POST"}, "/api/user/wallet/topup/orders", s.hTopupCreate)
	r.Handle([]string{"GET", "POST"}, "/api/user/wallet/topup/notify", s.hTopupNotify)
	r.Handle([]string{"GET", "POST"}, "/api/user/wallet/topup/notify/crypto", s.hTopupNotifyCrypto)
	r.Handle([]string{"POST"}, "/api/user/wallet/pay-subscription", s.hPaySubscription)
	r.Handle([]string{"POST"}, "/api/user/wallet/redeem", s.hWalletRedeem)
	r.Handle([]string{"POST"}, "/api/user/wallet/gift-codes", s.hGiftCodesCreate)
	// 会员兑换（api/user.py membership 段）。
	r.Handle([]string{"POST"}, "/api/user/membership/redeem", s.hMembershipRedeem)
	r.Handle([]string{"POST"}, "/api/user/membership/redeem/preview", s.hMembershipRedeemPreview)
	// 我的订阅（api/user.py 订阅段）。
	r.Handle([]string{"GET"}, "/api/user/subscriptions", s.hMySubscriptions)
	r.Handle([]string{"GET"}, "/api/user/subscriptions/records", s.hMySubscriptionRecords)
	r.Handle([]string{"POST"}, "/api/user/subscriptions/{sub_id}/cancel", s.hMySubscriptionCancel)
	r.Handle([]string{"POST"}, "/api/user/subscriptions/{sub_id}/auto-renew", s.hMySubscriptionAutoRenew)
	r.Handle([]string{"GET"}, "/api/user/subscription-plans", s.hSubscriptionPlans)
	// 流量写面（traffic.py）。
	r.Handle([]string{"POST"}, "/api/user/traffic/exchange", s.hTrafficExchange)
	r.Handle([]string{"POST"}, "/api/user/traffic/buy-balance", s.hTrafficBuyBalance)
	// 邀请写面（api/invitation.py）。
	r.Handle([]string{"POST"}, "/api/user/invite/trial-codes", s.hInviteTrialGenerate)
	r.Handle([]string{"POST"}, "/api/user/invite/trial-codes/claim", s.hInviteTrialClaim)
	r.Handle([]string{"POST"}, "/api/user/invite/my-code/regenerate", s.hInviteMyCodeRegenerate)
	// 团队写面（teams.py）。
	r.Handle([]string{"POST"}, "/api/user/teams/purchase", s.hTeamsPurchase)
	r.Handle([]string{"POST"}, "/api/user/teams/members", s.hTeamsCreateMember)
	r.Handle([]string{"DELETE"}, "/api/user/teams/members/{member_user_id}", s.hTeamsRemoveMember)
	r.Handle([]string{"PUT"}, "/api/user/teams/name", s.hTeamsRename)
	// 追剧订阅（series_follow_api.py）。
	r.Handle([]string{"GET"}, "/api/user/series-follows", s.hSeriesFollowsList)
	r.Handle([]string{"POST"}, "/api/user/series-follows", s.hSeriesFollowsSubscribe)
	r.Handle([]string{"DELETE"}, "/api/user/series-follows/{series_item_id}", s.hSeriesFollowsUnsubscribe)
	// 管理端账本写面（admin_wallet.py / orders_admin.py / admin.py）。
	r.Handle([]string{"POST"}, "/api/admin/economy/wallet/adjust", s.hAdminWalletAdjust)
	r.Handle([]string{"POST"}, "/api/admin/economy/orders/{order_id}/close", s.hAdminOrderClose)
	r.Handle([]string{"POST"}, "/api/admin/economy/orders/{order_id}/refund", s.hAdminOrderRefund)
	r.Handle([]string{"POST"}, "/api/admin/economy/orders/{order_id}/mark-paid", s.hAdminOrderMarkPaid)
	r.Handle([]string{"POST"}, "/api/admin/economy/wallet/rebate-reversals/{accrual_id}/retry", s.hAdminRebateRetry)
	r.Handle([]string{"POST"}, "/api/admin/economy/wallet/rebate-reversals/{accrual_id}/waive", s.hAdminRebateWaive)
	r.Handle([]string{"POST"}, "/api/admin/invite/rebates/settle", s.hAdminRebatesSettle)
	r.Handle([]string{"POST"}, "/api/admin/economy/plans", s.hAdminPlanCreate)
	r.Handle([]string{"PUT"}, "/api/admin/economy/plans/{plan_id}", s.hAdminPlanUpdate)
	r.Handle([]string{"DELETE"}, "/api/admin/economy/plans/{plan_id}", s.hAdminPlanDelete)
	r.Handle([]string{"POST"}, "/api/admin/economy/coupons", s.hAdminCouponCreate)
	r.Handle([]string{"PUT"}, "/api/admin/economy/coupons/{coupon_id}", s.hAdminCouponUpdate)
	r.Handle([]string{"DELETE"}, "/api/admin/economy/coupons/{coupon_id}", s.hAdminCouponDelete)
	r.Handle([]string{"POST"}, "/api/admin/users/{user_id}/subscriptions", s.hAdminGrantSubscription)
	r.Handle([]string{"POST"}, "/api/admin/subscriptions/{sub_id}/extend", s.hAdminExtendSubscription)
	// 管理端团队与边界五件。
	r.Handle([]string{"PUT"}, "/api/admin/teams/config", s.hAdminTeamsConfigPut)
	r.Handle([]string{"POST"}, "/api/admin/teams/{team_id}/activate", s.hAdminTeamActivate)
	r.Handle([]string{"PUT"}, "/api/admin/invite/promoters/{user_id}", s.hAdminPromoterUpdate)
	r.Handle([]string{"PUT"}, "/api/admin/invite/trial-policy", s.hAdminTrialPolicyUpdate)
	r.Handle([]string{"PUT"}, "/api/admin/economy/expiry-reminders/settings", s.hAdminReminderSettings)
	r.Handle([]string{"POST"}, "/api/admin/economy/expiry-reminders/run", s.hAdminReminderRun)
	r.Handle([]string{"POST"}, "/api/admin/series-follows/{follow_id}/cancel", s.hAdminSeriesFollowCancel)
	r.Handle([]string{"POST"}, "/api/admin/gdrive/sa-rotate", s.hAdminSARotate)

	if s.parity {
		r.Handle([]string{"POST"}, "/__parity/publish", s.parityPublish)
		r.Handle([]string{"POST"}, "/__parity/flush-proactive", s.parityFlushProactive)
		r.Handle([]string{"POST"}, "/__parity/metadata", s.parityMetadata)
		r.Handle([]string{"GET"}, "/__parity/state", s.parityState)
		r.Handle([]string{"GET"}, "/__parity/sub-forbid", s.paritySubForbid)
		r.Handle([]string{"GET"}, "/__parity/tg-login-token", s.parityTgLoginToken)
		r.Handle([]string{"POST"}, "/__parity/s4/notify-send", s.parityS4NotifySend)
		r.Handle([]string{"POST"}, "/__parity/s4/notify-send-rich", s.parityS4NotifySendRich)
		r.Handle([]string{"POST"}, "/__parity/s4/email-deliver", s.parityS4EmailDeliver)
		r.Handle([]string{"POST"}, "/__parity/s4/tg-dispatch", s.parityS4TGDispatch)
		r.Handle([]string{"POST"}, "/__parity/s4/poller-loop", s.parityS4PollerLoop)
		r.Handle([]string{"POST"}, "/__parity/s4/tick", s.parityS4Tick)
		r.Handle([]string{"POST"}, "/__parity/s4/digest-preview", s.parityS4DigestPreview)
		r.Handle([]string{"POST"}, "/__parity/s4/newmedia", s.parityS4NewMedia)
		r.Handle([]string{"POST"}, "/__parity/s4/announce", s.parityS4Announce)
		r.Handle([]string{"POST"}, "/__parity/s4/login-token", s.parityS4LoginToken)
		r.Handle([]string{"POST"}, "/__parity/s4/bot-status", s.parityS4BotStatus)
	}
	// 全量路由对账普查补迁（2026-12-03，census_*.go）：Python 门户
	// 928 条对账中漏迁的 65 条。字面段先于参数段注册（router 取
	// 第一个路径+方法全命中）。
	// A1 portal.py 残部（115 账号 / 库写口 / 动态与虚拟库 / 封面 /
	// 扫描触发 / items / sessions / overview / reachability /
	// fs-watch / 图片回填）。
	r.Handle([]string{"GET"}, "/api/admin/emby/115/accounts", s.hList115Accounts)
	r.Handle([]string{"POST"}, "/api/admin/emby/115/accounts", s.hCreate115Account)
	r.Handle([]string{"PUT"}, "/api/admin/emby/115/accounts/{account_id}", s.hUpdate115Account)
	r.Handle([]string{"DELETE"}, "/api/admin/emby/115/accounts/{account_id}", s.hDelete115Account)
	r.Handle([]string{"POST"}, "/api/admin/emby/115/accounts/{account_id}/verify", s.hVerify115Account)
	r.Handle([]string{"POST"}, "/api/admin/emby/115/verify", s.hVerify115Cookie)
	r.Handle([]string{"GET"}, "/api/admin/emby/115/browse", s.hBrowse115)
	r.Handle([]string{"GET"}, "/api/admin/emby/items", s.hAdminItems)
	r.Handle([]string{"DELETE"}, "/api/admin/emby/items/{item_id}", s.hAdminDeleteItem)
	r.Handle([]string{"POST"}, "/api/admin/emby/libraries/virtual", s.hGenerateVirtualLibraries)
	r.Handle([]string{"POST"}, "/api/admin/emby/libraries/dynamic", s.hCreateDynamicLibrary)
	r.Handle([]string{"POST"}, "/api/admin/emby/libraries/dynamic/preview", s.hDynamicPreview)
	r.Handle([]string{"GET"}, "/api/admin/emby/libraries/dynamic/sources", s.hDynamicSources)
	r.Handle([]string{"GET"}, "/api/admin/emby/libraries/repair/queue", s.hRepairQueue)
	r.Handle([]string{"POST"}, "/api/admin/emby/libraries/repair/run", s.hRepairRun)
	r.Handle([]string{"POST"}, "/api/admin/emby/libraries", s.hCreateLibrary)
	r.Handle([]string{"PUT"}, "/api/admin/emby/libraries/{lib_id}", s.hUpdateLibrary)
	r.Handle([]string{"DELETE"}, "/api/admin/emby/libraries/{lib_id}", s.hDeleteLibrary)
	r.Handle([]string{"PUT"}, "/api/admin/emby/libraries/{lib_id}/dynamic", s.hUpdateDynamicLibrary)
	r.Handle([]string{"POST"}, "/api/admin/emby/libraries/{lib_id}/dynamic/refresh", s.hRefreshDynamicLibrary)
	r.Handle([]string{"GET"}, "/api/admin/emby/libraries/{lib_id}/cover", s.hGetLibraryCover)
	r.Handle([]string{"POST"}, "/api/admin/emby/libraries/{lib_id}/cover", s.hUploadLibraryCover)
	r.Handle([]string{"DELETE"}, "/api/admin/emby/libraries/{lib_id}/cover", s.hRemoveLibraryCover)
	r.Handle([]string{"GET"}, "/api/admin/emby/libraries/{lib_id}/scans", s.hListLibraryScans)
	r.Handle([]string{"POST"}, "/api/admin/emby/libraries/{lib_id}/scan", s.hScanLibrary)
	r.Handle([]string{"POST"}, "/api/admin/emby/scan/all", s.hScanAll)
	r.Handle([]string{"GET"}, "/api/admin/emby/sessions", s.hAdminSessions)
	r.Handle([]string{"DELETE"}, "/api/admin/emby/sessions/{session_key}", s.hAdminStopSession)
	r.Handle([]string{"GET"}, "/api/admin/emby/overview", s.hEmbyOverview)
	r.Handle([]string{"GET"}, "/api/admin/emby/reachability", s.hReachability)
	r.Handle([]string{"GET"}, "/api/admin/emby/fs-watch/status", s.hFSWatchStatus)
	r.Handle([]string{"GET"}, "/api/admin/emby/images/thumbs/status", s.hThumbsStatus)
	r.Handle([]string{"POST"}, "/api/admin/emby/images/thumbs/backfill", s.hThumbsBackfill)
	r.Handle([]string{"GET"}, "/api/admin/emby/images/webp/status", s.hWebpStatus)
	r.Handle([]string{"POST"}, "/api/admin/emby/images/webp/backfill", s.hWebpBackfill)
	// A2 portal_mount_routes（挂载 CRUD / browse / test / health /
	// rclone conf + picker 两条）。
	r.Handle([]string{"GET"}, "/api/admin/emby/mounts", s.hListMounts)
	r.Handle([]string{"POST"}, "/api/admin/emby/mounts", s.hCreateMount)
	r.Handle([]string{"POST"}, "/api/admin/emby/mounts/test", s.hTestUnsavedMount)
	r.Handle([]string{"POST"}, "/api/admin/emby/mounts/health", s.hMountsHealth)
	r.Handle([]string{"GET"}, "/api/admin/emby/mounts/rclone/conf", s.hGetRcloneConf)
	r.Handle([]string{"POST"}, "/api/admin/emby/mounts/rclone/conf", s.hSaveRcloneConf)
	r.Handle([]string{"PUT"}, "/api/admin/emby/mounts/{mount_id}", s.hUpdateMount)
	r.Handle([]string{"DELETE"}, "/api/admin/emby/mounts/{mount_id}", s.hDeleteMount)
	r.Handle([]string{"GET"}, "/api/admin/emby/mounts/{mount_id}/browse", s.hBrowseMount)
	r.Handle([]string{"POST"}, "/api/admin/emby/mounts/{mount_id}/test", s.hTestSavedMount)
	r.Handle([]string{"GET"}, "/api/admin/mounts/local-dirs", s.hBrowseLocalDirs)
	r.Handle([]string{"GET"}, "/api/admin/mounts/{mount_id}/browse", s.hBrowseMountDirs)
	// A3 stream_nodes。
	r.Handle([]string{"GET"}, "/api/admin/stream-nodes", s.hListStreamNodes)
	r.Handle([]string{"POST"}, "/api/admin/stream-nodes/register", s.hRegisterStreamNode)
	r.Handle([]string{"DELETE"}, "/api/admin/stream-nodes", s.hUnregisterStreamNode)
	r.Handle([]string{"GET"}, "/api/admin/stream-nodes/bundle", s.hStreamNodesBundle)
	// A4 平台 API Key（verify 先于 {key_id}）。
	r.Handle([]string{"GET"}, "/api/admin/api-keys", s.hListAPIKeys)
	r.Handle([]string{"POST"}, "/api/admin/api-keys", s.hCreateAPIKey)
	r.Handle([]string{"GET"}, "/api/admin/api-keys/verify", s.hVerifyAPIKey)
	r.Handle([]string{"PUT"}, "/api/admin/api-keys/{key_id}", s.hUpdateAPIKey)
	r.Handle([]string{"DELETE"}, "/api/admin/api-keys/{key_id}", s.hDeleteAPIKey)
	// A5 媒体版本合并。
	r.Handle([]string{"GET"}, "/api/admin/media/versions/{item_id}", s.hAdminGetVersions)
	r.Handle([]string{"POST"}, "/api/admin/media/episode-versions/merge", s.hAdminMergeEpisodeVersions)
	r.Handle([]string{"POST"}, "/api/admin/media/versions/{item_id}/unmerge", s.hAdminUnmergeVersion)
	r.Handle([]string{"POST"}, "/api/admin/media/versions/{item_id}/unmerge-all", s.hAdminUnmergeAll)
	// A6 散条。
	r.Handle([]string{"GET"}, "/api/user/home/summary", s.hHomeSummary)
	r.Handle([]string{"GET"}, "/api/user/announcements", s.hUserAnnouncements)
	r.Handle([]string{"POST"}, "/api/user/probe-4k/result", s.hProbe4kResult)
	r.Handle([]string{"GET"}, "/api/admin/tg-bot/status", s.hTgBotStatus)
	r.Handle([]string{"GET"}, "/api/admin/playback/play-start-stats", s.hPlayStartStats)
	// 播放统计统一视图（客户端×线路×成功率，客服自检）。
	r.Handle([]string{"GET"}, "/api/admin/playback/stats-view", s.hPlaybackStatsView)

	// 全局横切装配（httpx 全站共用一份，三服务同序）：
	// CORS 最外层；其内依次是全局限流、请求耗时打点、请求体上限、
	// 安全响应头（对齐 Python 两 app 的相对序：timing 在
	// add_middleware 层、body limit 外于 security headers；限流
	// 在 CORS 之内、timing 之外）。/speedtest/bin 由 CORS 与
	// BodyLimit 共同绕行给端点自管。
	// envCfg 已合并 .env 与进程环境；未装配时直读进程环境兜底。
	rawCORS := os.Getenv("CORS_ORIGINS")
	rawBodyMB := os.Getenv("MAX_REQUEST_BODY_MB")
	if s.envCfg != nil {
		rawCORS = s.envCfg.Get("CORS_ORIGINS", "")
		rawBodyMB = s.envCfg.Get("MAX_REQUEST_BODY_MB", "")
	}
	// 全局限流（对齐 main.py 的 rate_limit_middleware）：httpx 一份
	// 实现，计数键无命名空间（ratelimit:<ip>:...）；IP 与认证档判定
	// 注入本服务既有口径（webauth.ClientIP / JWT 验签）。
	getCfg := func(k string) string {
		if s.envCfg != nil {
			return s.envCfg.Get(k, "")
		}
		return os.Getenv(k)
	}
	rlStore := httpx.NewRateLimitStoreFromConfig(getCfg("REDIS_ENABLED"), getCfg("REDIS_URL"))
	// 前台活跃打点（EM 口径）：_check_rate_limit 命中非零规则时顺手
	// note_redis——写方在此注入，httpx 限流在计数前回调（见
	// RateLimitOptions.OnCheck）。Redis 客户端存在条件与
	// database.redis_client 一致：REDIS_ENABLED=true 才构造；
	// 写失败静默（打点永不影响主链路）。
	var fgWriter *workers.RedisMini
	if strings.EqualFold(strings.TrimSpace(getCfg("REDIS_ENABLED")), "true") {
		raw := strings.TrimSpace(getCfg("REDIS_URL"))
		if raw == "" {
			raw = "redis://localhost:6379/0"
		}
		if rm, err := workers.RedisFromURL(raw); err == nil {
			fgWriter = rm
		}
	}
	// 访问拦截（对齐 main.py 的 AccessGuardMiddleware 装配位：
	// 写审计之内侧——Python 序为 CORS → … → AdminWriteAudit →
	// AccessGuard → 路由）。默认全关＝零行为变化；判定复用
	// adminops2 既有移植，执行点见 accessguard.go。
	return httpx.CORS(rawCORS, httpx.RequestID(httpx.RateLimit(rlStore, httpx.RateLimitOptions{
		ClientIP: func(r *http.Request) string {
			return webauth.ClientIP(r, s.trustedProxiesEnv())
		},
		IsAuthenticated: func(r *http.Request) bool {
			return httpx.IsAuthenticatedRequest(s.secret, r)
		},
		OnCheck: func(ctx context.Context) {
			if fgWriter != nil {
				ts := strconv.FormatFloat(float64(time.Now().UnixNano())/1e9, 'f', -1, 64)
				_ = fgWriter.SetEX(ctx, workers.ForegroundKey, ts, workers.ForegroundTTLSeconds)
			}
		},
	}, httpx.RequestTiming(httpx.BodyLimit(rawBodyMB,
		httpx.SecurityHeaders(s.withEmbyWriteAudit(s.accessGuardHandler(r))))))))
}

// handleHealth 对齐 main.health_check：未授权只回最小存活体
// （_health_minimal），可信来源回全量体。HTTP 状态恒 200
// （FastAPI 返回 dict 无状态覆盖，unhealthy 也是 200）。
func (s *Server) handleHealth(w http.ResponseWriter, req *http.Request, _ map[string]string) {
	ctx := req.Context()
	agg := s.collectHealthAgg(ctx)
	if !s.healthDetailAllowed(ctx, req) {
		writeJSON(w, http.StatusOK, healthMinimalBody(agg))
		return
	}
	body := newPyObj()
	body.Set("status", agg.Status)
	body.Set("health_level", agg.Level)
	body.Set("health_issues", agg.Issues)
	body.Set("health_metrics", agg.Metrics)
	body.Set("observability", s.healthObservability(ctx))
	body.Set("timestamp", pyISO(nowNaive()))
	body.Set("database", databaseType())
	body.Set("online_users", pyNumInt(int64(s.wsManager().onlineCount())))
	body.Set("emby_server", s.serverDisplayName(ctx))
	body.Set("service", "em")
	body.Set("version", appVersionBiz())
	body.Set("emby_gateway", embyGatewayEnabled())
	body.Set("runtime", s.healthRuntimeReport(ctx))
	body.Set("redis", s.healthRedisStatus(ctx))
	writeJSON(w, http.StatusOK, body)
}

// clientIP 对齐 Starlette request.client.host：RemoteAddr 去端口。
func clientIP(r *http.Request) string {
	addr := r.RemoteAddr
	if i := strings.LastIndex(addr, ":"); i >= 0 {
		return strings.Trim(addr[:i], "[]")
	}
	return addr
}

// auditSync 以独立短事务写一条 admin_logs 并提交（对齐管理端端点
// 的 _audit+commit 口径）；失败只记日志。
func (s *Server) auditSync(ctx context.Context, adminID int64, action, targetType string, targetID *int64, details map[string]any, ip string) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.log.Warn("biz audit begin failed", "action", action, "error", err)
		return
	}
	defer tx.Rollback(ctx)
	var ipPtr *string
	if ip != "" {
		ipPtr = &ip
	}
	if err := s.core.Audit.Write(ctx, tx, &adminID, action, &targetType, targetID, details, ipPtr); err != nil {
		s.log.Warn("biz audit write failed", "action", action, "error", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.log.Warn("biz audit commit failed", "action", action, "error", err)
	}
}
