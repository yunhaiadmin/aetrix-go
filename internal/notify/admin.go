package notify

import (
	"context"
	"strings"
)

// AdminEvent 管理员操作事件常量（对齐 notifications.AdminEvent）。
const (
	EventExchangeCodeGenerated = "exchange_code.generated"
	EventExchangeCodeUsed      = "exchange_code.used"

	EventTicketCreated = "ticket.created"
	EventTicketReplied = "ticket.replied"
	EventTicketClosed  = "ticket.closed"

	EventAnnouncementPublished = "announcement.published"
	EventAnnouncementUpdated   = "announcement.updated"
	EventAnnouncementDeleted   = "announcement.deleted"

	EventSubscriptionManual   = "subscription.manual"
	EventSubscriptionExtended = "subscription.extended"
	EventSubscriptionExpired  = "subscription.expired"
	EventSubscriptionReminder = "subscription.reminder"

	EventRechargeSuccess     = "economy.recharge_success"
	EventSubscriptionSuccess = "economy.subscription_success"
	EventFulfillPartial      = "economy.fulfill_partial"
	EventOrderRefunded       = "economy.order_refunded"

	EventMediaSeekApproved  = "media_seek.approved"
	EventMediaSeekRejected  = "media_seek.rejected"
	EventMediaSeekCompleted = "media_seek.completed"

	EventReportDecided = "governance.report_decided"

	EventSystemMaintenance = "system.maintenance"
	EventUserWarning       = "user.warning"
	EventUserBanned        = "user.banned"
)

// messageTypeOf 对齐 event_type.split('.')[0]。
func messageTypeOf(eventType string) string {
	if i := strings.Index(eventType, "."); i >= 0 {
		return eventType[:i]
	}
	return eventType
}

// AdminEventOptions 是 NotifyAdminEvent 的入参。
type AdminEventOptions struct {
	RelatedID   *int64
	FromAdminID *int64
	Channels    []string
}

// NotifyAdminEvent 对齐 notify_admin_event：message_type 取
// event_type 首段；channels 缺省 ["telegram"]（站内信 in_app 已退役）。
func (s *Service) NotifyAdminEvent(ctx context.Context, eventType string, userID int64, title, content string, o AdminEventOptions) map[string]bool {
	channels := o.Channels
	if channels == nil {
		channels = []string{"telegram"}
	}
	return s.Send(ctx, userID, title, content, SendOptions{
		Channels:    channels,
		MessageType: messageTypeOf(eventType),
		RelatedID:   o.RelatedID,
		FromUserID:  o.FromAdminID,
	})
}

// NotifyAdminEventQuiet 对齐 notify_admin_event_quiet：通知失败
// 只记日志回 false，永不抛（post-commit 通知唯一守卫）。
// 2026-12-19 起默认渠道由站内信改为 Telegram 等外部 HTTP 渠道，
// 改为后台异步派发（GoAsync），不把外呼超时压进支付回调等前台请求。
func (s *Service) NotifyAdminEventQuiet(ctx context.Context, eventType, logCtx string, userID int64, title, content string, o AdminEventOptions) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			ctxName := logCtx
			if ctxName == "" {
				ctxName = eventType
			}
			s.log().Warn("管理事件通知发送失败", "ctx", ctxName, "panic", r)
			ok = false
		}
	}()
	channels := o.Channels
	if channels == nil {
		channels = []string{"telegram"}
	}
	s.GoAsync(ctx, userID, title, content, SendOptions{
		Channels:    channels,
		MessageType: messageTypeOf(eventType),
		RelatedID:   o.RelatedID,
		FromUserID:  o.FromAdminID,
	})
	return true
}
