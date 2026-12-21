package biz

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/safego"
)

// 本文件是 D2 常驻分发路由（移植 cedar backend/api/plugin_dispatch.py）：
//   - 用户侧 ALL /api/plugins/{plugin_id}/{path}
//   - 管理侧 ALL /api/admin/plugins/{plugin_id}/ext/{path}
//
// 宿主先鉴权（用户侧 get_current_user / 管理侧 get_current_admin），
// 再进宿主 dispatch；未启用/未登记/无路由一律由宿主回 404 口径。
// 管理侧非 GET 且分发成功（<400）时另起事务写审计
// plugin_admin_dispatch（Python 侧走线程池异步写、失败只记日志，
// Go 侧 goroutine 等价）。

// readDispatchBody 对齐 plugin_dispatch._read_body：空体/坏 JSON →
// nil；dict 原样；非 dict 包 {"value": parsed}。
func readDispatchBody(r *http.Request) any {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil || len(raw) == 0 {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil
	}
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{"value": v}
}

func queryFirst(r *http.Request) map[string]string {
	out := map[string]string{}
	for k, vs := range r.URL.Query() {
		if len(vs) > 0 {
			out[k] = vs[0]
		}
	}
	return out
}

func (s *Server) dispatchUser(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	user, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body := readDispatchBody(r)
	userInfo := map[string]any{"user_id": user.ID, "username": user.Username}
	status, payload := s.host.Dispatch(ctx, s.pool, params["plugin_id"], "user",
		r.Method, params["path"], queryFirst(r), body, userInfo)
	writeJSON(w, status, payload)
}

func (s *Server) dispatchAdmin(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body := readDispatchBody(r)
	userInfo := map[string]any{"user_id": admin.ID, "username": admin.Username, "admin": true}
	status, payload := s.host.Dispatch(ctx, s.pool, params["plugin_id"], "admin",
		r.Method, params["path"], queryFirst(r), body, userInfo)
	if r.Method != "GET" && status < 400 {
		details := map[string]any{
			"plugin_id": params["plugin_id"],
			"method":    r.Method,
			"path":      params["path"],
		}
		ip := clientIP(r)
		adminID := admin.ID
		safego.Go(s.log, "biz-plugin-admin-audit", func() {
			s.auditSync(context.WithoutCancel(ctx), adminID,
				"plugin_admin_dispatch", "plugin", nil, details, ip)
		})
	}
	writeJSON(w, status, payload)
}

// ---------------- 对拍内省端点（BIZ_PARITY=1 才挂载） ----------------

func (s *Server) parityPublish(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	body := readDispatchBody(r)
	m, _ := body.(map[string]any)
	eventType, _ := m["event_type"].(string)
	payload, _ := m["payload"].(map[string]any)
	if payload == nil {
		payload = map[string]any{}
	}
	n := s.host.PublishEvent(ctx, eventType, payload, nil)
	writeJSON(w, 200, map[string]any{"delivered": n})
}

func (s *Server) parityFlushProactive(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	sent := s.proact.FlushDue(r.Context(), time.Time{})
	writeJSON(w, 200, map[string]any{"sent": sent})
}

func (s *Server) parityMetadata(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	body := readDispatchBody(r)
	m, _ := body.(map[string]any)
	op, _ := m["op"].(string)
	sourceID, _ := m["source_id"].(string)
	switch op {
	case "search":
		title, _ := m["title"].(string)
		kind, _ := m["kind"].(string)
		res, found := s.host.MetadataSearch(ctx, sourceID, title, m["year"], kind)
		writeJSON(w, 200, map[string]any{"found": found, "result": res})
	case "fetch":
		extID, _ := m["external_id"].(string)
		res, found := s.host.MetadataFetch(ctx, sourceID, extID)
		writeJSON(w, 200, map[string]any{"found": found, "result": res})
	default:
		writeDetail(w, 400, "op 须为 search/fetch")
	}
}

func (s *Server) parityState(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	tasks := s.host.Scheduler.Registered()
	taskList := make([]any, 0, len(tasks))
	for _, t := range tasks {
		taskList = append(taskList, []any{t[0], t[1]})
	}
	writeJSON(w, 200, map[string]any{
		"subscriptions":    s.host.Bus.Subscriptions(),
		"tasks":            taskList,
		"metadata_sources": s.host.MetadataSources(),
		"registered":       s.host.RegisteredPlugins(),
	})
}
