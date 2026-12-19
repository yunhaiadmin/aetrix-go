// Package notify 是 cedar backend/notifications.py 的 Go 形态
// （第 6 步 S4）：多渠道通知中枢——邮件（SMTP 与 seek.li 二选一）/
// Telegram / Webhook 三类渠道 + 聚合发送面 + 管理事件。渠道与
// 发送口径对齐 Python 现行实现。
//
// 2026-12-19：站内信 in_app 通道整体退役（用户端站内消息入口早已
// 下线，station_messages 只有写入没有读取）。本包不再保留 in_app
// 渠道、未读数/已读/列表查询与 WS 推送；表结构不动，历史行保留。
// 缺省渠道收敛为 telegram；历史配置里残留的 in_app 视为已退役
// 渠道直接忽略，不再记 warning。
package notify

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
)

// Querier 是 dbx.Querier 的别名（批 13a 合一）。
type Querier = dbx.Querier

// nowWall 本地墙钟 naive 值（与 Python datetime.now() 同形态：
// 取进程本地时间的年月日时分秒，存入无时区列）。
func nowWall() time.Time {
	n := time.Now()
	return time.Date(n.Year(), n.Month(), n.Day(), n.Hour(), n.Minute(),
		n.Second(), n.Nanosecond(), time.UTC)
}

// truncRunes 对齐 Python 的 str[:n]（按 unicode 码点截断）。
func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// Service 是 NotificationService 的 Go 形态。
type Service struct {
	Pool *pgxpool.Pool
	Cfg  *bizcfg.Reader
	Log  *slog.Logger

	// SeekLiBase / TGBase 是出站 API 根（对拍可覆盖到本地桩；
	// 缺省为 Python 常量原值）。
	SeekLiBase string
	TGBase     string

	mu       sync.Mutex
	channels map[string]channel
	loaded   bool
}

// NewService 构造服务（渠道按 Python 口径在首次使用时从
// system_configs 加载；ReloadChannels 可强制重建）。
func NewService(pool *pgxpool.Pool, cfg *bizcfg.Reader, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{
		Pool:       pool,
		Cfg:        cfg,
		Log:        log,
		SeekLiBase: "https://seek.li/openapi/v1",
		TGBase:     "https://api.telegram.org",
	}
}

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// channel 是渠道内口：send 返回是否成功（失败原因由渠道自己
// 落历史行/记日志，与 Python 各 Channel.send 同口径）。
type channel interface {
	Name() string
	Send(ctx context.Context, s *Service, userID int64, title, content string, o sendOpts) bool
}

type sendOpts struct {
	messageType string
	relatedID   *int64
	fromUserID  *int64
	data        map[string]any
}

// ReloadChannels 对齐 reload_channels：按最新配置重建渠道表
// （in_app 已退役，不在此登记）。
func (s *Service) ReloadChannels(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.channels = map[string]channel{}
	s.loadChannelsLocked(ctx)
	s.loaded = true
}

func (s *Service) channelsNow(ctx context.Context) map[string]channel {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loaded {
		s.channels = map[string]channel{}
		s.loadChannelsLocked(ctx)
		s.loaded = true
	}
	return s.channels
}

// RetiredChannel 报告渠道名是否为已退役渠道。in_app（站内信）随
// 用户端收件箱下线于 2026-12-19 退役：存量配置/规则里的这个名字
// 由调用方剔除，Send 也不为它记 warning。
func RetiredChannel(name string) bool { return name == "in_app" }

// ChannelNames 当前已加载渠道名（new_media_notify 的渠道有效性
// 过滤用）。
func (s *Service) ChannelNames(ctx context.Context) map[string]bool {
	out := map[string]bool{}
	for k := range s.channelsNow(ctx) {
		out[k] = true
	}
	return out
}

// TelegramChannel 返回已加载的 telegram 渠道（未加载回 nil）。
func (s *Service) TelegramChannel(ctx context.Context) *TelegramChannel {
	ch, ok := s.channelsNow(ctx)["telegram"]
	if !ok {
		return nil
	}
	if tc, ok := ch.(*TelegramChannel); ok {
		return tc
	}
	return nil
}

// configByPrefix 对齐 Python 的 key LIKE 'prefix%' 全量读取：
// 行存在即入表（值 NULL 按空串，与 Python dict 里 None 在各
// 消费点的 or 兜底同结果）。
func (s *Service) configByPrefix(ctx context.Context, prefix string) map[string]string {
	out := map[string]string{}
	rows, err := s.Pool.Query(ctx,
		`SELECT key, value FROM system_configs WHERE key LIKE $1`, prefix+"%")
	if err != nil {
		s.log().Error("加载通知渠道配置失败", "error", err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var v *string
		if err := rows.Scan(&k, &v); err != nil {
			continue
		}
		val := ""
		if v != nil {
			val = *v
		}
		out[k] = val
	}
	return out
}

func (s *Service) configExact(ctx context.Context, key string) (string, bool) {
	var v *string
	err := s.Pool.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = $1`, key).Scan(&v)
	if err != nil || v == nil {
		if err == nil {
			return "", true
		}
		return "", false
	}
	return *v, true
}

// loadChannelsLocked 对齐 _load_channels_from_config。
func (s *Service) loadChannelsLocked(ctx context.Context) {
	// 邮件配置（email_% 前缀）。
	emailConfig := s.configByPrefix(ctx, "email_")
	if emailConfig["email_enabled"] == "true" {
		provider := strings.ToLower(strings.TrimSpace(orDefault(emailConfig["email_provider"], "smtp")))
		if provider == "seekli" {
			seekli := s.configByPrefix(ctx, "seekli_")
			for k, v := range s.configExactMap(ctx, []string{"seekli_api_key", "seekli_mailbox_id"}) {
				seekli[k] = v
			}
			mailboxID := int64(82449)
			if raw := strings.TrimSpace(seekli["seekli_mailbox_id"]); raw != "" {
				if n, ok := pyIntStrict(raw); ok {
					mailboxID = n
				} else {
					mailboxID = 0
				}
			}
			s.channels["email"] = &SeekLiMailChannel{
				APIKey:    strings.TrimSpace(seekli["seekli_api_key"]),
				MailboxID: mailboxID,
				Base:      s.SeekLiBase,
			}
			s.log().Info("邮件通知渠道已启用（seek.li）")
		} else {
			port := int64(587)
			if raw, ok := emailConfig["email_smtp_port"]; ok {
				if n, ok2 := pyIntStrict(strings.TrimSpace(raw)); ok2 {
					port = n
				} else {
					// Python: int(...) 抛 ValueError → 整个配置加载
					// 进 except，渠道保持已加载部分。与之对齐：
					// 本次加载到此为止（_config_loaded 仍置位，
					// Python 是异常后 finally 关会话、loaded 标志
					// 未置——下次构造新 Service 才重试；Go 单例
					// 口径下以 ReloadChannels 为重试点，差异登记
					// 于 business-spec §16）。
					s.log().Error("加载通知渠道配置失败", "error", "email_smtp_port invalid")
					return
				}
			}
			s.channels["email"] = &EmailChannel{
				SMTPHost:     emailConfig["email_smtp_host"],
				SMTPPort:     port,
				SMTPUser:     emailConfig["email_smtp_user"],
				SMTPPassword: emailConfig["email_smtp_password"],
				FromName:     emailConfig["email_from_name"],
				FromEmail:    emailConfig["email_from_email"],
			}
			s.log().Info("邮件通知渠道已启用")
		}
	}

	// Telegram 配置（telegram_% 前缀）。
	tgConfig := s.configByPrefix(ctx, "telegram_")
	if tgConfig["telegram_bot_token"] != "" {
		tc := &TelegramChannel{
			BotToken: tgConfig["telegram_bot_token"],
			Base:     s.TGBase,
		}
		tc.AttachService(s)
		s.channels["telegram"] = tc
		s.log().Info("Telegram 通知渠道已启用")
	}

	// Webhook 渠道。
	if urlVal, ok := s.configExact(ctx, "webhook_alert_url"); ok {
		urlVal = strings.TrimSpace(urlVal)
		if urlVal != "" {
			secretVal, _ := s.configExact(ctx, "webhook_alert_secret")
			s.channels["webhook"] = NewWebhookChannel(urlVal, secretVal, s.log())
			s.log().Info("webhook 通知渠道已启用")
		}
	}
}

func (s *Service) configExactMap(ctx context.Context, keys []string) map[string]string {
	out := map[string]string{}
	for _, k := range keys {
		if v, ok := s.configExact(ctx, k); ok {
			out[k] = v
		}
	}
	return out
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// pyIntStrict 对齐 Python int(str)：允许首尾空白与正负号，
// 其余形态非法。
func pyIntStrict(raw string) (int64, bool) {
	t := strings.TrimSpace(raw)
	if t == "" {
		return 0, false
	}
	neg := false
	if t[0] == '+' || t[0] == '-' {
		neg = t[0] == '-'
		t = t[1:]
	}
	if t == "" {
		return 0, false
	}
	var n int64
	for _, c := range t {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int64(c-'0')
	}
	if neg {
		n = -n
	}
	return n, true
}

// SendOptions 是 Service.Send 的入参（对齐 Python 关键字参数）。
type SendOptions struct {
	Channels    []string
	MessageType string
	RelatedID   *int64
	FromUserID  *int64
	Data        map[string]any
}

// Send 对齐 NotificationService.send：channels 为 nil 时默认
// ["telegram"]（实际在用的用户触达渠道）；已退役的 in_app 直接
// 忽略；未知渠道记 warning 并回 false；返回 {渠道: 成功}。
// SendRichToChat 直调 TelegramChannel.send_rich（chat_id 形态，
// 与 Python 渠道级方法同面）：渠道未配置回
// (false, "Telegram 通知未配置")。
func (s *Service) SendRichToChat(ctx context.Context, chatID int64, text string, photos []string, title string) (bool, string) {
	loaded := s.channelsNow(ctx)
	ch, ok := loaded["telegram"]
	if !ok {
		return false, "Telegram 通知未配置"
	}
	tc, ok := ch.(*TelegramChannel)
	if !ok {
		return false, "Telegram 通知未配置"
	}
	return tc.SendRich(ctx, chatID, text, photos, title)
}

// DeliverEmail 直调 EmailChannel._deliver（SMTP 投递本体，不经
// 用户查表）：渠道未配置回 (false, "邮件渠道未配置")。
func (s *Service) DeliverEmail(ctx context.Context, to, title, content string) (bool, string) {
	loaded := s.channelsNow(ctx)
	ch, ok := loaded["email"]
	if !ok {
		return false, "邮件渠道未配置"
	}
	ec, ok := ch.(*EmailChannel)
	if !ok {
		return false, "邮件渠道未配置"
	}
	return ec.Deliver(ctx, to, title, content)
}

func (s *Service) Send(ctx context.Context, userID int64, title, content string, o SendOptions) map[string]bool {
	channels := o.Channels
	if channels == nil {
		channels = []string{"telegram"}
	}
	messageType := o.MessageType
	if messageType == "" {
		messageType = "system"
	}
	loaded := s.channelsNow(ctx)
	results := map[string]bool{}
	for _, name := range channels {
		if RetiredChannel(name) {
			continue
		}
		ch, ok := loaded[name]
		if !ok {
			s.log().Warn("通知渠道不存在", "channel", name)
			results[name] = false
			continue
		}
		opts := sendOpts{
			messageType: messageType,
			relatedID:   o.RelatedID,
			fromUserID:  o.FromUserID,
			data:        o.Data,
		}
		results[name] = ch.Send(ctx, s, userID, title, content, opts)
	}
	return results
}

// GoAsync 以脱离请求取消的上下文后台派发一次 Send（best-effort）。
// 用于把原本同步落站内信、现改走外部 HTTP 渠道（Telegram 等）的通知
// 移出请求关键路径，避免外部接口超时拖慢登录/支付回调等前台请求。
func (s *Service) GoAsync(ctx context.Context, userID int64, title, content string, o SendOptions) {
	bctx := context.WithoutCancel(ctx)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				s.log().Warn("异步通知发送异常", "user_id", userID, "panic", r)
			}
		}()
		s.Send(bctx, userID, title, content, o)
	}()
}

// recordHistory 写一条 notification_history（各渠道共用；
// sent 时才填 sent_at，error 为空存 NULL）。
func (s *Service) recordHistory(ctx context.Context, q Querier, notificationType, target, title, content string, ok bool, errText string) {
	if q == nil {
		q = s.Pool
	}
	var sentAt *time.Time
	if ok {
		n := nowWall()
		sentAt = &n
	}
	var errArg any
	if errText != "" {
		errArg = errText
	}
	_, err := q.Exec(ctx,
		`INSERT INTO notification_history
			(notification_type, target, title, content, status, error_message, created_at, sent_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		notificationType, target, title, content,
		map[bool]string{true: "sent", false: "failed"}[ok],
		errArg, nowWall(), sentAt)
	if err != nil {
		s.log().Warn("通知历史记录失败", "error", err)
	}
}
