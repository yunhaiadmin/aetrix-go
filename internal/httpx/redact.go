package httpx

import (
	"errors"
	"regexp"
)

// redact.go 是 Telegram Bot token 的脱敏横切（L-069，唯一实现）：
//
// Telegram Bot API 的 URL 形态是 https://api.telegram.org/bot<token>/<method>，
// Go http 客户端的错误字符串（*url.Error 等）原样包含完整请求 URL。调用方
// 若把这类错误原样记日志、写配置或返回给用户，token 即泄露。所有拼
// bot<token> URL 的调用点（tgbot poller/sender、biz tg 绑定、notify 通知
// 通道）都必须在错误离开进程前（日志/配置/API 响应/历史落库）走这里脱敏。
//
// 只认 "/bot<token>/" 与行尾 "/bot<token>" 两种形态：token 字符集不含 "/"
// 与空白，方法名恒跟在 token 之后，故第一条正则覆盖全部真实请求 URL；
// 第二条兜底 token 落在串尾（无方法段）的退化形态。

var (
	botTokenSegmentRe  = regexp.MustCompile(`/bot[^/\s"'<>]+/`)
	botTokenTrailingRe = regexp.MustCompile(`/bot[^/\s"'<>]+(["')\]])?$`)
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

// RedactBotTokenErr 对错误值做同样脱敏（nil 回 nil；错误身份不保留，
// 调用方若需 errors.Is/As 判定应在脱敏前完成）。
func RedactBotTokenErr(err error) error {
	if err == nil {
		return nil
	}
	return errors.New(RedactBotToken(err.Error()))
}
