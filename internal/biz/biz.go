// Package biz 是第 6 步业务面的 HTTP 框架与装配（S1 起，后续
// S2–S7 共用）。形态对齐第 5 步 proto 的既定口径：标准库 net/http
// ＋显式路由表（router.go），响应 JSON 为 Starlette 形状。
//
// 与 proto 的一处刻意差异（DV-37 / parent 裁定）：只登记了 GET 的
// 路由收到 HEAD 时回 405，而不是 Go ServeMux 默认的 200——方法
// 语义按 Python/FastAPI 实测对齐。proto 侧同口径对齐另开小 PR，
// 不在本片范围。
package biz

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcore"
	"github.com/yunhaiadmin/aetrix-go/internal/plugins"
	"github.com/yunhaiadmin/aetrix-go/internal/plugins/builtin"
	"github.com/yunhaiadmin/aetrix-go/internal/tgbot"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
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
}

// New 组装全部组件。secret 为门户 JWT 的 SECRET_KEY（与 Python 同值）。
func New(pool *pgxpool.Pool, log *slog.Logger, secret string) *Server {
	if log == nil {
		log = slog.Default()
	}
	s := &Server{
		pool:       pool,
		log:        log,
		secret:     []byte(secret),
		revokedJTI: newRevokedSet(),
		revokedFam: newRevokedSet(),
		limiter:    webauth.NewSlidingLimiter(),
		lockout:    webauth.NewLockoutGuard(),
		parity:     os.Getenv("BIZ_PARITY") == "1",
	}
	s.validator = &webauth.Validator{
		Secret:     s.secret,
		Pool:       pool,
		Log:        log,
		RevokedJTI: s.revokedJTI,
		RevokedFam: s.revokedFam,
	}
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
	deps := &builtin.Deps{Pool: pool, Cfg: s.cfg, Proactive: s.proact}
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
	synced, loaded := s.host.Bootstrap(ctx, startTasks)
	s.log.Info("biz plugins bootstrapped",
		"synced", synced, "loaded", loaded, "start_tasks", startTasks)
}

// Shutdown 停调度器（worker 角色）。
func (s *Server) Shutdown() { s.host.Scheduler.Stop() }

// Handler 返回全部 biz 路由。
func (s *Server) Handler() http.Handler {
	r := &Router{}
	r.Handle([]string{"GET"}, "/api/health", s.handleHealth)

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

	if s.parity {
		r.Handle([]string{"POST"}, "/__parity/publish", s.parityPublish)
		r.Handle([]string{"POST"}, "/__parity/flush-proactive", s.parityFlushProactive)
		r.Handle([]string{"POST"}, "/__parity/metadata", s.parityMetadata)
		r.Handle([]string{"GET"}, "/__parity/state", s.parityState)
	}
	return r
}

func (s *Server) handleHealth(w http.ResponseWriter, req *http.Request, _ map[string]string) {
	writeJSON(w, 200, map[string]any{"status": "ok", "service": "aetrix-biz"})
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
