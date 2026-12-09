package biz

import (
	"context"
	"net"
	"net/http"
	"os"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// 本文件移植 authlog.py（登录与账号安全事件日志）。
// record_event 的事务口径：Python 以 Session 为单位、commit=True
// 时连同调用方挂起的变更一并提交；Go 侧消费点已按「先落前置
// 变更、再独立记日志」的顺序组织（见规格 §14 决策记录），故
// recordEvent 以独立短事务/自动提交落行；须与业务变更同事务
// 的三处（改密、找回密码确认、magic-exchange 的 share_guard
// 停用日志）经 recordEventTx 在事务内调用。

// loginReasons 对齐 authlog.REASONS（login-history 的
// reason_label 查表）。
var loginReasons = map[string]string{
	"portal_login":                 "门户登录",
	"portal_login_failed":          "门户登录失败",
	"admin_login":                  "管理员登录",
	"admin_login_failed":           "管理员登录失败",
	"emby_login":                   "客户端登录",
	"emby_login_failed":            "客户端登录失败",
	"device_limit":                 "设备数超限",
	"player_blacklisted":           "播放器黑名单拦截",
	"decoy_code":                   "诱饵码触发",
	"password_change":              "修改密码",
	"password_change_failed":       "修改密码失败",
	"email_change":                 "更换恢复邮箱",
	"email_change_failed":          "更换恢复邮箱失败",
	"password_reset_request":       "找回密码申请",
	"password_reset":               "找回密码重置成功",
	"password_reset_failed":        "找回密码失败",
	"telegram_bind":                "Telegram 绑定",
	"telegram_bind_failed":         "Telegram 绑定失败",
	"admin_password_change_failed": "管理员修改密码失败",
	"admin_magic_login":            "管理员免登录链接登录",
	"admin_magic_login_failed":     "管理员免登录链接失败",
	"share_guard":                  "防共享停用",
}

type loginEvent struct {
	UserID   *int64
	Username string
	IP       string
	Agent    string
	Success  bool
	Reason   string
	Detail   string
	// Region 非 nil 时用其值（截断 100 后空 → NULL）；nil 时按
	// IP 现查 geoip（authlog 的 region or resolve_region 口径）。
	Region *string
}

func emptyToNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// insertLoginEvent 组装一行并 INSERT（截断口径：username/ip 64、
// UA 300、reason 100、detail 255、region 100，均为码点；空串
// 落 NULL）。
func (s *Server) insertLoginEvent(ctx context.Context, q webauth.Querier, ev loginEvent) error {
	if q == nil {
		q = s.pool
	}
	region := ""
	if ev.Region != nil {
		region = *ev.Region
	} else {
		region = s.resolveRegion(ctx, ev.IP)
	}
	_, err := q.Exec(ctx,
		`INSERT INTO login_logs (user_id, username, ip, user_agent, success, reason, detail, region, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		ev.UserID,
		emptyToNil(truncRunes(ev.Username, 64)),
		emptyToNil(truncRunes(ev.IP, 64)),
		emptyToNil(truncRunes(ev.Agent, 300)),
		ev.Success,
		emptyToNil(truncRunes(ev.Reason, 100)),
		emptyToNil(truncRunes(ev.Detail, 255)),
		emptyToNil(truncRunes(region, 100)),
		webauth.NowWall(),
	)
	return err
}

// recordEvent 对齐 authlog.record_event（commit=True 形态）：
// 独立落行，失败只记日志不冒泡（Python 侧异常会冒泡至端点，
// 但登录路径的调用方多已 try 兜底；对拍以终态行为准——日志
// 写失败时 Python 端点会 500，Go 侧差异见规格 §14）。
func (s *Server) recordEvent(ctx context.Context, ev loginEvent) {
	if err := s.insertLoginEvent(ctx, nil, ev); err != nil {
		s.log.Warn("record login event failed", "reason", ev.Reason, "error", err)
	}
}

// recordEventTx 在给定事务内落行（commit=False 形态）。
func (s *Server) recordEventTx(ctx context.Context, q webauth.Querier, ev loginEvent) error {
	return s.insertLoginEvent(ctx, q, ev)
}

// resolveRegion 对齐 authlog.resolve_region：IP 空 → ""；
// geoip 异常/未配置 → ""。
func (s *Server) resolveRegion(ctx context.Context, ip string) string {
	if ip == "" {
		return ""
	}
	defer func() { _ = recover() }()
	return s.geoipRegionOf(ctx, ip)
}

// trustedProxiesEnv 读 env TRUSTED_PROXIES 原文（ratelimit
// .client_ip 的信任名单来源，与 readapi 的 cfg.Get 同值）。
func (s *Server) trustedProxiesEnv() string {
	return os.Getenv("TRUSTED_PROXIES")
}

// authlogClientIP 对齐 authlog.client_ip：ratelimit.client_ip
// （webauth 全口径），异常回退 RemoteAddr 主机。
func (s *Server) authlogClientIP(r *http.Request) string {
	defer func() { _ = recover() }()
	ip := webauth.ClientIP(r, s.trustedProxiesEnv())
	if ip != "" {
		return ip
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

func requestUserAgent(r *http.Request) string {
	return r.Header.Get("User-Agent")
}
