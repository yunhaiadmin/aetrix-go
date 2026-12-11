package biz

// S5b · F12 尾段：媒体库可见范围（library_scope.py）、邀请码
// 管理（api/admin_ops.py 后段）、统一审计事件（api/
// admin_audit.py）、存储绑定只读面（api/admin_readonly.py）。

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// ---- 媒体库可见范围 ----

var libraryScopeDescriptions = map[string]string{
	"library_scope_default_enabled":   "媒体库可见范围·服务器默认总开关（关闭 = 所有启用的库都可见）",
	"library_scope_default_libraries": "媒体库可见范围·服务器默认可见的库 id（JSON 数组，总开关关闭时无效）",
	"library_scope_user_overrides":    "媒体库可见范围·逐用户覆盖（JSON：{用户id:{enabled,libraries}}），enabled=false 表示该用户恢复跟随服务器默认",
}

func parseIDListBiz(raw string) []int64 {
	out := []int64{}
	v, err := ParsePyJSON([]byte(raw))
	if err != nil {
		return out
	}
	arr, isArr := v.([]any)
	if !isArr {
		return out
	}
	seen := map[int64]bool{}
	for _, e := range arr {
		var n int64
		switch t := e.(type) {
		case PyNum:
			parsed, perr := strconv.ParseInt(t.Raw, 10, 64)
			if perr != nil {
				// Python int(1.5) 也接受 float 截断——int() 对
				// float 直接截断；字符串数字同样接受。
				if f, ferr := strconv.ParseFloat(t.Raw, 64); ferr == nil {
					n = int64(f)
				} else {
					continue
				}
			} else {
				n = parsed
			}
		case string:
			parsed, perr := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
			if perr != nil {
				continue
			}
			n = parsed
		case bool:
			if t {
				n = 1
			}
		default:
			continue
		}
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

type scopeOverride struct {
	enabled   bool
	libraries []int64
}

func parseScopeOverrides(raw string) map[int64]*scopeOverride {
	out := map[int64]*scopeOverride{}
	v, err := ParsePyJSON([]byte(raw))
	if err != nil {
		return out
	}
	obj, isObj := v.(*PyObj)
	if !isObj {
		return out
	}
	count := 0
	for _, key := range obj.Keys {
		if count >= 2000 {
			break
		}
		count++
		uid, perr := strconv.ParseInt(strings.TrimSpace(key), 10, 64)
		if perr != nil {
			continue
		}
		valRaw, _ := obj.Get(key)
		valObj, isObj2 := valRaw.(*PyObj)
		if !isObj2 {
			continue
		}
		enabled := true
		if ev, has := valObj.Get("enabled"); has {
			if b, isBool := ev.(bool); isBool {
				enabled = b
			} else if ev == nil {
				enabled = false
			} else {
				// Python bool(x)：非空字符串/非零数字为真。
				enabled = pyTruthy(ev)
			}
		}
		var libs []int64
		if lv, has := valObj.Get("libraries"); has {
			libs = parseIDListAny(lv)
		}
		out[uid] = &scopeOverride{enabled: enabled, libraries: libs}
	}
	return out
}

func pyTruthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case PyNum:
		f, err := strconv.ParseFloat(t.Raw, 64)
		return err == nil && f != 0
	case []any:
		return len(t) > 0
	case *PyObj:
		return len(t.Keys) > 0
	}
	return true
}

func parseIDListAny(v any) []int64 {
	arr, isArr := v.([]any)
	if !isArr {
		return []int64{}
	}
	out := []int64{}
	seen := map[int64]bool{}
	for _, e := range arr {
		var n int64
		var okConv bool
		switch t := e.(type) {
		case PyNum:
			if parsed, perr := strconv.ParseInt(t.Raw, 10, 64); perr == nil {
				n, okConv = parsed, true
			} else if f, ferr := strconv.ParseFloat(t.Raw, 64); ferr == nil {
				n, okConv = int64(f), true
			}
		case string:
			if parsed, perr := strconv.ParseInt(strings.TrimSpace(t), 10, 64); perr == nil {
				n, okConv = parsed, true
			}
		case bool:
			n, okConv = 0, true
			if t {
				n = 1
			}
		}
		if okConv && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

func (s *Server) scopeExistingIDs(ctx context.Context, ids []int64) []int64 {
	if len(ids) == 0 {
		return []int64{}
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id FROM emby_libraries WHERE id = ANY($1)`, ids)
	if err != nil {
		return []int64{}
	}
	defer rows.Close()
	exists := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			exists[id] = true
		}
	}
	out := []int64{}
	for _, id := range ids {
		if exists[id] {
			out = append(out, id)
			if len(out) >= 500 {
				break
			}
		}
	}
	return out
}

func (s *Server) scopeDefaultPolicy(ctx context.Context) (bool, []int64) {
	enabledRaw := s.cfg.GetString(ctx, "library_scope_default_enabled", "0")
	enabled := false
	switch strings.ToLower(strings.TrimSpace(enabledRaw)) {
	case "1", "true", "yes", "on":
		enabled = true
	}
	ids := s.scopeExistingIDs(ctx, parseIDListBiz(
		s.cfg.GetString(ctx, "library_scope_default_libraries", "[]")))
	return enabled, ids
}

type libraryOption struct {
	id        int64
	guid      string
	name      string
	isEnabled bool
	isVirtual bool
	itemCount int64
}

func (s *Server) scopeLibraryOptions(ctx context.Context) []libraryOption {
	rows, err := s.pool.Query(ctx,
		`SELECT id, guid, name, is_enabled, is_virtual, item_count
		 FROM emby_libraries ORDER BY name ASC LIMIT 1000`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []libraryOption{}
	for rows.Next() {
		var o libraryOption
		var cnt *int64
		var isEnabled, isVirtual *bool
		if err := rows.Scan(&o.id, &o.guid, &o.name, &isEnabled,
			&isVirtual, &cnt); err != nil {
			continue
		}
		// is_enabled/is_virtual 可空口径：NULL 按 falsy 落 false（R7 硬化）。
		if isEnabled != nil {
			o.isEnabled = *isEnabled
		}
		if isVirtual != nil {
			o.isVirtual = *isVirtual
		}
		o.itemCount = int64PtrVal(cnt)
		out = append(out, o)
	}
	return out
}

func intersectIDs(ids []int64, options []libraryOption) []int64 {
	allowed := map[int64]bool{}
	for _, o := range options {
		allowed[o.id] = true
	}
	out := []int64{}
	for _, id := range ids {
		if allowed[id] {
			out = append(out, id)
		}
	}
	return out
}

func (s *Server) scopePolicyPayload(ctx context.Context) *PyObj {
	options := s.scopeLibraryOptions(ctx)
	defEnabled, defIDs := s.scopeDefaultPolicy(ctx)
	defIDsShown := intersectIDs(defIDs, options)
	overridesRaw := parseScopeOverrides(
		s.cfg.GetString(ctx, "library_scope_user_overrides", "{}"))
	overrides := newPyObj()
	uids := make([]int64, 0, len(overridesRaw))
	for uid := range overridesRaw {
		uids = append(uids, uid)
	}
	sortInt64s(uids)
	for _, uid := range uids {
		ov := overridesRaw[uid]
		item := newPyObj()
		item.Set("enabled", ov.enabled)
		item.Set("library_ids", int64SliceToAny(intersectIDs(ov.libraries, options)))
		overrides.Set(strconv.FormatInt(uid, 10), item)
	}
	libsArr := []any{}
	for _, o := range options {
		item := newPyObj()
		item.Set("id", o.id)
		item.Set("guid", o.guid)
		item.Set("name", o.name)
		item.Set("is_enabled", o.isEnabled)
		item.Set("is_virtual", o.isVirtual)
		item.Set("item_count", o.itemCount)
		libsArr = append(libsArr, item)
	}
	usersArr := []any{}
	urows, err := s.pool.Query(ctx,
		`SELECT id, username, is_staff, is_active FROM web_users
		 ORDER BY username ASC LIMIT 1000`)
	if err == nil {
		for urows.Next() {
			var id int64
			var name string
			// is_staff/is_active 可空（审计 R6）：指针中转扫，
			// NULL 按 Python falsy 落 false——曾扫进普通 bool，
			// NULL 行用户被静默跳过不进列表。
			var staffPtr, activePtr *bool
			if err := urows.Scan(&id, &name, &staffPtr, &activePtr); err != nil {
				continue
			}
			staff := staffPtr != nil && *staffPtr
			active := activePtr != nil && *activePtr
			item := newPyObj()
			item.Set("id", id)
			item.Set("username", name)
			item.Set("is_staff", staff)
			item.Set("is_active", active)
			usersArr = append(usersArr, item)
		}
		urows.Close()
	}
	defObj := newPyObj()
	defObj.Set("enabled", defEnabled)
	defObj.Set("library_ids", int64SliceToAny(defIDsShown))
	defObj.Set("active", defEnabled && len(defIDsShown) > 0)
	counts := newPyObj()
	counts.Set("libraries", int64(len(options)))
	counts.Set("overrides", int64(len(overridesRaw)))
	counts.Set("users", int64(len(usersArr)))
	labels := newPyObj()
	labels.Set("default_title", "服务器默认范围")
	labels.Set("note", "默认关闭 = 所有启用的库都可见（与升级前一致）；打开并勾选后，未单独覆盖的用户只看到勾选的库。")
	out := newPyObj()
	out.Set("default", defObj)
	out.Set("overrides", overrides)
	out.Set("libraries", libsArr)
	out.Set("counts", counts)
	out.Set("users", usersArr)
	out.Set("labels", labels)
	return out
}

func int64SliceToAny(v []int64) []any {
	out := []any{}
	for _, e := range v {
		out = append(out, e)
	}
	return out
}

func normalizeScopeIDs(ids []int64) []int64 {
	if len(ids) > 500 {
		ids = ids[:500]
	}
	out := []int64{}
	seen := map[int64]bool{}
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func (s *Server) scopeWriteDefault(ctx context.Context, enabled bool, ids []int64) (*PyObj, error) {
	resolved := s.scopeExistingIDs(ctx, normalizeScopeIDs(ids))
	if enabled && len(resolved) == 0 {
		return nil, errScopeValue("启用默认范围至少要勾选一个存在的媒体库")
	}
	if len(resolved) == 0 {
		enabled = false
	}
	enabledText := "0"
	if enabled {
		enabledText = "1"
	}
	idsObj := []any{}
	for _, id := range resolved {
		idsObj = append(idsObj, PyNum{Raw: strconv.FormatInt(id, 10)})
	}
	values := map[string]string{
		"library_scope_default_enabled":   enabledText,
		"library_scope_default_libraries": dumpPyJSON(idsObj),
	}
	if _, err := s.cfg.WriteValuesDesc(ctx, nil, values, libraryScopeDescriptions); err != nil {
		return nil, err
	}
	out := newPyObj()
	out.Set("enabled", enabled)
	out.Set("library_ids", int64SliceToAny(resolved))
	return out, nil
}

type scopeValueError struct{ msg string }

func (e *scopeValueError) Error() string { return e.msg }
func errScopeValue(msg string) error     { return &scopeValueError{msg: msg} }

func (s *Server) scopeWriteUserOverride(ctx context.Context, userID int64, enabled bool, ids []int64) (*PyObj, error) {
	if userID <= 0 {
		return nil, errScopeValue("用户不存在")
	}
	resolved := s.scopeExistingIDs(ctx, normalizeScopeIDs(ids))
	if enabled && len(resolved) == 0 {
		return nil, errScopeValue("启用个人覆盖至少要勾选一个存在的媒体库")
	}
	overrides := parseScopeOverrides(
		s.cfg.GetString(ctx, "library_scope_user_overrides", "{}"))
	overrides[userID] = &scopeOverride{enabled: enabled, libraries: resolved}
	if err := s.scopeSaveOverrides(ctx, overrides); err != nil {
		return nil, err
	}
	out := newPyObj()
	out.Set("user_id", userID)
	out.Set("enabled", enabled)
	out.Set("library_ids", int64SliceToAny(resolved))
	return out, nil
}

func (s *Server) scopeSaveOverrides(ctx context.Context, overrides map[int64]*scopeOverride) error {
	obj := newPyObj()
	uids := make([]int64, 0, len(overrides))
	for uid := range overrides {
		uids = append(uids, uid)
	}
	sortInt64s(uids)
	for _, uid := range uids {
		ov := overrides[uid]
		item := newPyObj()
		item.Set("enabled", ov.enabled)
		item.Set("libraries", int64SliceToAny(ov.libraries))
		obj.Set(strconv.FormatInt(uid, 10), item)
	}
	_, err := s.cfg.WriteValuesDesc(ctx, nil,
		map[string]string{"library_scope_user_overrides": dumpPyJSON(obj)},
		libraryScopeDescriptions)
	return err
}

func (s *Server) hAdminLibraryScopeGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	out := newPyObj()
	out.Set("success", true)
	payload := s.scopePolicyPayload(r.Context())
	for _, k := range payload.Keys {
		v, _ := payload.Get(k)
		out.Set(k, v)
	}
	writeJSON(w, http.StatusOK, out)
}

func idsFromAnyList(v any) []int64 {
	out := []int64{}
	arr, isArr := v.([]any)
	if !isArr {
		return out
	}
	for _, e := range arr {
		if n, ok := pyIntOfOK(e); ok {
			out = append(out, n)
		}
	}
	return out
}

func (s *Server) hAdminLibraryScopePut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		boolField("enabled", false),
		{name: "library_ids", kind: kindAny, optional: true},
	})
	if !ok2 {
		return
	}
	enabled := boolFieldVal(fields, "enabled", false)
	ids := idsFromAnyList(fields["library_ids"])
	ctx := r.Context()
	applied, err := s.scopeWriteDefault(ctx, enabled, ids)
	if err != nil {
		var sve *scopeValueError
		if errors.As(err, &sve) {
			writeDetail(w, http.StatusBadRequest, sve.msg)
			return
		}
		writeCodedError(w, http.StatusInternalServerError, "admin_library_scope_put_scope_write_default_failed", "保存失败")
		return
	}
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "update_library_scope_default",
		strPtr("system"), nil, applied, nil)
	out := newPyObj()
	out.Set("success", true)
	out.Set("applied", applied)
	out.Set("policy", s.scopePolicyPayload(ctx))
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminLibraryScopeUserPut(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	userID, _ := strconv.ParseInt(params["user_id"], 10, 64)
	ctx := r.Context()
	if s.usernameOf(ctx, userID) == "" {
		var exists bool
		if err := s.pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM web_users WHERE id = $1)`, userID).Scan(&exists); err != nil {
			writeInternalError(w, "admin_library_scope_user_put_query_row_web_users_failed")
			return
		}
		if !exists {
			writeDetail(w, http.StatusNotFound, "用户不存在")
			return
		}
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		boolField("enabled", false),
		{name: "library_ids", kind: kindAny, optional: true},
	})
	if !ok2 {
		return
	}
	enabled := boolFieldVal(fields, "enabled", false)
	ids := idsFromAnyList(fields["library_ids"])
	applied, err := s.scopeWriteUserOverride(ctx, userID, enabled, ids)
	if err != nil {
		var sve *scopeValueError
		if errors.As(err, &sve) {
			writeDetail(w, http.StatusBadRequest, sve.msg)
			return
		}
		writeCodedError(w, http.StatusInternalServerError, "admin_library_scope_user_put_scope_write_user_override_failed", "保存失败")
		return
	}
	details := newPyObj()
	for _, k := range applied.Keys {
		v, _ := applied.Get(k)
		details.Set(k, v)
	}
	details.Set("username", s.usernameOf(ctx, userID))
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "update_library_scope_user",
		strPtr("user"), &userID, details, nil)
	out := newPyObj()
	out.Set("success", true)
	out.Set("applied", applied)
	out.Set("policy", s.scopePolicyPayload(ctx))
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminLibraryScopeUserDelete(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	userID, _ := strconv.ParseInt(params["user_id"], 10, 64)
	ctx := r.Context()
	overrides := parseScopeOverrides(
		s.cfg.GetString(ctx, "library_scope_user_overrides", "{}"))
	_, had := overrides[userID]
	if had {
		delete(overrides, userID)
		if err := s.scopeSaveOverrides(ctx, overrides); err != nil {
			writeCodedError(w, http.StatusInternalServerError, "admin_library_scope_user_delete_scope_save_overrides_failed", "保存失败")
			return
		}
	}
	applied := newPyObj()
	applied.Set("user_id", userID)
	applied.Set("removed", had)
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "remove_library_scope_user",
		strPtr("user"), &userID, applied, nil)
	out := newPyObj()
	out.Set("success", true)
	out.Set("applied", applied)
	out.Set("policy", s.scopePolicyPayload(ctx))
	writeJSON(w, http.StatusOK, out)
}

// ---- 邀请码管理 ----

var invCodeStateLabels = map[string]string{
	"active": "可用", "used_up": "已用完", "expired": "已过期", "revoked": "已作废",
}

const invCodeStateSQL = `CASE WHEN is_active IS NOT TRUE THEN 'revoked'
	WHEN expires_at IS NOT NULL AND expires_at < $NOW THEN 'expired'
	WHEN max_uses IS NOT NULL AND max_uses > 0
		AND COALESCE(use_count, 0) >= max_uses THEN 'used_up'
	ELSE 'active' END`

type invCodeRow struct {
	id           int64
	code         string
	userID       int64
	maxUses      *int64
	useCount     *int64
	isActive     *bool
	expiresAt    *time.Time
	whitelist    *string
	rewardPoints *int64
	createdAt    *time.Time
	batchID      *string
	batchName    *string
}

const invCodeCols = `id, code, user_id, max_uses, use_count, is_active,
	expires_at, whitelist, reward_points, created_at, batch_id, batch_name`

func scanInvCode(rows pgx.Rows) (*invCodeRow, error) {
	c := &invCodeRow{}
	err := rows.Scan(&c.id, &c.code, &c.userID, &c.maxUses, &c.useCount,
		&c.isActive, &c.expiresAt, &c.whitelist, &c.rewardPoints,
		&c.createdAt, &c.batchID, &c.batchName)
	return c, err
}

func invCodeStateOf(c *invCodeRow, now time.Time) string {
	if c.isActive == nil || !*c.isActive {
		return "revoked"
	}
	if c.expiresAt != nil && c.expiresAt.Before(now) {
		return "expired"
	}
	if c.maxUses != nil && *c.maxUses > 0 && int64PtrVal(c.useCount) >= *c.maxUses {
		return "used_up"
	}
	return "active"
}

func normalizeWhitelistBiz(text string) string {
	text = strings.ReplaceAll(text, "，", ",")
	text = strings.ReplaceAll(text, "\n", ",")
	seen := map[string]bool{}
	parts := []string{}
	for _, p := range strings.Split(text, ",") {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		parts = append(parts, p)
	}
	out := strings.Join(parts, ",")
	if runes := []rune(out); len(runes) > 2000 {
		out = string(runes[:2000])
	}
	return out
}

func (s *Server) invCodeDTO(c *invCodeRow, now time.Time, ownerName string) *PyObj {
	out := newPyObj()
	out.Set("id", c.id)
	out.Set("code", c.code)
	out.Set("owner_user_id", c.userID)
	out.Set("owner_username", ownerName)
	maxUses := int64PtrVal(c.maxUses)
	out.Set("max_uses", maxUses)
	useCount := int64PtrVal(c.useCount)
	out.Set("use_count", useCount)
	if c.maxUses == nil || *c.maxUses == 0 {
		out.Set("remaining", nil)
	} else {
		rem := maxUses - useCount
		if rem < 0 {
			rem = 0
		}
		out.Set("remaining", rem)
	}
	wl := []any{}
	if c.whitelist != nil {
		for _, p := range strings.Split(*c.whitelist, ",") {
			if p = strings.TrimSpace(p); p != "" {
				wl = append(wl, p)
			}
		}
	}
	out.Set("whitelist", wl)
	out.Set("is_active", c.isActive != nil && *c.isActive)
	state := invCodeStateOf(c, now)
	out.Set("state", state)
	out.Set("state_label", invCodeStateLabels[state])
	out.Set("expires_at", isoOrNull(c.expiresAt))
	if c.expiresAt != nil {
		days := int64(c.expiresAt.Sub(now).Hours() / 24)
		if days < 0 {
			days = 0
		}
		out.Set("expires_days_left", days)
	} else {
		out.Set("expires_days_left", nil)
	}
	out.Set("reward_points", int64PtrVal(c.rewardPoints))
	out.Set("created_at", isoOrNull(c.createdAt))
	out.Set("batch_id", c.batchID)
	out.Set("batch_name", c.batchName)
	return out
}

const invCodeAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

func generateInviteCode() string {
	var sb strings.Builder
	max := big.NewInt(int64(len(invCodeAlphabet)))
	for i := 0; i < 6; i++ {
		idx, err := rand.Int(rand.Reader, max)
		if err != nil {
			return ""
		}
		sb.WriteByte(invCodeAlphabet[idx.Int64()])
	}
	return sb.String()
}

func (s *Server) hAdminInvitationCreate(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		intField("owner_user_id", 0, false),
		intField("count", 1, true),
		intField("max_uses", 100, true),
		intField("expires_days", 0, true),
		defStrField("whitelist", "", 0, -1),
		defStrField("batch_name", "", 0, 100),
		{name: "reward_points", kind: kindInt, optional: true},
	})
	if !ok2 {
		return
	}
	ownerID := intFieldVal(fields, "owner_user_id", 0)
	count := intFieldVal(fields, "count", 1)
	maxUses := intFieldVal(fields, "max_uses", 100)
	expiresDays := intFieldVal(fields, "expires_days", 0)
	if !rangeCheck(w, "owner_user_id", ownerID, 1, 1<<62) ||
		!rangeCheck(w, "count", count, 1, 200) ||
		!rangeCheck(w, "max_uses", maxUses, 0, 100000) ||
		!rangeCheck(w, "expires_days", expiresDays, 0, 3650) {
		return
	}
	var rewardPoints int64
	if v := fields["reward_points"]; v != nil {
		if n, isInt := v.(int64); isInt {
			if !rangeCheck(w, "reward_points", n, 0, 1000000) {
				return
			}
			rewardPoints = n
		}
	}
	ctx := r.Context()
	ownerName := s.usernameOf(ctx, ownerID)
	var ownerExists bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM web_users WHERE id = $1)`, ownerID).Scan(&ownerExists); err != nil {
		writeInternalError(w, "admin_invitation_create_query_row_web_users_failed")
		return
	}
	if !ownerExists {
		writeDetail(w, http.StatusNotFound, "归属用户不存在")
		return
	}
	now := webauth.NowWall()
	var expiresAt *time.Time
	if expiresDays > 0 {
		t := now.Add(time.Duration(expiresDays) * 24 * time.Hour)
		expiresAt = &t
	}
	whitelist := normalizeWhitelistBiz(strFieldVal(fields, "whitelist"))
	// Python 落库口径：空名单存空串而非 NULL。
	whitelistPtr := &whitelist
	batchName := strings.TrimSpace(strFieldVal(fields, "batch_name"))
	var batchNamePtr *string
	if batchName != "" {
		batchNamePtr = &batchName
	}
	batchID := newBatchID()
	insertBatch := func() ([]*invCodeRow, error) {
		tx, terr := s.pool.Begin(ctx)
		if terr != nil {
			return nil, terr
		}
		defer tx.Rollback(ctx)
		made := []*invCodeRow{}
		for i := 0; i < int(count); i++ {
			var codeStr string
			for {
				codeStr = generateInviteCode()
				var taken bool
				if err := tx.QueryRow(ctx,
					`SELECT EXISTS(SELECT 1 FROM invitation_codes WHERE code = $1)`,
					codeStr).Scan(&taken); err != nil {
					return nil, err
				}
				if !taken {
					break
				}
			}
			row := &invCodeRow{code: codeStr, userID: ownerID,
				maxUses: &maxUses, useCount: int64Ptr(0),
				isActive: boolPtr(true), expiresAt: expiresAt,
				whitelist: whitelistPtr, rewardPoints: &rewardPoints,
				createdAt: &now, batchID: &batchID, batchName: batchNamePtr}
			err := tx.QueryRow(ctx, `
				INSERT INTO invitation_codes
				  (code, user_id, max_uses, use_count, is_active,
				   expires_at, whitelist, reward_points, created_at,
				   batch_id, batch_name)
				VALUES ($1, $2, $3, 0, true, $4, $5, $6, $7, $8, $9)
				RETURNING id`,
				codeStr, ownerID, maxUses, expiresAt, whitelistPtr,
				rewardPoints, now, batchID, batchNamePtr).Scan(&row.id)
			if err != nil {
				return nil, err
			}
			made = append(made, row)
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return made, nil
	}
	made, err := insertBatch()
	if err != nil {
		// IntegrityError → 全批换新码重试一次。
		made, err = insertBatch()
		if err != nil {
			writeCodedError(w, http.StatusInternalServerError, "admin_invitation_create_insert_batch_failed", "邀请码生成失败，请重试")
			return
		}
	}
	details := newPyObj()
	details.Set("count", count)
	details.Set("owner_user_id", ownerID)
	details.Set("max_uses", maxUses)
	details.Set("expires_days", expiresDays)
	details.Set("reward_points", rewardPoints)
	if whitelist != "" {
		details.Set("whitelist", whitelist)
	} else {
		// 审计 details 口径：空名单记 None（落库列存空串，两回事）。
		details.Set("whitelist", nil)
	}
	details.Set("batch_id", batchID)
	details.Set("batch_name", batchNamePtr)
	var firstID *int64
	if len(made) > 0 {
		firstID = &made[0].id
	}
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "generate_invitation_codes",
		strPtr("invitation_code"), firstID, details, nil)
	codes := []any{}
	for _, row := range made {
		codes = append(codes, s.invCodeDTO(row, now, ownerName))
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("message", fmt.Sprintf("已为「%s」生成 %d 个邀请码", ownerName, count))
	out.Set("batch_id", batchID)
	out.Set("batch_name", batchNamePtr)
	out.Set("codes", codes)
	writeJSON(w, http.StatusOK, out)
}

func int64Ptr(v int64) *int64 { return &v }
func boolPtr(v bool) *bool    { return &v }

func (s *Server) invCodeByID(ctx context.Context, codeID int64) *invCodeRow {
	row := s.pool.QueryRow(ctx,
		`SELECT `+invCodeCols+` FROM invitation_codes WHERE id = $1`, codeID)
	c := &invCodeRow{}
	err := row.Scan(&c.id, &c.code, &c.userID, &c.maxUses, &c.useCount,
		&c.isActive, &c.expiresAt, &c.whitelist, &c.rewardPoints,
		&c.createdAt, &c.batchID, &c.batchName)
	if err != nil {
		return nil
	}
	return c
}

func invCodeAuditShape(c *invCodeRow) *PyObj {
	out := newPyObj()
	out.Set("max_uses", c.maxUses)
	out.Set("is_active", c.isActive != nil && *c.isActive)
	out.Set("expires_at", isoOrNull(c.expiresAt))
	out.Set("reward_points", c.rewardPoints)
	out.Set("whitelist", c.whitelist)
	return out
}

func (s *Server) hAdminInvitationUpdate(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		{name: "max_uses", kind: kindInt, optional: true},
		{name: "expires_days", kind: kindInt, optional: true},
		optStrField("whitelist", -1),
		optBoolField("is_active"),
		{name: "reward_points", kind: kindInt, optional: true},
	})
	if !ok2 {
		return
	}
	codeID, _ := strconv.ParseInt(params["code_id"], 10, 64)
	ctx := r.Context()
	row := s.invCodeByID(ctx, codeID)
	if row == nil {
		writeDetail(w, http.StatusNotFound, "邀请码不存在")
		return
	}
	before := invCodeAuditShape(row)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_invitation_update_tx_begin_failed", "操作失败")
		return
	}
	defer tx.Rollback(ctx)
	if v := fields["max_uses"]; v != nil {
		if n, isInt := v.(int64); isInt {
			if !rangeCheck(w, "max_uses", n, 0, 100000) {
				return
			}
			if n < int64PtrVal(row.useCount) {
				writeDetail(w, http.StatusBadRequest,
					fmt.Sprintf("该邀请码已有 %d 次使用，总次数不能低于这个数",
						int64PtrVal(row.useCount)))
				return
			}
			if _, err := tx.Exec(ctx,
				`UPDATE invitation_codes SET max_uses = $1 WHERE id = $2`,
				n, codeID); err != nil {
				writeCodedError(w, http.StatusInternalServerError, "admin_invitation_update_update_invitation_codes_max_uses_failed", "操作失败")
				return
			}
		}
	}
	if v := fields["expires_days"]; v != nil {
		if n, isInt := v.(int64); isInt {
			if !rangeCheck(w, "expires_days", n, 0, 3650) {
				return
			}
			var newExp *time.Time
			if n > 0 {
				t := webauth.NowWall().Add(time.Duration(n) * 24 * time.Hour)
				newExp = &t
			}
			if _, err := tx.Exec(ctx,
				`UPDATE invitation_codes SET expires_at = $1 WHERE id = $2`,
				newExp, codeID); err != nil {
				writeCodedError(w, http.StatusInternalServerError, "admin_invitation_update_update_invitation_codes_expires_at_failed", "操作失败")
				return
			}
		}
	}
	if v := fields["whitelist"]; v != nil {
		if sv, isStr := v.(string); isStr {
			norm := normalizeWhitelistBiz(sv)
			if _, err := tx.Exec(ctx,
				`UPDATE invitation_codes SET whitelist = $1 WHERE id = $2`,
				norm, codeID); err != nil {
				writeCodedError(w, http.StatusInternalServerError, "admin_invitation_update_update_invitation_codes_whitelist_failed", "操作失败")
				return
			}
		}
	}
	if v := fields["is_active"]; v != nil {
		if b, isBool := v.(bool); isBool {
			if _, err := tx.Exec(ctx,
				`UPDATE invitation_codes SET is_active = $1 WHERE id = $2`,
				b, codeID); err != nil {
				writeCodedError(w, http.StatusInternalServerError, "admin_invitation_update_update_invitation_codes_is_active_failed", "操作失败")
				return
			}
		}
	}
	if v := fields["reward_points"]; v != nil {
		if n, isInt := v.(int64); isInt {
			if !rangeCheck(w, "reward_points", n, 0, 1000000) {
				return
			}
			if _, err := tx.Exec(ctx,
				`UPDATE invitation_codes SET reward_points = $1 WHERE id = $2`,
				n, codeID); err != nil {
				writeCodedError(w, http.StatusInternalServerError, "admin_invitation_update_update_invitation_codes_reward_points_failed", "操作失败")
				return
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_invitation_update_tx_commit_failed", "操作失败")
		return
	}
	updated := s.invCodeByID(ctx, codeID)
	details := newPyObj()
	details.Set("before", before)
	details.Set("after", invCodeAuditShape(updated))
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "update_invitation_code",
		strPtr("invitation_code"), &codeID, details, nil)
	ownerName := s.usernameOf(ctx, updated.userID)
	out := newPyObj()
	out.Set("success", true)
	out.Set("code", s.invCodeDTO(updated, webauth.NowWall(), ownerName))
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminInvitationRevoke(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	idsRaw, present := body.Get("ids")
	if !present || idsRaw == nil {
		validationError(w, "missing", []any{"body", "ids"},
			"Field required", body, "")
		return
	}
	idsArr, isArr := idsRaw.([]any)
	if !isArr {
		validationError(w, "list_type", []any{"body", "ids"},
			"Input should be a valid list", idsRaw, "")
		return
	}
	if len(idsArr) == 0 {
		validationError(w, "too_short", []any{"body", "ids"},
			"List should have at least 1 item after validation", idsRaw, "")
		return
	}
	if len(idsArr) > 500 {
		validationError(w, "too_long", []any{"body", "ids"},
			"List should have at most 500 items after validation", idsRaw, "")
		return
	}
	ids := []int64{}
	for _, e := range idsArr {
		if n, isNum := e.(int64); isNum {
			ids = append(ids, n)
		} else if pn, isPN := e.(PyNum); isPN {
			if n, perr := strconv.ParseInt(pn.Raw, 10, 64); perr == nil {
				ids = append(ids, n)
			}
		}
	}
	ctx := r.Context()
	rows, err := s.pool.Query(ctx,
		`SELECT id FROM invitation_codes WHERE id = ANY($1)`, ids)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_invitation_revoke_query_invitation_codes_failed", "查询失败")
		return
	}
	foundIDs := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			foundIDs = append(foundIDs, id)
		}
	}
	rows.Close()
	if len(foundIDs) > 0 {
		if _, err := s.pool.Exec(ctx,
			`UPDATE invitation_codes SET is_active = false WHERE id = ANY($1)`,
			foundIDs); err != nil {
			writeCodedError(w, http.StatusInternalServerError, "admin_invitation_revoke_update_invitation_codes_failed", "操作失败")
			return
		}
	}
	details := newPyObj()
	idsAny := []any{}
	for _, id := range foundIDs {
		idsAny = append(idsAny, id)
	}
	details.Set("ids", idsAny)
	details.Set("count", int64(len(foundIDs)))
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "revoke_invitation_codes",
		strPtr("invitation_code"), nil, details, nil)
	out := newPyObj()
	out.Set("success", true)
	out.Set("message", fmt.Sprintf("已作废 %d 个邀请码", len(foundIDs)))
	out.Set("count", int64(len(foundIDs)))
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminInvitationList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	ctx := r.Context()
	q := r.URL.Query()
	state := q.Get("state")
	if state != "" {
		if _, known := invCodeStateLabels[state]; !known {
			writeDetail(w, http.StatusBadRequest, "未知状态："+state)
			return
		}
	}
	now := webauth.NowWall()
	args := []any{}
	where := []string{}
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	stateExpr := ""
	ensureStateExpr := func() string {
		if stateExpr == "" {
			stateExpr = strings.ReplaceAll(invCodeStateSQL, "$NOW", addArg(now))
		}
		return stateExpr
	}
	if kw := strings.ToLower(strings.TrimSpace(q.Get("keyword"))); kw != "" {
		where = append(where, "code ILIKE "+addArg("%"+kw+"%"))
	}
	if raw := q.Get("owner_user_id"); raw != "" {
		if n, perr := strconv.ParseInt(raw, 10, 64); perr == nil {
			where = append(where, "user_id = "+addArg(n))
		}
	}
	if raw := q.Get("batch_id"); raw != "" {
		where = append(where, "batch_id = "+addArg(raw))
	}
	if state != "" {
		where = append(where, "("+ensureStateExpr()+") = "+addArg(state))
	}
	whereSQL := ""
	if len(where) > 0 {
		whereSQL = " WHERE " + strings.Join(where, " AND ")
	}
	summary := newPyObj()
	var sActive, sUsedUp, sExpired, sRevoked, sTotal, sUses int64
	summaryExpr := stateExpr
	summaryArgs := args
	if summaryExpr == "" {
		summaryArgs = append(append([]any{}, args...), now)
		summaryExpr = strings.ReplaceAll(invCodeStateSQL, "$NOW",
			fmt.Sprintf("$%d", len(summaryArgs)))
	}
	err := s.pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT COUNT(*) FILTER (WHERE (%[1]s) = 'active'),
		  COUNT(*) FILTER (WHERE (%[1]s) = 'used_up'),
		  COUNT(*) FILTER (WHERE (%[1]s) = 'expired'),
		  COUNT(*) FILTER (WHERE (%[1]s) = 'revoked'),
		  COUNT(*), COALESCE(SUM(use_count), 0)
		FROM invitation_codes%[2]s`, summaryExpr, whereSQL), summaryArgs...).Scan(
		&sActive, &sUsedUp, &sExpired, &sRevoked, &sTotal, &sUses)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_invitation_list_summary_query_failed", "查询失败")
		return
	}
	summary.Set("active", sActive)
	summary.Set("used_up", sUsedUp)
	summary.Set("expired", sExpired)
	summary.Set("revoked", sRevoked)
	summary.Set("total", sTotal)
	summary.Set("uses", sUses)
	limit, offset := pgParams(r, 100, 300)
	pageArgs := append(append([]any{}, args...), limit, offset)
	rows, err := s.pool.Query(ctx,
		`SELECT `+invCodeCols+` FROM invitation_codes`+whereSQL+
			` ORDER BY id DESC LIMIT $`+strconv.Itoa(len(pageArgs)-1)+
			` OFFSET $`+strconv.Itoa(len(pageArgs)), pageArgs...)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_invitation_list_query_invitation_codes_failed", "查询失败")
		return
	}
	codes := []*invCodeRow{}
	for rows.Next() {
		c, serr := scanInvCode(rows)
		if serr != nil {
			rows.Close()
			writeCodedError(w, http.StatusInternalServerError, "admin_invitation_list_scan_inv_code_failed", "查询失败")
			return
		}
		codes = append(codes, c)
	}
	rows.Close()
	ownerSet := map[int64]bool{}
	for _, c := range codes {
		ownerSet[c.userID] = true
	}
	owners := s.usernameMap(ctx, ownerSet)
	items := []any{}
	for _, c := range codes {
		ownerName := owners[c.userID]
		if ownerName == "" {
			ownerName = fmt.Sprintf("用户 #%d", c.userID)
		}
		items = append(items, s.invCodeDTO(c, now, ownerName))
	}
	states := []any{}
	first := newPyObj()
	first.Set("value", "")
	first.Set("label", "全部")
	states = append(states, first)
	for _, key := range []string{"active", "used_up", "expired", "revoked"} {
		item := newPyObj()
		item.Set("value", key)
		item.Set("label", invCodeStateLabels[key])
		states = append(states, item)
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("total", sTotal)
	out.Set("summary", summary)
	out.Set("states", states)
	out.Set("codes", items)
	writeJSON(w, http.StatusOK, out)
}

// ---- 统一审计事件（api/admin_audit.py） ----

type auditEventRow struct {
	id          string
	occurredAt  *time.Time
	source      string
	category    string
	actionLabel string
	userID      *int64
	memberID    *int64
	bindingID   *int64
	itemID      *int64
	result      any
	outcome     string
	reason      any
	detail      *PyObj
	sortID      string
}

func (e *auditEventRow) toPyObj() *PyObj {
	out := newPyObj()
	out.Set("id", e.id)
	out.Set("occurred_at", isoOrNull(e.occurredAt))
	out.Set("source", e.source)
	out.Set("category", e.category)
	out.Set("action_label", e.actionLabel)
	out.Set("user_id", e.userID)
	out.Set("member_id", e.memberID)
	out.Set("binding_id", e.bindingID)
	out.Set("item_id", e.itemID)
	out.Set("result", e.result)
	out.Set("outcome", e.outcome)
	out.Set("reason", e.reason)
	out.Set("detail", e.detail)
	return out
}

var decisionScopeLabels = map[string]string{
	"transfer_gate":      "转存门禁（个人盘）",
	"pool_gate":          "池门禁（公共盘）",
	"pool_pick":          "池选盘",
	"pool_breaker":       "池熔断",
	"pool_evict":         "池清理淘汰",
	"upstream_aggregate": "上游聚合",
}

var playAccessLabels = map[string]string{
	"gate_reject":   "起播门禁被拒",
	"copy_resolve":  "副本选路",
	"switch_failed": "换线失败",
}

func pyIntOfOK(v any) (int64, bool) {
	switch t := v.(type) {
	case PyNum:
		return t.Int64()
	case int64:
		return t, true
	}
	return 0, false
}

func parseResourceKey(key string) (string, *int64) {
	for _, prefix := range []string{"item:", "member:"} {
		if strings.HasPrefix(key, prefix) {
			if n, err := strconv.ParseInt(key[len(prefix):], 10, 64); err == nil {
				return prefix[:len(prefix)-1], &n
			}
			return prefix[:len(prefix)-1], nil
		}
	}
	return "", nil
}

func decisionOutcome(decision string) string {
	switch decision {
	case "proceed", "serve_pool_copy", "serve_115_copy", "recover":
		return "success"
	case "preparing":
		return "in_progress"
	case "failed", "error", "none":
		return "rejected"
	}
	if strings.HasPrefix(decision, "member:") {
		return "success"
	}
	return "changed"
}

func (s *Server) hAdminAuditEvents(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	ctx := r.Context()
	q := r.URL.Query()
	outcome := q.Get("outcome")
	if outcome != "" {
		switch outcome {
		case "success", "rejected", "in_progress", "changed", "error":
		default:
			writeDetail(w, http.StatusBadRequest,
				"outcome 不认识（可选 success/rejected/in_progress/changed/error）")
			return
		}
	}
	source := q.Get("source")
	if source != "" {
		switch source {
		case "decision", "drive_error", "play_access":
		default:
			writeDetail(w, http.StatusBadRequest,
				"source 不认识（可选 decision/drive_error/play_access）")
			return
		}
	}
	parseDT := func(field string) (*time.Time, bool) {
		raw := strings.TrimSpace(q.Get(field))
		if raw == "" {
			return nil, true
		}
		t, err := parseISODateTime(raw)
		if err != nil {
			writeDetail(w, http.StatusBadRequest,
				fmt.Sprintf("%s 不是合法的时间（需 ISO 格式，如 2026-11-09T00:00:00）", field))
			return nil, false
		}
		return &t, true
	}
	startAt, okStart := parseDT("start")
	if !okStart {
		return
	}
	endAt, okEnd := parseDT("end")
	if !okEnd {
		return
	}
	intParamQ := func(name string) *int64 {
		raw := q.Get(name)
		if raw == "" {
			return nil
		}
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return nil
		}
		return &n
	}
	userIDF := intParamQ("user_id")
	memberIDF := intParamQ("member_id")
	bindingIDF := intParamQ("binding_id")
	itemIDF := intParamQ("item_id")
	categoryF := q.Get("category")
	limit, offset := pgParams(r, 50, 200)
	need := offset + limit

	events := []*auditEventRow{}
	var total int64

	// ---- decision 路 ----
	if source == "" || source == "decision" {
		skip := (bindingIDF != nil && memberIDF == nil) ||
			(outcome == "error")
		if !skip {
			args := []any{}
			where := []string{}
			addArg := func(v any) string {
				args = append(args, v)
				return fmt.Sprintf("$%d", len(args))
			}
			if categoryF != "" {
				where = append(where, "scope = "+addArg(categoryF))
			}
			if itemIDF != nil {
				where = append(where, "resource_key = "+addArg(fmt.Sprintf("item:%d", *itemIDF)))
			}
			if memberIDF != nil {
				p := addArg(fmt.Sprintf("member:%d", *memberIDF))
				where = append(where, fmt.Sprintf(
					"(resource_key = %s OR decision = %s)", p, p))
			}
			if userIDF != nil && memberIDF == nil {
				p1 := addArg(fmt.Sprintf(`%%"user_id": %d,%%`, *userIDF))
				p2 := addArg(fmt.Sprintf(`%%"user_id": %d}%%`, *userIDF))
				where = append(where, fmt.Sprintf(
					"(candidates_json LIKE %s OR candidates_json LIKE %s)", p1, p2))
			}
			if startAt != nil {
				where = append(where, "created_at >= "+addArg(*startAt))
			}
			if endAt != nil {
				where = append(where, "created_at <= "+addArg(*endAt))
			}
			// outcome 是 decision 的纯函数：计数走 SQL 等价式，
			// 与行组装后的 decisionOutcome 过滤同结果集。
			if outcome != "" {
				switch outcome {
				case "success":
					where = append(where,
						"(decision IN ('proceed', 'serve_pool_copy', 'serve_115_copy', 'recover') OR decision LIKE 'member:%')")
				case "in_progress":
					where = append(where, "decision = 'preparing'")
				case "rejected":
					where = append(where, "decision IN ('failed', 'error', 'none')")
				case "changed":
					where = append(where,
						"NOT (decision IN ('proceed', 'serve_pool_copy', 'serve_115_copy', 'recover', 'preparing', 'failed', 'error', 'none') OR decision LIKE 'member:%')")
				}
			}
			whereSQL := ""
			if len(where) > 0 {
				whereSQL = " WHERE " + strings.Join(where, " AND ")
			}
			var cnt int64
			if err := s.pool.QueryRow(ctx,
				`SELECT COUNT(*) FROM transfer_decision_rounds`+whereSQL,
				args...).Scan(&cnt); err != nil {
				s.log.Warn("audit transfer rounds count read failed", "error", err)
			}
			total += cnt
			pageArgs := append(append([]any{}, args...), need)
			rows, err := s.pool.Query(ctx,
				`SELECT id, scope, resource_key, decision, execution_ref,
				   candidates_json, created_at
				 FROM transfer_decision_rounds`+whereSQL+
					` ORDER BY created_at DESC, id DESC LIMIT $`+
					strconv.Itoa(len(pageArgs)), pageArgs...)
			if err == nil {
				matched := int64(0)
				for rows.Next() {
					var id int64
					var scope, resourceKey, decision string
					var execRef, candidates *string
					var createdAt *time.Time
					if err := rows.Scan(&id, &scope, &resourceKey,
						&decision, &execRef, &candidates, &createdAt); err != nil {
						continue
					}
					oc := decisionOutcome(decision)
					if outcome != "" && oc != outcome {
						continue
					}
					matched++
					kind, rid := parseResourceKey(resourceKey)
					var itemID, memberID, candUser *int64
					if kind == "item" {
						itemID = rid
					}
					if kind == "member" {
						memberID = rid
					}
					var candObj *PyObj
					if candidates != nil && *candidates != "" {
						if v, perr := ParsePyJSON([]byte(*candidates)); perr == nil {
							candObj, _ = v.(*PyObj)
						}
					}
					if candObj != nil {
						if itemID == nil {
							if v, has := candObj.Get("item_id"); has {
								if n, ok := pyIntOfOK(v); ok {
									itemID = &n
								}
							}
						}
						if memberID == nil {
							if v, has := candObj.Get("member_id"); has {
								if n, ok := pyIntOfOK(v); ok {
									memberID = &n
								}
							}
						}
						if v, has := candObj.Get("user_id"); has {
							if n, ok := pyIntOfOK(v); ok {
								candUser = &n
							}
						}
					}
					detail := newPyObj()
					detail.Set("scope", scope)
					detail.Set("resource_key", resourceKey)
					detail.Set("execution_ref", execRef)
					if candObj != nil {
						detail.Set("candidates", candObj)
					} else {
						detail.Set("candidates", nil)
					}
					label, known := decisionScopeLabels[scope]
					if !known {
						label = scope
					}
					events = append(events, &auditEventRow{
						id:         fmt.Sprintf("decision:%d", id),
						occurredAt: createdAt, source: "decision",
						category: scope, actionLabel: label,
						userID: candUser, memberID: memberID,
						itemID: itemID, result: decision,
						outcome: oc, detail: detail,
						sortID: fmt.Sprintf("decision:%d", id),
					})
				}
				rows.Close()
				_ = matched
			}
		}
	}

	// ---- drive_error 路 ----
	if source == "" || source == "drive_error" {
		skip := userIDF != nil || memberIDF != nil || bindingIDF != nil ||
			itemIDF != nil || (outcome != "" && outcome != "error")
		if !skip {
			args := []any{}
			where := []string{}
			addArg := func(v any) string {
				args = append(args, v)
				return fmt.Sprintf("$%d", len(args))
			}
			if categoryF != "" {
				where = append(where, "caller = "+addArg(categoryF))
			}
			if startAt != nil {
				where = append(where, "created_at >= "+addArg(*startAt))
			}
			if endAt != nil {
				where = append(where, "created_at <= "+addArg(*endAt))
			}
			whereSQL := ""
			if len(where) > 0 {
				whereSQL = " WHERE " + strings.Join(where, " AND ")
			}
			var cnt int64
			if err := s.pool.QueryRow(ctx,
				`SELECT COUNT(*) FROM drive_api_error_events`+whereSQL,
				args...).Scan(&cnt); err != nil {
				s.log.Warn("audit drive api errors count read failed", "error", err)
			}
			total += cnt
			pageArgs := append(append([]any{}, args...), need)
			rows, err := s.pool.Query(ctx,
				`SELECT id, domain, caller, status_code, account_hash, created_at
				 FROM drive_api_error_events`+whereSQL+
					` ORDER BY created_at DESC, id DESC LIMIT $`+
					strconv.Itoa(len(pageArgs)), pageArgs...)
			if err == nil {
				for rows.Next() {
					var id int64
					var domain, caller, accountHash *string
					var statusCode *int64
					var createdAt *time.Time
					if err := rows.Scan(&id, &domain, &caller,
						&statusCode, &accountHash, &createdAt); err != nil {
						continue
					}
					detail := newPyObj()
					detail.Set("domain", domain)
					detail.Set("caller", caller)
					detail.Set("status_code", statusCode)
					detail.Set("account_hash", accountHash)
					var result any
					if statusCode != nil {
						result = strconv.FormatInt(*statusCode, 10)
					}
					events = append(events, &auditEventRow{
						id:         fmt.Sprintf("drive_error:%d", id),
						occurredAt: createdAt, source: "drive_error",
						category:    strPtrVal(caller),
						actionLabel: "Drive 接口报错",
						result:      result, outcome: "error",
						detail: detail,
						sortID: fmt.Sprintf("drive_error:%d", id),
					})
				}
				rows.Close()
			}
		}
	}

	// ---- play_access 路 ----
	if source == "" || source == "play_access" {
		skip := memberIDF != nil || outcome == "in_progress"
		if !skip {
			args := []any{}
			where := []string{}
			addArg := func(v any) string {
				args = append(args, v)
				return fmt.Sprintf("$%d", len(args))
			}
			if categoryF != "" {
				where = append(where, "action = "+addArg(categoryF))
			}
			if userIDF != nil {
				where = append(where, "user_id = "+addArg(*userIDF))
			}
			if bindingIDF != nil {
				where = append(where, "binding_id = "+addArg(*bindingIDF))
			}
			if itemIDF != nil {
				where = append(where, "item_id = "+addArg(*itemIDF))
			}
			if startAt != nil {
				where = append(where, "created_at >= "+addArg(*startAt))
			}
			if endAt != nil {
				where = append(where, "created_at <= "+addArg(*endAt))
			}
			if outcome != "" {
				switch outcome {
				case "success":
					where = append(where, "result = 'hit'")
				case "rejected":
					where = append(where, "result = 'denied'")
				case "error":
					where = append(where, "result = 'error'")
				case "changed":
					where = append(where,
						"result NOT IN ('hit', 'denied', 'error')")
				}
			}
			whereSQL := ""
			if len(where) > 0 {
				whereSQL = " WHERE " + strings.Join(where, " AND ")
			}
			var cnt int64
			if err := s.pool.QueryRow(ctx,
				`SELECT COUNT(*) FROM drive_play_access_events`+whereSQL,
				args...).Scan(&cnt); err != nil {
				s.log.Warn("audit play access count read failed", "error", err)
			}
			total += cnt
			pageArgs := append(append([]any{}, args...), need)
			rows, err := s.pool.Query(ctx,
				`SELECT id, user_id, binding_id, item_id, action, result,
				   reason, entry, detail, created_at
				 FROM drive_play_access_events`+whereSQL+
					` ORDER BY created_at DESC, id DESC LIMIT $`+
					strconv.Itoa(len(pageArgs)), pageArgs...)
			if err == nil {
				matched := int64(0)
				for rows.Next() {
					var id int64
					var uid, bid, iid *int64
					var action, ocRaw, reason, entry, detailRaw *string
					var createdAt *time.Time
					if err := rows.Scan(&id, &uid, &bid, &iid, &action,
						&ocRaw, &reason, &entry, &detailRaw, &createdAt); err != nil {
						continue
					}
					oc := "changed"
					switch strPtrVal(ocRaw) {
					case "hit":
						oc = "success"
					case "denied":
						oc = "rejected"
					case "error":
						oc = "error"
					}
					if outcome != "" && oc != outcome {
						continue
					}
					matched++
					detail := newPyObj()
					detail.Set("entry", entry)
					var detailVal any
					if detailRaw != nil && *detailRaw != "" {
						if v, perr := ParsePyJSON([]byte(*detailRaw)); perr == nil {
							detailVal = v
						}
					}
					detail.Set("detail", detailVal)
					label, known := playAccessLabels[strPtrVal(action)]
					if !known {
						label = strPtrVal(action)
					}
					events = append(events, &auditEventRow{
						id:         fmt.Sprintf("play_access:%d", id),
						occurredAt: createdAt, source: "play_access",
						category: strPtrVal(action), actionLabel: label,
						userID: uid, bindingID: bid, itemID: iid,
						result: ocRaw, outcome: oc, reason: reason,
						detail: detail,
						sortID: fmt.Sprintf("play_access:%d", id),
					})
				}
				rows.Close()
				_ = matched
			}
		}
	}

	// 合并排序：(occurred_at, id 字符串) 倒序。
	sortAuditEvents(events)
	page := []*auditEventRow{}
	if offset < len(events) {
		end := offset + limit
		if end > len(events) {
			end = len(events)
		}
		page = events[offset:end]
	}
	items := []any{}
	for _, e := range page {
		items = append(items, e.toPyObj())
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("items", items)
	out.Set("total", total)
	out.Set("limit", int64(limit))
	out.Set("offset", int64(offset))
	writeJSON(w, http.StatusOK, out)
}

func sortAuditEvents(events []*auditEventRow) {
	less := func(i, j int) bool {
		a, b := events[i], events[j]
		var at, bt time.Time
		if a.occurredAt != nil {
			at = *a.occurredAt
		}
		if b.occurredAt != nil {
			bt = *b.occurredAt
		}
		if !at.Equal(bt) {
			return at.After(bt)
		}
		return a.sortID > b.sortID
	}
	for i := 1; i < len(events); i++ {
		for j := i; j > 0 && less(j, j-1); j-- {
			events[j], events[j-1] = events[j-1], events[j]
		}
	}
}

// ---- 存储绑定只读面 ----

var bindingErrorMessages = map[string]string{
	"auth_error":          "账号凭据不对，请重新绑定。",
	"expired":             "登录已过期，请重新绑定。",
	"throttled":           "账号被限制，请稍后再试或更换账号绑定。",
	"pan115_vip_required": "该 115 账号不是 VIP，115 绑定需要 VIP 账号，请开通后重新绑定。",
	"quark_vip_required":  "该夸克账号不是会员，夸克绑定需要会员账号（免费账号下载限速、容量有限，无法正常使用），请开通会员后重新绑定。",
	"provider_removed":    "该网盘已下线，请改绑 Google Drive。",
}

var bindingErrorOverrides = map[string]map[string]string{
	"quark": {
		"expired":   "夸克登录已过期，请重新绑定。",
		"throttled": "夸克临时拦截了这次验证（风控或操作频繁），账号没有过期，请稍后再试。",
	},
}

const driveFileScope = "https://www.googleapis.com/auth/drive.file"

func bindingErrorMessage(kind, provider string) string {
	if ov, ok := bindingErrorOverrides[provider]; ok {
		if msg, ok2 := ov[kind]; ok2 {
			return msg
		}
	}
	if msg, ok := bindingErrorMessages[kind]; ok {
		return msg
	}
	return "绑定不可用，请重新绑定。"
}

func (s *Server) hAdminStorageBindings(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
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
		if n, perr := strconv.ParseInt(raw, 10, 64); perr == nil {
			where = append(where, "user_id = "+addArg(n))
		}
	}
	if raw := q.Get("status"); raw != "" {
		where = append(where, "status = "+addArg(raw))
	}
	whereSQL := ""
	if len(where) > 0 {
		whereSQL = " WHERE " + strings.Join(where, " AND ")
	}
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM user_storage_bindings`+whereSQL,
		args...).Scan(&total); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_storage_bindings_count_query_failed", "查询失败")
		return
	}
	limit, offset := pgParams(r, 50, 200)
	pageArgs := append(append([]any{}, args...), limit, offset)
	rows, err := s.pool.Query(ctx,
		`SELECT id, user_id, provider, account_label, oauth_client, status,
		   last_verified_at, last_error_kind, granted_scopes, created_at
		 FROM user_storage_bindings`+whereSQL+
			` ORDER BY id DESC LIMIT $`+strconv.Itoa(len(pageArgs)-1)+
			` OFFSET $`+strconv.Itoa(len(pageArgs)), pageArgs...)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_storage_bindings_query_user_storage_bindings_failed", "查询失败")
		return
	}
	items := []any{}
	for rows.Next() {
		var id, userID int64
		var provider string
		var accountLabel, oauthClient, status, errKind, scopes *string
		var lastVerified, createdAt *time.Time
		if err := rows.Scan(&id, &userID, &provider, &accountLabel,
			&oauthClient, &status, &lastVerified, &errKind, &scopes,
			&createdAt); err != nil {
			rows.Close()
			writeCodedError(w, http.StatusInternalServerError, "admin_storage_bindings_scan_failed", "查询失败")
			return
		}
		item := newPyObj()
		item.Set("id", id)
		item.Set("provider", provider)
		item.Set("account_label", accountLabel)
		isDrive := provider == "drive"
		if isDrive {
			if strPtrVal(oauthClient) == "oauth2" {
				item.Set("oauth_client", "oauth2")
			} else {
				item.Set("oauth_client", "primary")
			}
		} else {
			item.Set("oauth_client", nil)
		}
		item.Set("status", status)
		item.Set("last_verified_at", isoOrNull(lastVerified))
		item.Set("last_error_kind", errKind)
		if errKind != nil && *errKind != "" {
			item.Set("error_message", bindingErrorMessage(*errKind, provider))
		} else {
			item.Set("error_message", nil)
		}
		item.Set("has_credential", true)
		if isDrive {
			scopeSet := map[string]bool{}
			for _, sc := range strings.Fields(strPtrVal(scopes)) {
				scopeSet[sc] = true
			}
			item.Set("needs_rebind", !scopeSet[driveFileScope])
			if scopes != nil && strings.TrimSpace(*scopes) != "" {
				item.Set("granted_scopes", strSliceToAny(strings.Fields(*scopes)))
			} else {
				item.Set("granted_scopes", nil)
			}
		} else {
			item.Set("needs_rebind", false)
			item.Set("granted_scopes", nil)
		}
		item.Set("created_at", isoOrNull(createdAt))
		item.Set("user_id", userID)
		items = append(items, item)
	}
	rows.Close()
	out := newPyObj()
	out.Set("items", items)
	out.Set("total", total)
	out.Set("limit", int64(limit))
	out.Set("offset", int64(offset))
	writeJSON(w, http.StatusOK, out)
}
