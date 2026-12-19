package biz

import "context"

// notifyStaffTelegram 把管理员通知收敛到实际在用的 Telegram 渠道。
// 站内信 in_app 通道随用户端收件箱下线于 2026-12-19 退役，管理员
// 通知（工单新单/回复、防共享告警等）改发各启用中管理员绑定的 TG
// 私聊，返回派发人数（后台异步发送；未绑定或未配置 TG 时静默跳过，
// best-effort）。
func (s *Server) notifyStaffTelegram(ctx context.Context, title, content, messageType string, relatedID *int64) int {
	if s.notify == nil {
		return 0
	}
	return s.notify.NotifyStaffTelegram(ctx, title, content, messageType, relatedID)
}
