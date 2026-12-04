// Package notify 是 cedar backend/notifications.py 的 Go 形态
// （第 6 步 S4）：多渠道通知中枢——站内信 / 邮件（SMTP 与
// seek.li 二选一）/ Telegram / Webhook 四类渠道 + 聚合发送面 +
// 管理事件与广播。渠道与发送口径逐字对齐 Python 现行实现；
// 收件人扇出走有界 goroutine 池（见 fanout.go），单次 Send 内的
// 渠道顺序与 Python 一致（历史行落库顺序可比）。
package notify

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
)

// Querier 抽象 pgxpool.Pool 与 pgx.Tx。
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Pusher 是 WebSocket 实时推送面（websocket.manager 的 Go 形态由
// 组合根注入；nil 时只落库不推送，与 Python 无连接时同结果）。
type Pusher interface {
	// SendNotification 对齐 websocket.send_notification。
	SendNotification(ctx context.Context, userID int64, notificationType, title, message string, data map[string]any)
	// OnlineUsers 对齐 manager.get_online_users。
	OnlineUsers(ctx context.Context) []int64
}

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
	Push Pusher

	// SeekLiBase / TGBase 是出站 API 根（对拍可覆盖到本地桩；
	// 缺省为 Python 常量原值）。
	SeekLiBase string
	TGBase     string

	mu       sync.Mutex
	channels map[string]channel
	loaded   bool
	fanout   *fanoutPool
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
		fanout:     newFanoutPool(8),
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

// ReloadChannels 对齐 reload_channels：站内信保留，其余按最新
// 配置重建。
func (s *Service) ReloadChannels(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.channels = map[string]channel{"in_app": inAppChannel{}}
	s.loadChannelsLocked(ctx)
	s.loaded = true
}

func (s *Service) channelsNow(ctx context.Context) map[string]channel {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loaded {
		s.channels = map[string]channel{"in_app": inAppChannel{}}
		s.loadChannelsLocked(ctx)
		s.loaded = true
	}
	return s.channels
}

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
// ["in_app"]；未知渠道记 warning 并回 false；返回 {渠道: 成功}。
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
		channels = []string{"in_app"}
	}
	messageType := o.MessageType
	if messageType == "" {
		messageType = "system"
	}
	loaded := s.channelsNow(ctx)
	results := map[string]bool{}
	for _, name := range channels {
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

// GetUnreadCount 对齐 get_unread_count。
func (s *Service) GetUnreadCount(ctx context.Context, userID int64) int64 {
	var n int64
	err := s.Pool.QueryRow(ctx,
		`SELECT count(*) FROM station_messages
		 WHERE to_user_id = $1 AND is_read = false`, userID).Scan(&n)
	if err != nil {
		return 0
	}
	return n
}

// MarkAsRead 对齐 mark_as_read：置已读 + 回推未读数。
func (s *Service) MarkAsRead(ctx context.Context, messageID, userID int64) bool {
	now := nowWall()
	tag, err := s.Pool.Exec(ctx,
		`UPDATE station_messages SET is_read = true, read_at = $3
		 WHERE id = $1 AND to_user_id = $2`, messageID, userID, now)
	if err != nil || tag.RowsAffected() == 0 {
		return false
	}
	if s.Push != nil {
		unread := s.GetUnreadCount(ctx, userID)
		s.Push.SendNotification(ctx, userID, "station.unread_count", "", "",
			map[string]any{"unread_count": unread})
	}
	return true
}

// MarkAllAsRead 对齐 user.py mark_all_read 的批量 UPDATE：
// 该用户全部未读置已读（read_at 同批时刻）+ 回推未读数 0。
// Python 侧 UPDATE 出错即 500、无静默吞错的本意；此处保持
// 「执行后无条件回推」的形态，错误只记日志（与本服务其余
// 写路径的 best-effort 口径一致）。
func (s *Service) MarkAllAsRead(ctx context.Context, userID int64) {
	now := nowWall()
	if _, err := s.Pool.Exec(ctx,
		`UPDATE station_messages SET is_read = true, read_at = $2
		 WHERE to_user_id = $1 AND is_read = false`, userID, now); err != nil {
		s.log().Warn("mark all as read failed", "user_id", userID, "error", err)
	}
	if s.Push != nil {
		s.Push.SendNotification(ctx, userID, "station.unread_count", "", "",
			map[string]any{"unread_count": int64(0)})
	}
}

// StationMessage 是 station_messages 行（get_messages 返回形态）。
type StationMessage struct {
	ID          int64
	FromUserID  *int64
	ToUserID    int64
	Title       string
	Content     string
	MessageType string
	RelatedID   *int64
	IsRead      bool
	ReadAt      *time.Time
	CreatedAt   time.Time
}

// GetMessages 对齐 get_messages（created_at desc，limit 缺省 50）。
func (s *Service) GetMessages(ctx context.Context, userID int64, limit int, unreadOnly bool) []StationMessage {
	if limit <= 0 {
		limit = 50
	}
	sql := `SELECT id, from_user_id, to_user_id, title, content,
		message_type, related_id, is_read, read_at, created_at
		FROM station_messages WHERE to_user_id = $1`
	if unreadOnly {
		sql += ` AND is_read = false`
	}
	sql += ` ORDER BY created_at DESC LIMIT $2`
	rows, err := s.Pool.Query(ctx, sql, userID, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []StationMessage
	for rows.Next() {
		var m StationMessage
		// message_type/is_read/created_at 可空口径：指针中转扫，
		// NULL 分别按空串/false/零值时间落值（R7 硬化）。
		var msgType *string
		var isRead *bool
		var createdAt *time.Time
		if err := rows.Scan(&m.ID, &m.FromUserID, &m.ToUserID, &m.Title,
			&m.Content, &msgType, &m.RelatedID, &isRead,
			&m.ReadAt, &createdAt); err != nil {
			continue
		}
		if msgType != nil {
			m.MessageType = *msgType
		}
		if isRead != nil {
			m.IsRead = *isRead
		}
		if createdAt != nil {
			m.CreatedAt = *createdAt
		}
		out = append(out, m)
	}
	return out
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
