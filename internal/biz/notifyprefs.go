package biz

// DV-87 补迁：panel 通知偏好（TG 私聊开关）。
//
//   - GET  /api/panel/notify-prefs       api/panel.py + notify_prefs.get_prefs
//   - PUT  /api/panel/notify-prefs
//
// 鉴权统一 currentUser；panel 面信封 {code:0,msg:"ok",data}
// ＋ PANEL_V4_ENABLED 守卫（与 hPanelServer 同）。
//
// 2026-12-19：站内信 in_app 通道退役，原文件里的四条用户站内消息
// HTTP 面（GET /api/user/messages、unread-count、POST {id}/read、
// read-all）一并删除；本文件只保留实际在用的 TG 通知偏好。

import (
	"context"
	"net/http"
	"strconv"
	"strings"
)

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
