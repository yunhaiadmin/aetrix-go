package biz

import (
	"context"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// 本文件移植 sub_accounts.py（家庭子账号：有效账号解析的唯一
// 实现 + 生命周期服务）与 api/sub_accounts.py 端点（A8）。
// 判定口径逐条对齐 Python；子账号禁经济动作的 403 单口
// （forbidSubAccount）供 S6/S7 经济面消费。

type subAccountError struct {
	msg  string
	code string
}

func (e *subAccountError) Error() string { return e.msg }

var subAccountStatusByCode = map[string]int{
	"is_sub_account":         403,
	"no_active_subscription": 403,
	"limit_reached":          403,
	"username_taken":         409,
	"bad_username":           400,
	"bad_password":           400,
	"not_found":              404,
}

var usernameRe = regexp.MustCompile(`^[a-zA-Z0-9_]{3,32}$`)

// isSubAccount 对齐 sub_accounts.is_sub_account（只看对象）。
func isSubAccount(u *fullUser) bool {
	return u != nil && u.ParentUserID != nil
}

// rootID 对齐 sub_accounts._root_id：沿 parent 链最多 5 跳，
// 成环时停在当前节点。
func (s *Server) rootID(ctx context.Context, q webauth.Querier, userID int64) int64 {
	if q == nil {
		q = s.pool
	}
	current := userID
	seen := map[int64]bool{current: true}
	for hop := 0; hop < 5; hop++ {
		var parent *int64
		err := q.QueryRow(ctx,
			`SELECT parent_user_id FROM web_users WHERE id = $1`, current).Scan(&parent)
		if err != nil || parent == nil {
			// 行不存在时 Python .first() 为 None → parent None →
			// 停在 current（查询异常在 Python 同样冒泡，但本解析
			// 位于展示/门禁热路径，消费方均已按「异常回本人」
			// 兜底，此处保持同形）。
			return current
		}
		if seen[*parent] {
			s.log.Warn("sub-account parent chain cycle", "user", current)
			return current
		}
		seen[*parent] = true
		current = *parent
	}
	s.log.Warn("sub-account parent chain too deep", "user", current)
	return current
}

// effectiveUserID 对齐 sub_accounts.effective_user_id（对象形态）：
// 对象带 parent 时从 parent 起跟随。
func (s *Server) effectiveUserID(ctx context.Context, q webauth.Querier, u *fullUser) int64 {
	if u.ParentUserID == nil {
		return u.ID
	}
	return s.rootID(ctx, q, *u.ParentUserID)
}

// effectiveUser 对齐 sub_accounts.effective_user：主账号行不存
// 在时回退本人。
func (s *Server) effectiveUser(ctx context.Context, q webauth.Querier, u *fullUser) *fullUser {
	root := s.effectiveUserID(ctx, q, u)
	if root == u.ID {
		return u
	}
	parent, err := s.fullUserByID(ctx, q, root)
	if err != nil || parent == nil {
		s.log.Warn("sub-account parent missing, treat as self", "user", u.ID, "root", root)
		return u
	}
	return parent
}

// familyUserIDs 对齐 sub_accounts.family_user_ids。
func (s *Server) familyUserIDs(ctx context.Context, q webauth.Querier, u *fullUser) []int64 {
	if q == nil {
		q = s.pool
	}
	root := s.effectiveUserID(ctx, q, u)
	rows, err := q.Query(ctx,
		`SELECT id FROM web_users WHERE parent_user_id = $1 ORDER BY id ASC`, root)
	if err != nil {
		return []int64{root}
	}
	defer rows.Close()
	out := []int64{root}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			out = append(out, id)
		}
	}
	return out
}

// childrenOf 对齐 sub_accounts.children_of（含已禁用，
// created_at asc, id asc）。
func (s *Server) childrenOf(ctx context.Context, q webauth.Querier, parentID int64) ([]*fullUser, error) {
	if q == nil {
		q = s.pool
	}
	rows, err := q.Query(ctx,
		`SELECT `+fullUserCols+` FROM web_users WHERE parent_user_id = $1
		 ORDER BY created_at ASC, id ASC`, parentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*fullUser
	for rows.Next() {
		u, err := scanFullUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// teamMemberIDs 对齐 sub_accounts._team_member_ids（role=member）。
func (s *Server) teamMemberIDs(ctx context.Context, q webauth.Querier) (map[int64]bool, error) {
	if q == nil {
		q = s.pool
	}
	rows, err := q.Query(ctx, `SELECT user_id FROM team_members WHERE role = 'member'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var id *int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if id != nil {
			out[*id] = true
		}
	}
	return out, rows.Err()
}

// activeChildrenCount 对齐 sub_accounts.active_children_count：
// is_active 且不在 team 成员集内。
func (s *Server) activeChildrenCount(ctx context.Context, q webauth.Querier, parentID int64) (int64, error) {
	teamIDs, err := s.teamMemberIDs(ctx, q)
	if err != nil {
		return 0, err
	}
	if q == nil {
		q = s.pool
	}
	var n int64
	if len(teamIDs) == 0 {
		err = q.QueryRow(ctx,
			`SELECT count(id) FROM web_users WHERE parent_user_id = $1 AND is_active IS TRUE`,
			parentID).Scan(&n)
		return n, err
	}
	ids := make([]int64, 0, len(teamIDs))
	for id := range teamIDs {
		ids = append(ids, id)
	}
	err = q.QueryRow(ctx,
		`SELECT count(id) FROM web_users WHERE parent_user_id = $1 AND is_active IS TRUE AND id <> ALL($2)`,
		parentID, ids).Scan(&n)
	return n, err
}

// subAccountLimit 对齐 sub_accounts.sub_account_limit（按有效
// 账号读当前套餐声明，未声明 0）。
func (s *Server) subAccountLimit(ctx context.Context, q webauth.Querier, u *fullUser) int64 {
	root := s.effectiveUserID(ctx, q, u)
	v, err := s.userEntitlement(ctx, q, root, "sub_account_limit")
	if err != nil || v == nil {
		return 0
	}
	return *v
}

// createSubAccount 对齐 sub_accounts.create_sub_account（校验
// 顺序即报错优先级）。
func (s *Server) createSubAccount(ctx context.Context, parent *fullUser, username, password string) (*fullUser, error) {
	if isSubAccount(parent) {
		return nil, &subAccountError{"子账号不能再创建子账号", "is_sub_account"}
	}
	hasSub, err := s.hasActiveSubscription(ctx, nil, parent.ID, 0)
	if err != nil {
		return nil, err
	}
	if !hasSub {
		return nil, &subAccountError{"主账号没有生效中的订阅，无法创建子账号", "no_active_subscription"}
	}
	limit := s.subAccountLimit(ctx, nil, parent)
	used, err := s.activeChildrenCount(ctx, nil, parent.ID)
	if err != nil {
		return nil, err
	}
	if used >= limit {
		return nil, &subAccountError{"子账号数量已达当前套餐上限", "limit_reached"}
	}
	name := strings.TrimSpace(username)
	if !usernameRe.MatchString(name) {
		return nil, &subAccountError{"用户名需为 3-32 位字母、数字或下划线", "bad_username"}
	}
	// 密码 8–64 字节（集中校验；handler 层已先验，此处兜底
	// 直接调 createSubAccount 的调用方）。
	if err := checkPasswordBytes(password); err != nil {
		return nil, &subAccountError{err.Error(), "bad_password"}
	}
	ciHits, err := s.findUserIDsByUsernameCI(ctx, nil, name, false, nil)
	if err != nil {
		return nil, err
	}
	if len(ciHits) > 0 {
		return nil, &subAccountError{"用户名已被注册", "username_taken"}
	}
	conflict, err := s.usernameConflict(ctx, nil, name, nil)
	if err != nil {
		return nil, err
	}
	if conflict != 0 {
		return nil, &subAccountError{"用户名已被占用", "username_taken"}
	}
	hash, err := webauth.HashPassword(password)
	if err != nil {
		return nil, err
	}
	var child *fullUser
	err = commitWithRetry(func() error {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback(ctx)
		now := webauth.NowWall()
		child, err = scanFullUser(tx.QueryRow(ctx,
			`INSERT INTO web_users (username, password_hash, is_active, is_staff,
				parent_user_id, public_id, token_version, created_at, updated_at)
			 VALUES ($1, $2, true, false, $3, $4, 0, $5, $5)
			 RETURNING `+fullUserCols,
			name, hash, parent.ID, generatePublicID(), now))
		if err != nil {
			return err
		}
		return tx.Commit(ctx)
	})
	if err != nil {
		return nil, err
	}
	return child, nil
}

// disableSubAccount 对齐 sub_accounts.disable_sub_account（软
// 禁用 + token_version 递增，只许操作自己的子账号）。
func (s *Server) disableSubAccount(ctx context.Context, parent *fullUser, subUserID int64) (*fullUser, error) {
	if isSubAccount(parent) {
		return nil, &subAccountError{"子账号不能管理子账号", "is_sub_account"}
	}
	child, err := scanFullUser(s.pool.QueryRow(ctx,
		`SELECT `+fullUserCols+` FROM web_users WHERE id = $1 AND parent_user_id = $2`,
		subUserID, parent.ID))
	if err != nil || child == nil {
		return nil, &subAccountError{"子账号不存在", "not_found"}
	}
	if child.IsActive {
		err = commitWithRetry(func() error {
			tx, err := s.pool.Begin(ctx)
			if err != nil {
				return err
			}
			defer tx.Rollback(ctx)
			if _, err := tx.Exec(ctx,
				`UPDATE web_users SET is_active = false,
					token_version = coalesce(token_version, 0) + 1, updated_at = $3
				 WHERE id = $1 AND parent_user_id = $2`,
				subUserID, parent.ID, webauth.NowWall()); err != nil {
				return err
			}
			return tx.Commit(ctx)
		})
		if err != nil {
			return nil, err
		}
		child.IsActive = false
		child.TokenVersion++
	}
	return child, nil
}

// forbidSubAccount 对齐 sub_accounts.forbid_sub_account：子账号
// 经济动作统一 403（S6/S7 经济面在入口调用）。
func forbidSubAccount(u *fullUser) *httpError {
	if isSubAccount(u) {
		return &httpError{Status: 403, Detail: "子账号不能进行购买、充值、兑换等操作，请使用主账号"}
	}
	return nil
}

// managementPayload 对齐 sub_accounts.management_payload。
func (s *Server) managementPayload(ctx context.Context, user *fullUser) (*PyObj, error) {
	out := newPyObj()
	if isSubAccount(user) {
		parent := s.effectiveUser(ctx, nil, user)
		out.Set("is_sub_account", true)
		if parent != nil {
			out.Set("parent_username", parent.Username)
		} else {
			out.Set("parent_username", nil)
		}
		out.Set("limit", int64(0))
		out.Set("used", int64(0))
		out.Set("can_create", false)
		out.Set("items", []any{})
		return out, nil
	}
	limit := s.subAccountLimit(ctx, nil, user)
	teamIDs, err := s.teamMemberIDs(ctx, nil)
	if err != nil {
		return nil, err
	}
	children, err := s.childrenOf(ctx, nil, user.ID)
	if err != nil {
		return nil, err
	}
	used, err := s.activeChildrenCount(ctx, nil, user.ID)
	if err != nil {
		return nil, err
	}
	hasSub, err := s.hasActiveSubscription(ctx, nil, user.ID, 0)
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, c := range children {
		if teamIDs[c.ID] {
			continue
		}
		item := newPyObj()
		item.Set("id", c.ID)
		item.Set("username", c.Username)
		item.Set("is_active", c.IsActive)
		item.Set("created_at", pyISOPtr(c.CreatedAt))
		items = append(items, item)
	}
	out.Set("is_sub_account", false)
	out.Set("parent_username", nil)
	out.Set("limit", limit)
	out.Set("used", used)
	out.Set("can_create", used < limit && hasSub)
	out.Set("items", items)
	return out, nil
}

// ---- api/sub_accounts.py 端点 ----

func (s *Server) handleGetSubAccounts(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user, herr := s.currentFullUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	payload, err := s.managementPayload(r.Context(), user)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "get_sub_accounts_management_payload_failed", "Internal Server Error")
		return
	}
	writeJSON(w, 200, payload)
}

func (s *Server) handleCreateSubAccount(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user, herr := s.currentFullUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		strField("username", 3, 32),
		reqStrField("password"),
	})
	if !ok {
		return
	}
	// 子账号密码 8–64 字节（集中校验，与门户注册同一口径；
	// 原 strField(6, 128) 按码点计，6 位密码可建）。
	if err := checkPasswordBytes(vals["password"].(string)); err != nil {
		out := newPyObj()
		out.Set("detail", err.Error())
		out.Set("code", "bad_password")
		writeJSON(w, 400, out)
		return
	}
	allowed, _ := s.limiter.Check("sub_account_create:"+strconv.FormatInt(user.ID, 10), 10, 60)
	if !allowed {
		out := newPyObj()
		out.Set("detail", "操作太频繁，请稍后再试")
		writeJSON(w, 429, out)
		return
	}
	child, err := s.createSubAccount(r.Context(), user,
		vals["username"].(string), vals["password"].(string))
	if err != nil {
		if saErr, ok := err.(*subAccountError); ok {
			status := subAccountStatusByCode[saErr.code]
			if status == 0 {
				status = 400
			}
			out := newPyObj()
			out.Set("detail", saErr.msg)
			out.Set("code", saErr.code)
			writeJSON(w, status, out)
			return
		}
		writeCodedError(w, http.StatusInternalServerError, "create_sub_account_failed", "Internal Server Error")
		return
	}
	item := newPyObj()
	item.Set("id", child.ID)
	item.Set("username", child.Username)
	item.Set("is_active", child.IsActive)
	item.Set("created_at", pyISOPtr(child.CreatedAt))
	out := newPyObj()
	out.Set("ok", true)
	out.Set("item", item)
	writeJSON(w, 201, out)
}

func (s *Server) handleDeleteSubAccount(w http.ResponseWriter, r *http.Request, params map[string]string) {
	user, herr := s.currentFullUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	subUserID, ok := parseIntParam(w, params["sub_user_id"], []any{"path", "sub_user_id"})
	if !ok {
		return
	}
	child, err := s.disableSubAccount(r.Context(), user, subUserID)
	if err != nil {
		if saErr, ok := err.(*subAccountError); ok {
			status := subAccountStatusByCode[saErr.code]
			if status == 0 {
				status = 400
			}
			out := newPyObj()
			out.Set("detail", saErr.msg)
			out.Set("code", saErr.code)
			writeJSON(w, status, out)
			return
		}
		writeCodedError(w, http.StatusInternalServerError, "delete_sub_account_disable_failed", "Internal Server Error")
		return
	}
	out := newPyObj()
	out.Set("ok", true)
	out.Set("id", child.ID)
	out.Set("is_active", child.IsActive)
	writeJSON(w, 200, out)
}
