// bot.go 是 tg_bot 包的组合根类型与横切小件：Bot 依赖面、WebUser
// 行形态、system_configs 读写口径（对齐 integrations.store）、
// Telegram update 的 JSON map 取值助手、Python html.escape 同形
// 转义与本地墙钟时间口径。
//
// 会话/事务口径：Python 侧每个 handler 在一个 SQLAlchemy Session
// 里跑、于明确的 commit 点提交；Go 侧以 pgxpool 的单语句自动提交
// 对应每个提交点（多语句须原子处显式开 pgx.Tx）。Python 的
// rollback 多数是「丢弃未提交的 ORM 变更」，Go 侧对应为不发出
// 后续写，无残留可回滚。
package tgbot

import (
	"context"
	"encoding/json"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
)

// Bot 是 tg_bot 本体的组合根：router / handlers / poller /
// rankpush / playrank / updatedigest 共用一个实例。
type Bot struct {
	Pool   *pgxpool.Pool
	Cfg    *bizcfg.Reader
	Log    *slog.Logger
	Sender *Sender

	// PluginFaceEnabled 是插件消费面状态门（plugins.Registry.
	// PluginFaceEnabled 的注入形态）：无行一律开、判定异常放行。
	PluginFaceEnabled func(ctx context.Context, pluginID string) bool
	// SeekEnabled 是 media_seek.seek_enabled 的注入形态。
	SeekEnabled func(ctx context.Context) bool
	// SeekCreate 是 api.user._create_media_seek_sync 的注入形态：
	// 成功回新求片 id；业务拒绝回 *SeekError（detail 原样上屏）。
	SeekCreate func(ctx context.Context, user *BotUser, name string, year, note *string) (int64, error)
	// LocalizeImage 是 emby_server.image_store.localize 的注入
	// 形态：远程图落本地文件，回本地路径，失败回空串。
	LocalizeImage func(ctx context.Context, url string) string

	pollerOnce sync.Once
	pollerInst *pollerState

	routerOnce sync.Once
	routerInst *routerState

	convertersOnce struct {
		done bool
		t2s  func(string) string
		s2t  func(string) string
	}

	// ephemeral 自毁调度状态（懒初始化，见 ephemeral.go）。
	ephOnce sync.Once
	eph     *ephemeralState
}

// SeekError 对齐 FastAPI HTTPException 在 features.handle_request
// 里的消费形态：detail 文案经 _esc 后直接回复用户。
type SeekError struct {
	StatusCode int
	Detail     string
}

func (e *SeekError) Error() string { return e.Detail }

func (b *Bot) log() *slog.Logger {
	if b.Log != nil {
		return b.Log
	}
	return slog.Default()
}

// ---- WebUser 行形态（tg_bot 消费列） ----

// BotUser 是 web_users 行在 tg_bot 里的形态（列与 cedar
// models.WebUser 对齐；member_level/member_xp 列已删，features 的
// 等级口径恒按 xp=0 现算，不在此建模）。
type BotUser struct {
	ID                int64
	Username          string
	TelegramID        *int64
	IsStaff           bool
	IsActive          bool
	AdminRole         *string
	TokenVersion      int64
	ShowOnLeaderboard *bool
	ParentUserID      *int64
}

const webUserCols = `id, username, telegram_id, is_staff, is_active,
	admin_role, coalesce(token_version, 0), show_on_leaderboard, parent_user_id`

func scanBotUser(row pgx.Row) (*BotUser, error) {
	u := &BotUser{}
	var isStaff, isActive *bool
	err := row.Scan(&u.ID, &u.Username, &u.TelegramID, &isStaff,
		&isActive, &u.AdminRole, &u.TokenVersion,
		&u.ShowOnLeaderboard, &u.ParentUserID)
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
	return u, nil
}

// Resolve 对齐 identity.resolve：telegram_id 精确查一行。
func (b *Bot) Resolve(ctx context.Context, tgUserID int64) *BotUser {
	u, err := scanBotUser(b.Pool.QueryRow(ctx,
		`SELECT `+webUserCols+` FROM web_users WHERE telegram_id = $1`, tgUserID))
	if err != nil {
		return nil
	}
	return u
}

// UserByID 按站内 id 查一行（whois 面板目标、govlog 名字解析用）。
func (b *Bot) UserByID(ctx context.Context, id int64) *BotUser {
	u, err := scanBotUser(b.Pool.QueryRow(ctx,
		`SELECT `+webUserCols+` FROM web_users WHERE id = $1`, id))
	if err != nil {
		return nil
	}
	return u
}

// ---- store 口径（integrations.store） ----

// ReadCfg 对齐 store.read_value + 调用方 `or ""` 的合成口径：
// 无行回缺省、值 NULL 回空串、读失败回缺省（各调用方的 _cfg
// 助手都是这个形状：异常吞掉回缺省并记日志，此处统一在助手内
// 记 debug，调用点不再重复）。
func (b *Bot) ReadCfg(ctx context.Context, key, def string) string {
	v, err := b.Cfg.ReadValue(ctx, b.Pool, key, def)
	if err != nil {
		b.log().Debug("tg 配置直读失败", "key", key, "error", err)
		return def
	}
	return v
}

// GetCfg 对齐 store.get_value：带 env 摘面板开关叠加的读
// （bizcfg.ReadValueWithEnv；Python 侧另有 60 秒 TTL 缓存，
// Go 侧直读更新鲜，行为差异只在配置变更生效时延，登记 §16）。
func (b *Bot) GetCfg(ctx context.Context, key, def string) string {
	return b.Cfg.ReadValueWithEnv(ctx, b.Pool, key, def)
}

// WriteCfg 对齐 store.write_values（Python 侧不提交、由调用方
// commit；Go 侧单次调用即一个事务提交——提交点口径见包头注）。
func (b *Bot) WriteCfg(ctx context.Context, values map[string]string) {
	if _, err := b.Cfg.WriteValues(ctx, b.Pool, values); err != nil {
		b.log().Debug("tg 配置写入失败", "error", err)
	}
}

// ---- 时间口径 ----

// wallNow 对齐 Python datetime.now()：本地时区墙钟的无时区时间。
// 生产与对拍两侧都以进程 TZ 为本地时区（对拍 TZ=Asia/Shanghai）。
func wallNow() time.Time {
	return time.Now()
}

// nowShanghai 对齐 rankpush._now_shanghai：Asia/Shanghai 墙钟，
// 时区库不可用时回落本地时间。
func nowShanghai() time.Time {
	if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return time.Now().In(loc)
	}
	return time.Now()
}

// shanghaiLoc 返回 Asia/Shanghai 时区（不可用回 UTC 帧等价处理
// 由调用方决定；本仓运行环境 tzdata 恒在）。
func shanghaiLoc() *time.Location {
	if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return loc
	}
	return time.UTC
}

// ---- 文本口径 ----

var pyEscaper = strings.NewReplacer(
	"&", "&amp;",
	"<", "&lt;",
	">", "&gt;",
	`"`, "&quot;",
	"'", "&#x27;",
)

// esc 对齐 Python html.escape(str(value or ""))（quote=True）。
func escAny(v any) string {
	if v == nil {
		return ""
	}
	return pyEscaper.Replace(pyStr(v))
}

// pyStr 对齐 Python str() 在 tg_bot 消费点的形态：None→"None"
// 不会出现（调用点都先 or ""）；bool→"True"/"False"；整数十进制；
// 字符串原样。
func pyStr(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case float64:
		return strconv.FormatFloat(t, 'g', -1, 64)
	case json.Number:
		return t.String()
	case nil:
		return ""
	default:
		return ""
	}
}

// ---- update JSON map 取值助手 ----

// jMap 取子对象（非对象回 nil）。
func jMap(m map[string]any, key string) map[string]any {
	if m == nil {
		return nil
	}
	if v, ok := m[key].(map[string]any); ok {
		return v
	}
	return nil
}

// jStr 取字符串（非字符串回空串）。
func jStr(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

// jInt 取整数（JSON 数字 float64 / json.Number / 字符串数字）。
func jInt(m map[string]any, key string) (int64, bool) {
	if m == nil {
		return 0, false
	}
	switch v := m[key].(type) {
	case float64:
		return int64(v), true
	case json.Number:
		n, err := v.Int64()
		if err == nil {
			return n, true
		}
		f, err := v.Float64()
		if err == nil {
			return int64(f), true
		}
	case int64:
		return v, true
	case int:
		return int64(v), true
	}
	return 0, false
}

// jIntOr 取整数，缺失/异型回缺省。
func jIntOr(m map[string]any, key string, def int64) int64 {
	if n, ok := jInt(m, key); ok {
		return n
	}
	return def
}

// jHas 键是否存在且非 null。
func jHas(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	v, ok := m[key]
	return ok && v != nil
}

// decodeUpdate 把 getUpdates 的一条 update 解成 map（数字保
// json.Number，避免大 chat_id 精度丢失）。
func decodeUpdate(raw json.RawMessage) (map[string]any, error) {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	return m, nil
}

// escHTML 对齐 Python html.escape(s)（quote=True，字符串入参）。
func escHTML(s string) string { return pyEscaper.Replace(s) }
