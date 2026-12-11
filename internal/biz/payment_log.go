package biz

import (
	"context"
	"log/slog"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
)

// 支付回调与履约日志（工程攻坚批 12a）：此前回调入口与履约全程
// 零日志，用户「付了钱没到账」时无法区分网关没回调、验签失败、
// 金额不符、履约失败四段。每段恰好一条结构化行：到达 Info、
// 可预期拒绝（验签/金额/订单不存在/非成功状态）Warn、系统失败
// Error、到账/履约提交 Info。只记订单号、用户 id、渠道、金额
// 与状态——永不记验签 key、签名串与回调原文参数。

// paymentLog 是支付链路统一记录口：补 request_id，logger 缺失时
// 回落 slog.Default()（测试构造的 Server 可能未注入）。
func (s *Server) paymentLog(ctx context.Context, level slog.Level, msg string, args ...any) {
	log := s.log
	if log == nil {
		log = slog.Default()
	}
	if rid := httpx.RequestIDFromContext(ctx); rid != "" {
		args = append(args, "request_id", rid)
	}
	log.Log(ctx, level, msg, args...)
}

// safeOrderID 把回调带来的订单号压成可安全进日志的形态：去控制
// 字符、截 128 字符（防伪造回调塞超长/换行污染日志）。
func safeOrderID(raw string) string {
	cleaned := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, raw)
	if len(cleaned) > 128 {
		cleaned = cleaned[:128]
	}
	return cleaned
}
