// Package seeksvc 是第 6 步 S3「求片与外部服务（MoviePilot）」簇的
// 领域实现：cedar backend/media_seek.py、api/user.py 与 api/admin.py
// 的求片段、api/store_requests.py、servers.py（服务层）与
// api/servers.py、emby_server/server_ops.py、
// api/admin_missing_episodes.py 的 Go 移植。
//
// 同一份实现被两处消费（parent 裁定 R-2）：
//   - internal/biz 的规范路由（/api/user/media-seek 等，与 Python
//     现行逐字对拍）；
//   - internal/plugins/builtin 的 aetrix.seek-center 插件 dispatch
//     路由（插件形态落地；该 id 在 Python 侧未登记、dispatch 恒
//     404，差异登记为 DV-54）。
//
// 刻意不经 Host.Dispatch 转发规范路由：插件被禁用时 dispatch 会
// 404，而 Python 规范路由与插件状态无关。
package seeksvc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

// Querier 抽象 pgxpool 与事务（与仓内既有口径一致）。
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Error 是业务错误 → (status, {"detail": ...})，对齐 FastAPI
// HTTPException 的出口形状。
type Error struct {
	Status int
	Detail string
}

func (e *Error) Error() string { return e.Detail }

// Errf 构造业务错误。
func Errf(status int, format string, args ...any) *Error {
	return &Error{Status: status, Detail: fmt.Sprintf(format, args...)}
}

// UserRef 是求片链路需要的用户最小面（调用方从鉴权结果装配，
// 或经 LoadUser 按 id 回查）。
type UserRef struct {
	ID           int64
	Username     string
	IsStaff      bool
	IsActive     bool
	ParentUserID *int64
}

// TGSender 是 tg_bot.sender.send_message 的最小面（tgbot.Sender 满足）。
type TGSender interface {
	SendMessage(ctx context.Context, chatID int64, text string, replyMarkup any, parseMode *string) (bool, string)
}

// AuditFunc 写一条管理员审计（只 add 不 commit，随调用方事务提交；
// 对齐 admin_core._audit）。
type AuditFunc func(ctx context.Context, q Querier, adminID int64, action, targetType string, targetID *int64, details map[string]any, ip string) error

// PublishFunc 经插件宿主发布事件（对齐 plugins.events.publish：
// session 透传、失败不抛）。
type PublishFunc func(ctx context.Context, q Querier, eventType string, payload map[string]any) int

// NotifyStaffFunc 站内信通知全部启用中的管理员（对齐
// notifications.notify_staff_users 的落库部分；best-effort）。
type NotifyStaffFunc func(ctx context.Context, title, content, messageType string, relatedID *int64)

// NotifyUserEventFunc 定向通知单个用户（对齐
// notifications.notify_admin_event 的落库部分；channels 只影响 TG
// 通道，落库恒为 in_app 一条；best-effort）。
type NotifyUserEventFunc func(ctx context.Context, userID int64, eventType, title, content string, channels []string, relatedID, fromAdminID *int64)

// Deps 是 seeksvc 的组合根依赖。
type Deps struct {
	Pool   *pgxpool.Pool
	Cfg    *bizcfg.Reader
	Env    *config.Config
	Log    *slog.Logger
	Secret string // SECRET_KEY（节点签名派生用）

	Publish         PublishFunc
	NotifyStaff     NotifyStaffFunc
	NotifyUserEvent NotifyUserEventFunc
	Audit           AuditFunc
	TGSender        TGSender

	// Tmdb 可注入（对拍/测试）；nil 时按 Env + SysConfig 懒构造。
	Tmdb *tmdb.Client
	Sys  *workers.SysConfig
}

// Service 是求片簇的领域服务。
type Service struct {
	deps     Deps
	tmdbOnce bool
	tmdbCli  *tmdb.Client

	localQueue *localScanQueue
}

// New 构造 Service。
func New(deps Deps) *Service {
	if deps.Log == nil {
		deps.Log = slog.Default()
	}
	s := &Service{deps: deps, localQueue: newLocalScanQueue()}
	if deps.Tmdb != nil {
		s.tmdbCli = deps.Tmdb
		s.tmdbOnce = true
	}
	return s
}

// Pool 暴露连接池（组合层装配用）。
func (s *Service) Pool() *pgxpool.Pool { return s.deps.Pool }

// TMDB 返回 TMDB 客户端（懒构造：workers/tmdb.New 读 env 优先、
// sys config 兜底，与 Python emby_server/tmdb.tmdb_client 同序）。
func (s *Service) TMDB() *tmdb.Client {
	if s.tmdbOnce {
		return s.tmdbCli
	}
	s.tmdbOnce = true
	sys := s.deps.Sys
	if sys == nil && s.deps.Pool != nil {
		sys = workers.NewSysConfig(s.deps.Pool)
	}
	env := s.deps.Env
	if env == nil {
		env, _ = config.Load("")
	}
	s.tmdbCli = tmdb.New(env, sys, nil)
	return s.tmdbCli
}

// envGet 读环境配置（Deps.Env 优先，回落 os.Getenv）。
func (s *Service) envGet(key, def string) string {
	if s.deps.Env != nil {
		if v := s.deps.Env.Get(key, ""); v != "" {
			return v
		}
		return def
	}
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// envRaw 读环境原文（区分「未设置」与「空串」的消费点用）。
func (s *Service) envRaw(key string) (string, bool) {
	if s.deps.Env != nil {
		// config.Config 只暴露 Get（缺省即空），无法区分未设与空设；
		// 与 os.Getenv 合并判定：任一处有非空值即视为已设置。
		if v := s.deps.Env.Get(key, ""); v != "" {
			return v, true
		}
	}
	v, ok := os.LookupEnv(key)
	return v, ok
}

// ---------------- 时间口径 ----------------

// wallNow 对齐 Python datetime.now() 入库帧：本地墙钟分量（与
// webauth.NowWall 同法：取本地分量、按 UTC 标签承载，pgx 以分量
// 写入无时区列）。
func wallNow() time.Time {
	n := time.Now()
	return time.Date(n.Year(), n.Month(), n.Day(), n.Hour(), n.Minute(),
		n.Second(), n.Nanosecond(), time.UTC)
}

var shanghaiLoc = func() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}()

// todayStartUTCNaive 对齐 economy._today_start_utc_naive：上海自然
// 日 00:00 换算成 UTC naive 分量。
func todayStartUTCNaive() time.Time {
	now := time.Now().In(shanghaiLoc)
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, shanghaiLoc)
	return utcNaive(start)
}

// monthStartUTCNaive 对齐 economy._month_start_utc_naive。
func monthStartUTCNaive() time.Time {
	now := time.Now().In(shanghaiLoc)
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, shanghaiLoc)
	return utcNaive(start)
}

func utcNaive(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), u.Hour(), u.Minute(),
		u.Second(), u.Nanosecond(), time.UTC)
}

// pyISO 对齐 Python datetime.isoformat()：微秒非零时带 6 位小数。
func pyISO(t *time.Time) any {
	if t == nil {
		return nil
	}
	return pyISOStr(*t)
}

// pyISOStr 同 pyISO，回字符串。
func pyISOStr(t time.Time) string {
	base := t.Format("2006-01-02T15:04:05")
	if t.Nanosecond() != 0 {
		base += "." + strconv.Itoa(t.Nanosecond()/1000 + 1000000)[1:]
	}
	return base
}

// pyISOSeconds 对齐 isoformat(timespec="seconds")。
func pyISOSeconds(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.Format("2006-01-02T15:04:05")
}

// pyISOOrEmpty 对齐 `x.isoformat() if x else ""`。
func pyISOOrEmpty(t *time.Time) string {
	if t == nil {
		return ""
	}
	return pyISOStr(*t)
}

// ---------------- 保序 JSON ----------------

// Obj 是保序 JSON 对象（对齐 biz.PyObj 的渲染口径；本包自带一份，
// 避免反向依赖 biz）。
type Obj struct {
	Keys []string
	Vals map[string]any
}

// NewObj 构造空对象。
func NewObj() *Obj { return &Obj{Vals: map[string]any{}} }

// Set 按 Python dict 语义赋值（已有键保原位，新键追加）。
func (o *Obj) Set(k string, v any) *Obj {
	if _, ok := o.Vals[k]; !ok {
		o.Keys = append(o.Keys, k)
	}
	o.Vals[k] = v
	return o
}

// Get 取值。
func (o *Obj) Get(k string) (any, bool) {
	v, ok := o.Vals[k]
	return v, ok
}

// MarshalJSON 按保序键序输出（不转义 HTML，与 Starlette 形状一致）。
func (o *Obj) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range o.Keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		kb, err := marshalJSONValue(k)
		if err != nil {
			return nil, err
		}
		buf.Write(kb)
		buf.WriteByte(':')
		vb, err := marshalJSONValue(o.Vals[k])
		if err != nil {
			return nil, err
		}
		buf.Write(vb)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

func marshalJSONValue(v any) ([]byte, error) {
	switch t := v.(type) {
	case *Obj:
		return t.MarshalJSON()
	case Num:
		return []byte(t.Raw), nil
	default:
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(v); err != nil {
			return nil, err
		}
		return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
	}
}

// Num 是 JSON 数字字面保真形态（Python float 的 repr 渲染用）。
type Num struct{ Raw string }

// MarshalJSON 输出原始字面量。
func (n Num) MarshalJSON() ([]byte, error) { return []byte(n.Raw), nil }

// PyFloat 对齐 Python json.dumps 对 float 的渲染（repr 最短形，
// 整数值带 .0）。
func PyFloat(f float64) Num {
	if f == float64(int64(f)) && f < 1e15 && f > -1e15 {
		return Num{Raw: strconv.FormatInt(int64(f), 10) + ".0"}
	}
	return Num{Raw: strconv.FormatFloat(f, 'g', -1, 64)}
}

// ---------------- 通用小工具 ----------------

// pyTruthy 对齐 Python 真值判定（JSON 值域）。
func pyTruthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case int64:
		return t != 0
	case int:
		return t != 0
	case float64:
		return t != 0
	case json.Number:
		f, _ := t.Float64()
		return f != 0
	case []any:
		return len(t) > 0
	case map[string]any:
		return len(t) > 0
	}
	return true
}

// strOf 对齐 Python str() 对 JSON 标量的常用形态（字符串原样、
// None→""、bool→True/False、数字走字面）。
func strOf(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	case json.Number:
		return t.String()
	case float64:
		return PyFloat(t).Raw
	case int64:
		return strconv.FormatInt(t, 10)
	case int:
		return strconv.Itoa(t)
	}
	return ""
}

// intOf 对齐 Python int() 的宽松转换（失败回 ok=false）。
func intOf(v any) (int64, bool) {
	switch t := v.(type) {
	case int64:
		return t, true
	case int:
		return int64(t), true
	case float64:
		return int64(t), true
	case json.Number:
		if i, err := t.Int64(); err == nil {
			return i, true
		}
		f, err := t.Float64()
		if err != nil {
			return 0, false
		}
		return int64(f), true
	case string:
		s := strings.TrimSpace(t)
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			return i, true
		}
		return 0, false
	case bool:
		if t {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

// isASCIIDigits 对齐 Python str.isascii() and str.isdigit()（空串 false）。
func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// escapeLike 对齐 media_seek._escape_like。
func escapeLike(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "%", "\\%")
	s = strings.ReplaceAll(s, "_", "\\_")
	return s
}

// lockUserRow 对齐 economy.lock_user_row（PG 分支）：SELECT ... FOR UPDATE。
func lockUserRow(ctx context.Context, q Querier, userID int64) error {
	var id int64
	err := q.QueryRow(ctx,
		`SELECT id FROM web_users WHERE id = $1 FOR UPDATE`, userID).Scan(&id)
	if err == pgx.ErrNoRows {
		return nil
	}
	return err
}

// LoadUser 按 id 回查用户最小面（不存在回 nil）。
func (s *Service) LoadUser(ctx context.Context, q Querier, userID int64) (*UserRef, error) {
	if q == nil {
		q = s.deps.Pool
	}
	u := &UserRef{}
	var parent *int64
	var isStaff, isActive *bool
	err := q.QueryRow(ctx,
		`SELECT id, username, is_staff, is_active, parent_user_id FROM web_users WHERE id = $1`,
		userID).Scan(&u.ID, &u.Username, &isStaff, &isActive, &parent)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// is_active/is_staff 可空口径：NULL 落 false（L-056 同族硬化）。
	if isStaff != nil {
		u.IsStaff = *isStaff
	}
	if isActive != nil {
		u.IsActive = *isActive
	}
	u.ParentUserID = parent
	return u, nil
}
