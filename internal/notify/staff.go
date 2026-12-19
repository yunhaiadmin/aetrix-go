package notify

import "context"

// NotifyStaffTelegram 把管理员通知发到各启用中管理员绑定的 TG 私聊
// （站内信 in_app 通道退役后的唯一管理员通知路径，biz/proto 共用
// 一套实现）。返回派发人数（后台异步发送；未绑定或未配置 TG 时
// 静默跳过，best-effort）。
func (s *Service) NotifyStaffTelegram(ctx context.Context, title, content, messageType string, relatedID *int64) int {
	if s == nil || s.Pool == nil {
		return 0
	}
	if messageType == "" {
		messageType = "system"
	}
	rows, err := s.Pool.Query(ctx,
		`SELECT id FROM web_users WHERE is_staff = true AND is_active = true ORDER BY id`)
	if err != nil {
		s.log().Warn("管理员通知查名单失败", "error", err)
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
	// 后台异步派发：不把 Telegram 外呼超时压进前台请求。
	for _, id := range ids {
		s.GoAsync(ctx, id, title, content, SendOptions{
			Channels:    []string{"telegram"},
			MessageType: messageType,
			RelatedID:   relatedID,
		})
	}
	return len(ids)
}
