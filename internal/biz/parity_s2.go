package biz

import (
	"net/http"
	"strconv"
)

// S2 对拍内省端点（BIZ_PARITY=1 时登记，与 py_s2_harness 的
// /__parity/* 同形）：服务层裁决直查——子账号经济动作门
// （S2 范围内无 HTTP 端点触发）与 TG 登录令牌签发（机器人
// 侧动作、无 HTTP 入口）。

func (s *Server) paritySubForbid(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	uid, err := strconv.ParseInt(r.URL.Query().Get("user_id"), 10, 64)
	if err != nil {
		writeDetail(w, 422, "user_id invalid")
		return
	}
	user := s.fullUserByIDOpt(ctx, uid)
	if user == nil {
		writeDetail(w, 404, "user not found")
		return
	}
	out := newPyObj()
	if herr := forbidSubAccount(user); herr != nil {
		out.Set("status", PyNum{Raw: strconv.Itoa(herr.Status)})
		out.Set("detail", herr.Detail)
	} else {
		out.Set("status", PyNum{Raw: "200"})
		out.Set("detail", "")
	}
	writeJSON(w, 200, out)
}

func (s *Server) parityTgLoginToken(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	uid, err := strconv.ParseInt(r.URL.Query().Get("user_id"), 10, 64)
	if err != nil {
		writeDetail(w, 422, "user_id invalid")
		return
	}
	user := s.fullUserByIDOpt(ctx, uid)
	if user == nil {
		writeDetail(w, 404, "user not found")
		return
	}
	tgid := int64(0)
	if user.TelegramID != nil {
		tgid = *user.TelegramID
	}
	out := newPyObj()
	out.Set("token", s.createLoginToken(uid, tgid))
	_ = ctx
	writeJSON(w, 200, out)
}
