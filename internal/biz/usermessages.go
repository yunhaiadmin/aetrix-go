package biz

// DV-87 补迁：站内信 HTTP 面与 panel 通知偏好（第 7 步删
// Python 前的欠账补齐）。S4 只落了 internal/notify 服务层
// （InApp 落库、未读数、单条已读、列表查询），HTTP 读/已读
// 面此前在 Go biz 无同形路由——本文件按 cedar 现行实现逐条
// 对齐（2026-12-03 亲核：cedar main aa3d3bdb 与参照克隆在
// 这六条端点上零差异）：
//
//   - GET  /api/user/messages            api/user.py get_messages
//   - GET  /api/user/messages/unread-count
//   - POST /api/user/messages/{message_id}/read
//   - POST /api/user/messages/read-all
//   - GET  /api/panel/notify-prefs       api/panel.py + notify_prefs.get_prefs
//   - PUT  /api/panel/notify-prefs
//
// 鉴权统一 get_current_user（currentUser）；消息面无信封
// （response_model 直出），panel 面信封 {code:0,msg:"ok",data}
// ＋ PANEL_V4_ENABLED 守卫（与 hPanelServer 同）。

import (
	"context"
	"net/http"
	"strconv"
	"strings"
)

// ---- 站内信 ----

func (s *Server) hUserMessages(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	unreadOnly, ok := queryBool(w, r, "unread_only", false)
	if !ok {
		return
	}
	// limit 缺省 50、收口 [1,200]（handler 层 max/min 夹，
	// 不是报错）；解析失败走 FastAPI int_parsing 422。
	limit := int64(50)
	if raw := optQueryStr(r, "limit"); raw != nil {
		n, ok := parseIntParam(w, *raw, []any{"query", "limit"})
		if !ok {
			return
		}
		limit = n
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 200 {
		limit = 200
	}
	msgs := s.notify.GetMessages(ctx, user.ID, int(limit), unreadOnly)

	// from_user 是发送者 username（relationship 口径：无发送
	// 者/发送者行不存在 → null），批量回查一次。
	names := map[int64]string{}
	seen := map[int64]bool{}
	fromIDs := []int64{}
	for _, m := range msgs {
		if m.FromUserID != nil && !seen[*m.FromUserID] {
			seen[*m.FromUserID] = true
			fromIDs = append(fromIDs, *m.FromUserID)
		}
	}
	if len(fromIDs) > 0 {
		rows, err := s.pool.Query(ctx,
			`SELECT id, username FROM web_users WHERE id = ANY($1)`, fromIDs)
		if err == nil {
			for rows.Next() {
				var id int64
				var name string
				if err := rows.Scan(&id, &name); err == nil {
					names[id] = name
				}
			}
			rows.Close()
		}
	}

	arr := make([]any, 0, len(msgs))
	for _, m := range msgs {
		o := newPyObj()
		o.Set("id", PyNum{Raw: itoa64(m.ID)})
		o.Set("title", m.Title)
		o.Set("content", m.Content)
		o.Set("message_type", m.MessageType)
		if m.RelatedID != nil {
			o.Set("related_id", PyNum{Raw: itoa64(*m.RelatedID)})
		} else {
			o.Set("related_id", nil)
		}
		o.Set("is_read", m.IsRead)
		o.Set("created_at", pyISO(m.CreatedAt))
		var fromName any
		if m.FromUserID != nil {
			if name, ok := names[*m.FromUserID]; ok {
				fromName = name
			}
		}
		o.Set("from_user", fromName)
		arr = append(arr, o)
	}
	writeJSON(w, http.StatusOK, arr)
}

func (s *Server) hUserMessagesUnreadCount(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	out := newPyObj()
	out.Set("unread_count", PyNum{Raw: itoa64(s.notify.GetUnreadCount(ctx, user.ID))})
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hUserMessageRead(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	user, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	mid, ok := parseIntParam(w, params["message_id"], []any{"path", "message_id"})
	if !ok {
		return
	}
	// mark_as_read：消息不存在或不属于本人 → 404；已读再标
	// 仍成功（幂等，read_at 刷新＋未读数回推在服务层）。
	if !s.notify.MarkAsRead(ctx, mid, user.ID) {
		writeDetail(w, http.StatusNotFound, "消息不存在")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("message", "消息已标记为已读")
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hUserMessagesReadAll(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	s.notify.MarkAllAsRead(ctx, user.ID)
	out := newPyObj()
	out.Set("success", true)
	out.Set("message", "所有消息已标记为已读")
	writeJSON(w, http.StatusOK, out)
}

// ---- panel 通知偏好 ----

var notifyPrefsFields = []fieldSpec{
	optBoolField("seek"),
	optBoolField("expiry"),
}

// notifyPrefsOf 直查两列当前值（对齐 handler 的 db.refresh
// 回读口径；行恒存在，查失败按 get_prefs 的缺值口径回
// True/True，不把偏好读面打成 500）。
func (s *Server) notifyPrefsOf(ctx context.Context, userID int64) (bool, bool) {
	var seek, expiry bool
	err := s.pool.QueryRow(ctx,
		`SELECT tg_notify_seek, tg_notify_expiry FROM web_users
		 WHERE id = $1`, userID).Scan(&seek, &expiry)
	if err != nil {
		return true, true
	}
	return seek, expiry
}

func panelNotifyPrefsOut(seek, expiry bool) *PyObj {
	data := newPyObj()
	data.Set("seek", seek)
	data.Set("expiry", expiry)
	out := newPyObj()
	out.Set("code", PyNum{Raw: "0"})
	out.Set("msg", "ok")
	out.Set("data", data)
	return out
}

func (s *Server) hPanelNotifyPrefsGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if !panelV4Enabled() {
		writeDetail(w, http.StatusForbidden, "面板 v4 未启用")
		return
	}
	ctx := r.Context()
	user, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	seek, expiry := s.notifyPrefsOf(ctx, user.ID)
	writeJSON(w, http.StatusOK, panelNotifyPrefsOut(seek, expiry))
}

func (s *Server) hPanelNotifyPrefsPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if !panelV4Enabled() {
		writeDetail(w, http.StatusForbidden, "面板 v4 未启用")
		return
	}
	ctx := r.Context()
	user, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, notifyPrefsFields)
	if !ok {
		return
	}
	// 只更新本次传入（非 null）的类别；都没传则不发 UPDATE，
	// 与 Python ORM 无变更 commit 的终态一致。
	sets := []string{}
	args := []any{}
	if v := vals["seek"]; v != nil {
		args = append(args, v.(bool))
		sets = append(sets, "tg_notify_seek = $"+strconv.Itoa(len(args)))
	}
	if v := vals["expiry"]; v != nil {
		args = append(args, v.(bool))
		sets = append(sets, "tg_notify_expiry = $"+strconv.Itoa(len(args)))
	}
	if len(sets) > 0 {
		args = append(args, user.ID)
		_, _ = s.pool.Exec(ctx,
			`UPDATE web_users SET `+strings.Join(sets, ", ")+
				` WHERE id = $`+strconv.Itoa(len(args)), args...)
	}
	seek, expiry := s.notifyPrefsOf(ctx, user.ID)
	writeJSON(w, http.StatusOK, panelNotifyPrefsOut(seek, expiry))
}
