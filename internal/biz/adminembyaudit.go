package biz

// S5a：/api/admin/emby 写操作审计中间件（emby_server/audit.py 的
// AdminWriteAuditMiddleware 等价实现）。挂在该前缀下的端点在
// Python 侧不自写审计——成功（2xx/3xx）的 POST/PUT/PATCH/DELETE
// 由中间件统一落 admin_logs：动作名按 (方法, 归一化路径模板)
// 查表，未命中回落 emby_admin_write；身份只认 Bearer JWT 解析出的
// 启用 staff（不走 get_current_admin 的 freshness/角色门）；
// target_id 恒 None；details 只含 method/path/client_ip/
// admin_user_id + 端点经 context 挂的 audit_extra（保留键禁覆盖）。

import (
	"context"
	"net/http"
	"regexp"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

const embyAdminPrefix = "/api/admin/emby"

var embyAuditActions = map[[2]string][2]string{
	{"POST", "/libraries"}:              {"emby_create_library", "library"},
	{"PUT", "/libraries/{}"}:            {"emby_update_library", "library"},
	{"DELETE", "/libraries/{}"}:         {"emby_delete_library", "library"},
	{"POST", "/libraries/{}/scan"}:      {"emby_scan_library", "library"},
	{"POST", "/libraries/{}/cover"}:     {"emby_upload_library_cover", "library"},
	{"DELETE", "/libraries/{}/cover"}:   {"emby_remove_library_cover", "library"},
	{"POST", "/libraries/virtual"}:      {"emby_generate_virtual_libraries", "library"},
	{"POST", "/libraries/repair/run"}:   {"emby_run_repair", "library"},
	{"DELETE", "/scan-queue/{}"}:        {"emby_scan_cancel", "library"},
	{"DELETE", "/items/{}"}:             {"emby_delete_item", "media_item"},
	{"DELETE", "/sessions/{}"}:          {"emby_stop_session", "playback_session"},
	{"POST", "/scrape/probe/reset"}:     {"emby_probe_queue_reset", "probe"},
	{"POST", "/115/accounts"}:           {"emby_create_pan115", "pan115_account"},
	{"PUT", "/115/accounts/{}"}:         {"emby_update_pan115", "pan115_account"},
	{"DELETE", "/115/accounts/{}"}:      {"emby_delete_pan115", "pan115_account"},
	{"POST", "/115/accounts/{}/verify"}: {"emby_verify_pan115", "pan115_account"},
	{"POST", "/mounts"}:                 {"emby_create_mount", "storage_mount"},
	{"PUT", "/mounts/{}"}:               {"emby_update_mount", "storage_mount"},
	{"DELETE", "/mounts/{}"}:            {"emby_delete_mount", "storage_mount"},
}

// literalSegments 是 ACTION_TABLE 出现过的字面量段集合：这些段
// 永远不当 id 收敛（115、virtual 等）。
var embyAuditLiteralSegments = func() map[string]bool {
	out := map[string]bool{}
	for key := range embyAuditActions {
		for _, seg := range strings.Split(strings.Trim(key[1], "/"), "/") {
			if seg != "" && seg != "{}" {
				out[seg] = true
			}
		}
	}
	return out
}()

var itemIDSegmentRe = regexp.MustCompile(`^(?:[0-9a-fA-F]{16,}|[0-9a-fA-F-]{20,})$`)
var sessionKeyRe = regexp.MustCompile(`^s[0-9A-Za-z_-]{8,}$`)

// normalizeEmbyPath 对齐 audit.normalize_path：剥前缀后逐段收敛。
func normalizeEmbyPath(path string) string {
	tail := path
	if i := strings.Index(tail, "?"); i >= 0 {
		tail = tail[:i]
	}
	if strings.HasPrefix(tail, embyAdminPrefix) {
		tail = tail[len(embyAdminPrefix):]
	}
	var segments []string
	for _, seg := range strings.Split(tail, "/") {
		if seg != "" {
			segments = append(segments, seg)
		}
	}
	out := make([]string, 0, len(segments))
	for i, seg := range segments {
		switch {
		case embyAuditLiteralSegments[seg]:
			out = append(out, seg)
		case pyIsDigit(seg) || itemIDSegmentRe.MatchString(seg):
			out = append(out, "{}")
		case i == len(segments)-1 && sessionKeyRe.MatchString(seg):
			out = append(out, "{}")
		default:
			out = append(out, seg)
		}
	}
	return "/" + strings.Join(out, "/")
}

// embyAuditLookup 对齐 audit.lookup。
func embyAuditLookup(method, path string) (string, string) {
	template := normalizeEmbyPath(path)
	if hit, ok := embyAuditActions[[2]string{method, template}]; ok {
		return hit[0], hit[1]
	}
	if strings.HasSuffix(template, "/{}") {
		if hit, ok := embyAuditActions[[2]string{method, template[:len(template)-len("/{}")]}]; ok {
			return hit[0], hit[1]
		}
	}
	trimmed := strings.Trim(template, "/")
	target := ""
	if trimmed != "" {
		target = strings.Split(trimmed, "/")[0]
	}
	if target == "" {
		target = "emby"
	}
	return "emby_admin_write", target
}

// auditExtraCtxKey 承载端点自助富化（request.state.audit_extra）。
type auditExtraCtxKey struct{}

type auditExtraHolder struct{ extra *PyObj }

// setAuditExtra 供端点在成功路径上挂业务细节（中间件合并时
// method/path/admin_user_id/client_ip 四保留键不可覆盖）。
func setAuditExtra(r *http.Request, extra *PyObj) {
	if holder, ok := r.Context().Value(auditExtraCtxKey{}).(*auditExtraHolder); ok && holder != nil {
		holder.extra = extra
	}
}

type statusCaptureWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (w *statusCaptureWriter) WriteHeader(code int) {
	if !w.wrote {
		w.status = code
		w.wrote = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusCaptureWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.status = 200
		w.wrote = true
	}
	return w.ResponseWriter.Write(b)
}

// withEmbyWriteAudit 复刻中间件：仅该前缀的写方法进入，
// 响应 <400 且能从 Bearer 解析出启用 staff 时落一行。
func (s *Server) withEmbyWriteAudit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := r.Method
		isWrite := method == "POST" || method == "PUT" ||
			method == "PATCH" || method == "DELETE"
		if !isWrite || !strings.HasPrefix(r.URL.Path, embyAdminPrefix) {
			next.ServeHTTP(w, r)
			return
		}
		holder := &auditExtraHolder{}
		r = r.WithContext(context.WithValue(r.Context(), auditExtraCtxKey{}, holder))
		cw := &statusCaptureWriter{ResponseWriter: w, status: 500}
		next.ServeHTTP(cw, r)
		if cw.status < 200 || cw.status >= 400 {
			return
		}
		s.recordEmbyWriteAudit(r, holder.extra)
	})
}

func (s *Server) recordEmbyWriteAudit(r *http.Request, extra *PyObj) {
	defer func() { _ = recover() }()
	auth := r.Header.Get("Authorization")
	if len(auth) < 7 || !strings.EqualFold(auth[:7], "bearer ") {
		return
	}
	uid, ok := webauth.ResolveUserID(s.secret, strings.TrimSpace(auth[7:]))
	if !ok {
		return
	}
	ctx := r.Context()
	// is_staff/is_active 可空（审计 R6）：指针中转扫，NULL 按
	// Python falsy 落 false——曾扫进普通 bool，NULL 行审计被
	// 静默丢弃。
	var isStaffPtr, isActivePtr *bool
	err := s.pool.QueryRow(ctx,
		`SELECT is_staff, is_active FROM web_users WHERE id = $1`, uid).
		Scan(&isStaffPtr, &isActivePtr)
	isStaff := isStaffPtr != nil && *isStaffPtr
	isActive := isActivePtr != nil && *isActivePtr
	if err != nil || !isStaff || !isActive {
		return
	}
	action, targetType := embyAuditLookup(r.Method, r.URL.Path)
	ip := s.authlogClientIP(r)
	details := newPyObj()
	details.Set("method", r.Method)
	details.Set("path", normalizeEmbyPath(r.URL.Path))
	details.Set("client_ip", ip)
	details.Set("admin_user_id", PyNum{Raw: itoa64(uid)})
	if extra != nil {
		for _, k := range extra.Keys {
			switch k {
			case "method", "path", "admin_user_id", "client_ip":
				// 保留键禁覆盖。
			default:
				details.Set(k, extra.Vals[k])
			}
		}
	}
	var ipPtr *string
	if ip != "" {
		ipPtr = &ip
	}
	if err := s.core.Audit.Write(ctx, s.pool, &uid, action, &targetType,
		nil, details, ipPtr); err != nil {
		s.log.Warn("emby write audit failed", "action", action, "error", err)
	}
}
