package biz

// S5b · F12 后半（api/admin_ops.py 后半 + share_guard.py +
// access_guard.py）：设备管理、登录日志、防共享策略、访问防护。

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// devicesLimitOffset 对齐 devices/login-logs 的内联钳制：
// offset=max(0)、limit=min(max(1),300)，解析失败回缺省。
func devicesLimitOffset(r *http.Request) (int, int) {
	limit := 100
	offset := 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			limit = n
		}
	}
	if raw := r.URL.Query().Get("offset"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			offset = n
		}
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 300 {
		limit = 300
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

func deviceLimitPerUser(ctx context.Context, s *Server) int64 {
	raw := s.cfg.GetString(ctx, "device_limit_per_user", "")
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || raw == "" {
		n = 0
	}
	if n < 0 {
		n = 0
	}
	return n
}

func deviceAutoEvict(ctx context.Context, s *Server) bool {
	raw := strings.ToLower(strings.TrimSpace(
		s.cfg.GetString(ctx, "device_limit_auto_evict", "")))
	switch raw {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func (s *Server) hAdminDevicesStats(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	cutoff := webauth.NowWall().Add(-30 * 24 * time.Hour)
	var total, active30, blocked, users int64
	err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*),
		  COUNT(*) FILTER (WHERE is_blocked IS FALSE AND last_seen_at >= $1),
		  COUNT(*) FILTER (WHERE is_blocked IS TRUE),
		  COUNT(DISTINCT user_id)
		FROM user_devices`, cutoff).Scan(&total, &active30, &blocked, &users)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_devices_stats_count_user_devices_failed", "查询失败")
		return
	}
	out := newPyObj()
	out.Set("total", total)
	out.Set("active_30d", active30)
	out.Set("blocked", blocked)
	out.Set("users", users)
	out.Set("limit_per_user", deviceLimitPerUser(ctx, s))
	out.Set("auto_evict", deviceAutoEvict(ctx, s))
	out.Set("active_days", int64(30))
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminDevicesList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	q := r.URL.Query()
	args := []any{}
	where := []string{}
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	if raw := q.Get("user_id"); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n != 0 {
			where = append(where, "d.user_id = "+addArg(n))
		}
	}
	if q.Get("only_blocked") == "true" {
		where = append(where, "d.is_blocked IS TRUE")
	}
	if kw := q.Get("keyword"); kw != "" {
		p := addArg("%" + kw + "%")
		where = append(where, fmt.Sprintf(
			"(d.device_id ILIKE %s OR d.name ILIKE %s OR d.client ILIKE %s OR d.ip ILIKE %s OR u.username ILIKE %s)",
			p, p, p, p, p))
	}
	whereSQL := ""
	if len(where) > 0 {
		whereSQL = " WHERE " + strings.Join(where, " AND ")
	}
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM user_devices d
		 LEFT JOIN web_users u ON u.id = d.user_id`+whereSQL,
		args...).Scan(&total); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_devices_list_count_user_devices_failed", "查询失败")
		return
	}
	limit, offset := devicesLimitOffset(r)
	pageArgs := append(append([]any{}, args...), limit, offset)
	rows, err := s.pool.Query(ctx,
		`SELECT d.id, d.user_id, `+deviceColsPrefixed()+`, u.username, u.is_active
		 FROM user_devices d LEFT JOIN web_users u ON u.id = d.user_id`+
			whereSQL+` ORDER BY d.last_seen_at DESC LIMIT $`+
			strconv.Itoa(len(pageArgs)-1)+` OFFSET $`+strconv.Itoa(len(pageArgs)),
		pageArgs...)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_devices_list_query_user_devices_failed", "查询失败")
		return
	}
	defer rows.Close()
	cutoff := webauth.NowWall().Add(-30 * 24 * time.Hour)
	items := []any{}
	for rows.Next() {
		var rowID, userID int64
		d := &deviceRow{}
		var username *string
		var userActive *bool
		var isBlocked, locked *bool
		if err := rows.Scan(&rowID, &userID, &d.DeviceID, &d.Name, &d.Client,
			&d.AppVersion, &d.IP, &isBlocked, &locked, &d.FirstSeenAt,
			&d.LastSeenAt, &username, &userActive); err != nil {
			writeCodedError(w, http.StatusInternalServerError, "admin_devices_list_scan_user_devices_failed", "查询失败")
			return
		}
		// is_blocked/locked 可空口径：NULL 落 false（L-056 同型，
		// 管理端设备列表与用户端 listDevices 同列同扫）。
		if isBlocked != nil {
			d.IsBlocked = *isBlocked
		}
		if locked != nil {
			d.Locked = *locked
		}
		item := deviceDTO(d)
		item.Set("user_id", userID)
		if username != nil {
			item.Set("username", *username)
		} else {
			item.Set("username", fmt.Sprintf("用户 #%d", userID))
		}
		item.Set("is_user_active", userActive != nil && *userActive)
		online := d.LastSeenAt == nil || !d.LastSeenAt.Before(cutoff)
		item.Set("is_online_recent", online)
		items = append(items, item)
	}
	out := newPyObj()
	out.Set("total", total)
	out.Set("devices", items)
	writeJSON(w, http.StatusOK, out)
}

func deviceColsPrefixed() string {
	parts := []string{}
	for _, c := range []string{"device_id", "name", "client", "app_version",
		"ip", "is_blocked", "locked", "first_seen_at", "last_seen_at"} {
		parts = append(parts, "d."+c)
	}
	return strings.Join(parts, ", ")
}

// deviceUserIDQuery 取必填 query 参数 user_id（缺失/非法 → 422）。
func deviceUserIDQuery(w http.ResponseWriter, r *http.Request) (int64, bool) {
	raw := r.URL.Query().Get("user_id")
	if raw == "" {
		validationError(w, "missing", []any{"query", "user_id"},
			"Field required", nil, "")
		return 0, false
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		validationError(w, "int_parsing", []any{"query", "user_id"},
			"Input should be a valid integer, unable to parse string as an integer", raw, "")
		return 0, false
	}
	return n, true
}

func (s *Server) hAdminDeviceUpdate(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	// FastAPI 口径：query 与 body 的校验错误聚合一次返回。
	var aggErrs []fieldError
	var userID int64
	rawUID := r.URL.Query().Get("user_id")
	if rawUID == "" {
		aggErrs = append(aggErrs, fieldError{typ: "missing",
			loc: []any{"query", "user_id"}, msg: "Field required", input: nil})
	} else if n, perr := strconv.ParseInt(rawUID, 10, 64); perr != nil {
		aggErrs = append(aggErrs, fieldError{typ: "int_parsing",
			loc:   []any{"query", "user_id"},
			msg:   "Input should be a valid integer, unable to parse string as an integer",
			input: rawUID})
	} else {
		userID = n
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, bodyErrs := validateFieldsCollect(body,
		[]fieldSpec{reqBoolField("is_blocked")})
	aggErrs = append(aggErrs, bodyErrs...)
	if len(aggErrs) > 0 {
		writeFieldErrors(w, aggErrs)
		return
	}
	isBlocked, _ := fields["is_blocked"].(bool)
	deviceID := params["device_id"]
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_device_update_tx_begin_failed", "操作失败")
		return
	}
	defer tx.Rollback(ctx)
	var rowID int64
	err = tx.QueryRow(ctx,
		`SELECT id FROM user_devices WHERE user_id = $1 AND device_id = $2`,
		userID, deviceID).Scan(&rowID)
	if err == pgx.ErrNoRows {
		writeDetail(w, http.StatusNotFound, "设备不存在")
		return
	}
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_device_update_query_user_devices_failed", "查询失败")
		return
	}
	if _, err := tx.Exec(ctx,
		`UPDATE user_devices SET is_blocked = $1 WHERE id = $2`,
		isBlocked, rowID); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_device_update_update_user_devices_is_blocked_failed", "操作失败")
		return
	}
	if isBlocked {
		if _, err := tx.Exec(ctx,
			`UPDATE emby_api_tokens SET is_revoked = true
			 WHERE user_id = $1 AND device_id = $2`,
			userID, deviceID); err != nil {
			writeCodedError(w, http.StatusInternalServerError, "admin_device_update_update_emby_api_tokens_is_revoked_failed", "操作失败")
			return
		}
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_device_update_tx_commit_failed", "操作失败")
		return
	}
	details := newPyObj()
	details.Set("device_id", deviceID)
	details.Set("user_id", userID)
	details.Set("is_blocked", isBlocked)
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "update_device",
		strPtr("user_device"), &rowID, details, nil)
	message := "设备已解封"
	if isBlocked {
		message = "设备已封禁，该设备需重新登录且会被拒绝"
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("message", message)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminDeviceDelete(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	userID, okQ := deviceUserIDQuery(w, r)
	if !okQ {
		return
	}
	deviceID := params["device_id"]
	ctx := r.Context()
	removed, err := s.removeDevice(ctx, nil, userID, deviceID, true)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_device_delete_remove_device_failed", "操作失败")
		return
	}
	if !removed {
		writeDetail(w, http.StatusNotFound, "设备不存在")
		return
	}
	s.auditSync(ctx, admin.ID, "remove_device", "user_device", nil,
		map[string]any{"device_id": deviceID, "user_id": userID}, "")
	// Python 端点无 return → 响应体 null（现行行为复刻；其源码里
	// 的 success 文案是 revoke_emby_token 的不可达死代码）。
	writeJSON(w, http.StatusOK, nil)
}

func (s *Server) hAdminEmbyTokenRevoke(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	tokenID, _ := strconv.ParseInt(params["token_id"], 10, 64)
	ctx := r.Context()
	var userID int64
	// device_id 可空口径：指针中转扫，NULL 按空串落值（R7 硬化）。
	var deviceIDPtr *string
	err := s.pool.QueryRow(ctx,
		`SELECT user_id, device_id FROM emby_api_tokens WHERE id = $1`,
		tokenID).Scan(&userID, &deviceIDPtr)
	deviceID := ""
	if deviceIDPtr != nil {
		deviceID = *deviceIDPtr
	}
	if err == pgx.ErrNoRows {
		writeDetail(w, http.StatusNotFound, "令牌不存在")
		return
	}
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_emby_token_revoke_query_emby_api_tokens_failed", "查询失败")
		return
	}
	tag, err := s.pool.Exec(ctx,
		`UPDATE emby_api_tokens SET is_revoked = true
		 WHERE id = $1 AND user_id = $2`, tokenID, userID)
	if err != nil || tag.RowsAffected() == 0 {
		writeDetail(w, http.StatusNotFound, "令牌不存在")
		return
	}
	s.auditSync(ctx, admin.ID, "revoke_emby_token", "emby_api_token",
		&tokenID, map[string]any{"user_id": userID, "device_id": deviceID},
		"")
	out := newPyObj()
	out.Set("success", true)
	out.Set("user_id", userID)
	out.Set("device_id", deviceID)
	writeJSON(w, http.StatusOK, out)
}

// ---- 登录日志 ----

var loginReasonOrder = []string{
	"portal_login", "portal_login_failed", "admin_login",
	"admin_login_failed", "emby_login", "emby_login_failed",
	"device_limit", "player_blacklisted", "decoy_code",
	"password_change", "password_change_failed", "email_change",
	"email_change_failed", "password_reset_request", "password_reset",
	"password_reset_failed", "admin_password_change_failed",
	"admin_magic_login", "admin_magic_login_failed", "share_guard",
}

func (s *Server) hAdminLoginLogs(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	q := r.URL.Query()
	args := []any{}
	where := []string{}
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	if v := strings.TrimSpace(q.Get("username")); v != "" {
		where = append(where, "username ILIKE "+addArg("%"+v+"%"))
	}
	if v := strings.TrimSpace(q.Get("ip")); v != "" {
		where = append(where, "ip ILIKE "+addArg("%"+v+"%"))
	}
	if v := q.Get("reason"); v != "" {
		where = append(where, "reason = "+addArg(v))
	}
	if raw := q.Get("success"); raw != "" {
		where = append(where, "success = "+addArg(raw == "true"))
	}
	whereSQL := ""
	if len(where) > 0 {
		whereSQL = " WHERE " + strings.Join(where, " AND ")
	}
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM login_logs`+whereSQL, args...).Scan(&total); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_login_logs_count_login_logs_failed", "查询失败")
		return
	}
	limit, offset := devicesLimitOffset(r)
	pageArgs := append(append([]any{}, args...), limit, offset)
	rows, err := s.pool.Query(ctx,
		`SELECT id, user_id, username, ip, region, user_agent, success,
		   reason, detail, created_at FROM login_logs`+whereSQL+
			` ORDER BY created_at DESC LIMIT $`+strconv.Itoa(len(pageArgs)-1)+
			` OFFSET $`+strconv.Itoa(len(pageArgs)), pageArgs...)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_login_logs_query_login_logs_failed", "查询失败")
		return
	}
	items := []any{}
	for rows.Next() {
		var id int64
		var userID *int64
		var username, ip, userAgent, reason, detail *string
		var region *string
		var success *bool
		var createdAt *time.Time
		if err := rows.Scan(&id, &userID, &username, &ip, &region,
			&userAgent, &success, &reason, &detail, &createdAt); err != nil {
			rows.Close()
			writeCodedError(w, http.StatusInternalServerError, "admin_login_logs_scan_login_logs_failed", "查询失败")
			return
		}
		item := newPyObj()
		item.Set("id", id)
		item.Set("user_id", userID)
		item.Set("username", username)
		item.Set("ip", ip)
		item.Set("region", strOrDefault(region, ""))
		item.Set("user_agent", userAgent)
		item.Set("success", success != nil && *success)
		item.Set("reason", reason)
		reasonText := strPtrVal(reason)
		label, known := loginReasons[reasonText]
		if !known {
			if reasonText == "" {
				label = "-"
			} else {
				label = reasonText
			}
		}
		item.Set("reason_label", label)
		item.Set("detail", detail)
		item.Set("created_at", isoOrNull(createdAt))
		items = append(items, item)
	}
	rows.Close()
	since := webauth.NowWall().Add(-24 * time.Hour)
	var failed24, risk24 int64
	if err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*) FILTER (WHERE success IS FALSE AND created_at >= $1),
		  COUNT(*) FILTER (WHERE reason IN ('device_limit', 'decoy_code')
		    AND created_at >= $1)
		FROM login_logs`, since).Scan(&failed24, &risk24); err != nil {
		s.log.Warn("login summary counts read failed", "error", err)
	}
	summary := newPyObj()
	summary.Set("failed_24h", failed24)
	summary.Set("risk_24h", risk24)
	reasons := []any{}
	for _, key := range loginReasonOrder {
		item := newPyObj()
		item.Set("value", key)
		item.Set("label", loginReasons[key])
		reasons = append(reasons, item)
	}
	out := newPyObj()
	out.Set("total", total)
	out.Set("summary", summary)
	out.Set("reasons", reasons)
	out.Set("logs", items)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminLoginLogsPurge(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		{name: "days", kind: kindInt, optional: true},
	})
	if !ok2 {
		return
	}
	var days *int64
	if v := fields["days"]; v != nil {
		if n, isInt := v.(int64); isInt {
			if !rangeCheck(w, "days", n, 0, 3650) {
				return
			}
			days = &n
		}
	}
	ctx := r.Context()
	var deleted int64
	if days != nil && *days == 0 {
		tag, err := s.pool.Exec(ctx, `DELETE FROM login_logs`)
		if err != nil {
			writeCodedError(w, http.StatusInternalServerError, "admin_login_logs_purge_delete_all_login_logs_failed", "清理失败")
			return
		}
		deleted = tag.RowsAffected()
	} else {
		effective := int64(90)
		if days != nil {
			effective = *days
		} else {
			raw := s.cfg.GetString(ctx, "login_log_retention_days", "")
			if n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64); err == nil && raw != "" {
				effective = n
			}
		}
		if effective > 0 {
			cutoff := webauth.NowWall().Add(-time.Duration(effective) * 24 * time.Hour)
			tag, err := s.pool.Exec(ctx,
				`DELETE FROM login_logs WHERE created_at < $1`, cutoff)
			if err != nil {
				writeCodedError(w, http.StatusInternalServerError, "admin_login_logs_purge_delete_expired_login_logs_failed", "清理失败")
				return
			}
			deleted = tag.RowsAffected()
		}
	}
	details := newPyObj()
	details.Set("days", days)
	details.Set("deleted", deleted)
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "purge_login_logs",
		strPtr("login_log"), nil, details, nil)
	out := newPyObj()
	out.Set("success", true)
	out.Set("message", fmt.Sprintf("已清理 %d 条日志", deleted))
	out.Set("deleted", deleted)
	writeJSON(w, http.StatusOK, out)
}

// ---- 防共享（share_guard.py 管理面） ----

var shareGuardActions = []string{"off", "record", "alert", "enforce"}
var shareGuardKindLabels = map[string]string{
	"travel": "跨城市轨迹", "concurrent": "同播检测",
}

func (s *Server) shareGuardPolicyPayload(ctx context.Context) *PyObj {
	out := newPyObj()
	out.Set("travel_action", s.shareGuardAction(ctx, "share_travel_action"))
	out.Set("travel_window_minutes", s.shareGuardInt(ctx, "share_travel_window_minutes", 1, 1440))
	out.Set("concurrent_action", s.shareGuardAction(ctx, "share_concurrent_action"))
	out.Set("concurrent_limit", s.shareGuardInt(ctx, "share_concurrent_limit", 1, 20))
	out.Set("retention_days", s.shareGuardInt(ctx, "share_guard_retention_days", 0, 3650))
	actions := []any{}
	for _, a := range shareGuardActions {
		actions = append(actions, a)
	}
	out.Set("actions", actions)
	labels := newPyObj()
	for _, a := range shareGuardActions {
		labels.Set(a, shareGuardActionLabels[a])
	}
	out.Set("action_labels", labels)
	out.Set("geo_ready", s.geoipProvider(ctx) != "none")
	out.Set("entitlement_note", "同时播放实际上限先看用户套餐权益（可同时播放路数），套餐未声明时才用上面的全局上限；权益在套餐编辑里设置。")
	return out
}

// shareGuardWritePolicy 对齐 share_guard.write_policy：键是完整
// config 键名，只认 DEFAULTS 内的键；非法值跳过。
func (s *Server) shareGuardWritePolicy(ctx context.Context, values *PyObj) (*PyObj, error) {
	applied := newPyObj()
	if values == nil {
		return applied, nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	for _, key := range values.Keys {
		def, known := shareGuardDefaults[key]
		if !known {
			continue
		}
		_ = def
		rawVal, _ := values.Get(key)
		var text string
		switch key {
		case "share_travel_action", "share_concurrent_action":
			sv := strings.ToLower(strings.TrimSpace(pyStrOfAny(rawVal)))
			valid := false
			for _, a := range shareGuardActions {
				if sv == a {
					valid = true
				}
			}
			if !valid {
				continue
			}
			text = sv
		default:
			f, ferr := pyFloatOfAny(rawVal)
			if ferr != nil {
				continue
			}
			n := int64(f)
			var lo, hi int64
			switch key {
			case "share_travel_window_minutes":
				lo, hi = 1, 1440
			case "share_concurrent_limit":
				lo, hi = 1, 20
			default:
				lo, hi = 0, 3650
			}
			if n < lo {
				n = lo
			}
			if n > hi {
				n = hi
			}
			text = strconv.FormatInt(n, 10)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO system_configs (key, value) VALUES ($1, $2)
			ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`,
			key, text); err != nil {
			return nil, err
		}
		applied.Set(key, text)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	s.cfg.Invalidate()
	return applied, nil
}

func pyFloatOfAny(v any) (float64, error) {
	switch t := v.(type) {
	case PyNum:
		return strconv.ParseFloat(t.Raw, 64)
	case int64:
		return float64(t), nil
	case string:
		return strconv.ParseFloat(strings.TrimSpace(t), 64)
	case bool:
		if t {
			return 1, nil
		}
		return 0, nil
	}
	return 0, fmt.Errorf("not a number")
}

func (s *Server) hAdminShareGuardGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	q := r.URL.Query()
	args := []any{}
	where := []string{"is_baseline IS FALSE"}
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	kind := q.Get("kind")
	if kind == "travel" || kind == "concurrent" {
		where = append(where, "kind = "+addArg(kind))
	}
	whereSQL := " WHERE " + strings.Join(where, " AND ")
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM share_guard_events`+whereSQL,
		args...).Scan(&total); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_share_guard_get_count_share_guard_events_failed", "查询失败")
		return
	}
	limit, offset := devicesLimitOffset(r)
	pageArgs := append(append([]any{}, args...), limit, offset)
	rows, err := s.pool.Query(ctx,
		`SELECT id, user_id, kind, action, is_baseline, ip, region,
		   prev_region, sessions, detail, created_at
		 FROM share_guard_events`+whereSQL+
			` ORDER BY created_at DESC LIMIT $`+strconv.Itoa(len(pageArgs)-1)+
			` OFFSET $`+strconv.Itoa(len(pageArgs)), pageArgs...)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_share_guard_get_query_share_guard_events_failed", "查询失败")
		return
	}
	type evRow struct {
		id         int64
		userID     int64
		kind       string
		action     string
		isBaseline bool
		ip         *string
		region     *string
		prevRegion *string
		sessions   *int64
		detail     *string
		createdAt  *time.Time
	}
	evs := []evRow{}
	for rows.Next() {
		var e evRow
		if err := rows.Scan(&e.id, &e.userID, &e.kind, &e.action,
			&e.isBaseline, &e.ip, &e.region, &e.prevRegion, &e.sessions,
			&e.detail, &e.createdAt); err != nil {
			rows.Close()
			writeCodedError(w, http.StatusInternalServerError, "admin_share_guard_get_scan_share_guard_events_failed", "查询失败")
			return
		}
		evs = append(evs, e)
	}
	rows.Close()
	idSet := map[int64]bool{}
	for _, e := range evs {
		idSet[e.userID] = true
	}
	names := s.usernameMap(ctx, idSet)
	events := []any{}
	for _, e := range evs {
		item := newPyObj()
		item.Set("id", e.id)
		item.Set("user_id", e.userID)
		item.Set("username", names[e.userID])
		item.Set("kind", e.kind)
		kindLabel, known := shareGuardKindLabels[e.kind]
		if !known {
			kindLabel = e.kind
		}
		item.Set("kind_label", kindLabel)
		item.Set("action", e.action)
		actionLabel, known := shareGuardActionLabels[e.action]
		if !known {
			actionLabel = e.action
		}
		item.Set("action_label", actionLabel)
		item.Set("is_baseline", e.isBaseline)
		item.Set("ip", strOrDefault(e.ip, ""))
		item.Set("region", strOrDefault(e.region, ""))
		item.Set("prev_region", strOrDefault(e.prevRegion, ""))
		item.Set("sessions", int64PtrVal(e.sessions))
		item.Set("detail", strOrDefault(e.detail, ""))
		item.Set("created_at", isoOrNull(e.createdAt))
		events = append(events, item)
	}
	since := webauth.NowWall().Add(-24 * time.Hour)
	var travel24, conc24, enforced24 int64
	if err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*) FILTER (WHERE kind = 'travel'),
		  COUNT(*) FILTER (WHERE kind = 'concurrent'),
		  COUNT(*) FILTER (WHERE action = 'enforce')
		FROM share_guard_events
		WHERE is_baseline IS FALSE AND created_at >= $1`, since).Scan(
		&travel24, &conc24, &enforced24); err != nil {
		s.log.Warn("share guard summary counts read failed", "error", err)
	}
	summary := newPyObj()
	summary.Set("total", total)
	summary.Set("travel_24h", travel24)
	summary.Set("concurrent_24h", conc24)
	summary.Set("enforced_24h", enforced24)
	kinds := []any{}
	for _, kv := range []struct{ v, l string }{
		{"", "全部"}, {"travel", "跨城市轨迹"}, {"concurrent", "同播检测"},
	} {
		item := newPyObj()
		item.Set("value", kv.v)
		item.Set("label", kv.l)
		kinds = append(kinds, item)
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("policy", s.shareGuardPolicyPayload(ctx))
	out.Set("summary", summary)
	out.Set("kinds", kinds)
	out.Set("events", events)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminShareGuardPolicyPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{dictField("policy", false)})
	if !ok2 {
		return
	}
	policyObj, _ := fields["policy"].(*PyObj)
	ctx := r.Context()
	applied, err := s.shareGuardWritePolicy(ctx, policyObj)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_share_guard_policy_put_share_guard_write_policy_failed", "保存失败")
		return
	}
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "share_guard_policy_update",
		strPtr("system"), nil, applied, nil)
	out := newPyObj()
	out.Set("success", true)
	out.Set("applied", applied)
	out.Set("policy", s.shareGuardPolicyPayload(ctx))
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminShareGuardPurge(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		{name: "days", kind: kindInt, optional: true},
	})
	if !ok2 {
		return
	}
	var days *int64
	if v := fields["days"]; v != nil {
		if n, isInt := v.(int64); isInt {
			if !rangeCheck(w, "days", n, 0, 3650) {
				return
			}
			days = &n
		}
	}
	ctx := r.Context()
	var deleted int64
	if days != nil && *days == 0 {
		tag, err := s.pool.Exec(ctx, `DELETE FROM share_guard_events`)
		if err != nil {
			writeCodedError(w, http.StatusInternalServerError, "admin_share_guard_purge_delete_all_share_guard_events_failed", "清理失败")
			return
		}
		deleted = tag.RowsAffected()
	} else {
		effective := s.shareGuardInt(ctx, "share_guard_retention_days", 0, 3650)
		if days != nil {
			effective = *days
		}
		if effective > 0 {
			cutoff := webauth.NowWall().Add(-time.Duration(effective) * 24 * time.Hour)
			tag, err := s.pool.Exec(ctx,
				`DELETE FROM share_guard_events WHERE created_at < $1`, cutoff)
			if err != nil {
				writeCodedError(w, http.StatusInternalServerError, "admin_share_guard_purge_delete_expired_share_guard_events_failed", "清理失败")
				return
			}
			deleted = tag.RowsAffected()
		}
	}
	details := newPyObj()
	details.Set("days", days)
	details.Set("deleted", deleted)
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "purge_share_guard_events",
		strPtr("share_guard_event"), nil, details, nil)
	out := newPyObj()
	out.Set("success", true)
	out.Set("message", fmt.Sprintf("已清理 %d 条防共享事件", deleted))
	out.Set("deleted", deleted)
	writeJSON(w, http.StatusOK, out)
}

// ---- 访问防护（access_guard.py 管理面） ----

var accessGuardFieldToKey = map[string]string{
	"ua_enabled":       "access_guard_ua_enabled",
	"ua_allow":         "access_guard_ua_allow",
	"ua_deny":          "access_guard_ua_deny",
	"region_enabled":   "access_guard_region_enabled",
	"region_mode":      "access_guard_region_mode",
	"region_countries": "access_guard_region_countries",
	"region_keywords":  "access_guard_region_keywords",
}

var accessGuardDescriptions = map[string]string{
	"access_guard_ua_enabled":       "访问拦截·UA 规则开关（true/false，默认 false）",
	"access_guard_ua_allow":         "访问拦截·UA 白名单关键词（逗号或换行分隔，非空时只放行命中的）",
	"access_guard_ua_deny":          "访问拦截·UA 黑名单关键词（逗号或换行分隔，命中即拦）",
	"access_guard_region_enabled":   "访问拦截·IP 归属地规则开关（true/false，默认 false）",
	"access_guard_region_mode":      "访问拦截·归属地方向（block=屏蔽名单内 / allow=只允许名单内）",
	"access_guard_region_countries": "访问拦截·国家/地区关键词（只与国家名比对，如「中国」）",
	"access_guard_region_keywords":  "访问拦截·省/市关键词（与地区串比对，如「香港」）",
}

var accessGuardDefaults = map[string]string{
	"access_guard_ua_enabled":       "false",
	"access_guard_ua_allow":         "",
	"access_guard_ua_deny":          "",
	"access_guard_region_enabled":   "false",
	"access_guard_region_mode":      "block",
	"access_guard_region_countries": "",
	"access_guard_region_keywords":  "",
}

func splitKeywordsBiz(text string) []string {
	replacer := strings.NewReplacer(
		",", " ", "，", " ", ";", " ", "；", " ",
		"\n", " ", "\r", " ", "\t", " ")
	parts := strings.Fields(replacer.Replace(text))
	out := []string{}
	seen := map[string]bool{}
	for _, p := range parts {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

func accessGuardBool(text string) bool {
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

type accessGuardRules struct {
	uaEnabled       bool
	uaAllow         []string
	uaDeny          []string
	regionEnabled   bool
	regionMode      string
	regionCountries []string
	regionKeywords  []string
}

func (rl *accessGuardRules) active() bool {
	return (rl.uaEnabled && (len(rl.uaAllow) > 0 || len(rl.uaDeny) > 0)) ||
		(rl.regionEnabled && (len(rl.regionCountries) > 0 || len(rl.regionKeywords) > 0))
}

func (s *Server) accessGuardLoadRules(ctx context.Context) *accessGuardRules {
	get := func(key string) string {
		return s.cfg.GetString(ctx, key, accessGuardDefaults[key])
	}
	mode := strings.ToLower(strings.TrimSpace(get("access_guard_region_mode")))
	if mode != "block" && mode != "allow" {
		mode = "block"
	}
	return &accessGuardRules{
		uaEnabled:       accessGuardBool(get("access_guard_ua_enabled")),
		uaAllow:         splitKeywordsBiz(get("access_guard_ua_allow")),
		uaDeny:          splitKeywordsBiz(get("access_guard_ua_deny")),
		regionEnabled:   accessGuardBool(get("access_guard_region_enabled")),
		regionMode:      mode,
		regionCountries: splitKeywordsBiz(get("access_guard_region_countries")),
		regionKeywords:  splitKeywordsBiz(get("access_guard_region_keywords")),
	}
}

func (s *Server) accessGuardPolicyPayload(ctx context.Context) *PyObj {
	rl := s.accessGuardLoadRules(ctx)
	out := newPyObj()
	out.Set("ua_enabled", rl.uaEnabled)
	out.Set("ua_allow", strSliceToAny(rl.uaAllow))
	out.Set("ua_deny", strSliceToAny(rl.uaDeny))
	out.Set("region_enabled", rl.regionEnabled)
	out.Set("region_mode", rl.regionMode)
	out.Set("region_countries", strSliceToAny(rl.regionCountries))
	out.Set("region_keywords", strSliceToAny(rl.regionKeywords))
	out.Set("active", rl.active())
	modes := newPyObj()
	modes.Set("block", "屏蔽名单内的地区")
	modes.Set("allow", "只允许名单内的地区")
	out.Set("modes", []any{"block", "allow"})
	out.Set("mode_labels", modes)
	fields := []string{}
	for k := range accessGuardFieldToKey {
		fields = append(fields, k)
	}
	sortStrings(fields)
	out.Set("fields", strSliceToAny(fields))
	out.Set("geo_ready", s.geoipProvider(ctx) != "none")
	return out
}

func strSliceToAny(v []string) []any {
	out := []any{}
	for _, e := range v {
		out = append(out, e)
	}
	return out
}

// accessGuardWritePolicy 对齐 access_guard.write_policy（入参短名）。
func (s *Server) accessGuardWritePolicy(ctx context.Context, values *PyObj) (*PyObj, error) {
	applied := newPyObj()
	if values == nil {
		return applied, nil
	}
	pending := map[string]string{}
	for _, short := range values.Keys {
		key, known := accessGuardFieldToKey[short]
		if !known {
			continue
		}
		rawVal, _ := values.Get(short)
		switch short {
		case "ua_enabled", "region_enabled":
			text := pyStrOfAny(rawVal)
			if b, isBool := rawVal.(bool); isBool {
				if b {
					text = "true"
				} else {
					text = "false"
				}
			}
			if accessGuardBool(text) {
				pending[key] = "true"
			} else {
				pending[key] = "false"
			}
		case "region_mode":
			mode := strings.ToLower(strings.TrimSpace(pyStrOfAny(rawVal)))
			if mode != "block" && mode != "allow" {
				continue
			}
			pending[key] = mode
		default:
			pending[key] = strings.Join(splitKeywordsBiz(pyStrOfAny(rawVal)), ",")
		}
		applied.Set(key, pending[key])
	}
	if len(pending) == 0 {
		return applied, nil
	}
	if _, err := s.cfg.WriteValuesDesc(ctx, nil, pending, accessGuardDescriptions); err != nil {
		return nil, err
	}
	return applied, nil
}

func matchKeywordsBiz(text string, keywords []string) string {
	lower := strings.ToLower(text)
	for _, kw := range keywords {
		if kw != "" && strings.Contains(lower, kw) {
			return kw
		}
	}
	return ""
}

type accessVerdict struct {
	blocked bool
	reason  string
	message string
	matched string
	detail  string
}

func accessGuardEvaluateUA(rl *accessGuardRules, ua string) *accessVerdict {
	if !rl.uaEnabled || (len(rl.uaAllow) == 0 && len(rl.uaDeny) == 0) {
		return &accessVerdict{}
	}
	if len(rl.uaAllow) > 0 {
		if matchKeywordsBiz(ua, rl.uaAllow) == "" {
			return &accessVerdict{blocked: true, reason: "ua_not_allowed",
				message: "当前客户端不在允许访问的名单内", matched: "",
				detail: truncateRunesBiz(ua, 200)}
		}
		return &accessVerdict{}
	}
	if hit := matchKeywordsBiz(ua, rl.uaDeny); hit != "" {
		return &accessVerdict{blocked: true, reason: "ua_blocked",
			message: "当前客户端已被站点屏蔽", matched: hit,
			detail: truncateRunesBiz(ua, 200)}
	}
	return &accessVerdict{}
}

func (s *Server) accessGuardResolveGeo(ctx context.Context, ip string) (string, string, bool) {
	if s.geoipProvider(ctx) == "none" || ip == "" {
		return "", "", false
	}
	parsed := net.ParseIP(ip)
	if parsed == nil || parsed.IsPrivate() || parsed.IsLoopback() ||
		parsed.IsLinkLocalUnicast() || parsed.IsLinkLocalMulticast() ||
		parsed.IsMulticast() || parsed.IsUnspecified() {
		return "", "", false
	}
	res := s.geoipLookup(ctx, ip)
	if !res.OK {
		return "", "", false
	}
	country := res.Country
	region := res.Region
	if shareGuardUnknownRegions[strings.ToLower(country)] &&
		shareGuardUnknownRegions[strings.ToLower(region)] {
		return "", "", false
	}
	return country, region, true
}

func accessGuardEvaluateRegion(rl *accessGuardRules, country, region string, resolved bool, ip string) *accessVerdict {
	if !rl.regionEnabled || (len(rl.regionCountries) == 0 && len(rl.regionKeywords) == 0) || !resolved {
		return &accessVerdict{}
	}
	detailParts := []string{}
	for _, p := range []string{country, region, ip} {
		if p != "" {
			detailParts = append(detailParts, p)
		}
	}
	detail := truncateRunesBiz(strings.Join(detailParts, " "), 200)
	hit := matchKeywordsBiz(country, rl.regionCountries)
	if hit == "" {
		hit = matchKeywordsBiz(region, rl.regionKeywords)
	}
	if rl.regionMode == "allow" {
		if hit != "" {
			return &accessVerdict{}
		}
		return &accessVerdict{blocked: true, reason: "region_not_allowed",
			message: "当前所在地区不在本站允许访问的范围内", matched: "",
			detail: detail}
	}
	if hit != "" {
		return &accessVerdict{blocked: true, reason: "region_blocked",
			message: "当前所在地区已被站点屏蔽", matched: hit, detail: detail}
	}
	return &accessVerdict{}
}

func (s *Server) hAdminAccessGuardGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("policy", s.accessGuardPolicyPayload(r.Context()))
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminAccessGuardPolicyPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{dictField("policy", false)})
	if !ok2 {
		return
	}
	policyObj, _ := fields["policy"].(*PyObj)
	ctx := r.Context()
	applied, err := s.accessGuardWritePolicy(ctx, policyObj)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_access_guard_policy_put_access_guard_write_policy_failed", "保存失败")
		return
	}
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "access_guard_policy_update",
		strPtr("system"), nil, applied, nil)
	out := newPyObj()
	out.Set("success", true)
	out.Set("applied", applied)
	out.Set("policy", s.accessGuardPolicyPayload(ctx))
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminAccessGuardPreview(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		optStrField("ip", -1), optStrField("user_agent", -1),
	})
	if !ok2 {
		return
	}
	ip := strFieldVal(fields, "ip")
	ua := strFieldVal(fields, "user_agent")
	ctx := r.Context()
	// Python 先审计后评估。
	details := newPyObj()
	details.Set("ip", ip)
	details.Set("user_agent", truncateRunesBiz(ua, 200))
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "access_guard_preview",
		strPtr("system"), nil, details, nil)
	rl := s.accessGuardLoadRules(ctx)
	result := newPyObj()
	result.Set("ip", ip)
	result.Set("user_agent", ua)
	verdict := accessGuardEvaluateUA(rl, ua)
	country, region, resolved := "", "", false
	if !verdict.blocked {
		country, region, resolved = s.accessGuardResolveGeo(ctx, ip)
		if rv := accessGuardEvaluateRegion(rl, country, region, resolved, ip); rv.blocked {
			verdict = rv
		}
	}
	result.Set("country", country)
	result.Set("region", region)
	result.Set("resolved", resolved)
	result.Set("active", rl.active())
	result.Set("blocked", verdict.blocked)
	result.Set("reason", verdict.reason)
	result.Set("message", verdict.message)
	result.Set("matched", verdict.matched)
	out := newPyObj()
	out.Set("success", true)
	out.Set("result", result)
	writeJSON(w, http.StatusOK, out)
}
