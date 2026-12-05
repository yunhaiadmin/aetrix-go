package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
)

// ---------------- InAppChannel（E7 站内信） ----------------

type inAppChannel struct{}

func (inAppChannel) Name() string { return "in_app" }

// Send 对齐 InAppChannel.send：落 station_messages + WS 推送。
func (inAppChannel) Send(ctx context.Context, s *Service, userID int64, title, content string, o sendOpts) bool {
	var id int64
	err := s.Pool.QueryRow(ctx,
		`INSERT INTO station_messages
			(from_user_id, to_user_id, title, content, message_type, related_id, is_read, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, false, $7) RETURNING id`,
		o.fromUserID, userID, title, content, o.messageType, o.relatedID, nowWall()).Scan(&id)
	if err != nil {
		s.log().Error("发送站内消息失败", "error", err)
		return false
	}
	if s.Push != nil {
		s.Push.SendNotification(ctx, userID, "station."+o.messageType, title, content,
			map[string]any{
				"message_id":   id,
				"message_type": o.messageType,
				"related_id":   o.relatedID,
			})
	}
	s.log().Info("站内消息已发送", "user_id", userID, "title", title)
	return true
}

// ---------------- EmailChannel（SMTP） ----------------

// EmailChannel 对齐 notifications.EmailChannel。
type EmailChannel struct {
	SMTPHost     string
	SMTPPort     int64
	SMTPUser     string
	SMTPPassword string
	FromName     string // 构造时已 strip
	FromEmail    string
}

func (c *EmailChannel) Name() string { return "email" }

// Enabled 对齐 enabled = bool(smtp_host and smtp_user)。
func (c *EmailChannel) Enabled() bool { return c.SMTPHost != "" && c.SMTPUser != "" }

func (c *EmailChannel) Send(ctx context.Context, s *Service, userID int64, title, content string, o sendOpts) bool {
	if !c.Enabled() {
		s.log().Warn("邮件通知未配置，跳过发送")
		return false
	}
	email, found, err := userEmail(ctx, s.Pool, userID)
	if err != nil {
		s.log().Error("发送邮件失败", "error", err)
		return false
	}
	if !found || email == "" {
		s.log().Warn("用户没有邮箱地址", "user_id", userID)
		return false
	}
	ok, errText := c.Deliver(ctx, email, title, content)
	s.recordHistory(ctx, nil, "email", email, title, content, ok, errText)
	if ok {
		s.log().Info("邮件已发送", "user_id", userID, "title", title)
	} else {
		s.log().Error("邮件发送失败", "user_id", userID, "error", errText)
	}
	return ok
}

// userEmail 查 web_users.email（用户不存在回 found=false）。
func userEmail(ctx context.Context, q Querier, userID int64) (string, bool, error) {
	var email *string
	err := q.QueryRow(ctx, `SELECT email FROM web_users WHERE id = $1`, userID).Scan(&email)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, nil
		}
		return "", false, err
	}
	if email == nil {
		return "", true, nil
	}
	return *email, true, nil
}

// ---------------- SeekLiMailChannel（E6） ----------------

// SeekLiDailyLimit 对齐 SEEKLI_DAILY_LIMIT（账号侧每日硬限）。
const SeekLiDailyLimit = 100

// SeekLiMailChannel 对齐 notifications.SeekLiMailChannel。
type SeekLiMailChannel struct {
	APIKey    string // 构造时已 strip
	MailboxID int64
	Base      string // API 根（缺省 https://seek.li/openapi/v1）
	// HTTPClient 可注入（对拍/测试用）；nil 用默认 15 秒超时。
	HTTPClient *http.Client
}

func (c *SeekLiMailChannel) Name() string { return "email" }

// Enabled 对齐 enabled = bool(api_key and mailbox_id > 0)。
func (c *SeekLiMailChannel) Enabled() bool { return c.APIKey != "" && c.MailboxID > 0 }

func (c *SeekLiMailChannel) base() string {
	if c.Base != "" {
		return c.Base
	}
	return "https://seek.li/openapi/v1"
}

func (c *SeekLiMailChannel) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: 15 * time.Second}
}

// SentToday 对齐 _sent_today：当日（本地零点起）notification_type
// =email 且 status=sent 的历史行数。
func (c *SeekLiMailChannel) SentToday(ctx context.Context, q Querier) int64 {
	now := time.Now()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	var n int64
	err := q.QueryRow(ctx,
		`SELECT count(*) FROM notification_history
		 WHERE notification_type = 'email' AND status = 'sent' AND sent_at >= $1`,
		dayStart).Scan(&n)
	if err != nil {
		return 0
	}
	return n
}

func (c *SeekLiMailChannel) Send(ctx context.Context, s *Service, userID int64, title, content string, o sendOpts) bool {
	if !c.Enabled() {
		s.log().Warn("seek.li 邮件通知未配置，跳过发送")
		return false
	}
	email, found, err := userEmail(ctx, s.Pool, userID)
	if err != nil {
		s.log().Error("发送邮件失败", "error", err)
		return false
	}
	if !found || email == "" {
		s.log().Warn("用户没有邮箱地址", "user_id", userID)
		return false
	}
	// 每日上限硬闸：动手前先按当日已发计数拦截，超限如实记
	// failed 并写明原因，不静默（2026-11-25 事故口径）。
	if c.SentToday(ctx, s.Pool) >= SeekLiDailyLimit {
		errText := fmt.Sprintf("seek.li 每日发送上限 %d 封已达，今日不再发送", SeekLiDailyLimit)
		s.log().Error("邮件发送失败", "user_id", userID, "error", errText)
		s.recordHistory(ctx, nil, "email", email, title, content, false, errText)
		return false
	}
	ok, errText := c.Deliver(ctx, email, title, content)
	s.recordHistory(ctx, nil, "email", email, title, content, ok, errText)
	if ok {
		s.log().Info("邮件已发送", "user_id", userID, "title", title)
	} else {
		s.log().Error("邮件发送失败", "user_id", userID, "error", errText)
	}
	return ok
}

// Deliver 对齐 _deliver：to 必须是单个地址字符串（传数组会被
// seek.li 400 拒绝——2026-11-25 事故口径，绝不改回数组）。
func (c *SeekLiMailChannel) Deliver(ctx context.Context, to, title, content string) (bool, string) {
	bodyHTML := "<div>" + strings.ReplaceAll(pyHTMLEscape(content), "\n", "<br>") + "</div>"
	payload := orderedJSON{
		{"mailboxId", c.MailboxID},
		{"to", to},
		{"subject", title},
		{"bodyText", content},
		{"bodyHtml", bodyHTML},
	}
	raw, err := payload.Marshal()
	if err != nil {
		return false, fmt.Sprintf("TypeError: %v", err)
	}
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost,
		c.base()+"/send", bytes.NewReader(raw))
	if err != nil {
		return false, fmt.Sprintf("TypeError: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return false, fmt.Sprintf("%T: %v", err, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		text, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return false, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, truncRunes(string(text), 200))
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return true, ""
}

// ListMailboxes 对齐 list_mailboxes。
func (c *SeekLiMailChannel) ListMailboxes(ctx context.Context) (bool, any) {
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet,
		c.base()+"/mailboxes", nil)
	if err != nil {
		return false, fmt.Sprintf("TypeError: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return false, fmt.Sprintf("%T: %v", err, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != 200 {
		return false, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, truncRunes(string(body), 200))
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return false, fmt.Sprintf("JSONDecodeError: %v", err)
	}
	data, _ := parsed["data"].([]any)
	if data == nil {
		data = []any{}
	}
	return true, data
}

// pyHTMLEscape 对齐 Python html.escape（quote=True）。
func pyHTMLEscape(s string) string {
	r := strings.NewReplacer(
		"&", "&amp;", "<", "&lt;", ">", "&gt;", "\"", "&quot;", "'", "&#x27;",
	)
	return r.Replace(s)
}

// ---------------- TelegramChannel（E2） ----------------

// MaxMediaGroup / MaxCaptionLen 对齐 notifications 常量。
const (
	MaxMediaGroup = 10
	MaxCaptionLen = 1024
)

var unclosedTagTail = regexp.MustCompile(`<[^>]*$`)

// TruncateCaption 对齐 _truncate_caption：安全截断 HTML caption。
func TruncateCaption(text string, limit int) string {
	if limit <= 0 {
		limit = MaxCaptionLen
	}
	if len([]rune(text)) <= limit {
		return text
	}
	cutLen := limit - 8
	if cutLen < 0 {
		cutLen = 0
	}
	cut := string([]rune(text)[:cutLen])
	cut = unclosedTagTail.ReplaceAllString(cut, "")
	for _, tag := range []string{"b", "i"} {
		if strings.Count(cut, "<"+tag+">") > strings.Count(cut, "</"+tag+">") {
			cut += "</" + tag + ">"
		}
	}
	return cut
}

// TelegramChannel 对齐 notifications.TelegramChannel。
type TelegramChannel struct {
	BotToken string
	Base     string // 缺省 https://api.telegram.org
	// HTTPClient 可注入；nil 用默认（_deliver 15 秒 / _api 20 秒
	// 两档在调用点以 context 超时区分，客户端本身不设总超时）。
	HTTPClient *http.Client
	// History 是 send_rich 的历史落库点（组合根注入；nil 时用
	// Service 的池——经 AttachService 绑定）。
	svc *Service
}

func (c *TelegramChannel) Name() string { return "telegram" }

// Enabled 对齐 enabled = bool(bot_token)。
func (c *TelegramChannel) Enabled() bool { return c.BotToken != "" }

// AttachService 绑定历史落库用的服务（Service 加载渠道时调用）。
func (c *TelegramChannel) AttachService(s *Service) { c.svc = s }

func (c *TelegramChannel) base() string {
	if c.Base != "" {
		return c.Base
	}
	return "https://api.telegram.org"
}

func (c *TelegramChannel) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return http.DefaultClient
}

func (c *TelegramChannel) Send(ctx context.Context, s *Service, userID int64, title, content string, o sendOpts) bool {
	if !c.Enabled() {
		s.log().Warn("Telegram 通知未配置，跳过发送")
		return false
	}
	var tgID *int64
	err := s.Pool.QueryRow(ctx,
		`SELECT telegram_id FROM web_users WHERE id = $1`, userID).Scan(&tgID)
	if err != nil {
		s.log().Error("发送 Telegram 消息失败", "error", err)
		return false
	}
	if tgID == nil {
		s.log().Warn("用户没有关联 Telegram 账号", "user_id", userID)
		return false
	}
	ok, errText := c.Deliver(ctx, *tgID, title, content)
	s.recordHistory(ctx, nil, "telegram", fmt.Sprintf("%d", *tgID), title, content, ok, errText)
	if ok {
		s.log().Info("Telegram 消息已发送", "user_id", userID)
	} else {
		s.log().Error("Telegram 消息发送失败", "user_id", userID, "error", errText)
	}
	return ok
}

// Deliver 对齐 _deliver：sendMessage，text=「*title*\n\ncontent」，
// parse_mode=Markdown；非 200 回 HTTP 错误原文。
func (c *TelegramChannel) Deliver(ctx context.Context, chatID int64, title, content string) (bool, string) {
	payload := orderedJSON{
		{"chat_id", chatID},
		{"text", "*" + title + "*\n\n" + content},
		{"parse_mode", "Markdown"},
	}
	return c.postJSON(ctx, "sendMessage", payload, 15*time.Second, false)
}

// api 对齐 _api：timeout 20，非 200 同式；200 但 ok=false 回
// 「API error: {body 前 200}」。
func (c *TelegramChannel) api(ctx context.Context, method string, payload orderedJSON) (bool, string) {
	return c.postJSON(ctx, method, payload, 20*time.Second, true)
}

func (c *TelegramChannel) postJSON(ctx context.Context, method string, payload orderedJSON, timeout time.Duration, checkOK bool) (bool, string) {
	raw, err := payload.Marshal()
	if err != nil {
		return false, fmt.Sprintf("TypeError: %v", err)
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost,
		fmt.Sprintf("%s/bot%s/%s", c.base(), c.BotToken, method), bytes.NewReader(raw))
	if err != nil {
		return false, httpx.RedactBotToken(fmt.Sprintf("TypeError: %v", err))
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		// errText 先脱敏（L-069）：网络错误原样含 token URL，该串进
		// 日志（Telegram 消息发送失败）与通知历史落库。
		return false, httpx.RedactBotToken(fmt.Sprintf("%T: %v", err, err))
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != 200 {
		return false, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, truncRunes(string(body), 200))
	}
	if checkOK {
		var parsed map[string]any
		if err := json.Unmarshal(body, &parsed); err != nil {
			return false, fmt.Sprintf("JSONDecodeError: %v", err)
		}
		if ok, _ := parsed["ok"].(bool); !ok {
			return false, fmt.Sprintf("API error: %s", truncRunes(string(body), 200))
		}
	}
	return true, ""
}

// SendRich 对齐 send_rich：无图 sendMessage / 1 图 sendPhoto /
// 2–10 图 sendMediaGroup（caption 只挂第一张）；发图失败降级
// 纯文本；结果写一条历史（content 截 2000）。
func (c *TelegramChannel) SendRich(ctx context.Context, chatID int64, text string, photos []string, title string) (bool, string) {
	if title == "" {
		title = "通知"
	}
	if !c.Enabled() {
		return false, "Telegram 通知未配置"
	}
	filtered := make([]string, 0, len(photos))
	for _, p := range photos {
		if p != "" {
			filtered = append(filtered, p)
		}
	}
	if len(filtered) > MaxMediaGroup {
		filtered = filtered[:MaxMediaGroup]
	}
	var ok bool
	var errText string
	switch {
	case len(filtered) == 0:
		ok, errText = c.api(ctx, "sendMessage", orderedJSON{
			{"chat_id", chatID}, {"text", text}, {"parse_mode", "HTML"},
		})
	case len(filtered) == 1:
		ok, errText = c.api(ctx, "sendPhoto", orderedJSON{
			{"chat_id", chatID}, {"photo", filtered[0]},
			{"caption", TruncateCaption(text, MaxCaptionLen)}, {"parse_mode", "HTML"},
		})
		if !ok {
			c.logWarn("sendPhoto 失败，降级为纯文本", errText)
			ok, errText = c.api(ctx, "sendMessage", orderedJSON{
				{"chat_id", chatID}, {"text", text}, {"parse_mode", "HTML"},
			})
		}
	default:
		media := make([]any, 0, len(filtered))
		for i, u := range filtered {
			item := orderedJSON{{"type", "photo"}, {"media", u}}
			if i == 0 {
				item = append(item, jsonPair{"caption", TruncateCaption(text, MaxCaptionLen)},
					jsonPair{"parse_mode", "HTML"})
			}
			media = append(media, item)
		}
		ok, errText = c.api(ctx, "sendMediaGroup", orderedJSON{
			{"chat_id", chatID}, {"media", media},
		})
		if !ok {
			c.logWarn("sendMediaGroup 失败，降级为纯文本", errText)
			ok, errText = c.api(ctx, "sendMessage", orderedJSON{
				{"chat_id", chatID}, {"text", text}, {"parse_mode", "HTML"},
			})
		}
	}
	if c.svc != nil {
		c.svc.recordHistory(ctx, nil, "telegram", fmt.Sprintf("%d", chatID),
			title, truncRunes(text, 2000), ok, errText)
	}
	return ok, errText
}

func (c *TelegramChannel) logWarn(msg, errText string) {
	if c.svc != nil {
		c.svc.log().Warn(msg, "error", errText)
	}
}

// ---------------- WebhookChannel ----------------

// WebhookChannel 对齐 notifications.WebhookChannel（含 SSRF 守卫）。
type WebhookChannel struct {
	URL     string
	Secret  string
	Timeout int // 秒，缺省 10
	Enabled bool
	// HTTPClient 可注入；nil 用默认。
	HTTPClient *http.Client
}

// NewWebhookChannel 对齐构造口径：url 空 → 未启用；不安全 →
// 记 warning 并禁用。
func NewWebhookChannel(rawURL, secret string, log interface {
	Warn(msg string, args ...any)
}) *WebhookChannel {
	c := &WebhookChannel{
		URL:     strings.TrimSpace(rawURL),
		Secret:  strings.TrimSpace(secret),
		Timeout: 10,
	}
	c.Enabled = c.URL != ""
	if c.Enabled && !IsSafeWebhookURL(c.URL) {
		if log != nil {
			log.Warn("webhook URL 不安全（疑似内网/保留地址），已禁用该渠道", "url", c.URL)
		}
		c.Enabled = false
	}
	return c
}

func (c *WebhookChannel) Name() string { return "webhook" }

// IsSafeWebhookURL 对齐 _is_safe_url。
func IsSafeWebhookURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return false
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return true // 普通公网域名放行
	}
	if ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalMulticast() ||
		ip.IsLinkLocalUnicast() || ip.IsMulticast() || ip.IsUnspecified() ||
		isReservedIP(ip) {
		return false
	}
	return true
}

// isReservedIP 对齐 Python ipaddress 的 is_private/is_reserved
// 在 Go net.IP 未覆盖的段：240.0.0.0/4（保留）、文档示例段
// 192.0.2.0/24、198.51.100.0/24、203.0.113.0/24 与基准测试段
// 198.18.0.0/15（Python is_private 含以上全部）。
func isReservedIP(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	switch {
	case ip4[0] >= 240:
		return true
	case ip4[0] == 192 && ip4[1] == 0 && ip4[2] == 2:
		return true
	case ip4[0] == 198 && ip4[1] == 51 && ip4[2] == 100:
		return true
	case ip4[0] == 203 && ip4[1] == 0 && ip4[2] == 113:
		return true
	case ip4[0] == 198 && (ip4[1] == 18 || ip4[1] == 19):
		return true
	}
	return false
}

func (c *WebhookChannel) Send(ctx context.Context, s *Service, userID int64, title, content string, o sendOpts) bool {
	if !c.Enabled {
		s.log().Warn("webhook 通知未配置 URL，跳过发送")
		return false
	}
	data := o.data
	if data == nil {
		data = map[string]any{}
	}
	payload := orderedJSON{
		{"title", title},
		{"content", content},
		{"user_id", userID},
		{"data", data},
		{"ts", time.Now().Unix()},
		{"source", "aetrix"},
	}
	body, err := payload.Marshal()
	if err != nil {
		s.log().Error("webhook 发送异常", "error", err)
		return false
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 10
	}
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.URL, bytes.NewReader(body))
	if err != nil {
		s.log().Error("webhook 发送异常", "error", err)
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Secret != "" {
		mac := hmac.New(sha256.New, []byte(c.Secret))
		mac.Write(body)
		req.Header.Set("X-Signature", hex.EncodeToString(mac.Sum(nil)))
	}
	client := c.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		s.log().Error("webhook 发送异常", "error", err)
		return false
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		s.log().Error("webhook 发送失败", "status", resp.StatusCode,
			"body", truncRunes(string(respBody), 200))
		return false
	}
	s.log().Info("webhook 通知已发送", "title", title)
	return true
}

// ---------------- 有序 JSON（对齐 Python dict 插入序） ----------------

// jsonPair 是有序 JSON 的一个键值对。
type jsonPair struct {
	Key string
	Val any
}

// orderedJSON 按插入序序列化（Python json.dumps 的 dict 序 +
// ensure_ascii=False + 默认分隔符形态由 Marshal 给出）。
type orderedJSON []jsonPair

// Marshal 序列化为 JSON 字节（键序即插入序）。
func (o orderedJSON) Marshal() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, p := range o {
		if i > 0 {
			buf.WriteString(", ")
		}
		kb, err := marshalJSONValue(p.Key)
		if err != nil {
			return nil, err
		}
		buf.Write(kb)
		buf.WriteString(": ")
		vb, err := marshalJSONValue(p.Val)
		if err != nil {
			return nil, err
		}
		buf.Write(vb)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// marshalJSONValue 序列化单个值：orderedJSON 递归；其余走
// encoding/json（ensure_ascii=False 等价：Go 默认不转义非 ASCII，
// 但会转义 < > & —— 用 Encoder 关 HTML 转义对齐 Python）。
func marshalJSONValue(v any) ([]byte, error) {
	switch t := v.(type) {
	case orderedJSON:
		return t.Marshal()
	case []any:
		var buf bytes.Buffer
		buf.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				buf.WriteString(", ")
			}
			b, err := marshalJSONValue(e)
			if err != nil {
				return nil, err
			}
			buf.Write(b)
		}
		buf.WriteByte(']')
		return buf.Bytes(), nil
	default:
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(v); err != nil {
			return nil, err
		}
		return bytes.TrimRight(buf.Bytes(), "\n"), nil
	}
}
