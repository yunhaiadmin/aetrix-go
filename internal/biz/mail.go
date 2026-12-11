package biz

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// 本文件移植 integrations/mail.py 的 build_channel 与
// notifications.py 的 EmailChannel._deliver /
// SeekLiMailChannel._deliver（S2 只需要「按地址直投」这条路径；
// 通知服务的 send() 历史记录与每日上限属 S4，不在此）。

var mailConfigKeys = []string{
	"email_enabled", "email_provider", "email_smtp_host", "email_smtp_port",
	"email_smtp_user", "email_smtp_password", "email_from_name",
	"email_from_email", "seekli_api_key", "seekli_mailbox_id",
}

func (s *Server) loadMailConfig(ctx context.Context) map[string]string {
	cfg := make(map[string]string, len(mailConfigKeys))
	for _, k := range mailConfigKeys {
		cfg[k] = s.cfg.GetString(ctx, k, "")
	}
	return cfg
}

func mailProvider(cfg map[string]string) string {
	p := strings.TrimSpace(cfg["email_provider"])
	if p == "" {
		p = "smtp"
	}
	return strings.ToLower(p)
}

// seekliMailboxID 对齐 mail._mailbox_id：空 → 82449；非法 → 0。
func seekliMailboxID(cfg map[string]string) int64 {
	text := strings.TrimSpace(cfg["seekli_mailbox_id"])
	if text == "" {
		return 82449
	}
	n, ok := webauth.PyIntFromString(text)
	if !ok {
		return 0
	}
	return n
}

type mailChannel interface {
	deliver(ctx context.Context, to, title, content string) (bool, string)
}

// buildMailChannel 对齐 mail.build_channel：未启用/配置不全 → nil。
func (s *Server) buildMailChannel(ctx context.Context) mailChannel {
	cfg := s.loadMailConfig(ctx)
	if strings.ToLower(cfg["email_enabled"]) != "true" {
		return nil
	}
	if mailProvider(cfg) == "seekli" {
		apiKey := strings.TrimSpace(cfg["seekli_api_key"])
		mailboxID := seekliMailboxID(cfg)
		if apiKey == "" || mailboxID <= 0 {
			return nil
		}
		return &seekliChannel{apiKey: apiKey, mailboxID: mailboxID}
	}
	if cfg["email_smtp_host"] == "" || cfg["email_smtp_user"] == "" {
		return nil
	}
	port := int64(587)
	if p, ok := webauth.PyIntFromString(strings.TrimSpace(cfg["email_smtp_port"])); ok {
		port = p
	} else if strings.TrimSpace(cfg["email_smtp_port"]) != "" {
		// Python: int(cfg or 587) 抛 ValueError → 回 587；
		// 空串走 or 587。两路同为 587。
		port = 587
	}
	return &smtpChannel{
		host: cfg["email_smtp_host"], port: port,
		user: cfg["email_smtp_user"], password: cfg["email_smtp_password"],
		fromName: strings.TrimSpace(cfg["email_from_name"]),
		fromMail: strings.TrimSpace(cfg["email_from_email"]),
	}
}

// deliverEmail 对齐 emby_portal._deliver_email：渠道为 nil 或
// 投递失败 → false。失败时记一条 Warn 日志（渠道＋脱敏原因，
// 不记收件地址全文、不记密钥），否则发信失败悄悄丢弃、成功事件
// 还会谎报（查因：90 天 59 次申请 0 成功不是邮件链路坏了）。
func (s *Server) deliverEmail(ctx context.Context, to, title, content string) bool {
	ch := s.buildMailChannel(ctx)
	if ch == nil {
		s.log.Warn("deliverEmail failed", "channel", "none", "reason", "mail channel not configured")
		return false
	}
	ok, reason := ch.deliver(ctx, to, title, content)
	if !ok {
		if to != "" {
			// 失败原因理论上不含地址，但 SMTP 服务端报错可能回显收件人：
			// 先把收件地址原文替换掉，日志里不留邮箱全文。
			reason = strings.ReplaceAll(reason, to, "[redacted]")
		}
		s.log.Warn("deliverEmail failed", "channel", mailChannelName(ch), "reason", truncRunes(reason, 200))
	}
	return ok
}

// mailChannelName 仅用于日志：不含任何凭据与地址。
func mailChannelName(ch mailChannel) string {
	switch ch.(type) {
	case *seekliChannel:
		return "seekli"
	case *smtpChannel:
		return "smtp"
	default:
		return "unknown"
	}
}

// ---- SMTP 渠道 ----

type smtpChannel struct {
	host     string
	port     int64
	user     string
	password string
	fromName string
	fromMail string
}

func headerEncode(s string) string {
	// Python email 包对非 ASCII 头值走 RFC 2047（utf-8）。
	for _, c := range s {
		if c > 127 {
			return mime.BEncoding.Encode("utf-8", s)
		}
	}
	return s
}

func (c *smtpChannel) deliver(_ context.Context, to, title, content string) (bool, string) {
	sender := c.fromMail
	if sender == "" {
		sender = c.user
	}
	from := sender
	if c.fromName != "" {
		from = headerEncode(c.fromName) + " <" + sender + ">"
	}
	var b strings.Builder
	b.WriteString("From: " + from + "\r\n")
	b.WriteString("To: " + to + "\r\n")
	b.WriteString("Subject: " + headerEncode(title) + "\r\n")
	b.WriteString("Content-Type: text/plain; charset=\"utf-8\"\r\n")
	b.WriteString("Content-Transfer-Encoding: base64\r\n")
	b.WriteString("MIME-Version: 1.0\r\n\r\n")
	b.WriteString(base64.StdEncoding.EncodeToString([]byte(content)))
	msg := b.String()

	addr := net.JoinHostPort(c.host, strconv.FormatInt(c.port, 10))
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	var conn net.Conn
	var err error
	if c.port == 465 {
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, &tls.Config{ServerName: c.host})
	} else {
		conn, err = dialer.Dial("tcp", addr)
	}
	if err != nil {
		return false, fmt.Sprintf("%T: %v", err, err)
	}
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	client, err := smtp.NewClient(conn, c.host)
	if err != nil {
		conn.Close()
		return false, fmt.Sprintf("%T: %v", err, err)
	}
	defer client.Close()
	if c.port != 465 {
		if err := client.StartTLS(&tls.Config{ServerName: c.host}); err != nil {
			return false, fmt.Sprintf("%T: %v", err, err)
		}
	}
	if c.user != "" {
		if err := client.Auth(smtp.PlainAuth("", c.user, c.password, c.host)); err != nil {
			return false, fmt.Sprintf("%T: %v", err, err)
		}
	}
	if err := client.Mail(c.user); err != nil {
		return false, fmt.Sprintf("%T: %v", err, err)
	}
	if err := client.Rcpt(to); err != nil {
		return false, fmt.Sprintf("%T: %v", err, err)
	}
	wc, err := client.Data()
	if err != nil {
		return false, fmt.Sprintf("%T: %v", err, err)
	}
	if _, err := io.WriteString(wc, msg); err != nil {
		return false, fmt.Sprintf("%T: %v", err, err)
	}
	if err := wc.Close(); err != nil {
		return false, fmt.Sprintf("%T: %v", err, err)
	}
	_ = client.Quit()
	return true, ""
}

// ---- seek.li 渠道 ----

type seekliChannel struct {
	apiKey    string
	mailboxID int64
}

// pyHTMLEscape 对齐 Python html.escape（quote=True）：
// & < > " ' → &amp; &lt; &gt; &quot; &#x27;。
func pyHTMLEscape(s string) string {
	r := strings.NewReplacer(
		"&", "&amp;", "<", "&lt;", ">", "&gt;", "\"", "&quot;", "'", "&#x27;",
	)
	return r.Replace(s)
}

func (c *seekliChannel) deliver(ctx context.Context, to, title, content string) (bool, string) {
	bodyHTML := "<div>" + strings.ReplaceAll(pyHTMLEscape(content), "\n", "<br>") + "</div>"
	payload := newPyObj()
	payload.Set("mailboxId", c.mailboxID)
	payload.Set("to", to)
	payload.Set("subject", title)
	payload.Set("bodyText", content)
	payload.Set("bodyHtml", bodyHTML)
	raw, err := payload.MarshalJSON()
	if err != nil {
		return false, fmt.Sprintf("%T: %v", err, err)
	}
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost,
		"https://seek.li/openapi/v1/send", strings.NewReader(string(raw)))
	if err != nil {
		return false, fmt.Sprintf("%T: %v", err, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, fmt.Sprintf("%T: %v", err, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		text, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return false, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, truncRunes(string(text), 200))
	}
	return true, ""
}
