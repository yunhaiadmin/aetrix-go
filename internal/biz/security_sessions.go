package biz

import (
	"net/http"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// 账号安全面的会话四端点（列表 / 锁定 / 重命名 / 吊销）：薄胶水，
// 服务层实现留在 internal/biz/securitysvc.go（biz 自身状态）。

func (s *Server) hSessionsList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentFullUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	writeJSON(w, 200, s.listActiveSessions(ctx, user))
}

func (s *Server) hSessionLock(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	user, herr := s.currentFullUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		reqBoolField("locked"),
	})
	if !ok {
		return
	}
	if s.acctsecRateGuard(w, user.ID, "session_lock", 10) {
		return
	}
	locked, _ := vals["locked"].(bool)
	out, err := s.setSessionLock(ctx, user, params["session_id"], locked)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if out == nil {
		writeDetail(w, 404, "会话不存在")
		return
	}
	writeJSON(w, 200, out)
}

func (s *Server) hSessionRename(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	user, herr := s.currentFullUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		strField("display_name", 1, 100),
	})
	if !ok {
		return
	}
	if s.acctsecRateGuard(w, user.ID, "session_rename", 10) {
		return
	}
	name, _ := vals["display_name"].(string)
	out, err := s.renameSession(ctx, user, params["session_id"], name)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if out == nil {
		writeDetail(w, 404, "会话不存在")
		return
	}
	writeJSON(w, 200, out)
}

func (s *Server) hSessionRevoke(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	user, herr := s.currentFullUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	if s.acctsecRateGuard(w, user.ID, "session_revoke", 10) {
		return
	}
	done, err := s.revokeSession(ctx, user, params["session_id"])
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if !done {
		writeDetail(w, 404, "会话不存在")
		return
	}
	// 吊销的是当前浏览器自己的网页会话（或网页专用图片令牌所在设备）时，
	// 本浏览器的图片鉴权 Cookie 一并清除。
	if tok, ok := bearerToken(r); ok {
		if payload := s.jwtDecode(tok, "access"); payload != nil {
			if fid, _ := payload["fid"].(string); fid != "" && params["session_id"] == "web:"+fid {
				webauth.ClearImageCookie(w, r)
			}
		}
	}
	if sid := strings.TrimSpace(params["session_id"]); sid == "device:"+webPortalDeviceIDBiz {
		webauth.ClearImageCookie(w, r)
	}
	out := newPyObj()
	out.Set("revoked", true)
	writeJSON(w, 200, out)
}
