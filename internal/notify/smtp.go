package notify

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"time"
)

// Deliver 对齐 EmailChannel._deliver：MIMEText 组装（头序与
// Python email 包一致：Content-Type / MIME-Version /
// Content-Transfer-Encoding 后接 Subject / From / To），465 走
// 隐式 TLS、其余 STARTTLS，timeout 15；失败回
// (false, "异常类名: 原文") 形态的错误文本（Go 侧以 %T: %v
// 近似，类名差异由对拍归一，见 business-spec §16）。
func (c *EmailChannel) Deliver(_ context.Context, to, title, content string) (bool, string) {
	sender := c.FromEmail
	if sender == "" {
		sender = c.SMTPUser
	}
	from := sender
	if c.FromName != "" {
		from = headerEncode(c.FromName) + " <" + sender + ">"
	}
	var b strings.Builder
	b.WriteString("Content-Type: text/plain; charset=\"utf-8\"\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Transfer-Encoding: base64\r\n")
	b.WriteString("Subject: " + headerEncode(title) + "\r\n")
	b.WriteString("From: " + from + "\r\n")
	b.WriteString("To: " + to + "\r\n")
	b.WriteString("\r\n")
	b.WriteString(base64MIME(content))
	msg := b.String()

	port := c.SMTPPort
	if port == 0 {
		port = 587
	}
	addr := net.JoinHostPort(c.SMTPHost, strconv.FormatInt(port, 10))
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	var conn net.Conn
	var err error
	if port == 465 {
		conn, err = tls.DialWithDialer(dialer, "tcp", addr,
			&tls.Config{ServerName: c.SMTPHost})
	} else {
		conn, err = dialer.Dial("tcp", addr)
	}
	if err != nil {
		return false, fmt.Sprintf("%T: %v", err, err)
	}
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	client, err := smtp.NewClient(conn, c.SMTPHost)
	if err != nil {
		conn.Close()
		return false, fmt.Sprintf("%T: %v", err, err)
	}
	defer client.Close()
	if port != 465 {
		if err := client.StartTLS(&tls.Config{ServerName: c.SMTPHost}); err != nil {
			return false, fmt.Sprintf("%T: %v", err, err)
		}
	}
	if c.SMTPUser != "" {
		if err := client.Auth(smtp.PlainAuth("", c.SMTPUser, c.SMTPPassword, c.SMTPHost)); err != nil {
			return false, fmt.Sprintf("%T: %v", err, err)
		}
	}
	if err := client.Mail(c.SMTPUser); err != nil {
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

// headerEncode 对齐 Python email.header.Header(utf-8) 的常用
// 形态：纯 ASCII 原样；含非 ASCII 走 RFC 2047 B 编码。
func headerEncode(s string) string {
	for _, r := range s {
		if r > 127 {
			return mime.BEncoding.Encode("utf-8", s)
		}
	}
	return s
}

// base64MIME 对齐 Python email 的 base64 正文：76 字符一行，
// CRLF 分隔，末尾带换行。
func base64MIME(s string) string {
	enc := base64.StdEncoding.EncodeToString([]byte(s))
	var out strings.Builder
	for len(enc) > 76 {
		out.WriteString(enc[:76])
		out.WriteString("\r\n")
		enc = enc[76:]
	}
	out.WriteString(enc)
	out.WriteString("\r\n")
	return out.String()
}
