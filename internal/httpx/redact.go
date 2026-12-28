package httpx

import "github.com/yunhaiadmin/aetrix-go/internal/redact"

// redact.go 是 Telegram Bot token 脱敏（L-069）的转发层：唯一实现
// 已下沉 internal/redact（safego/logging 共用且不与 httpx 成环），
// 本包保留原导出名，调用方不变。所有拼 bot<token> URL 的调用点
// （tgbot poller/sender、biz tg 绑定、notify 通知通道）在错误离开
// 进程前（日志/配置/API 响应/历史落库）仍必须走这里脱敏。

// RedactBotToken 把 s 里 Telegram Bot API URL 的 token 段替换为
// /bot<redacted>/；不含该形态时原样返回。
func RedactBotToken(s string) string { return redact.RedactBotToken(s) }

// RedactBotTokenErr 对错误值做同样脱敏（nil 回 nil；错误身份不保留，
// 调用方若需 errors.Is/As 判定应在脱敏前完成）。
func RedactBotTokenErr(err error) error { return redact.RedactBotTokenErr(err) }
