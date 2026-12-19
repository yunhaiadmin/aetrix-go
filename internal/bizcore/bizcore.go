// Package bizcore 是 cedar backend/plugins/core_api.py 的 Go 形态：
// 插件访问核心能力的唯一门面（ctx.core）。插件只许走这里，不许直
// 碰核心表——未收编的能力一律响亮报 CoreCapabilityUnavailable，
// 不许静默降级（对齐 Python 的 CoreCapabilityUnavailable 口径）。
//
// S1 落地：users.brief / notify.staff / notify.user_event /
// audit.write（工单插件的实际消费面）。其余子门面先立占位、随消费
// 片（S3 求片/MP 等）逐个收编。
package bizcore

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
	"github.com/yunhaiadmin/aetrix-go/internal/extsvc"
)

// Querier 是 dbx.Querier 的别名（批 13a 合一）。
type Querier = dbx.Querier

// CoreCapabilityUnavailable 能力未收编（响亮失败）。
type CoreCapabilityUnavailable struct{ Capability string }

func (e *CoreCapabilityUnavailable) Error() string {
	return fmt.Sprintf("core_api 能力未收编：%s", e.Capability)
}

// Facade 是 ctx.core 门面（按插件绑定，仅作归属标识；能力本身全是
// 核心单点的无状态转调）。
type Facade struct {
	PluginID string

	pool *pgxpool.Pool
	log  *slog.Logger

	Entitlements *UnavailableCap
	Accounts     *UnavailableCap
	Codes        *UnavailableCap
	Governance   *GovernanceCap
	Users        *UsersCap
	Tmdb         *UnavailableCap
	Library      *UnavailableCap
	Servers      *UnavailableCap
	MpManual     *MpManualCap
	Notify       *NotifyCap
	Audit        *AuditCap
}

// New 构造门面。pluginID 仅作归属标识。
func New(pool *pgxpool.Pool, log *slog.Logger, pluginID string) *Facade {
	if log == nil {
		log = slog.Default()
	}
	f := &Facade{PluginID: pluginID, pool: pool, log: log}
	f.Entitlements = &UnavailableCap{name: "entitlements"}
	f.Accounts = &UnavailableCap{name: "accounts"}
	f.Codes = &UnavailableCap{name: "codes"}
	f.Governance = &GovernanceCap{f: f}
	f.Users = &UsersCap{f: f}
	f.Tmdb = &UnavailableCap{name: "tmdb"}
	f.Library = &UnavailableCap{name: "library"}
	f.Servers = &UnavailableCap{name: "servers"}
	f.MpManual = &MpManualCap{f: f}
	f.Notify = &NotifyCap{f: f}
	f.Audit = &AuditCap{f: f}
	return f
}

// ForPlugin 派生按插件绑定的门面（能力转调无状态，共享连接池；
// 宿主注入的回调一并带过去，否则插件侧拿不到真实通知渠道）。
func (f *Facade) ForPlugin(pluginID string) *Facade {
	out := New(f.pool, f.log, pluginID)
	out.Notify.StaffFn = f.Notify.StaffFn
	out.Governance.Notify = f.Governance.Notify
	return out
}

// Pool 暴露连接池（宿主装配用；插件代码不许直接取——只许走门面
// 方法，这里仅供 biz 组合层与内置插件的服务层回查自家表）。
func (f *Facade) Pool() *pgxpool.Pool { return f.pool }

// UnavailableCap 未收编子门面占位：任何能力调用都应经 Unavailable
// 响亮失败（随消费片逐个替换为实作）。
type UnavailableCap struct{ name string }

// Unavailable 回 CoreCapabilityUnavailable。
func (c *UnavailableCap) Unavailable() error {
	return &CoreCapabilityUnavailable{Capability: c.name}
}

// nowWall 本地墙钟（与 Python datetime.now() 的 naive 值同形态）。
func nowWall() time.Time {
	n := time.Now()
	return time.Date(n.Year(), n.Month(), n.Day(), n.Hour(), n.Minute(),
		n.Second(), n.Nanosecond(), time.UTC)
}

// ---------------- users ----------------

// UserBrief 用户只读摘要。
type UserBrief struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
}

// UsersCap users 子门面。
type UsersCap struct{ f *Facade }

// Brief 批量取用户摘要：{id: {id, username}}（对齐 _Users.brief）。
func (c *UsersCap) Brief(ctx context.Context, q Querier, userIDs []int64) (map[int64]UserBrief, error) {
	out := map[int64]UserBrief{}
	if len(userIDs) == 0 {
		return out, nil
	}
	if q == nil {
		q = c.f.pool
	}
	rows, err := q.Query(ctx,
		`SELECT id, username FROM web_users WHERE id = ANY($1)`, userIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var b UserBrief
		if err := rows.Scan(&b.ID, &b.Username); err != nil {
			return nil, err
		}
		out[b.ID] = b
	}
	return out, rows.Err()
}

// ---------------- notify ----------------

// StaffFn 是组合根注入的管理员通知实现（实际在用的渠道，如 Telegram
// 私聊）；in_app 站内信通道已于 2026-12-19 退役，不再直接写
// station_messages。未注入时只记日志跳过。
type StaffFn func(ctx context.Context, title, content, messageType string, relatedID *int64) int

// NotifyCap notify 子门面。
type NotifyCap struct {
	f       *Facade
	StaffFn StaffFn
}

// Staff 通知全部启用中的管理员，返回成功送达人数。best-effort：
// 渠道未配置/未接线时记日志跳过，不返回错误（调用方多按「失败只记
// 日志」口径处理）。
func (c *NotifyCap) Staff(ctx context.Context, title, content, messageType string, relatedID *int64) (int, error) {
	if c.StaffFn == nil {
		c.f.log.Warn("管理员通知未接线，跳过", "title", title)
		return 0, nil
	}
	return c.StaffFn(ctx, title, content, messageType, relatedID), nil
}

// ---------------- mp_manual ----------------

// poolConfigSource 把 bizcfg.Reader 适配成 extsvc.ConfigSource
// （store.get_values 语义：热读 + env 摘面板开关叠加）。
type poolConfigSource struct{ r *bizcfg.Reader }

func (s poolConfigSource) GetValues(ctx context.Context, keys []string, defaults map[string]string) map[string]string {
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		out[k] = s.r.GetString(ctx, k, defaults[k])
	}
	return out
}

// MpManualCap mp_manual 子门面（第 6 步 S3 收编）：转调
// extsvc 的 MP 手动通道唯一实现；凭据未配或 MP 调用失败时
// extsvc.MpError 响亮失败（对齐 core_api._MpManual 口径）。
type MpManualCap struct{ f *Facade }

func (c *MpManualCap) source() extsvc.ConfigSource {
	return poolConfigSource{r: bizcfg.New(c.f.pool)}
}

// Media 对齐 mp_manual.media。
func (c *MpManualCap) Media(ctx context.Context, tmdbID int64) (map[string]any, error) {
	return extsvc.MpManualMedia(ctx, c.source(), tmdbID)
}

// SearchTitle 对齐 mp_manual.search_title。
func (c *MpManualCap) SearchTitle(ctx context.Context, keyword string) ([]any, error) {
	return extsvc.MpManualSearchTitle(ctx, c.source(), keyword)
}

// StartDownload 对齐 mp_manual.start_download。
func (c *MpManualCap) StartDownload(ctx context.Context, mediaIn, torrentIn map[string]any) (string, error) {
	return extsvc.MpManualStartDownload(ctx, c.source(), mediaIn, torrentIn)
}

// ---------------- audit ----------------

// AuditCap audit 子门面。
type AuditCap struct{ f *Facade }

// Write 写一条管理员审计（对齐 admin_core._audit：只 add 不 commit，
// 由调用方随其事务一起提交）。
func (c *AuditCap) Write(ctx context.Context, q Querier, adminID *int64, action string, targetType *string, targetID *int64, details any, ip *string) error {
	if q == nil {
		q = c.f.pool
	}
	var detailsArg any
	if details != nil {
		b, err := json.Marshal(details)
		if err != nil {
			return err
		}
		detailsArg = string(b)
	}
	_, err := q.Exec(ctx,
		`INSERT INTO admin_logs (admin_user_id, action, target_type, target_id, details, ip_address, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		adminID, action, targetType, targetID, detailsArg, ip, nowWall())
	return err
}
