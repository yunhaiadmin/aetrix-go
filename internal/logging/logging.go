// Package logging 是全站 slog 装配的唯一实现（工程攻坚批 12a）。
//
// 级别口径（Warn 筐拆分后钉死，新增日志按此选级）：
//   - Error：终局失败或需要人工介入——请求 5xx、支付回调/履约失败、
//     死信丢弃、重试登记失败（失去自动恢复路径）、进程级故障。
//   - Warn：已降级但功能仍在——回落现算、单次上游失败待换号/重试、
//     客户端 4xx、验签拒绝这类可预期拒绝。
//   - Info：正常完成的关键事件（支付到账、履约提交、角色启停）。
//   - Debug：成功路径明细（access log 成功行、relay 成功出流），
//     生产默认关，故障时用 LOG_LEVEL=debug 打开，不必改代码重发版。
//
// LOG_LEVEL 取 debug/info/warn/error（大小写不敏感，另认 warning）；
// 缺省与非法值回落 info（非法值另打一条 Warn 说明，绝不因日志配置
// 拦启动）。令牌、密码、完整播放签名永不进日志字段——调用方只记
// 订单号、用户 id、状态、耗时、错误类型等运维字段。
package logging

import (
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/redact"
)

// ParseLevel 解析 LOG_LEVEL 文本；ok=false 表示非法（调用方回落 info）。
func ParseLevel(raw string) (level slog.Level, ok bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "info":
		return slog.LevelInfo, true
	case "debug":
		return slog.LevelDebug, true
	case "warn", "warning":
		return slog.LevelWarn, true
	case "error":
		return slog.LevelError, true
	}
	return slog.LevelInfo, false
}

// New 按 LOG_LEVEL 构造 JSON logger（写 w，带 service 字段）。
// rawLevel 非法时回落 info 并在新 logger 上打一条 Warn。
func New(w io.Writer, service, rawLevel string) *slog.Logger {
	level, ok := ParseLevel(rawLevel)
	log := slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level:       level,
		ReplaceAttr: redactAttr,
	})).With("service", service)
	if !ok {
		log.Warn("LOG_LEVEL 非法，回落 info", "log_level", strings.TrimSpace(rawLevel))
	}
	return log
}

// Setup 装配进程默认 logger（JSON 写 stderr、LOG_LEVEL 定级、
// service 字段），并返回带 service 的 logger。各角色 main 只调
// 本函数，不再各自拼 NewJSONHandler（横切能力只许一套）。
func Setup(service string) *slog.Logger {
	log := New(os.Stderr, service, os.Getenv("LOG_LEVEL"))
	slog.SetDefault(log)
	return log
}

// redactAttr 是中央日志脱敏：所有字符串字段（msg、panic、error、
// path 等）落盘前过 redact.Secrets，各 recover 点裸记 panic 值、
// 错误串里带 DSN/Bearer/Bot token 也不会泄露。不含触发词的字符串
// 在 redact.Secrets 内零正则原样返回，热路径开销只有子串预检。
func redactAttr(groups []string, a slog.Attr) slog.Attr {
	if len(groups) > 0 {
		return a
	}
	switch a.Key {
	case slog.TimeKey, slog.LevelKey, slog.SourceKey:
		return a
	}
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString:
		if s := redact.Secrets(v.String()); s != v.String() {
			a.Value = slog.StringValue(s)
		}
	case slog.KindAny:
		switch raw := v.Any().(type) {
		case error:
			a.Value = slog.StringValue(redact.Secrets(raw.Error()))
		case string:
			a.Value = slog.StringValue(redact.Secrets(raw))
		}
	}
	return a
}
