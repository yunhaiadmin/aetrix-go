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
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcore"
	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/notify"
	"github.com/yunhaiadmin/aetrix-go/internal/plugins"
	"github.com/yunhaiadmin/aetrix-go/internal/plugins/builtin"
	"github.com/yunhaiadmin/aetrix-go/internal/seeksvc"
	"github.com/yunhaiadmin/aetrix-go/internal/tgbot"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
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

	// S3 求片面：进程配置（SetEnvConfig 注入）与 seeksvc 端点集
	// 懒构造。
	envCfg   *config.Config
	seekOnce sync.Once
	seekH    *seeksvc.Handlers

	// WS 长连（G1）：连接管理器与一起看 hub 懒初始化（进程级
	// 单例，与 Python 模块级单例同形态）。
	wsOnce sync.Once
	wsMgr  *connManager
	wtHub  *watchTogetherHub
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
	// S4：通知中枢（E1/E6/E7）。WS 推送经 connManager 适配。
	s.notify = &notify.Service{
		Pool: pool, Cfg: s.cfg, Log: log, Push: wsPusher{s: s},
		TGBase:     os.Getenv("TG_API_BASE"),
		SeekLiBase: os.Getenv("SEEKLI_API_BASE"),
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
	synced, loaded := s.host.Bootstrap(ctx, startTasks)
	s.log.Info("biz plugins bootstrapped",
		"synced", synced, "loaded", loaded, "start_tasks", startTasks)
	// S4：TG poller 随任务角色启动（对齐 Python scheduler 的
	// start_tg_bot_poller：进程内只启一次、token 未配置不启）。
	// API 角色（startTasks=false）不拉 poller，避免双进程双拉
	// getUpdates 冲突。
	if startTasks && s.bot != nil {
		if s.bot.StartPoller(ctx) {
			s.log.Info("tg bot poller started")
		}
	}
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
	r.Handle([]string{"GET"}, "/api/user/security/overview", s.hSecurityOverview)
	r.Handle([]string{"POST"}, "/api/user/security/totp/setup", s.hTOTPSetup)
	r.Handle([]string{"POST"}, "/api/user/security/totp/enable", s.hTOTPEnable)
	r.Handle([]string{"POST"}, "/api/user/security/totp/disable", s.hTOTPDisable)
	r.Handle([]string{"POST"}, "/api/user/security/passkeys/register/options", s.hPasskeyRegisterOptions)
	r.Handle([]string{"POST"}, "/api/user/security/passkeys/register/verify", s.hPasskeyRegisterVerify)
	r.Handle([]string{"DELETE"}, "/api/user/security/passkeys/{passkey_id}", s.hPasskeyDelete)
	r.Handle([]string{"POST"}, "/api/user/security/api-keys", s.hAPIKeyCreate)
	r.Handle([]string{"GET"}, "/api/user/security/api-keys", s.hAPIKeyList)
	r.Handle([]string{"DELETE"}, "/api/user/security/api-keys/{key_row_id}", s.hAPIKeyRevoke)
	r.Handle([]string{"GET"}, "/api/user/security/sessions", s.hSessionsList)
	r.Handle([]string{"POST"}, "/api/user/security/sessions/{session_id}/lock", s.hSessionLock)
	r.Handle([]string{"PATCH"}, "/api/user/security/sessions/{session_id}", s.hSessionRename)
	r.Handle([]string{"DELETE"}, "/api/user/security/sessions/{session_id}", s.hSessionRevoke)
	r.Handle([]string{"GET"}, "/api/platform/me", s.hPlatformMe)

	// A8 子账号 + A7 TG 绑定 + G2 设备/网络 + G10 偏好。
	r.Handle([]string{"GET"}, "/api/user/sub-accounts", s.handleGetSubAccounts)
	r.Handle([]string{"POST"}, "/api/user/sub-accounts", s.handleCreateSubAccount)
	r.Handle([]string{"DELETE"}, "/api/user/sub-accounts/{sub_user_id}", s.handleDeleteSubAccount)
	r.Handle([]string{"POST"}, "/api/user/telegram/bind-code", s.hTgBindCode)
	r.Handle([]string{"POST"}, "/api/user/telegram/verify", s.hTgVerify)
	r.Handle([]string{"GET"}, "/api/user/telegram/status", s.hTgStatus)
	r.Handle([]string{"DELETE"}, "/api/user/telegram/unbind", s.hTgUnbind)
	r.Handle([]string{"GET"}, "/api/user/emby/devices", s.hEmbyDevices)
	r.Handle([]string{"DELETE"}, "/api/user/emby/devices/{device_id}", s.hEmbyDeviceDelete)
	r.Handle([]string{"GET"}, "/api/user/emby/stream-ranges", s.hStreamRanges)
	r.Handle([]string{"GET"}, "/api/user/network-info", s.hNetworkInfo)
	r.Handle([]string{"GET"}, "/api/user/player-preferences", s.hPlayerPrefsGet)
	r.Handle([]string{"PUT"}, "/api/user/player-preferences", s.hPlayerPrefsPut)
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

	// G1 长连与通知。
	r.Handle([]string{"GET"}, "/ws/{user_id}", s.hWS)
	r.Handle([]string{"POST"}, "/api/notifications/send", s.hNotificationSend)
	r.Handle([]string{"POST"}, "/api/notifications/broadcast", s.hNotificationBroadcast)
	r.Handle([]string{"GET"}, "/api/notifications/online-users", s.hNotificationOnline)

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
