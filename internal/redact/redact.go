// Package redact 是全站日志/错误脱敏的唯一实现（横切能力只许一套）。
//
// 原 Telegram Bot token 脱敏在 internal/httpx（L-069）；safego 与
// logging 都需要同一套脱敏，而 httpx 依赖 safego，放在 httpx 会成环，
// 故下沉到本包，httpx.RedactBotToken 改为转发本包（调用方不变）。
package redact

import (
	"errors"
	"regexp"
	"strings"
)

var (
	botTokenSegmentRe  = regexp.MustCompile(`/bot[^/\s"'<>]+/`)
	botTokenTrailingRe = regexp.MustCompile(`/bot[^/\s"'<>]+(["')\]])?$`)

	// URL userinfo 密码：scheme://user:pass@host（DSN 形态）。
	urlPasswordRe = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://[^/\s:@]+):[^/\s@]+@`)
	// Bearer 令牌。
	bearerRe = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]+`)
	// key=value / key: value 形态的敏感键（query、表单、日志拼串）。
	kvSecretRe = regexp.MustCompile(`(?i)\b(password|passwd|pwd|token|access_token|refresh_token|api[_-]?key|secret|authorization|cookie|session|private[_-]?key)\s*[:=]\s*[^&\s"',;]+`)
)

// RedactBotToken 把 s 里 Telegram Bot API URL 的 token 段替换为
// /bot<redacted>/；不含该形态时原样返回。
func RedactBotToken(s string) string {
	if s == "" {
		return s
	}
	s = botTokenSegmentRe.ReplaceAllString(s, "/bot<redacted>/")
	return botTokenTrailingRe.ReplaceAllString(s, "/bot<redacted>$1")
}

// RedactBotTokenErr 对错误值做同样脱敏（nil 回 nil；错误身份不保留）。
func RedactBotTokenErr(err error) error {
	if err == nil {
		return nil
	}
	return errors.New(RedactBotToken(err.Error()))
}

// triggers 是快速预检子串：不含任何触发词的字符串直接原样返回，
// 避免每条日志字段都跑正则（access log 热路径）。
var triggers = []string{
	"/bot", "bearer", "password", "passwd", "pwd", "token",
	"api_key", "api-key", "apikey", "secret", "authorization",
	"cookie", "session", "private_key", "private-key", "://",
}

// Secrets 把 s 中已知秘密形态（Bot token、URL/DSN 密码、Bearer、
// 敏感键值对）替换为 <redacted>。panic 值、错误串、日志字段在落盘
// 前统一走这里；不含触发词时零正则原样返回。
func Secrets(s string) string {
	if s == "" {
		return s
	}
	lower := strings.ToLower(s)
	hit := false
	for _, t := range triggers {
		if strings.Contains(lower, t) {
			hit = true
			break
		}
	}
	if !hit {
		return s
	}
	s = RedactBotToken(s)
	s = urlPasswordRe.ReplaceAllString(s, "$1:<redacted>@")
	s = bearerRe.ReplaceAllString(s, "Bearer <redacted>")
	s = kvSecretRe.ReplaceAllString(s, "$1=<redacted>")
	return s
}
