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
// event_type 首段，channels 缺省 ["in_app"]。
func (s *Service) NotifyAdminEvent(ctx context.Context, eventType string, userID int64, title, content string, o AdminEventOptions) map[string]bool {
	channels := o.Channels
	if channels == nil {
		channels = []string{"in_app"}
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
	s.NotifyAdminEvent(ctx, eventType, userID, title, content, o)
	return true
}

// NotifyStaffUsers 对齐 notify_staff_users：给每位启用中的管理员
// 落一条站内消息并逐个推送，返回人数。落库走单事务批量插入
// （Python _persist_staff_messages 逐条 add 后一次 commit，
// 终态一致）；推送走有界扇出池。
func (s *Service) NotifyStaffUsers(ctx context.Context, title, content, messageType string, relatedID *int64) int {
	if messageType == "" {
		messageType = "system"
	}
	rows, err := s.Pool.Query(ctx,
		`SELECT id FROM web_users WHERE is_staff = true AND is_active = true ORDER BY id`)
	if err != nil {
		s.log().Error("通知管理员落库失败", "error", err)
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
	if err := rows.Err(); err != nil || len(ids) == 0 {
		return 0
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return 0
	}
	defer tx.Rollback(ctx)
	now := nowWall()
	for _, id := range ids {
		if _, err := tx.Exec(ctx,
			`INSERT INTO station_messages
				(from_user_id, to_user_id, title, content, message_type, related_id, is_read, created_at)
			 VALUES (NULL, $1, $2, $3, $4, $5, false, $6)`,
			id, title, content, messageType, relatedID, now); err != nil {
			s.log().Error("通知管理员落库失败", "error", err)
			return 0
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0
	}
	if s.Push != nil {
		tasks := make([]func(), 0, len(ids))
		for _, id := range ids {
			uid := id
			tasks = append(tasks, func() {
				s.Push.SendNotification(ctx, uid, "station."+messageType, title, content,
					map[string]any{"related_id": relatedID})
			})
		}
		s.fanoutPool().runAll(ctx, tasks)
	}
	return len(ids)
}

// PersistBroadcastMessages 对齐 _persist_broadcast_messages：
// userIDs=nil 为全部启用中用户；给了名单只落名单里仍启用中的
// （去重保序）。失败回空。
func (s *Service) PersistBroadcastMessages(ctx context.Context, title, content, messageType string, relatedID *int64, userIDs []int64) []int64 {
	var targetIDs []int64
	if userIDs == nil {
		rows, err := s.Pool.Query(ctx,
			`SELECT id FROM web_users WHERE is_active = true ORDER BY id`)
		if err != nil {
			s.log().Error("广播站内消息落库失败", "error", err)
			return []int64{}
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err == nil {
				targetIDs = append(targetIDs, id)
			}
		}
		if rows.Err() != nil {
			return []int64{}
		}
	} else {
		wanted := dedupInts(userIDs)
		if len(wanted) == 0 {
			return []int64{}
		}
		active := map[int64]bool{}
		rows, err := s.Pool.Query(ctx,
			`SELECT id FROM web_users WHERE id = ANY($1) AND is_active = true`, wanted)
		if err != nil {
			s.log().Error("广播站内消息落库失败", "error", err)
			return []int64{}
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err == nil {
				active[id] = true
			}
		}
		if rows.Err() != nil {
			return []int64{}
		}
		for _, uid := range wanted {
			if active[uid] {
				targetIDs = append(targetIDs, uid)
			}
		}
	}
	if len(targetIDs) == 0 {
		return []int64{}
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return []int64{}
	}
	defer tx.Rollback(ctx)
	now := nowWall()
	for _, uid := range targetIDs {
		if _, err := tx.Exec(ctx,
			`INSERT INTO station_messages
				(from_user_id, to_user_id, title, content, message_type, related_id, is_read, created_at)
			 VALUES (NULL, $1, $2, $3, $4, $5, false, $6)`,
			uid, title, content, messageType, relatedID, now); err != nil {
			s.log().Error("广播站内消息落库失败", "error", err)
			return []int64{}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return []int64{}
	}
	return targetIDs
}

func dedupInts(in []int64) []int64 {
	seen := map[int64]bool{}
	out := make([]int64, 0, len(in))
	for _, v := range in {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// pushBroadcastOnline 对齐 _push_broadcast_online：只推在线者。
func (s *Service) pushBroadcastOnline(ctx context.Context, userIDs []int64, eventType, messageType, title, content string, data map[string]any) {
	if s.Push == nil || len(userIDs) == 0 {
		return
	}
	online := map[int64]bool{}
	for _, id := range s.Push.OnlineUsers(ctx) {
		online[id] = true
	}
	pushData := data
	if pushData == nil {
		pushData = map[string]any{"event_type": eventType}
	}
	var tasks []func()
	for _, uid := range userIDs {
		if !online[uid] {
			continue
		}
		id := uid
		tasks = append(tasks, func() {
			s.Push.SendNotification(ctx, id, "station."+messageType, title, content, pushData)
		})
	}
	s.fanoutPool().runAll(ctx, tasks)
}

// NotifyUsers 对齐 notify_users（人群发送）：落库 + 在线推送，
// 返回实际落库人数。related_id 取 data["announcement_id"]。
func (s *Service) NotifyUsers(ctx context.Context, eventType, title, content string, userIDs []int64, data map[string]any) int {
	messageType := messageTypeOf(eventType)
	relatedID := announcementIDOf(data)
	persisted := s.PersistBroadcastMessages(ctx, title, content, messageType, relatedID, userIDs)
	if len(persisted) == 0 {
		return 0
	}
	s.pushBroadcastOnline(ctx, persisted, eventType, messageType, title, content, data)
	return len(persisted)
}

// NotifyAllUsers 对齐 notify_all_users（全站广播）。
func (s *Service) NotifyAllUsers(ctx context.Context, eventType, title, content string, data map[string]any) int {
	messageType := messageTypeOf(eventType)
	relatedID := announcementIDOf(data)
	persisted := s.PersistBroadcastMessages(ctx, title, content, messageType, relatedID, nil)
	if len(persisted) == 0 {
		return 0
	}
	s.pushBroadcastOnline(ctx, persisted, eventType, messageType, title, content, data)
	return len(persisted)
}

func announcementIDOf(data map[string]any) *int64 {
	if data == nil {
		return nil
	}
	switch v := data["announcement_id"].(type) {
	case int64:
		return &v
	case int:
		n := int64(v)
		return &n
	case float64:
		n := int64(v)
		return &n
	}
	return nil
}
