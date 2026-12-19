package biz

// S5b · F2 用户与账号（管理端用户面后半）＋ 公告（DV-61）＋
// 操作日志 ＋ 注册设置：
//   - api/admin.py 的 GET/PUT /users、reset-password、messages、
//     GET /logs、announcements 四端点、settings/registration；
//   - api/admin_passkeys.py / admin_totp.py / admin_user_favorites.py；
//   - api/admin_people.py（人物聚合/改名/合并）。
// 涉余额/账本写的端点不在本片（S7）。审计落行经 bizcore.Audit
// 单点，与 Python _audit 同事务口径对齐。

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/biz/errlex"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcore"
	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
	"github.com/yunhaiadmin/aetrix-go/internal/notify"
	"github.com/yunhaiadmin/aetrix-go/internal/tgbot"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// ---- 通用小件 ----

// pgParams 对齐 api/pagination.py 的 pagination_params：
// limit 非法回 default、钳 [1, max]；offset 非法回 0、钳 ≥0。
// 入参是已由 strconv 解析过的原始 query 值（解析失败按非法）。
func pgParams(r *http.Request, defaultLimit, maxLimit int) (int, int) {
	limit := defaultLimit
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			limit = n
		}
	}
	if limit < 1 {
		limit = 1
	}
	if limit > maxLimit {
		limit = maxLimit
	}
	offset := 0
	if raw := r.URL.Query().Get("offset"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			offset = n
		}
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

// isoOrNull 对齐 Python datetime.isoformat()（None → null）。
func isoOrNull(t *time.Time) any {
	if t == nil {
		return nil
	}
	return bizcore.FormatISO(*t)
}

// isoOrEmpty 对齐 admin_core._log_out（None → ""）。
func isoOrEmpty(t *time.Time) any {
	if t == nil {
		return ""
	}
	return bizcore.FormatISO(*t)
}

func intParam(params map[string]string, name string) (int64, bool) {
	n, err := strconv.ParseInt(params[name], 10, 64)
	return n, err == nil
}

// ---- 注册渠道（register_channel.py） ----

var registerChannelsAll = []string{"admin", "code", "invitation", "open"}

var registerChannelLabels = map[string]string{
	"admin": "管理员创建", "code": "卡密注册",
	"invitation": "邀请码注册", "open": "开放注册", "": "未记录",
}

const registerChannelUnrecorded = "__unrecorded"

func normalizeRegisterChannel(raw *string) string {
	if raw == nil {
		return ""
	}
	v := strings.ToLower(strings.TrimSpace(*raw))
	for _, c := range registerChannelsAll {
		if v == c {
			return v
		}
	}
	return ""
}

// ---- GET /api/admin/users ----

type adminUserRow struct {
	ID             int64
	PublicID       *string
	Username       string
	ParentUserID   *int64
	Email          *string
	IsActive       bool
	IsStaff        bool
	TelegramID     *int64
	RegisterChan   *string
	LastLoginAt    *time.Time
	CreatedAt      *time.Time
	HasSub         bool
	SubscriptionID *int64
	SubEnd         *time.Time
}

func (s *Server) hAdminUsersList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	_ = admin
	ctx := r.Context()
	q := r.URL.Query()
	search := q.Get("search")
	active := q.Get("active")
	channel := q.Get("channel")
	userType := q.Get("user_type")
	limit, offset := pgParams(r, 50, 200)

	conds := []string{"1=1"}
	args := []any{}
	n := 0
	next := func() string { n++; return "$" + strconv.Itoa(n) }
	if search != "" {
		p1 := next()
		args = append(args, "%"+search+"%")
		p2 := next()
		args = append(args, strings.ToUpper(strings.TrimSpace(search)))
		conds = append(conds, "(u.username ILIKE "+p1+" OR u.email ILIKE "+p1+" OR u.public_id = "+p2+")")
	}
	if active == "true" {
		conds = append(conds, "u.is_active IS TRUE")
	} else if active == "false" {
		conds = append(conds, "u.is_active IS FALSE")
	}
	now := time.Now()
	if channel == registerChannelUnrecorded {
		conds = append(conds, "(u.register_channel IS NULL OR u.register_channel = '')")
	} else if channel != "" {
		known := false
		for _, c := range registerChannelsAll {
			if channel == c {
				known = true
			}
		}
		if known {
			p := next()
			args = append(args, channel)
			conds = append(conds, "u.register_channel = "+p)
		} else {
			conds = append(conds, "(u.register_channel IS NULL OR u.register_channel = '')")
		}
	}
	if userType == "paid" || userType == "normal" {
		p := next()
		args = append(args, now)
		ex := `EXISTS (SELECT 1 FROM user_subscriptions s
			WHERE s.user_id = u.id AND s.status = 'active' AND s.end_date > ` + p + `)`
		if userType == "paid" {
			conds = append(conds, ex)
		} else {
			conds = append(conds, "NOT "+ex)
		}
	}
	where := strings.Join(conds, " AND ")

	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM web_users u WHERE `+where, args...).Scan(&total); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_users_list_count_user_failed", "查询失败")
		return
	}
	pNow := next()
	args = append(args, now)
	pLim := next()
	args = append(args, limit)
	pOff := next()
	args = append(args, offset)
	rows, err := s.pool.Query(ctx,
		`SELECT u.id, u.public_id, u.username, u.parent_user_id, u.email,
		        u.is_active, u.is_staff, u.telegram_id, u.register_channel,
		        u.last_login_at, u.created_at,
		        EXISTS (SELECT 1 FROM user_subscriptions s
		                 WHERE s.user_id = u.id AND s.status = 'active'
		                   AND s.end_date > `+pNow+`) AS has_sub,
		        (SELECT s.id FROM user_subscriptions s
		          WHERE s.user_id = u.id AND s.status = 'active'
		            AND s.end_date > `+pNow+`
		          ORDER BY s.end_date DESC LIMIT 1) AS sub_id,
		        (SELECT max(s.end_date) FROM user_subscriptions s
		          WHERE s.user_id = u.id AND s.status = 'active'
		            AND s.end_date > `+pNow+`) AS sub_end
		   FROM web_users u WHERE `+where+`
		  ORDER BY u.id DESC LIMIT `+pLim+` OFFSET `+pOff, args...)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_users_list_query_user_failed", "查询失败")
		return
	}
	defer rows.Close()
	var users []adminUserRow
	parentIDs := map[int64]bool{}
	for rows.Next() {
		var u adminUserRow
		var isActive, isStaff *bool
		if err := rows.Scan(&u.ID, &u.PublicID, &u.Username, &u.ParentUserID,
			&u.Email, &isActive, &isStaff, &u.TelegramID, &u.RegisterChan,
			&u.LastLoginAt, &u.CreatedAt, &u.HasSub, &u.SubscriptionID,
			&u.SubEnd); err == nil {
			// is_active/is_staff 可空口径：NULL 落 false（L-056 同族硬化）。
			if isActive != nil {
				u.IsActive = *isActive
			}
			if isStaff != nil {
				u.IsStaff = *isStaff
			}
			users = append(users, u)
			if u.ParentUserID != nil {
				parentIDs[*u.ParentUserID] = true
			}
		}
	}
	parentNames := map[int64]string{}
	if len(parentIDs) > 0 {
		ids := make([]int64, 0, len(parentIDs))
		for id := range parentIDs {
			ids = append(ids, id)
		}
		prows, err := s.pool.Query(ctx,
			`SELECT id, username FROM web_users WHERE id = ANY($1)`, ids)
		if err == nil {
			defer prows.Close()
			for prows.Next() {
				var id int64
				var name string
				if err := prows.Scan(&id, &name); err == nil {
					parentNames[id] = name
				}
			}
		}
	}
	items := []any{}
	for _, u := range users {
		o := newPyObj()
		o.Set("id", u.ID)
		o.Set("public_id", strOrNilVal(u.PublicID))
		o.Set("username", u.Username)
		o.Set("parent_user_id", int64PtrOrNil(u.ParentUserID))
		var parentName any
		if u.ParentUserID != nil {
			if nm, ok := parentNames[*u.ParentUserID]; ok {
				parentName = nm
			}
		}
		o.Set("parent_username", parentName)
		o.Set("email", strOrNilVal(u.Email))
		o.Set("is_active", u.IsActive)
		o.Set("is_staff", u.IsStaff)
		o.Set("tg_bound", u.TelegramID != nil)
		userTypeOut := "normal"
		if u.HasSub {
			userTypeOut = "paid"
		}
		o.Set("user_type", userTypeOut)
		o.Set("has_subscription", u.HasSub)
		o.Set("subscription_id", int64PtrOrNil(u.SubscriptionID))
		o.Set("subscription_end", isoOrNull(u.SubEnd))
		o.Set("last_login_at", isoOrNull(u.LastLoginAt))
		chanNorm := normalizeRegisterChannel(u.RegisterChan)
		o.Set("register_channel", chanNorm)
		// label_of 用原始值查表（未登记值原样返回，空 → 未记录）。
		rawChan := strPtrVal(u.RegisterChan)
		label, known := registerChannelLabels[rawChan]
		if !known {
			label = rawChan
		}
		o.Set("register_channel_label", label)
		o.Set("created_at", isoOrEmpty(u.CreatedAt))
		items = append(items, o)
	}
	channels := []any{}
	for _, c := range registerChannelsAll {
		co := newPyObj()
		co.Set("value", c)
		co.Set("label", registerChannelLabels[c])
		channels = append(channels, co)
	}
	co := newPyObj()
	co.Set("value", registerChannelUnrecorded)
	co.Set("label", registerChannelLabels[""])
	channels = append(channels, co)

	out := newPyObj()
	out.Set("total", total)
	out.Set("users", items)
	out.Set("channels", channels)
	writeJSON(w, http.StatusOK, out)
}

func strOrNilVal(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func int64PtrOrNil(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

// ---- PUT /api/admin/users/{user_id} ----

func (s *Server) requireCanManageTarget(w http.ResponseWriter, admin *webUser, targetStaff bool, targetID int64) bool {
	if targetStaff && targetID != admin.ID && normalizeRole(admin.AdminRole) != roleSuper {
		writeDetail(w, http.StatusForbidden,
			"目标账号是管理员：只有超级管理员能修改其他管理员（当前："+roleLabels[normalizeRole(admin.AdminRole)]+"）")
		return false
	}
	return true
}

func (s *Server) hAdminUserUpdate(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	userID, ok := intParam(params, "user_id")
	if !ok {
		writeDetail(w, http.StatusUnprocessableEntity, "user_id 不合法")
		return
	}
	body, ok2 := parseModelBody(w, r)
	if !ok2 {
		return
	}
	vals, ok3 := validateFields(w, body, []fieldSpec{
		optBoolField("is_active"), optBoolField("is_staff"),
	})
	if !ok3 {
		return
	}
	ctx := r.Context()
	// is_staff/is_active 可空（审计 R6）：指针中转扫，NULL 按
	// Python falsy 落 false——曾扫进普通 bool，NULL 行被误报
	// 「用户不存在」。（is_active 本 handler 只扫不读，落值
	// 不保留，与改前一致。）
	var targetStaff bool
	var targetStaffPtr, targetActivePtr *bool
	var targetRole *string
	err := s.pool.QueryRow(ctx,
		`SELECT is_staff, is_active, admin_role FROM web_users WHERE id = $1`,
		userID).Scan(&targetStaffPtr, &targetActivePtr, &targetRole)
	if targetStaffPtr != nil {
		targetStaff = *targetStaffPtr
	}
	if err != nil {
		writeDetail(w, http.StatusNotFound, "用户不存在")
		return
	}
	var isActivePtr, isStaffPtr *bool
	if v := vals["is_active"]; v != nil {
		if b, isB := v.(bool); isB {
			isActivePtr = &b
		}
	}
	if v := vals["is_staff"]; v != nil {
		if b, isB := v.(bool); isB {
			isStaffPtr = &b
		}
	}

	if userID == admin.ID && ((isActivePtr != nil && !*isActivePtr) || (isStaffPtr != nil && !*isStaffPtr)) {
		writeDetail(w, http.StatusBadRequest, "不能禁用或降级自己的账号")
		return
	}
	if !s.requireCanManageTarget(w, admin, targetStaff, userID) {
		return
	}
	staffChange := isStaffPtr != nil && *isStaffPtr != targetStaff
	if staffChange && normalizeRole(admin.AdminRole) != roleSuper {
		writeDetail(w, http.StatusForbidden, "授予 / 撤销管理员只有超级管理员能做")
		return
	}
	targetIsSuper := targetStaff && normalizeRole(derefStr(targetRole)) == roleSuper
	losingSuper := targetIsSuper && ((isActivePtr != nil && !*isActivePtr) || (isStaffPtr != nil && !*isStaffPtr))

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_user_update_tx_begin_failed", "服务繁忙")
		return
	}
	defer tx.Rollback(ctx)
	lockedSuperCount := func() int64 {
		// _locked_loginable_super_count：行锁全部 staff 后数
		// role==super 且 is_active 的行。
		rows, err := tx.Query(ctx,
			`SELECT admin_role, is_active FROM web_users
			  WHERE is_staff IS TRUE FOR UPDATE`)
		if err != nil {
			return 0
		}
		defer rows.Close()
		var cnt int64
		for rows.Next() {
			var role *string
			// is_active 可空（审计 R6）：指针中转扫，NULL 按
			// Python falsy 不计入可登录 super——曾扫进普通
			// bool，NULL 行被整行跳过、计数偏低。
			var actPtr *bool
			if err := rows.Scan(&role, &actPtr); err == nil {
				act := actPtr != nil && *actPtr
				if normalizeRole(derefStr(role)) == roleSuper && act {
					cnt++
				}
			}
		}
		return cnt
	}
	const superGuardMsg = "至少要保留一个可登录的超级管理员：请先给别的账号授予超级管理员"
	if losingSuper && isStaffPtr != nil && !*isStaffPtr && lockedSuperCount() <= 1 {
		writeDetail(w, http.StatusBadRequest, superGuardMsg)
		return
	}
	if losingSuper && isActivePtr != nil && !*isActivePtr && lockedSuperCount() <= 1 {
		writeDetail(w, http.StatusBadRequest, superGuardMsg)
		return
	}
	changed := newPyObj()
	if isActivePtr != nil {
		if _, err := tgbot.SetUserActiveTx(ctx, tx, userID, *isActivePtr); err != nil {
			writeCodedError(w, http.StatusInternalServerError, "admin_user_update_set_user_active_tx_failed", "更新失败")
			return
		}
		changed.Set("is_active", *isActivePtr)
	}
	if staffChange {
		if *isStaffPtr {
			var cnt int64
			if err := tx.QueryRow(ctx,
				`SELECT count(*) FROM web_users WHERE is_staff IS TRUE`).Scan(&cnt); err != nil {
				writeCodedError(w, http.StatusInternalServerError, "admin_user_update_count_user_failed", "更新失败")
				return
			}
			if cnt >= 50 {
				writeDetail(w, http.StatusBadRequest, "管理员已达上限（50 个）")
				return
			}
			if _, err := tx.Exec(ctx,
				`UPDATE web_users SET is_staff = TRUE, admin_role = 'viewer' WHERE id = $1`,
				userID); err != nil {
				writeCodedError(w, http.StatusInternalServerError, "admin_user_update_grant_staff_failed", "更新失败")
				return
			}
			changed.Set("admin_role", "viewer")
		} else {
			if _, err := tx.Exec(ctx,
				`UPDATE web_users SET is_staff = FALSE, admin_role = NULL WHERE id = $1`,
				userID); err != nil {
				writeCodedError(w, http.StatusInternalServerError, "admin_user_update_revoke_staff_failed", "更新失败")
				return
			}
		}
		changed.Set("is_staff", *isStaffPtr)
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_user_update_tx_commit_failed", "更新失败")
		return
	}
	s.auditSync(ctx, admin.ID, "update_user", "user", &userID,
		pyObjToMap(changed), "")
	out := newPyObj()
	out.Set("success", true)
	out.Set("changed", changed)
	writeJSON(w, http.StatusOK, out)
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// pyObjToMap 把 PyObj 转成审计 details 用的 map（JSONB 落库，
// 键序不影响对拍）。
func pyObjToMap(o *PyObj) map[string]any {
	m := map[string]any{}
	if o == nil {
		return m
	}
	for i, k := range o.Keys {
		m[k] = o.Vals[k]
		_ = i
	}
	return m
}

// ---- POST /api/admin/users/{user_id}/reset-password ----

func (s *Server) hAdminUserResetPassword(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	userID, ok := intParam(params, "user_id")
	if !ok {
		writeDetail(w, http.StatusUnprocessableEntity, "user_id 不合法")
		return
	}
	body, ok2 := parseModelBody(w, r)
	if !ok2 {
		return
	}
	fields, ok3 := validateFields(w, body, []fieldSpec{
		reqStrField("new_password"),
	})
	if !ok3 {
		return
	}
	newPassword, _ := fields["new_password"].(string)
	// 新密码 8–64 字节（集中校验 checkPasswordBytes；原
	// strField(6, -1) 下限 6 码点、无上限）。
	if err := checkPasswordBytes(newPassword); err != nil {
		writeDetail(w, 400, err.Error())
		return
	}
	ctx := r.Context()
	// is_staff 可空（审计 R6）：指针中转扫，NULL 按 Python
	// falsy 落 false——曾扫进普通 bool，NULL 行被误报
	// 「用户不存在」。
	var targetStaffPtr *bool
	err := s.pool.QueryRow(ctx,
		`SELECT is_staff FROM web_users WHERE id = $1`, userID).Scan(&targetStaffPtr)
	targetStaff := targetStaffPtr != nil && *targetStaffPtr
	if err != nil {
		writeDetail(w, http.StatusNotFound, "用户不存在")
		return
	}
	if !s.requireCanManageTarget(w, admin, targetStaff, userID) {
		return
	}
	hash, err := webauth.HashPassword(newPassword)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_user_reset_password_hash_password_failed", "重置失败")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_user_reset_password_tx_begin_failed", "服务繁忙")
		return
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx,
		`UPDATE web_users SET password_hash = $2,
		        token_version = COALESCE(token_version, 0) + 1
		  WHERE id = $1`, userID, hash); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_user_reset_password_update_user_password_hash_failed", "重置失败")
		return
	}
	if _, err := tx.Exec(ctx,
		`UPDATE emby_api_tokens SET is_revoked = TRUE WHERE user_id = $1`,
		userID); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_user_reset_password_update_api_tokens_is_revoked_failed", "重置失败")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_user_reset_password_tx_commit_failed", "重置失败")
		return
	}
	s.auditSync(ctx, admin.ID, "reset_user_password", "user", &userID,
		map[string]any{}, "")
	out := newPyObj()
	out.Set("success", true)
	out.Set("message", "密码已重置")
	writeJSON(w, http.StatusOK, out)
}

// ---- POST /api/admin/users/{user_id}/messages ----

func (s *Server) hAdminUserMessage(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	userID, ok := intParam(params, "user_id")
	if !ok {
		writeDetail(w, http.StatusUnprocessableEntity, "user_id 不合法")
		return
	}
	body, ok2 := parseModelBody(w, r)
	if !ok2 {
		return
	}
	fields, ok3 := validateFields(w, body, []fieldSpec{
		{name: "user_id", kind: kindInt, optional: true, hasDef: true, def: nil},
		reqStrField("title"), reqStrField("content"),
		defStrField("message_type", "system", -1, -1),
	})
	if !ok3 {
		return
	}
	title, _ := fields["title"].(string)
	content, _ := fields["content"].(string)
	msgType, _ := fields["message_type"].(string)
	ctx := r.Context()
	var exists bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM web_users WHERE id = $1)`, userID).Scan(&exists); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_user_message_exists_user_failed", "消息发送失败")
		return
	}
	if !exists {
		writeDetail(w, http.StatusNotFound, "用户不存在")
		return
	}
	s.auditSync(ctx, admin.ID, "send_user_message", "user", &userID,
		map[string]any{"title": title}, "")
	results := s.notify.NotifyAdminEvent(ctx, "station."+msgType, userID,
		title, content, notify.AdminEventOptions{FromAdminID: &admin.ID})
	if !results["in_app"] {
		writeCodedError(w, http.StatusInternalServerError, "admin_user_message_notify_admin_event_failed", "消息发送失败")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("message", "消息发送成功")
	writeJSON(w, http.StatusOK, out)
}

// ---- passkeys / totp / favorites（F2 卫星） ----

func (s *Server) adminTargetUser(w http.ResponseWriter, ctx context.Context, userID int64) (string, bool) {
	var username string
	err := s.pool.QueryRow(ctx,
		`SELECT username FROM web_users WHERE id = $1`, userID).Scan(&username)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "用户不存在")
		return "", false
	}
	return username, true
}

func (s *Server) hAdminUserPasskeys(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	userID, ok := intParam(params, "user_id")
	if !ok {
		writeDetail(w, http.StatusUnprocessableEntity, "user_id 不合法")
		return
	}
	ctx := r.Context()
	username, ok2 := s.adminTargetUser(w, ctx, userID)
	if !ok2 {
		return
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, device_name, transports, sign_count, created_at, last_used_at
		   FROM user_passkeys WHERE user_id = $1 ORDER BY id`, userID)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_user_passkeys_query_passkey_failed", "查询失败")
		return
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		var id, signCount int64
		var deviceName, transports *string
		var createdAt, lastUsedAt *time.Time
		if err := rows.Scan(&id, &deviceName, &transports, &signCount,
			&createdAt, &lastUsedAt); err == nil {
			o := newPyObj()
			o.Set("id", id)
			o.Set("device_name", strOrNilVal(deviceName))
			o.Set("transports", strOrNilVal(transports))
			o.Set("sign_count", signCount)
			o.Set("created_at", isoOrNull(createdAt))
			o.Set("last_used_at", isoOrNull(lastUsedAt))
			items = append(items, o)
		}
	}
	out := newPyObj()
	out.Set("user_id", userID)
	out.Set("username", username)
	out.Set("max_per_user", s.passkeyMaxPerUser(ctx))
	out.Set("items", items)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminUserPasskeyRevoke(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	userID, ok := intParam(params, "user_id")
	passkeyID, ok2 := intParam(params, "passkey_id")
	if !ok || !ok2 {
		writeDetail(w, http.StatusUnprocessableEntity, "参数不合法")
		return
	}
	ctx := r.Context()
	var deviceName *string
	err := s.pool.QueryRow(ctx,
		`SELECT device_name FROM user_passkeys WHERE id = $1 AND user_id = $2`,
		passkeyID, userID).Scan(&deviceName)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "凭据不存在")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_user_passkey_revoke_tx_begin_failed", "服务繁忙")
		return
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx,
		`DELETE FROM user_passkeys WHERE id = $1 AND user_id = $2`,
		passkeyID, userID); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_user_passkey_revoke_delete_passkey_failed", "撤销失败")
		return
	}
	ip := clientIP(r)
	var ipPtr *string
	if ip != "" {
		ipPtr = &ip
	}
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "user_passkey_revoke",
		strPtr("web_user"), &userID,
		map[string]any{"passkey_id": passkeyID, "device_name": strOrNilVal(deviceName)},
		ipPtr); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_user_passkey_revoke_audit_write_failed", "撤销失败")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_user_passkey_revoke_tx_commit_failed", "撤销失败")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminUserTOTP(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	userID, ok := intParam(params, "user_id")
	if !ok {
		writeDetail(w, http.StatusUnprocessableEntity, "user_id 不合法")
		return
	}
	ctx := r.Context()
	username, ok2 := s.adminTargetUser(w, ctx, userID)
	if !ok2 {
		return
	}
	var enabled *bool
	var confirmedAt, createdAt, updatedAt *time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT enabled, confirmed_at, created_at, updated_at
		   FROM user_totp WHERE user_id = $1`, userID).
		Scan(&enabled, &confirmedAt, &createdAt, &updatedAt)
	out := newPyObj()
	out.Set("user_id", userID)
	out.Set("username", username)
	if err != nil || enabled == nil {
		out.Set("enabled", false)
		out.Set("pending_setup", false)
		out.Set("confirmed_at", nil)
		out.Set("created_at", nil)
		out.Set("updated_at", nil)
	} else {
		out.Set("enabled", *enabled)
		out.Set("pending_setup", !*enabled)
		out.Set("confirmed_at", isoOrNull(confirmedAt))
		out.Set("created_at", isoOrNull(createdAt))
		out.Set("updated_at", isoOrNull(updatedAt))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminUserTOTPReset(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	userID, ok := intParam(params, "user_id")
	if !ok {
		writeDetail(w, http.StatusUnprocessableEntity, "user_id 不合法")
		return
	}
	ctx := r.Context()
	var wasEnabled *bool
	err := s.pool.QueryRow(ctx,
		`SELECT enabled FROM user_totp WHERE user_id = $1`, userID).Scan(&wasEnabled)
	if err != nil || wasEnabled == nil {
		writeDetail(w, http.StatusNotFound, "该用户未设置动态验证码")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_user_totp_reset_tx_begin_failed", "服务繁忙")
		return
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `DELETE FROM user_totp WHERE user_id = $1`, userID); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_user_totp_reset_delete_totp_failed", "重置失败")
		return
	}
	ip := clientIP(r)
	var ipPtr *string
	if ip != "" {
		ipPtr = &ip
	}
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "user_totp_reset",
		strPtr("web_user"), &userID,
		map[string]any{"was_enabled": *wasEnabled}, ipPtr); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_user_totp_reset_audit_write_failed", "重置失败")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_user_totp_reset_tx_commit_failed", "重置失败")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminUserFavorites(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	userID, ok := intParam(params, "user_id")
	if !ok {
		writeDetail(w, http.StatusUnprocessableEntity, "user_id 不合法")
		return
	}
	ctx := r.Context()
	username, ok2 := s.adminTargetUser(w, ctx, userID)
	if !ok2 {
		return
	}
	rows, err := s.pool.Query(ctx,
		`SELECT d.item_id, i.guid, i.name, i.item_type, i.production_year,
		        i.community_rating, (i.id IS NULL) AS item_missing, d.updated_at
		   FROM emby_user_media_data d
		   LEFT JOIN emby_items i ON i.id = d.item_id
		  WHERE d.user_id = $1 AND d.is_favorite IS TRUE
		  ORDER BY d.updated_at DESC`, userID)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_user_favorites_query_emby_user_media_data_failed", "查询失败")
		return
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		var itemID int64
		var guid, name, itemType *string
		var year *int64
		var rating *float64
		var missing bool
		var updatedAt *time.Time
		if err := rows.Scan(&itemID, &guid, &name, &itemType, &year,
			&rating, &missing, &updatedAt); err == nil {
			o := newPyObj()
			o.Set("item_id", itemID)
			if missing {
				o.Set("guid", nil)
				o.Set("name", "")
				o.Set("type", "")
				o.Set("year", nil)
				o.Set("rating", nil)
			} else {
				o.Set("guid", strOrNilVal(guid))
				o.Set("name", strOrNilVal(name))
				o.Set("type", strOrNilVal(itemType))
				o.Set("year", int64PtrOrNil(year))
				if rating != nil {
					o.Set("rating", *rating)
				} else {
					o.Set("rating", nil)
				}
			}
			o.Set("item_deleted", missing)
			o.Set("favorited_at", isoOrNull(updatedAt))
			items = append(items, o)
		}
	}
	prows, err := s.pool.Query(ctx,
		`SELECT person_key, name, image, person_tmdb_id, created_at
		   FROM emby_user_person_favorites
		  WHERE user_id = $1 ORDER BY created_at DESC`, userID)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_user_favorites_query_emby_user_person_favorites_failed", "查询失败")
		return
	}
	defer prows.Close()
	persons := []any{}
	for prows.Next() {
		var key, name string
		var image, tmdbID *string
		var createdAt *time.Time
		if err := prows.Scan(&key, &name, &image, &tmdbID, &createdAt); err == nil {
			o := newPyObj()
			o.Set("person_key", key)
			o.Set("name", name)
			o.Set("image", strOrNilVal(image))
			o.Set("person_tmdb_id", strOrNilVal(tmdbID))
			o.Set("created_at", isoOrNull(createdAt))
			persons = append(persons, o)
		}
	}
	userObj := newPyObj()
	userObj.Set("id", userID)
	userObj.Set("username", username)
	counts := newPyObj()
	counts.Set("items", int64(len(items)))
	counts.Set("persons", int64(len(persons)))
	out := newPyObj()
	out.Set("user", userObj)
	out.Set("items", items)
	out.Set("persons", persons)
	out.Set("counts", counts)
	writeJSON(w, http.StatusOK, out)
}

// ---- 人物（api/admin_people.py） ----

// normalizePersonName 对齐 portal.normalize_person_name：
// strip + 折叠连续空白 + casefold（Go 侧以 ToLower 近似
// casefold，差异仅 ß 等极少数码点）。
func normalizePersonName(name string) string {
	return strings.ToLower(strings.Join(strings.Fields(name), " "))
}

func isDigitID(v *string) bool {
	if v == nil || *v == "" {
		return false
	}
	for _, c := range *v {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// personKeyOf 对齐 portal.person_key_of。
func personKeyOf(tmdbID *string, name string) string {
	if isDigitID(tmdbID) {
		return "tmdb:" + *tmdbID
	}
	return "name:" + normalizePersonName(name)
}

// parsePersonKey 对齐 admin_people._parse_key。
func parsePersonKey(key string) (string, string, bool) {
	text := strings.TrimSpace(key)
	if strings.HasPrefix(text, "tmdb:") && isDigitID(strPtr(text[5:])) && text[5:] != "" {
		return "tmdb", text[5:], true
	}
	if strings.HasPrefix(text, "name:") {
		norm := normalizePersonName(text[5:])
		if norm != "" {
			return "name", norm, true
		}
	}
	return "", "", false
}

type personRow struct {
	ID         int64
	ItemID     int64
	Name       string
	Role       *string
	Image      *string
	PersonTmdb *string
}

// rowsForPersonGroup 对齐 admin_people._rows_for_group。
func (s *Server) rowsForPersonGroup(ctx context.Context, kind, value string) []personRow {
	var rows []personRow
	if kind == "tmdb" {
		pgRows, err := s.pool.Query(ctx,
			`SELECT id, item_id, name, role, image, person_tmdb_id
			   FROM emby_people WHERE person_tmdb_id = $1 ORDER BY id`, value)
		if err != nil {
			return nil
		}
		defer pgRows.Close()
		for pgRows.Next() {
			var pr personRow
			if err := pgRows.Scan(&pr.ID, &pr.ItemID, &pr.Name, &pr.Role,
				&pr.Image, &pr.PersonTmdb); err == nil {
				rows = append(rows, pr)
			}
		}
		return rows
	}
	squashed := strings.ReplaceAll(value, " ", "")
	pgRows, err := s.pool.Query(ctx,
		`SELECT id, item_id, name, role, image, person_tmdb_id
		   FROM emby_people
		  WHERE replace(lower(trim(name)), ' ', '') = $1 ORDER BY id`, squashed)
	if err != nil {
		return nil
	}
	defer pgRows.Close()
	for pgRows.Next() {
		var pr personRow
		if err := pgRows.Scan(&pr.ID, &pr.ItemID, &pr.Name, &pr.Role,
			&pr.Image, &pr.PersonTmdb); err == nil {
			if normalizePersonName(pr.Name) == value && !isDigitID(pr.PersonTmdb) {
				rows = append(rows, pr)
			}
		}
	}
	return rows
}

// rowsByNormalizedName 对齐 _rows_by_normalized_name（跨组）。
func (s *Server) rowsByNormalizedName(ctx context.Context, normalized string) []personRow {
	squashed := strings.ReplaceAll(normalized, " ", "")
	pgRows, err := s.pool.Query(ctx,
		`SELECT id, item_id, name, role, image, person_tmdb_id
		   FROM emby_people
		  WHERE replace(lower(trim(name)), ' ', '') = $1 ORDER BY id`, squashed)
	if err != nil {
		return nil
	}
	defer pgRows.Close()
	var rows []personRow
	for pgRows.Next() {
		var pr personRow
		if err := pgRows.Scan(&pr.ID, &pr.ItemID, &pr.Name, &pr.Role,
			&pr.Image, &pr.PersonTmdb); err == nil {
			if normalizePersonName(pr.Name) == normalized {
				rows = append(rows, pr)
			}
		}
	}
	return rows
}

// aggregatePerson 对齐 _aggregate。
func aggregatePerson(rows []personRow) *PyObj {
	var withImage *personRow
	for i := range rows {
		if rows[i].Image != nil && *rows[i].Image != "" {
			withImage = &rows[i]
			break
		}
	}
	name := rows[0].Name
	if withImage != nil {
		name = withImage.Name
	}
	var tmdbID *string
	for i := range rows {
		if isDigitID(rows[i].PersonTmdb) {
			tmdbID = rows[i].PersonTmdb
			break
		}
	}
	works := map[int64]bool{}
	for _, r := range rows {
		works[r.ItemID] = true
	}
	o := newPyObj()
	o.Set("key", personKeyOf(tmdbID, name))
	o.Set("name", name)
	if withImage != nil {
		o.Set("image", *withImage.Image)
	} else {
		o.Set("image", nil)
	}
	o.Set("tmdb_id", strOrNilVal(tmdbID))
	o.Set("credits_count", int64(len(rows)))
	o.Set("works_count", int64(len(works)))
	return o
}

func candidatePersonKeys(name string, tmdbID *string) map[string]bool {
	keys := map[string]bool{
		personKeyOf(tmdbID, name):           true,
		"name:" + normalizePersonName(name): true,
	}
	if tmdbID != nil && *tmdbID != "" {
		keys["tmdb:"+*tmdbID] = true
	}
	return keys
}

// migratePersonFavorites 对齐 _migrate_favorites（tx 内）。
// name/image/tmdbID 为 nil 表示该字段不动（_KEEP）。
func (s *Server) migratePersonFavorites(ctx context.Context, tx pgx.Tx, oldKeys map[string]bool, newKey string, name, image, tmdbID **string) (int64, error) {
	keyList := make([]string, 0, len(oldKeys))
	for k := range oldKeys {
		keyList = append(keyList, k)
	}
	rows, err := tx.Query(ctx,
		`SELECT id, user_id, person_key FROM emby_user_person_favorites
		  WHERE person_key = ANY($1)`, keyList)
	if err != nil {
		return 0, err
	}
	type fav struct {
		id, userID int64
		key        string
	}
	var favs []fav
	for rows.Next() {
		var f fav
		if err := rows.Scan(&f.id, &f.userID, &f.key); err == nil {
			favs = append(favs, f)
		}
	}
	rows.Close()
	var handled int64
	for _, f := range favs {
		if f.key == newKey {
			continue
		}
		var clash bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM emby_user_person_favorites
			  WHERE user_id = $1 AND person_key = $2)`,
			f.userID, newKey).Scan(&clash); err != nil {
			return handled, err
		}
		if clash {
			if _, err := tx.Exec(ctx,
				`DELETE FROM emby_user_person_favorites WHERE id = $1`, f.id); err != nil {
				return handled, err
			}
		} else {
			sets := []string{"person_key = $2"}
			args := []any{f.id, newKey}
			n := 2
			if name != nil {
				n++
				sets = append(sets, "name = $"+strconv.Itoa(n))
				args = append(args, *name)
			}
			if image != nil {
				n++
				sets = append(sets, "image = $"+strconv.Itoa(n))
				args = append(args, *image)
			}
			if tmdbID != nil {
				n++
				sets = append(sets, "person_tmdb_id = $"+strconv.Itoa(n))
				args = append(args, *tmdbID)
			}
			if _, err := tx.Exec(ctx,
				`UPDATE emby_user_person_favorites SET `+strings.Join(sets, ", ")+
					` WHERE id = $1`, args...); err != nil {
				return handled, err
			}
		}
		handled++
	}
	return handled, nil
}

// adminPersonGroup 是管理端人物列表的一行（fold 合并后）。
type adminPersonGroup struct {
	key, name      string
	image          *string
	tmdbID         *string
	credits, works int64
}

func (s *Server) hAdminPeopleList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	limit, offset := pgParams(r, 50, 200)
	q := strings.TrimSpace(r.URL.Query().Get("q"))

	total, page := s.adminPeoplePage(ctx, q, limit, offset)
	outItems := []any{}
	for _, g := range page {
		o := newPyObj()
		o.Set("key", g.key)
		o.Set("name", g.name)
		o.Set("image", strOrNilVal(g.image))
		o.Set("tmdb_id", strOrNilVal(g.tmdbID))
		o.Set("credits_count", g.credits)
		o.Set("works_count", g.works)
		outItems = append(outItems, o)
	}
	out := newPyObj()
	out.Set("total", total)
	out.Set("items", outItems)
	writeJSON(w, http.StatusOK, out)
}

// adminPeoplePage 管理端人物列表取一页＋总数。
//
// 工程攻坚批 5 实测取舍：两路分组聚合是成本大头（184k 行
// 合成数据本机 PG16：无索引 419ms）；fold 下推 SQL（CTE
// array_agg＋regexp 归一）实测 318ms，反而慢于 Go fold
// 227ms（同索引口径），且把 CPU 压回 DB。故管理端保留
// Go fold、只补索引（ensurePeopleIndexes）：tmdb 路与
// name 路各走覆盖索引。分组/fold/排序/分页语义与批 5 前
// 逐字一致，对拍见 admin_people_pagination_test。
func (s *Server) adminPeoplePage(ctx context.Context, q string, limit, offset int) (int64, []adminPersonGroup) {
	groups := map[string]*adminPersonGroup{}
	fold := func(key, name string, image, tmdbID *string, credits, works int64) {
		g, ok := groups[key]
		if !ok {
			groups[key] = &adminPersonGroup{key: key, name: name, image: image,
				tmdbID: tmdbID, credits: credits, works: works}
			return
		}
		g.credits += credits
		g.works += works
		if g.image == nil && image != nil {
			g.image = image
		}
	}

	// tmdb 路（person_tmdb_id 非空），按 tmdb 值升序处理。
	{
		conds := `person_tmdb_id IS NOT NULL AND person_tmdb_id <> ''`
		args := []any{}
		if q != "" {
			conds += ` AND (name ILIKE $1 OR person_tmdb_id = $2)`
			args = append(args, "%"+q+"%", q)
		}
		rows, err := s.pool.Query(ctx,
			`SELECT person_tmdb_id, count(id), count(DISTINCT item_id),
			        min(name), max(image)
			   FROM emby_people WHERE `+conds+`
			  GROUP BY person_tmdb_id ORDER BY person_tmdb_id`, args...)
		if err != nil {
			s.log.Warn("admin people tmdb query failed", "error", err)
		} else {
			defer rows.Close()
			for rows.Next() {
				var tid string
				var credits, works int64
				var name *string
				var image *string
				if err := rows.Scan(&tid, &credits, &works, &name, &image); err == nil {
					nm := derefStr(name)
					if isDigitID(&tid) {
						t := tid
						fold("tmdb:"+tid, nm, image, &t, credits, works)
					} else {
						fold("name:"+normalizePersonName(nm), nm, image, nil, credits, works)
					}
				}
			}
		}
	}
	// name 路（person_tmdb_id 空）。
	{
		conds := `(person_tmdb_id IS NULL OR person_tmdb_id = '')`
		args := []any{}
		if q != "" {
			conds += ` AND name ILIKE $1`
			args = append(args, "%"+q+"%")
		}
		rows, err := s.pool.Query(ctx,
			`SELECT count(id), count(DISTINCT item_id), min(name), max(image)
			   FROM emby_people WHERE `+conds+`
			  GROUP BY replace(lower(trim(name)), ' ', '')
			  ORDER BY replace(lower(trim(name)), ' ', '')`, args...)
		if err != nil {
			s.log.Warn("admin people name query failed", "error", err)
		} else {
			defer rows.Close()
			for rows.Next() {
				var credits, works int64
				var name, image *string
				if err := rows.Scan(&credits, &works, &name, &image); err == nil {
					nm := derefStr(name)
					fold("name:"+normalizePersonName(nm), nm, image, nil, credits, works)
				}
			}
		}
	}
	items := make([]adminPersonGroup, 0, len(groups))
	for _, g := range groups {
		items = append(items, *g)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].works != items[j].works {
			return items[i].works > items[j].works
		}
		if items[i].name != items[j].name {
			return items[i].name < items[j].name
		}
		return items[i].key < items[j].key
	})
	total := int64(len(items))
	page := []adminPersonGroup{}
	if offset < len(items) {
		end := offset + limit
		if end > len(items) {
			end = len(items)
		}
		page = items[offset:end]
	}
	return total, page
}

// ensurePeopleIndexes 幂等建 emby_people 人物读路径覆盖索引
// （工程攻坚批 5，与 ensureCalendarPremiereIndex 同口径：
// CONCURRENTLY 不锁表、失败只记日志不挡启动）。存档见
// deploy/migrations/20261211_people_indexes.sql，两处同步。
//   - idx_emby_people_name：/Persons GROUP BY name 分页下推
//     走索引有序扫描＋index-only，页查询可早停。
//   - idx_emby_people_tmdb：管理端 tmdb 路分组覆盖索引。
//   - idx_emby_people_namekey：管理端 name 路表达式分组
//     部分覆盖索引（仅 person_tmdb_id 空的行）。
func (s *Server) ensurePeopleIndexes(ctx context.Context) error {
	for _, idx := range []struct{ name, ddl string }{
		{"idx_emby_people_name", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_emby_people_name
		   ON emby_people (name, id, image)`},
		{"idx_emby_people_tmdb", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_emby_people_tmdb
		   ON emby_people (person_tmdb_id, id, item_id, name, image)`},
		{"idx_emby_people_namekey", `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_emby_people_namekey
		   ON emby_people ((replace(lower(trim(name)), ' ', '')), id, item_id, name, image)
		  WHERE (person_tmdb_id IS NULL OR person_tmdb_id = '')`},
	} {
		// 索引已存在时预检跳过（不取表锁），缺失才建。
		if _, err := dbx.EnsureIndex(ctx, s.pool, idx.name, idx.ddl); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) hAdminPeopleRename(w http.ResponseWriter, r *http.Request, _ map[string]string) {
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
		reqStrField("key"), reqStrField("new_name"),
	})
	if !ok2 {
		return
	}
	key, _ := fields["key"].(string)
	newNameRaw, _ := fields["new_name"].(string)
	kind, value, ok3 := parsePersonKey(key)
	if !ok3 {
		writeDetail(w, http.StatusBadRequest, "人员键格式不对")
		return
	}
	ctx := r.Context()
	rows := s.rowsForPersonGroup(ctx, kind, value)
	if len(rows) == 0 {
		writeDetail(w, http.StatusNotFound, "人物不存在")
		return
	}
	agg := aggregatePerson(rows)
	oldKey, _ := agg.Get("key")
	oldName, _ := agg.Get("name")
	newName := strings.Join(strings.Fields(newNameRaw), " ")
	if newName == "" {
		writeDetail(w, http.StatusBadRequest, "新名不能为空")
		return
	}
	if len([]rune(newName)) > 200 {
		writeDetail(w, http.StatusBadRequest, "新名过长（上限 200 字）")
		return
	}
	if normalizePersonName(newName) == normalizePersonName(oldName.(string)) {
		// 幂等：不落审计，原样回聚合。
		out := newPyObj()
		out.Set("success", true)
		out.Set("renamed", false)
		for _, k := range agg.Keys {
			v, _ := agg.Get(k)
			out.Set(k, v)
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	// 跨组撞名检查。
	clash := s.rowsByNormalizedName(ctx, normalizePersonName(newName))
	ownIDs := map[int64]bool{}
	for _, pr := range rows {
		ownIDs[pr.ID] = true
	}
	for _, pr := range clash {
		if !ownIDs[pr.ID] {
			writeDetail(w, http.StatusConflict, "已存在同名人物，改名不能并人；如需合并请用合并功能")
			return
		}
	}
	var aggTmdb *string
	if v, _ := agg.Get("tmdb_id"); v != nil {
		if sv, isStr := v.(string); isStr {
			aggTmdb = &sv
		}
	}
	newKey := personKeyOf(aggTmdb, newName)
	oldKeys := candidatePersonKeys(oldName.(string), aggTmdb)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_people_rename_tx_begin_failed", "服务繁忙")
		return
	}
	defer tx.Rollback(ctx)
	ids := make([]int64, len(rows))
	for i, pr := range rows {
		ids[i] = pr.ID
	}
	if _, err := tx.Exec(ctx,
		`UPDATE emby_people SET name = $2 WHERE id = ANY($1)`, ids, newName); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_people_rename_update_emby_people_name_failed", "改名失败")
		return
	}
	namePtr := &newName
	migrated, err := s.migratePersonFavorites(ctx, tx, oldKeys, newKey, &namePtr, nil, nil)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_people_rename_migrate_person_favorites_failed", "改名失败")
		return
	}
	ip := "" // admin_people 家族对齐 Python：审计不记 ip
	var ipPtr *string
	if ip != "" {
		ipPtr = &ip
	}
	details := map[string]any{
		"old_key": oldKey, "new_key": newKey,
		"old_name": oldName, "new_name": newName,
		"credits_count": int64(len(rows)), "favorites_migrated": migrated,
	}
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "person_rename",
		strPtr("person"), nil, details, ipPtr); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_people_rename_audit_write_failed", "改名失败")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_people_rename_tx_commit_failed", "改名失败")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("renamed", true)
	out.Set("key", newKey)
	out.Set("name", newName)
	img, _ := agg.Get("image")
	out.Set("image", img)
	out.Set("tmdb_id", strOrNilVal(aggTmdb))
	cc, _ := agg.Get("credits_count")
	out.Set("credits_count", cc)
	wc, _ := agg.Get("works_count")
	out.Set("works_count", wc)
	out.Set("favorites_migrated", migrated)
	writeJSON(w, http.StatusOK, out)
}

// mergePlan 对齐 admin_people._merge_plan 的只读计算。
type personMergePlan struct {
	srcRows, tgtRows []personRow
	srcAgg, tgtAgg   *PyObj
	migrate, drop    []personRow
	favoritesToMove  int64
	mergedTmdb       *string
	mergedKey        string
	resultCredits    int64
	resultWorks      int64
}

func (s *Server) personMergePlan(ctx context.Context, srcKind, srcVal, tgtKind, tgtVal string) (*personMergePlan, *httpError) {
	srcRows := s.rowsForPersonGroup(ctx, srcKind, srcVal)
	if len(srcRows) == 0 {
		return nil, &httpError{Status: http.StatusNotFound, Detail: "源人物不存在"}
	}
	tgtRows := s.rowsForPersonGroup(ctx, tgtKind, tgtVal)
	if len(tgtRows) == 0 {
		return nil, &httpError{Status: http.StatusNotFound, Detail: "目标人物不存在"}
	}
	srcAgg := aggregatePerson(srcRows)
	tgtAgg := aggregatePerson(tgtRows)
	srcKey, _ := srcAgg.Get("key")
	tgtKey, _ := tgtAgg.Get("key")
	if srcKey == tgtKey {
		return nil, &httpError{Status: http.StatusBadRequest, Detail: "不能把人物合并到自己"}
	}
	tgtItems := map[int64]bool{}
	for _, pr := range tgtRows {
		tgtItems[pr.ItemID] = true
	}
	plan := &personMergePlan{srcRows: srcRows, tgtRows: tgtRows,
		srcAgg: srcAgg, tgtAgg: tgtAgg}
	for _, pr := range srcRows {
		if tgtItems[pr.ItemID] {
			plan.drop = append(plan.drop, pr)
		} else {
			plan.migrate = append(plan.migrate, pr)
		}
	}
	// 收藏待改指数：键 ∈ 源候选键且 != 目标键的行数。
	srcName, _ := srcAgg.Get("name")
	var srcTmdb *string
	if v, _ := srcAgg.Get("tmdb_id"); v != nil {
		if sv, isStr := v.(string); isStr {
			srcTmdb = &sv
		}
	}
	srcKeys := candidatePersonKeys(srcName.(string), srcTmdb)
	keyList := make([]string, 0, len(srcKeys))
	for k := range srcKeys {
		if k != tgtKey.(string) {
			keyList = append(keyList, k)
		}
	}
	var cnt int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_user_person_favorites
		  WHERE person_key = ANY($1)`, keyList).Scan(&cnt); err != nil {
		s.log.Warn("person merge favorites count read failed", "error", err)
	}
	plan.favoritesToMove = cnt
	// merged_tmdb：目标优先，否则源。
	var tgtTmdb *string
	if v, _ := tgtAgg.Get("tmdb_id"); v != nil {
		if sv, isStr := v.(string); isStr {
			tgtTmdb = &sv
		}
	}
	plan.mergedTmdb = tgtTmdb
	if plan.mergedTmdb == nil {
		plan.mergedTmdb = srcTmdb
	}
	tgtName, _ := tgtAgg.Get("name")
	plan.mergedKey = personKeyOf(plan.mergedTmdb, tgtName.(string))
	plan.resultCredits = int64(len(tgtRows)) + int64(len(plan.migrate))
	works := map[int64]bool{}
	for _, pr := range tgtRows {
		works[pr.ItemID] = true
	}
	for _, pr := range srcRows {
		works[pr.ItemID] = true
	}
	plan.resultWorks = int64(len(works))
	return plan, nil
}

func (s *Server) parseMergeKeys(w http.ResponseWriter, r *http.Request) (string, string, string, string, bool) {
	var srcKey, tgtKey string
	if r.Method == http.MethodGet {
		srcKey = r.URL.Query().Get("source_key")
		tgtKey = r.URL.Query().Get("target_key")
	} else {
		body, ok := parseModelBody(w, r)
		if !ok {
			return "", "", "", "", false
		}
		fields, ok2 := validateFields(w, body, []fieldSpec{
			reqStrField("source_key"), reqStrField("target_key"),
		})
		if !ok2 {
			return "", "", "", "", false
		}
		srcKey, _ = fields["source_key"].(string)
		tgtKey, _ = fields["target_key"].(string)
	}
	sk, sv, ok1 := parsePersonKey(srcKey)
	tk, tv, ok2 := parsePersonKey(tgtKey)
	if !ok1 || !ok2 {
		writeDetail(w, http.StatusBadRequest, "人员键格式不对")
		return "", "", "", "", false
	}
	return sk, sv, tk, tv, true
}

func (s *Server) hAdminPeopleMergePreview(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	sk, sv, tk, tv, ok := s.parseMergeKeys(w, r)
	if !ok {
		return
	}
	plan, herr := s.personMergePlan(r.Context(), sk, sv, tk, tv)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	result := newPyObj()
	result.Set("key", plan.mergedKey)
	result.Set("credits_count", plan.resultCredits)
	result.Set("works_count", plan.resultWorks)
	out := newPyObj()
	out.Set("source", plan.srcAgg)
	out.Set("target", plan.tgtAgg)
	out.Set("will_migrate", int64(len(plan.migrate)))
	out.Set("will_drop_duplicates", int64(len(plan.drop)))
	out.Set("favorites_to_migrate", plan.favoritesToMove)
	out.Set("result", result)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminPeopleMerge(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	sk, sv, tk, tv, ok := s.parseMergeKeys(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	plan, herr2 := s.personMergePlan(ctx, sk, sv, tk, tv)
	if herr2 != nil {
		writeDetail(w, herr2.Status, herr2.Detail)
		return
	}
	srcName, _ := plan.srcAgg.Get("name")
	tgtName, _ := plan.tgtAgg.Get("name")
	srcKey, _ := plan.srcAgg.Get("key")
	tgtKey, _ := plan.tgtAgg.Get("key")
	var srcTmdb *string
	if v, _ := plan.srcAgg.Get("tmdb_id"); v != nil {
		if sv2, isStr := v.(string); isStr {
			srcTmdb = &sv2
		}
	}
	var tgtTmdb *string
	if v, _ := plan.tgtAgg.Get("tmdb_id"); v != nil {
		if sv2, isStr := v.(string); isStr {
			tgtTmdb = &sv2
		}
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_people_merge_tx_begin_failed", "服务繁忙")
		return
	}
	defer tx.Rollback(ctx)
	// drop 行：先把 image/role 补给目标同条目行（目标缺时），再删。
	tgtByItem := map[int64]personRow{}
	for _, pr := range plan.tgtRows {
		tgtByItem[pr.ItemID] = pr
	}
	for _, src := range plan.drop {
		tgt := tgtByItem[src.ItemID]
		sets := []string{}
		args := []any{tgt.ID}
		n := 1
		if (tgt.Image == nil || *tgt.Image == "") && src.Image != nil && *src.Image != "" {
			n++
			sets = append(sets, "image = $"+strconv.Itoa(n))
			args = append(args, *src.Image)
		}
		if (tgt.Role == nil || *tgt.Role == "") && src.Role != nil && *src.Role != "" {
			n++
			sets = append(sets, "role = $"+strconv.Itoa(n))
			args = append(args, *src.Role)
		}
		if len(sets) > 0 {
			if _, err := tx.Exec(ctx,
				`UPDATE emby_people SET `+strings.Join(sets, ", ")+` WHERE id = $1`,
				args...); err != nil {
				writeCodedError(w, http.StatusInternalServerError, "admin_people_merge_update_emby_people_failed", "合并失败")
				return
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM emby_people WHERE id = $1`, src.ID); err != nil {
			writeCodedError(w, http.StatusInternalServerError, "admin_people_merge_delete_emby_people_failed", "合并失败")
			return
		}
	}
	// migrate 行：name 改目标名；目标有 tmdb 时一并改指。
	for _, src := range plan.migrate {
		if tgtTmdb != nil {
			if _, err := tx.Exec(ctx,
				`UPDATE emby_people SET name = $2, person_tmdb_id = $3 WHERE id = $1`,
				src.ID, tgtName.(string), *tgtTmdb); err != nil {
				writeCodedError(w, http.StatusInternalServerError, "admin_people_merge_update_emby_people_name_tmdb_failed", "合并失败")
				return
			}
		} else {
			if _, err := tx.Exec(ctx,
				`UPDATE emby_people SET name = $2 WHERE id = $1`,
				src.ID, tgtName.(string)); err != nil {
				writeCodedError(w, http.StatusInternalServerError, "admin_people_merge_update_emby_people_name_failed", "合并失败")
				return
			}
		}
	}
	// 收藏改指：name=目标名，image=目标 image 或源 image，
	// tmdb_id=merged_tmdb。
	tgtImg, _ := plan.tgtAgg.Get("image")
	srcImg, _ := plan.srcAgg.Get("image")
	var favImage **string
	{
		var imgPtr *string
		if tgtImg != nil {
			if sv2, isStr := tgtImg.(string); isStr && sv2 != "" {
				imgPtr = &sv2
			}
		}
		if imgPtr == nil && srcImg != nil {
			if sv2, isStr := srcImg.(string); isStr && sv2 != "" {
				imgPtr = &sv2
			}
		}
		// Python 口径：fav.image = target.image or source.image
		// （可为 None，此时快照置 None）——用 **string 表达
		// 「写这个值（可能为 nil）」。
		favImage = &imgPtr
	}
	namePtr := strPtr(tgtName.(string))
	var tmdbPtr **string
	{
		p := plan.mergedTmdb
		tmdbPtr = &p
	}
	srcKeys := candidatePersonKeys(srcName.(string), srcTmdb)
	// 注意：Python 合并把收藏改指到目标的现行键（t_agg.key），
	// 不是 merged_key（源带 tmdb、目标不带时两者不同），照原样。
	migrated, err := s.migratePersonFavorites(ctx, tx, srcKeys,
		tgtKey.(string), &namePtr, favImage, tmdbPtr)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_people_merge_migrate_person_favorites_failed", "合并失败")
		return
	}
	ip := "" // admin_people 家族对齐 Python：审计不记 ip
	var ipPtr *string
	if ip != "" {
		ipPtr = &ip
	}
	tgtCreditsBefore, _ := plan.tgtAgg.Get("credits_count")
	details := map[string]any{
		"source_key": srcKey, "target_key": tgtKey,
		"merged_key":  plan.mergedKey,
		"source_name": srcName, "target_name": tgtName,
		"migrated":              int64(len(plan.migrate)),
		"duplicates_dropped":    int64(len(plan.drop)),
		"favorites_migrated":    migrated,
		"target_credits_before": tgtCreditsBefore,
		"target_credits_after":  plan.resultCredits,
		"target_works_after":    plan.resultWorks,
	}
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "person_merge",
		strPtr("person"), nil, details, ipPtr); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_people_merge_audit_write_failed", "合并失败")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_people_merge_tx_commit_failed", "合并失败")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("key", plan.mergedKey)
	out.Set("name", tgtName)
	mergedImg := tgtImg
	if mergedImg == nil {
		mergedImg = srcImg
	}
	out.Set("image", mergedImg)
	out.Set("tmdb_id", strOrNilVal(plan.mergedTmdb))
	out.Set("migrated", int64(len(plan.migrate)))
	out.Set("duplicates_dropped", int64(len(plan.drop)))
	out.Set("favorites_migrated", migrated)
	out.Set("credits_count", plan.resultCredits)
	out.Set("works_count", plan.resultWorks)
	writeJSON(w, http.StatusOK, out)
}

// ---- 公告（api/admin.py announcements，DV-61） ----
// 发送面只许接 tgbot.Bot.SendAnnouncementToTGGroup（S4 已落），
// 本文件不重写发送逻辑。

type announcementRow struct {
	ID        int64
	Title     string
	Content   string
	Type      string
	IsActive  bool
	IsPinned  bool
	CreatedAt *time.Time
	UpdatedAt *time.Time
}

func scanAnnouncement(row pgx.Row) (*announcementRow, error) {
	var a announcementRow
	err := row.Scan(&a.ID, &a.Title, &a.Content, &a.Type, &a.IsActive,
		&a.IsPinned, &a.CreatedAt, &a.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &a, nil
}

const announcementCols = `id, title, content, type, is_active, is_pinned, created_at, updated_at`

func announcementObj(a *announcementRow) *PyObj {
	o := newPyObj()
	o.Set("id", a.ID)
	o.Set("title", a.Title)
	o.Set("content", a.Content)
	o.Set("type", a.Type)
	o.Set("is_active", a.IsActive)
	o.Set("is_pinned", a.IsPinned)
	o.Set("created_at", isoOrNull(a.CreatedAt))
	o.Set("updated_at", isoOrNull(a.UpdatedAt))
	return o
}

func (s *Server) hAdminAnnouncementsList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	activeOnly := r.URL.Query().Get("active_only") == "true"
	limit := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			limit = n
		}
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 500 {
		limit = 500
	}
	cond := ""
	if activeOnly {
		cond = "WHERE is_active IS TRUE"
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+announcementCols+` FROM announcements `+cond+`
		  ORDER BY is_pinned DESC, created_at DESC LIMIT $1`, limit)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_announcements_list_query_announcements_failed", "查询失败")
		return
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		if a, err := scanAnnouncement(rows); err == nil {
			items = append(items, announcementObj(a))
		}
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) hAdminAnnouncementCreate(w http.ResponseWriter, r *http.Request, _ map[string]string) {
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
		reqStrField("title"), reqStrField("content"),
		defStrField("type", "system", -1, -1), boolField("is_pinned", false),
	})
	if !ok2 {
		return
	}
	title, _ := fields["title"].(string)
	content, _ := fields["content"].(string)
	typ, _ := fields["type"].(string)
	pinned, _ := fields["is_pinned"].(bool)
	ctx := r.Context()
	now := time.Now()
	var id int64
	err := s.pool.QueryRow(ctx,
		`INSERT INTO announcements (title, content, type, is_active, is_pinned, created_at, updated_at)
		 VALUES ($1, $2, $3, TRUE, $4, $5, $5) RETURNING id`,
		title, content, typ, pinned, now).Scan(&id)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_announcement_create_insert_announcements_failed", "创建失败")
		return
	}
	s.auditSync(ctx, admin.ID, "create_announcement", "announcement", &id,
		map[string]any{"title": title}, "")
	tgSent := s.bot.SendAnnouncementToTGGroup(ctx, title, content)
	msg := "公告创建成功，未能发送到 Telegram 群（群未配置或发送失败）"
	if tgSent {
		msg = "公告创建成功，已发送到 Telegram 群"
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("announcement_id", id)
	out.Set("tg_sent", tgSent)
	out.Set("message", msg)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminAnnouncementUpdate(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	annID, ok := intParam(params, "announcement_id")
	if !ok {
		writeDetail(w, http.StatusUnprocessableEntity, "announcement_id 不合法")
		return
	}
	body, ok2 := parseModelBody(w, r)
	if !ok2 {
		return
	}
	if _, ok3 := validateFields(w, body, []fieldSpec{
		optStrField("title", -1), optStrField("content", -1),
		optStrField("type", -1), optBoolField("is_active"),
		optBoolField("is_pinned"),
	}); !ok3 {
		return
	}
	ctx := r.Context()
	a, err := scanAnnouncement(s.pool.QueryRow(ctx,
		`SELECT `+announcementCols+` FROM announcements WHERE id = $1`, annID))
	if err != nil {
		writeDetail(w, http.StatusNotFound, "公告不存在")
		return
	}
	// exclude_unset：只改给出的键；details=update_data 原样。
	updates := newPyObj()
	sets := []string{}
	args := []any{annID}
	n := 1
	apply := func(col string, v any) {
		n++
		sets = append(sets, col+" = $"+strconv.Itoa(n))
		args = append(args, v)
		updates.Set(col, v)
	}
	if v, present := body.Get("title"); present {
		if sv, isStr := v.(string); isStr {
			apply("title", sv)
			a.Title = sv
		}
	}
	if v, present := body.Get("content"); present {
		if sv, isStr := v.(string); isStr {
			apply("content", sv)
			a.Content = sv
		}
	}
	if v, present := body.Get("type"); present {
		if sv, isStr := v.(string); isStr {
			apply("type", sv)
			a.Type = sv
		}
	}
	if v, present := body.Get("is_active"); present {
		if bv, isBool := v.(bool); isBool {
			apply("is_active", bv)
			a.IsActive = bv
		}
	}
	if v, present := body.Get("is_pinned"); present {
		if bv, isBool := v.(bool); isBool {
			apply("is_pinned", bv)
			a.IsPinned = bv
		}
	}
	now := time.Now()
	n++
	sets = append(sets, "updated_at = $"+strconv.Itoa(n))
	args = append(args, now)
	if _, err := s.pool.Exec(ctx,
		`UPDATE announcements SET `+strings.Join(sets, ", ")+` WHERE id = $1`,
		args...); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_announcement_update_update_announcements_failed", "更新失败")
		return
	}
	s.auditSync(ctx, admin.ID, "update_announcement", "announcement", &annID,
		pyObjToMap(updates), "")
	tgSent := s.bot.SendAnnouncementToTGGroup(ctx, a.Title, a.Content)
	msg := "公告更新成功，未能发送到 Telegram 群（群未配置或发送失败）"
	if tgSent {
		msg = "公告更新成功，已发送到 Telegram 群"
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("tg_sent", tgSent)
	out.Set("message", msg)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminAnnouncementDelete(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	annID, ok := intParam(params, "announcement_id")
	if !ok {
		writeDetail(w, http.StatusUnprocessableEntity, "announcement_id 不合法")
		return
	}
	ctx := r.Context()
	var title string
	err := s.pool.QueryRow(ctx,
		`SELECT title FROM announcements WHERE id = $1`, annID).Scan(&title)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "公告不存在")
		return
	}
	if _, err := s.pool.Exec(ctx,
		`DELETE FROM announcements WHERE id = $1`, annID); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_announcement_delete_delete_announcements_failed", "删除失败")
		return
	}
	s.auditSync(ctx, admin.ID, "delete_announcement", "announcement", &annID,
		map[string]any{"title": title}, "")
	out := newPyObj()
	out.Set("success", true)
	out.Set("message", "公告删除成功")
	writeJSON(w, http.StatusOK, out)
}

// ---- GET /api/admin/logs ----

var logErrorPrefilter = regexp.MustCompile(`(?i)fail|error|异常|失败|超时|拒绝|错误|exception|traceback`)

func (s *Server) hAdminLogs(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	q := r.URL.Query()
	actionFilter := q.Get("action_filter")
	targetTypeFilter := q.Get("target_type_filter")
	limit, offset := pgParams(r, 100, 500)

	conds := []string{"1=1"}
	args := []any{}
	n := 0
	next := func() string { n++; return "$" + strconv.Itoa(n) }
	if actionFilter != "" {
		p := next()
		args = append(args, actionFilter)
		conds = append(conds, "action = "+p)
	}
	if targetTypeFilter != "" {
		p := next()
		args = append(args, targetTypeFilter)
		conds = append(conds, "target_type = "+p)
	}
	where := strings.Join(conds, " AND ")
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM admin_logs WHERE `+where, args...).Scan(&total); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_logs_count_admin_logs_failed", "查询失败")
		return
	}
	pLim := next()
	args = append(args, limit)
	pOff := next()
	args = append(args, offset)
	rows, err := s.pool.Query(ctx,
		`SELECT id, admin_user_id, action, target_type, target_id,
		        details, ip_address, created_at
		   FROM admin_logs WHERE `+where+`
		  ORDER BY created_at DESC, id DESC LIMIT `+pLim+` OFFSET `+pOff, args...)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_logs_query_admin_logs_failed", "查询失败")
		return
	}
	defer rows.Close()
	type logRow struct {
		id        int64
		adminID   *int64
		action    string
		targetTyp *string
		targetID  *int64
		details   []byte
		ip        *string
		createdAt *time.Time
	}
	var logs []logRow
	adminIDs := map[int64]bool{}
	for rows.Next() {
		var lr logRow
		if err := rows.Scan(&lr.id, &lr.adminID, &lr.action, &lr.targetTyp,
			&lr.targetID, &lr.details, &lr.ip, &lr.createdAt); err == nil {
			logs = append(logs, lr)
			if lr.adminID != nil {
				adminIDs[*lr.adminID] = true
			}
		}
	}
	operators := map[int64]string{}
	if len(adminIDs) > 0 {
		ids := make([]int64, 0, len(adminIDs))
		for id := range adminIDs {
			ids = append(ids, id)
		}
		orows, err := s.pool.Query(ctx,
			`SELECT id, username FROM web_users WHERE id = ANY($1)`, ids)
		if err == nil {
			defer orows.Close()
			for orows.Next() {
				var id int64
				var name string
				if err := orows.Scan(&id, &name); err == nil {
					operators[id] = name
				}
			}
		}
	}
	items := []any{}
	for _, lr := range logs {
		o := newPyObj()
		o.Set("id", lr.id)
		o.Set("action", lr.action)
		o.Set("target_type", strOrNilVal(lr.targetTyp))
		o.Set("target_id", int64PtrOrNil(lr.targetID))
		var detailsVal any
		var detailsText string
		if lr.details != nil {
			detailsText = string(lr.details)
			if v, err := ParsePyJSON(lr.details); err == nil {
				detailsVal = v
			}
		}
		o.Set("details", detailsVal)
		o.Set("ip_address", strOrNilVal(lr.ip))
		o.Set("created_at", isoOrEmpty(lr.createdAt))
		// admin_name：操作人 username；系统动作（details.actor
		// == "system" 且无操作人）记「系统」；其余缺失记「未知」。
		adminName := "未知"
		if lr.adminID != nil {
			if name, ok := operators[*lr.adminID]; ok {
				adminName = name
			}
		} else if detailsVal != nil {
			if dv, isObj := detailsVal.(*PyObj); isObj {
				if av, has := dv.Get("actor"); has && av == "system" {
					adminName = "系统"
				}
			}
		}
		o.Set("admin_name", adminName)
		// error_hint：预过滤后走词典；翻译异常 → null。
		var hint *PyObj
		blob := lr.action + detailsText
		if logErrorPrefilter.MatchString(blob) {
			hint = errlex.Translate(blob)
		}
		o.Set("error_hint", hint)
		items = append(items, o)
	}
	out := newPyObj()
	out.Set("items", items)
	out.Set("total", total)
	writeJSON(w, http.StatusOK, out)
}

// ---- 注册设置（api/admin.py settings/registration） ----

// registrationSettings 对齐 admin.py 的 GET /settings/registration
// 回读口径：mode 归一（code→open、未知→closed）；ratelimit 三键。
func (s *Server) registrationSettings(ctx context.Context) (mode string, msg string, rlEnabled bool, rlMax, rlWindow int64) {
	// mode/message 直查行（一次取回）；mode 归一复用 S2 的
	// normalizeRegistrationMode（code→open、空→open、未知→closed）。
	var modeRaw, msgRaw *string
	rows, err := s.pool.Query(ctx,
		`SELECT key, value FROM system_configs
		  WHERE key IN ('registration_mode', 'registration_closed_message')`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var k string
			var v *string
			if err := rows.Scan(&k, &v); err == nil {
				switch k {
				case "registration_mode":
					modeRaw = v
				case "registration_closed_message":
					msgRaw = v
				}
			}
		}
	}
	mode = normalizeRegistrationMode(modeRaw)
	msg = derefStr(msgRaw)
	rlEnabled, rlMax, rlWindow = s.registerRatelimit(ctx)
	return
}

func (s *Server) hAdminRegistrationGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	mode, msg, rlEnabled, rlMax, rlWindow := s.registrationSettings(r.Context())
	out := newPyObj()
	out.Set("mode", mode)
	out.Set("message", msg)
	out.Set("ratelimit_enabled", rlEnabled)
	out.Set("ratelimit_max", rlMax)
	out.Set("ratelimit_window", rlWindow)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminRegistrationPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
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
		reqStrField("mode"), defStrField("message", "", -1, -1),
		optBoolField("ratelimit_enabled"),
		{name: "ratelimit_max", kind: kindInt, optional: true, hasDef: true, def: nil},
		{name: "ratelimit_window", kind: kindInt, optional: true, hasDef: true, def: nil},
	})
	if !ok2 {
		return
	}
	modeRaw, _ := fields["mode"].(string)
	message, _ := fields["message"].(string)
	rawMode := strings.ToLower(strings.TrimSpace(modeRaw))
	if rawMode != "open" && rawMode != "code" && rawMode != "closed" {
		writeDetail(w, http.StatusBadRequest, "mode 必须是 open/closed")
		return
	}
	// 落库前先归一（code→open），与 Python 同口径。
	mode := normalizeRegistrationMode(&rawMode)
	var rlMax, rlWindow *int64
	if v := fields["ratelimit_max"]; v != nil {
		if n, isInt := v.(int64); isInt {
			rlMax = &n
		}
	}
	if v := fields["ratelimit_window"]; v != nil {
		if n, isInt := v.(int64); isInt {
			rlWindow = &n
		}
	}
	if rlMax != nil && *rlMax < 1 {
		writeDetail(w, http.StatusBadRequest, "ratelimit_max 必须大于等于 1")
		return
	}
	if rlWindow != nil && *rlWindow < 60 {
		writeDetail(w, http.StatusBadRequest, "ratelimit_window 必须大于等于 60")
		return
	}
	ctx := r.Context()
	values := []bizcfg.KeyValue{
		{Key: "registration_mode", Value: mode},
		{Key: "registration_closed_message", Value: message},
	}
	details := map[string]any{"mode": mode}
	if v := fields["ratelimit_enabled"]; v != nil {
		if b, isBool := v.(bool); isBool {
			values = append(values, bizcfg.KeyValue{Key: "register_ratelimit_enabled", Value: b})
			details["ratelimit_enabled"] = b
		}
	}
	if rlMax != nil {
		values = append(values, bizcfg.KeyValue{Key: "register_ratelimit_max", Value: strconv.FormatInt(*rlMax, 10)})
		details["ratelimit_max"] = *rlMax
	}
	if rlWindow != nil {
		values = append(values, bizcfg.KeyValue{Key: "register_ratelimit_window", Value: strconv.FormatInt(*rlWindow, 10)})
		details["ratelimit_window"] = *rlWindow
	}
	if _, err := s.cfg.SaveConfig(ctx, s.pool, "registration", values, nil); err != nil {
		var ve *bizcfg.ValueError
		if errors.As(err, &ve) {
			writeDetail(w, http.StatusBadRequest, ve.Msg)
			return
		}
		writeCodedError(w, http.StatusInternalServerError, "admin_registration_put_save_config_failed", "保存失败")
		return
	}
	s.auditSync(ctx, admin.ID, "set_registration_mode", "system", nil,
		details, "")
	rlEnabled, _, _ := s.registerRatelimit(ctx)
	out := newPyObj()
	out.Set("success", true)
	out.Set("mode", mode)
	out.Set("ratelimit_enabled", rlEnabled)
	writeJSON(w, http.StatusOK, out)
}
