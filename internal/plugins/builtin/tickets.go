package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
	"github.com/yunhaiadmin/aetrix-go/internal/plugins"
)

// 本文件移植 cedar backend/plugins/builtin/tickets.py：工单插件
// （aetrix.tickets）全端点。校验、文案、通知、审计、F-P1-26 单事
// 务、F-P1-27 条件 UPDATE 原子 reopen 全部原样保留；通知经
// ctx.core 门面、审计经 ctx.core.audit 写回原动作名。

const ticketsPluginID = "aetrix.tickets"

// ticketCategories 是建单 category 白名单：与用户端
// RequestFeedbackView.vue 的 feedbackCategories 五类逐字对齐
// （emby/account/subscription/payment/other），另含同页 fbOptions
// 的 correction（修正信息与五类同走本建单链路）。白名单外的值
// 一律拒绝，不许任意字符串落库污染管理端筛选统计（L-028）。
var ticketCategories = map[string]bool{
	"emby": true, "account": true, "subscription": true,
	"payment": true, "other": true, "correction": true,
}

func validTicketCategory(category string) bool {
	return ticketCategories[category]
}

// ticketError 业务错误 → (status, {"detail": ...})。与
// httpx.HTTPError 同形，别名合一（批 13c），构造/读点字段
// 改导出名 Status/Detail。
type ticketError = httpx.HTTPError

type ticketsModule struct {
	deps *Deps
	ctx  *plugins.Context
}

func (m *ticketsModule) Register(c *plugins.Context) error {
	m.ctx = c
	c.Route("GET", "tickets", m.hUserList, "user")
	c.Route("POST", "tickets", m.hUserCreate, "user")
	c.Route("GET", "tickets/{ticket_id}", m.hUserDetail, "user")
	c.Route("GET", "tickets/{ticket_id}/messages", m.hUserMessages, "user")
	c.Route("POST", "tickets/{ticket_id}/messages", m.hUserReply, "user")
	c.Route("POST", "tickets/{ticket_id}/close", m.hUserClose, "user")
	c.Route("GET", "tickets", m.hAdminList, "admin")
	c.Route("GET", "tickets/{ticket_id}/messages", m.hAdminMessages, "admin")
	c.Route("PUT", "tickets/{ticket_id}", m.hAdminUpdate, "admin")
	c.Route("POST", "tickets/{ticket_id}/reply", m.hAdminReply, "admin")
	c.Route("POST", "tickets/{ticket_id}/close", m.hAdminClose, "admin")
	return nil
}

// guard 把 ticketError 转成 (status, {"detail"})，其余 error 上抛给
// 宿主记 500（对齐 Python handler 的 try/except TicketError）。
func guard(fn func() (int, any, error)) (int, any, error) {
	status, payload, err := fn()
	if err != nil {
		if te, ok := err.(*ticketError); ok {
			return te.Status, map[string]any{"detail": te.Detail}, nil
		}
		return 0, nil, err
	}
	return status, payload, nil
}

func (m *ticketsModule) pool() plugins.Querier { return m.deps.Pool }

func userIDOf(req *plugins.Request) int64 {
	if v, ok := req.User["user_id"].(int64); ok {
		return v
	}
	return 0
}

func usernameOf(req *plugins.Request) string {
	if v, ok := req.User["username"].(string); ok {
		return v
	}
	return ""
}

func bodyMap(req *plugins.Request) map[string]any {
	if b, ok := req.Body.(map[string]any); ok && b != nil {
		return b
	}
	return map[string]any{}
}

func ticketIDOf(req *plugins.Request) (int64, error) {
	raw := req.Params["ticket_id"]
	n, ok := plugins.PyInt(raw)
	if !ok {
		return 0, &ticketError{Status: 404, Detail: "工单不存在"}
	}
	return n, nil
}

type bodyValKind int

const (
	kindMissing bodyValKind = iota
	kindNone
	kindOK
	kindBad
)

// bodyStr 取 body 里的字符串字段：缺键/显式 null 分开报（Python 的
// `body.get(k) is None` 判据两者都算 None）；非字符串标量按 Python
// 的落库适配口径 str 化；dict/list 等复合值回 kindBad（Python 侧会
// 在落库或切片时抛错走 500）。
func bodyStr(body map[string]any, key string) (string, bodyValKind) {
	v, present := body[key]
	if !present {
		return "", kindMissing
	}
	if v == nil {
		return "", kindNone
	}
	if s, ok := v.(string); ok {
		return s, kindOK
	}
	switch v.(type) {
	case bool, json.Number, float64, int, int64:
		return plugins.PyStr(v), kindOK
	}
	return "", kindBad
}

func slogWarn(msg string, err error) {
	slog.Default().Warn(msg, "error", err)
}

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

type ticketRow struct {
	ID        int64
	UserID    int64
	Title     string
	Category  string
	Status    string
	Priority  string
	CreatedAt *time.Time
	UpdatedAt *time.Time
}

const ticketCols = `id, user_id, title, category, status, priority, created_at, updated_at`

func scanTicket(rows pgx.Rows) (*ticketRow, error) {
	t := &ticketRow{}
	err := rows.Scan(&t.ID, &t.UserID, &t.Title, &t.Category, &t.Status,
		&t.Priority, &t.CreatedAt, &t.UpdatedAt)
	return t, err
}

func (m *ticketsModule) loadTicket(ctx context.Context, q plugins.Querier, ticketID int64, userID *int64) (*ticketRow, error) {
	sql := `SELECT ` + ticketCols + ` FROM tickets WHERE id = $1`
	args := []any{ticketID}
	if userID != nil {
		sql += ` AND user_id = $2`
		args = append(args, *userID)
	}
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, &ticketError{Status: 404, Detail: "工单不存在"}
	}
	return scanTicket(rows)
}

func ticketView(t *ticketRow) (map[string]any, error) {
	if t.CreatedAt == nil || t.UpdatedAt == nil {
		// Python .isoformat() 对 None 抛 AttributeError → 500。
		return nil, fmt.Errorf("工单时间戳为空")
	}
	return map[string]any{
		"id":         t.ID,
		"title":      t.Title,
		"category":   t.Category,
		"status":     t.Status,
		"priority":   t.Priority,
		"created_at": plugins.ISOFormat(*t.CreatedAt),
		"updated_at": plugins.ISOFormat(*t.UpdatedAt),
	}, nil
}

// ---------------- 用户侧 ----------------

func (m *ticketsModule) hUserList(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		userID := userIDOf(req)
		statusFilter := req.Query["status_filter"]
		sql := `SELECT ` + ticketCols + ` FROM tickets WHERE user_id = $1`
		args := []any{userID}
		if statusFilter != "" {
			sql += ` AND status = $2`
			args = append(args, statusFilter)
		}
		sql += ` ORDER BY updated_at DESC`
		rows, err := m.pool().Query(ctx, sql, args...)
		if err != nil {
			return 0, nil, err
		}
		defer rows.Close()
		out := []any{}
		for rows.Next() {
			t, err := scanTicket(rows)
			if err != nil {
				return 0, nil, err
			}
			view, err := ticketView(t)
			if err != nil {
				return 0, nil, err
			}
			out = append(out, view)
		}
		if err := rows.Err(); err != nil {
			return 0, nil, err
		}
		return 200, out, nil
	})
}

func (m *ticketsModule) hUserCreate(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		body := bodyMap(req)
		title, titleKind := bodyStr(body, "title")
		message, messageKind := bodyStr(body, "message")
		if titleKind == kindMissing || titleKind == kindNone ||
			messageKind == kindMissing || messageKind == kindNone {
			return 422, map[string]any{"detail": "title 与 message 为必填"}, nil
		}
		if titleKind == kindBad || messageKind == kindBad {
			return 0, nil, fmt.Errorf("title/message 类型非法")
		}
		category, categoryKind := bodyStr(body, "category")
		if categoryKind != kindOK || category == "" {
			category = "other"
		}
		if !validTicketCategory(category) {
			return 422, map[string]any{"detail": "category 类型不合法"}, nil
		}
		userID := userIDOf(req)
		username := usernameOf(req)

		// F-P1-26：工单与首条消息同一事务提交。
		var ticketID int64
		err := func() error {
			tx, err := m.deps.Pool.Begin(ctx)
			if err != nil {
				return err
			}
			defer tx.Rollback(ctx)
			now := plugins.NowWall()
			err = tx.QueryRow(ctx,
				`INSERT INTO tickets (user_id, title, category, status, priority, created_at, updated_at)
				 VALUES ($1,$2,$3,'open','medium',$4,$4) RETURNING id`,
				userID, title, category, now).Scan(&ticketID)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx,
				`INSERT INTO ticket_messages (ticket_id, user_id, message, is_admin, created_at)
				 VALUES ($1,$2,$3,false,$4)`,
				ticketID, userID, message, now)
			if err != nil {
				return err
			}
			return tx.Commit(ctx)
		}()
		if err != nil {
			return 0, nil, err
		}

		req.Host.PublishEvent(ctx, "ticket.created",
			map[string]any{"ticket_id": ticketID, "user_id": userID}, nil)

		// 通知管理员有新工单，失败只记日志（原口径）。
		if _, err := m.ctx.Core.Notify.Staff(ctx,
			"🎫 新工单待处理",
			fmt.Sprintf("%s 提交了工单《%s》\n%s", username, title, truncRunes(message, 120)),
			"ticket", &ticketID); err != nil {
			slogWarn("工单管理员通知失败", err)
		}
		return 200, map[string]any{
			"success": true, "ticket_id": ticketID, "message": "工单创建成功",
		}, nil
	})
}

func (m *ticketsModule) hUserDetail(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		ticketID, err := ticketIDOf(req)
		if err != nil {
			return 0, nil, err
		}
		userID := userIDOf(req)
		t, err := m.loadTicket(ctx, m.pool(), ticketID, &userID)
		if err != nil {
			return 0, nil, err
		}
		view, err := ticketView(t)
		if err != nil {
			return 0, nil, err
		}
		return 200, view, nil
	})
}

func (m *ticketsModule) hUserMessages(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		ticketID, err := ticketIDOf(req)
		if err != nil {
			return 0, nil, err
		}
		userID := userIDOf(req)
		if _, err := m.loadTicket(ctx, m.pool(), ticketID, &userID); err != nil {
			return 0, nil, err
		}
		rows, err := m.pool().Query(ctx,
			`SELECT msg.id, msg.message, msg.is_admin, msg.created_at, adm.username
			 FROM ticket_messages msg
			 LEFT JOIN web_users adm ON adm.id = msg.admin_id
			 WHERE msg.ticket_id = $1
			 ORDER BY msg.created_at ASC`, ticketID)
		if err != nil {
			return 0, nil, err
		}
		defer rows.Close()
		out := []any{}
		for rows.Next() {
			var id int64
			var message string
			var isAdmin *bool
			var createdAt *time.Time
			var adminName *string
			if err := rows.Scan(&id, &message, &isAdmin, &createdAt, &adminName); err != nil {
				return 0, nil, err
			}
			if createdAt == nil {
				return 0, nil, fmt.Errorf("消息时间戳为空")
			}
			admin := isAdmin != nil && *isAdmin
			var name any
			if admin && adminName != nil {
				name = *adminName
			}
			out = append(out, map[string]any{
				"id":         id,
				"message":    message,
				"is_admin":   admin,
				"created_at": plugins.ISOFormat(*createdAt),
				"admin_name": name,
			})
		}
		if err := rows.Err(); err != nil {
			return 0, nil, err
		}
		return 200, out, nil
	})
}

func (m *ticketsModule) hUserReply(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		body := bodyMap(req)
		rawMessage, messageKind := bodyStr(body, "message")
		if messageKind == kindMissing || messageKind == kindNone {
			return 422, map[string]any{"detail": "message 为必填"}, nil
		}
		if messageKind == kindBad {
			return 0, nil, fmt.Errorf("message 类型非法")
		}
		content := strings.TrimSpace(rawMessage)
		userID := userIDOf(req)
		username := usernameOf(req)
		ticketID, err := ticketIDOf(req)
		if err != nil {
			return 0, nil, err
		}

		var title string
		err = func() error {
			tx, err := m.deps.Pool.Begin(ctx)
			if err != nil {
				return err
			}
			defer tx.Rollback(ctx)
			t, err := m.loadTicket(ctx, tx, ticketID, &userID)
			if err != nil {
				return err
			}
			title = t.Title
			if content == "" {
				return &ticketError{Status: 400, Detail: "回复内容不能为空"}
			}
			if len([]rune(content)) > 2000 {
				return &ticketError{Status: 400, Detail: "回复内容过长（最多 2000 字）"}
			}
			now := plugins.NowWall()
			// F-P1-27：条件 UPDATE 原子 reopen 先行（Python 同序：
			// 先 UPDATE 抢行、再插消息；反序会在回滚时白烧消息序列号，
			// 对拍 id 漂移实证）。
			tag, err := tx.Exec(ctx,
				`UPDATE tickets SET status='open', updated_at=$3
				 WHERE id=$1 AND user_id=$2 AND status != 'closed'`,
				ticketID, userID, now)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return &ticketError{Status: 400, Detail: "工单已关闭，无法回复"}
			}
			_, err = tx.Exec(ctx,
				`INSERT INTO ticket_messages (ticket_id, user_id, message, is_admin, created_at)
				 VALUES ($1,$2,$3,false,$4)`,
				ticketID, userID, content, now)
			if err != nil {
				return err
			}
			return tx.Commit(ctx)
		}()
		if err != nil {
			return 0, nil, err
		}

		req.Host.PublishEvent(ctx, "ticket.replied",
			map[string]any{"ticket_id": ticketID, "user_id": userID, "actor": "user"}, nil)

		// 通知管理员；通知成功后刷新一次时间戳（原口径怪癖，保留）。
		if _, err := m.ctx.Core.Notify.Staff(ctx,
			"💬 工单有新回复",
			fmt.Sprintf("%s 在「%s」中回复：%s", username, title, truncRunes(content, 60)),
			"ticket", &ticketID); err != nil {
			slogWarn("工单回复通知发送失败", err)
		} else {
			_, _ = m.deps.Pool.Exec(ctx,
				`UPDATE tickets SET updated_at=$2 WHERE id=$1`,
				ticketID, plugins.NowWall())
		}
		return 200, map[string]any{"success": true, "message": "回复成功"}, nil
	})
}

// closeTicketOnce 关单落库段（事务内，调用方提交）：条件 UPDATE
// 只许非 closed→closed，closedNow=false 表示本次是重复关单——
// 状态幂等，但调用方不许再发通知（#358 深审 P2-1：旧口径重复
// 关单照样给用户发「工单已关闭」+ TG 卡）。ownerScope 非空时
// 限定本人工单（用户端），为空是管理端全量。
func (m *ticketsModule) closeTicketOnce(ctx context.Context, tx pgx.Tx, ticketID int64, ownerScope *int64) (ownerID int64, title string, closedNow bool, err error) {
	t, err := m.loadTicket(ctx, tx, ticketID, ownerScope)
	if err != nil {
		return 0, "", false, err
	}
	tag, err := tx.Exec(ctx,
		`UPDATE tickets SET status='closed', updated_at=$2
		 WHERE id=$1 AND status <> 'closed'`,
		ticketID, plugins.NowWall())
	if err != nil {
		return 0, "", false, err
	}
	return t.UserID, t.Title, tag.RowsAffected() == 1, nil
}

func (m *ticketsModule) hUserClose(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		ticketID, err := ticketIDOf(req)
		if err != nil {
			return 0, nil, err
		}
		userID := userIDOf(req)
		err = func() error {
			tx, err := m.deps.Pool.Begin(ctx)
			if err != nil {
				return err
			}
			defer tx.Rollback(ctx)
			if _, _, _, err := m.closeTicketOnce(ctx, tx, ticketID, &userID); err != nil {
				return err
			}
			return tx.Commit(ctx)
		}()
		if err != nil {
			return 0, nil, err
		}
		return 200, map[string]any{"success": true, "message": "工单已关闭"}, nil
	})
}

// ---------------- 管理侧 ----------------

func intQuery(req *plugins.Request, key string, def int64) (int64, error) {
	raw, present := req.Query[key]
	if !present || raw == "" {
		return def, nil
	}
	n, ok := plugins.PyInt(raw)
	if !ok {
		return 0, &ticketError{Status: 422, Detail: fmt.Sprintf("%s 须为整数", key)}
	}
	return n, nil
}

func paginationParams(limit, offset int64) (int64, int64) {
	if limit < 1 {
		limit = 1
	}
	if limit > 200 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

func (m *ticketsModule) hAdminList(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		limit, err := intQuery(req, "limit", 50)
		if err != nil {
			return 0, nil, err
		}
		offset, err := intQuery(req, "offset", 0)
		if err != nil {
			return 0, nil, err
		}
		limit, offset = paginationParams(limit, offset)
		statusFilter := req.Query["status_filter"]
		categoryFilter := req.Query["category_filter"]
		keyword := strings.TrimSpace(req.Query["keyword"])

		where := []string{"1=1"}
		args := []any{}
		addArg := func(v any) string {
			args = append(args, v)
			return fmt.Sprintf("$%d", len(args))
		}
		if statusFilter != "" {
			where = append(where, "t.status = "+addArg(statusFilter))
		}
		if categoryFilter != "" {
			where = append(where, "t.category = "+addArg(categoryFilter))
		}
		if keyword != "" {
			ph := addArg("%" + keyword + "%")
			where = append(where, fmt.Sprintf(
				"(t.title ILIKE %s OR t.user_id IN (SELECT id FROM web_users WHERE username ILIKE %s))",
				ph, ph))
		}
		whereSQL := strings.Join(where, " AND ")

		var total int64
		err = m.pool().QueryRow(ctx,
			`SELECT count(*) FROM tickets t WHERE `+whereSQL, args...).Scan(&total)
		if err != nil {
			return 0, nil, err
		}
		listArgs := append(append([]any{}, args...), limit, offset)
		rows, err := m.pool().Query(ctx,
			`SELECT t.id, t.user_id, t.title, t.category, t.status, t.priority, t.created_at, t.updated_at,
			        u.username, lm.message
			 FROM tickets t
			 LEFT JOIN web_users u ON u.id = t.user_id
			 LEFT JOIN LATERAL (
			     SELECT message FROM ticket_messages
			     WHERE ticket_id = t.id ORDER BY id DESC LIMIT 1
			 ) lm ON true
			 WHERE `+whereSQL+`
			 ORDER BY t.created_at DESC, t.id DESC
			 LIMIT $`+fmt.Sprint(len(listArgs)-1)+` OFFSET $`+fmt.Sprint(len(listArgs)),
			listArgs...)
		if err != nil {
			return 0, nil, err
		}
		defer rows.Close()
		tickets := []any{}
		for rows.Next() {
			var id, tUserID int64
			var title, category, status, priority string
			var createdAt, updatedAt *time.Time
			var userName *string
			var latest *string
			if err := rows.Scan(&id, &tUserID, &title, &category, &status,
				&priority, &createdAt, &updatedAt, &userName, &latest); err != nil {
				return 0, nil, err
			}
			name := "未知"
			if userName != nil {
				name = *userName
			}
			created := ""
			if createdAt != nil {
				created = plugins.ISOFormat(*createdAt)
			}
			updated := ""
			if updatedAt != nil {
				updated = plugins.ISOFormat(*updatedAt)
			}
			latestMsg := ""
			if latest != nil {
				latestMsg = truncRunes(*latest, 100)
			}
			tickets = append(tickets, map[string]any{
				"id":             id,
				"title":          title,
				"category":       category,
				"status":         status,
				"priority":       priority,
				"user_name":      name,
				"created_at":     created,
				"updated_at":     updated,
				"latest_message": latestMsg,
			})
		}
		if err := rows.Err(); err != nil {
			return 0, nil, err
		}
		return 200, map[string]any{"total": total, "tickets": tickets}, nil
	})
}

func (m *ticketsModule) hAdminMessages(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		ticketID, err := ticketIDOf(req)
		if err != nil {
			return 0, nil, err
		}
		if _, err := m.loadTicket(ctx, m.pool(), ticketID, nil); err != nil {
			return 0, nil, err
		}
		rows, err := m.pool().Query(ctx,
			`SELECT msg.id, msg.message, msg.is_admin, msg.created_at, msg.user_id, u.username
			 FROM ticket_messages msg
			 LEFT JOIN web_users u ON u.id = msg.user_id
			 WHERE msg.ticket_id = $1
			 ORDER BY msg.created_at ASC`, ticketID)
		if err != nil {
			return 0, nil, err
		}
		defer rows.Close()
		out := []any{}
		for rows.Next() {
			var id int64
			var message string
			var isAdmin *bool
			var createdAt *time.Time
			var authorID *int64
			var authorName *string
			if err := rows.Scan(&id, &message, &isAdmin, &createdAt, &authorID, &authorName); err != nil {
				return 0, nil, err
			}
			admin := isAdmin != nil && *isAdmin
			var created any
			if createdAt != nil {
				created = plugins.ISOFormat(*createdAt)
			}
			var name any
			if admin {
				if authorName != nil {
					name = *authorName
				} else {
					name = "管理员"
				}
			}
			out = append(out, map[string]any{
				"id":         id,
				"message":    message,
				"is_admin":   admin,
				"created_at": created,
				"admin_name": name,
			})
		}
		if err := rows.Err(); err != nil {
			return 0, nil, err
		}
		return 200, out, nil
	})
}

func (m *ticketsModule) hAdminUpdate(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		body := bodyMap(req)
		updateData := map[string]any{}
		var statusVal, priorityVal *string
		for _, k := range []string{"status", "priority"} {
			if v, present := body[k]; present {
				updateData[k] = v
				s, ok := bodyStringLoose(v)
				if !ok {
					return 0, nil, fmt.Errorf("字段 %s 类型非法", k)
				}
				if k == "status" {
					statusVal = &s
				} else {
					priorityVal = &s
				}
			}
		}
		adminID := userIDOf(req)
		ticketID, err := ticketIDOf(req)
		if err != nil {
			return 0, nil, err
		}
		var ownerID int64
		var title, newStatus string
		err = func() error {
			tx, err := m.deps.Pool.Begin(ctx)
			if err != nil {
				return err
			}
			defer tx.Rollback(ctx)
			t, err := m.loadTicket(ctx, tx, ticketID, nil)
			if err != nil {
				return err
			}
			ownerID, title = t.UserID, t.Title
			newStatus = t.Status
			sets := []string{"updated_at = $2"}
			args := []any{ticketID, plugins.NowWall()}
			if statusVal != nil {
				args = append(args, *statusVal)
				sets = append(sets, fmt.Sprintf("status = $%d", len(args)))
				newStatus = *statusVal
			}
			if priorityVal != nil {
				args = append(args, *priorityVal)
				sets = append(sets, fmt.Sprintf("priority = $%d", len(args)))
			}
			_, err = tx.Exec(ctx,
				`UPDATE tickets SET `+strings.Join(sets, ", ")+` WHERE id = $1`, args...)
			if err != nil {
				return err
			}
			return tx.Commit(ctx)
		}()
		if err != nil {
			return 0, nil, err
		}
		// 审计随其后单独提交（svc 已 commit 的 Python 口径）。
		if err := m.audit(ctx, adminID, "update_ticket", ticketID, updateData); err != nil {
			return 0, nil, err
		}
		m.ctx.Core.Notify.UserEvent(ctx, "ticket.replied", ownerID,
			"工单状态已更新",
			fmt.Sprintf("您的工单「%s」状态已变更为：%s", title, newStatus),
			&ticketID, &adminID)
		// 第二批：状态变更后发工单状态卡（覆盖设计稿 §8.1 工单回复「不带图」原口径）。
		// 工单卡按默认开发送（库里无 tg_notify_ticket 列）；Bot 未接线时跳过。
		if m.deps.Bot != nil {
			_, _ = m.deps.Bot.SendTicketStatusCard(ctx, ownerID, ticketID)
		}
		return 200, map[string]any{"success": true, "message": "工单更新成功"}, nil
	})
}

// bodyStringLoose 把 body 标量转字符串（Python setattr 到 String 列
// 时 psycopg2 的适配口径近似）：字符串原样、数字/布尔 str 化。
func bodyStringLoose(v any) (string, bool) {
	if s, ok := v.(string); ok {
		return s, true
	}
	switch v.(type) {
	case bool, json.Number, float64, int, int64:
		return plugins.PyStr(v), true
	}
	return "", false
}

func (m *ticketsModule) audit(ctx context.Context, adminID int64, action string, ticketID int64, details map[string]any) error {
	tx, err := m.deps.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	targetType := "ticket"
	if err := m.ctx.Core.Audit.Write(ctx, tx, &adminID, action, &targetType, &ticketID, details, nil); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (m *ticketsModule) hAdminReply(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		body := bodyMap(req)
		rawMessage, messageKind := bodyStr(body, "message")
		if messageKind == kindMissing || messageKind == kindNone {
			return 422, map[string]any{"detail": "message 为必填"}, nil
		}
		if messageKind == kindBad {
			return 0, nil, fmt.Errorf("message 类型非法")
		}
		message := rawMessage
		closeTicket := plugins.PyTruthy(body["close_ticket"])
		adminID := userIDOf(req)
		ticketID, err := ticketIDOf(req)
		if err != nil {
			return 0, nil, err
		}
		var ownerID int64
		err = func() error {
			tx, err := m.deps.Pool.Begin(ctx)
			if err != nil {
				return err
			}
			defer tx.Rollback(ctx)
			t, err := m.loadTicket(ctx, tx, ticketID, nil)
			if err != nil {
				return err
			}
			ownerID = t.UserID
			now := plugins.NowWall()
			_, err = tx.Exec(ctx,
				`INSERT INTO ticket_messages (ticket_id, user_id, message, is_admin, created_at)
				 VALUES ($1,$2,$3,true,$4)`,
				ticketID, adminID, message, now)
			if err != nil {
				return err
			}
			newStatus := "open"
			if closeTicket {
				newStatus = "closed"
			}
			_, err = tx.Exec(ctx,
				`UPDATE tickets SET status=$2, updated_at=$3 WHERE id=$1`,
				ticketID, newStatus, now)
			if err != nil {
				return err
			}
			return tx.Commit(ctx)
		}()
		if err != nil {
			return 0, nil, err
		}
		if err := m.audit(ctx, adminID, "reply_ticket", ticketID,
			map[string]any{"closed": closeTicket}); err != nil {
			return 0, nil, err
		}
		req.Host.PublishEvent(ctx, "ticket.replied",
			map[string]any{"ticket_id": ticketID, "user_id": ownerID, "actor": "admin"}, nil)
		eventType := "ticket.replied"
		title := "工单有新回复"
		if closeTicket {
			eventType = "ticket.closed"
			title = "工单已关闭"
		}
		m.ctx.Core.Notify.UserEvent(ctx, eventType, ownerID, title, message,
			&ticketID, &adminID)
		// 第二批：客服回复／关闭后发工单状态卡（覆盖设计稿 §8.1 原口径）。
		if m.deps.Bot != nil {
			_, _ = m.deps.Bot.SendTicketStatusCard(ctx, ownerID, ticketID)
		}
		return 200, map[string]any{"success": true, "message": "回复成功"}, nil
	})
}

func (m *ticketsModule) hAdminClose(ctx context.Context, req *plugins.Request) (int, any, error) {
	return guard(func() (int, any, error) {
		adminID := userIDOf(req)
		ticketID, err := ticketIDOf(req)
		if err != nil {
			return 0, nil, err
		}
		var ownerID int64
		var title string
		var closedNow bool
		err = func() error {
			tx, err := m.deps.Pool.Begin(ctx)
			if err != nil {
				return err
			}
			defer tx.Rollback(ctx)
			var cerr error
			ownerID, title, closedNow, cerr = m.closeTicketOnce(ctx, tx, ticketID, nil)
			if cerr != nil {
				return cerr
			}
			return tx.Commit(ctx)
		}()
		if err != nil {
			return 0, nil, err
		}
		if err := m.audit(ctx, adminID, "close_ticket", ticketID,
			map[string]any{"already_closed": !closedNow}); err != nil {
			return 0, nil, err
		}
		// 重复关单只记审计、不再通知用户（状态已是 closed，
		// 再发「已被管理员关闭」是骚扰且与事实不符）。
		if closedNow {
			m.ctx.Core.Notify.UserEvent(ctx, "ticket.closed", ownerID,
				"工单已关闭",
				fmt.Sprintf("您的工单「%s」已被管理员关闭", title),
				&ticketID, &adminID)
			// 第二批：关闭后发工单已关闭卡（覆盖设计稿 §8.1 原口径）。
			if m.deps.Bot != nil {
				_, _ = m.deps.Bot.SendTicketStatusCard(ctx, ownerID, ticketID)
			}
		}
		return 200, map[string]any{"success": true, "message": "工单已关闭"}, nil
	})
}
