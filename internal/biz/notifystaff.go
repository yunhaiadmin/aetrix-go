package biz

import (
	"context"

	"github.com/yunhaiadmin/aetrix-go/internal/notify"
)

// notifyStaffTelegram 把管理员通知收敛到实际在用的 Telegram 渠道。
// 站内信 in_app 通道随用户端收件箱下线于 2026-12-19 退役，管理员
// 通知（工单新单/回复、防共享告警等）改发各启用中管理员绑定的 TG
// 私聊，返回派发人数（后台异步发送；未绑定或未配置 TG 时静默跳过，
// best-effort）。
func (s *Server) notifyStaffTelegram(ctx context.Context, title, content, messageType string, relatedID *int64) int {
	if s.notify == nil || s.pool == nil {
		return 0
	}
	if messageType == "" {
		messageType = "system"
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id FROM web_users WHERE is_staff = true AND is_active = true ORDER BY id`)
	if err != nil {
		s.log.Warn("管理员通知查名单失败", "error", err)
		return 0
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0
	}
	// 后台异步派发：不把 Telegram 外呼超时压进登录/工单回复等前台请求。
	for _, id := range ids {
		s.notify.GoAsync(ctx, id, title, content, notify.SendOptions{
			Channels:    []string{"telegram"},
			MessageType: messageType,
			RelatedID:   relatedID,
		})
	}
	return len(ids)
}
