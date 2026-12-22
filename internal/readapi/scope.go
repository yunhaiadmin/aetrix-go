package readapi

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
)

// 本文件对齐 backend/library_scope.py（可见范围）与
// backend/emby_server/playback_gate.py + subscriptions.py + teams.py +
// sub_accounts.py + realms.py 中详情签 URL 用到的授权判定。

// idSet 是可见库集合；nil 表示不过滤（Python 的 None）。
type idSet map[int64]bool

// parseLibraryIDs 对齐 library_scope._parse_library_ids：JSON 数组，
// 逐个 int() 转换（数字串可转、浮点截断），坏值跳过，非数组回空。
func parseLibraryIDs(raw string) []int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var arr []any
	if err := json.Unmarshal([]byte(raw), &arr); err != nil {
		return nil
	}
	var out []int64
	for _, one := range arr {
		switch v := one.(type) {
		case float64:
			out = append(out, int64(v))
		case string:
			if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
				out = append(out, n)
			} else if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
				out = append(out, int64(f))
			}
		case bool:
			if v {
				out = append(out, 1)
			} else {
				out = append(out, 0)
			}
		}
	}
	return out
}

// resolveScopeIDs 对齐 _resolve：只保留仍存在的库 id、保序、上限 500。
func (s *Server) resolveScopeIDs(ctx context.Context, ids []int64) ([]int64, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	existing := map[int64]bool{}
	rows, err := s.store.pool.Query(ctx, `SELECT id FROM emby_libraries WHERE id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		existing[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if existing[id] {
			out = append(out, id)
			if len(out) >= 500 {
				break
			}
		}
	}
	return out, nil
}

// userOverride 对齐 _user_override 的解析结果。
type userOverride struct {
	enabled bool
	ids     []int64
	present bool
}

func (s *Server) userOverride(ctx context.Context, userID int64) (userOverride, error) {
	raw := s.store.configString(ctx, "library_scope_user_overrides", "{}")
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return userOverride{}, nil
	}
	entry, ok := parsed[strconv.FormatInt(userID, 10)]
	if !ok {
		return userOverride{}, nil
	}
	m, ok := entry.(map[string]any)
	if !ok {
		return userOverride{}, nil
	}
	ov := userOverride{enabled: true, present: true}
	if v, exists := m["enabled"]; exists {
		ov.enabled = pythonBool(v)
	}
	if libs, exists := m["libraries"]; exists {
		if b, err := json.Marshal(libs); err == nil {
			ov.ids = parseLibraryIDs(string(b))
		}
	}
	resolved, err := s.resolveScopeIDs(ctx, ov.ids)
	if err != nil {
		return userOverride{}, err
	}
	ov.ids = resolved
	return ov, nil
}

// pythonBool 对齐 Python bool() 对 JSON 值的真值口径。
func pythonBool(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case float64:
		return t != 0
	case string:
		return t != ""
	default:
		return true
	}
}

// effectiveIDs 对齐 library_scope.effective_ids（非 safe 版，错误上抛）。
func (s *Server) effectiveIDs(ctx context.Context, user *User) (idSet, error) {
	if user == nil {
		return nil, nil
	}
	if user.IsStaff {
		return nil, nil
	}
	ov, err := s.userOverride(ctx, user.ID)
	if err != nil {
		return nil, err
	}
	if ov.present && ov.enabled && len(ov.ids) > 0 {
		set := idSet{}
		for _, id := range ov.ids {
			set[id] = true
		}
		return set, nil
	}
	if truthy(s.store.configString(ctx, "library_scope_default_enabled", "0")) {
		ids, err := s.resolveScopeIDs(ctx,
			parseLibraryIDs(s.store.configString(ctx, "library_scope_default_libraries", "[]")))
		if err != nil {
			return nil, err
		}
		if len(ids) > 0 {
			set := idSet{}
			for _, id := range ids {
				set[id] = true
			}
			return set, nil
		}
	}
	return nil, nil
}

// effectiveIDsSafe 对齐 effective_ids_safe：读失败 fail-closed 空集
// （staff 仍不过滤）。
func (s *Server) effectiveIDsSafe(ctx context.Context, user *User) idSet {
	if user != nil && user.IsStaff {
		return nil
	}
	set, err := s.effectiveIDs(ctx, user)
	if err != nil {
		return idSet{}
	}
	return set
}

// allowedLibraries 本 dtoCtx 内只解析一次可见库范围（effectiveIDsSafe）：
// 多版本 MediaSources 逐副本过滤复用同一结果，避免整页重复读配置/库表。
// nil = 不过滤（staff 或未开启库范围限制）；空集 = 全部不可见。
func (dc *dtoCtx) allowedLibraries() idSet {
	dc.allowedOnce.Do(func() {
		dc.allowedIDs = dc.s.effectiveIDsSafe(dc.ctx, dc.user)
	})
	return dc.allowedIDs
}

// scopeFilterSQL 生成可见范围 SQL 片段（allowed 非 nil 时）。
func scopeFilterSQL(allowed idSet, alias string, b *argBuilder) string {
	if allowed == nil {
		return ""
	}
	ids := make([]int64, 0, len(allowed))
	for id := range allowed {
		ids = append(ids, id)
	}
	col := "library_id"
	if alias != "" {
		col = alias + ".library_id"
	}
	return col + " = ANY(" + b.ph(ids) + ")"
}

// libraryPubliclyVisible 对齐 library_scope.library_publicly_visible。
func (s *Server) libraryPubliclyVisible(ctx context.Context, libraryID *int64) bool {
	if libraryID == nil {
		return false
	}
	lid := *libraryID
	if truthy(s.store.configString(ctx, "library_scope_default_enabled", "0")) {
		ids, err := s.resolveScopeIDs(ctx,
			parseLibraryIDs(s.store.configString(ctx, "library_scope_default_libraries", "[]")))
		if err == nil && len(ids) > 0 {
			found := false
			for _, id := range ids {
				if id == lid {
					found = true
				}
			}
			if !found {
				return false
			}
		}
	}
	// 任一 enabled 用户覆盖解析非空且不含该库 → 不公开。
	raw := s.store.configString(ctx, "library_scope_user_overrides", "{}")
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err == nil {
		for _, entry := range parsed {
			m, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			enabled := true
			if v, exists := m["enabled"]; exists {
				enabled = pythonBool(v)
			}
			if !enabled {
				continue
			}
			var ids []int64
			if libs, exists := m["libraries"]; exists {
				if b, err := json.Marshal(libs); err == nil {
					ids = parseLibraryIDs(string(b))
				}
			}
			resolved, err := s.resolveScopeIDs(ctx, ids)
			if err != nil || len(resolved) == 0 {
				continue
			}
			found := false
			for _, id := range resolved {
				if id == lid {
					found = true
				}
			}
			if !found {
				return false
			}
		}
	}
	return true
}

// itemVisible 对齐 _item_visible：allowed 为 nil 或条目库在集合内。
func itemVisible(allowed idSet, it *Item) bool {
	if allowed == nil {
		return true
	}
	if it.LibraryID == nil {
		return false
	}
	return allowed[*it.LibraryID]
}

// ---- 授权判定（详情签 URL 用） ----

// activeRealmID 对齐 realms.active_realm_id 的只读口径：配置
// active_realm_id 指向的服存在且 is_active 用它；否则 id 最小的服
// （legacy_realm）；无任何服时返回 nil（Python 会建默认服，只读面
// 按不过滤处理，生产恒有服）。
func (s *Server) activeRealmID(ctx context.Context) *int64 {
	raw := strings.TrimSpace(s.store.configString(ctx, "active_realm_id", ""))
	if raw != "" {
		if id, err := strconv.ParseInt(raw, 10, 64); err == nil {
			// is_active 可空口径：指针中转扫，NULL 按 falsy 落 false（R7 硬化）。
			var active *bool
			err := s.store.pool.QueryRow(ctx,
				`SELECT is_active FROM server_realms WHERE id = $1`, id).Scan(&active)
			if err == nil && active != nil && *active {
				return &id
			}
		}
	}
	var id int64
	err := s.store.pool.QueryRow(ctx,
		`SELECT id FROM server_realms ORDER BY id LIMIT 1`).Scan(&id)
	if err != nil {
		return nil
	}
	return &id
}

// scopedRealmID 对齐 subscriptions._scoped_realm_id：process realm
// 优先（本进程未装解析器 → None），否则 active realm。
func (s *Server) scopedRealmID(ctx context.Context) *int64 {
	return s.activeRealmID(ctx)
}

// hasActiveSubscription 对齐 subscriptions.has_active_subscription。
func (s *Server) hasActiveSubscription(ctx context.Context, userID int64) bool {
	now := nowWall()
	if target := s.scopedRealmID(ctx); target != nil {
		n, err := s.store.count(ctx,
			`SELECT COUNT(*) FROM user_subscriptions
			 WHERE user_id = $1 AND status = 'active' AND end_date > $2 AND realm_id = $3`,
			userID, now, *target)
		return err == nil && n > 0
	}
	n, err := s.store.count(ctx,
		`SELECT COUNT(*) FROM user_subscriptions
		 WHERE user_id = $1 AND status = 'active' AND end_date > $2`, userID, now)
	return err == nil && n > 0
}

// playEligibleTeam 对齐 teams.play_eligible_team。团长列是
// owner_id（cedar models.Team.owner_id）——DV-22 曾误写
// owner_user_id，PG 无此列、查询恒报错恒 False，已修。
func (s *Server) playEligibleTeam(ctx context.Context, userID int64) bool {
	now := nowWall()
	n, err := s.store.count(ctx,
		`SELECT COUNT(*) FROM teams t
		 WHERE t.status = 'active' AND t.plan_expires_at IS NOT NULL AND t.plan_expires_at > $2
		   AND (t.owner_id = $1 OR EXISTS (
		     SELECT 1 FROM team_members m WHERE m.team_id = t.id AND m.user_id = $1))`,
		userID, now)
	return err == nil && n > 0
}

// viewGrant 对齐 subscriptions.view_grant。
func (s *Server) viewGrant(ctx context.Context, userID int64) bool {
	return s.hasActiveSubscription(ctx, userID) || s.playEligibleTeam(ctx, userID)
}

// effectiveUserID 对齐 sub_accounts.effective_user_id：有主账号取主账号。
func (s *Server) effectiveUserID(ctx context.Context, user *User) int64 {
	if user == nil {
		return 0
	}
	if user.ParentUserID != nil {
		return *user.ParentUserID
	}
	return user.ID
}

// hasPlayGrant 对齐 playback_gate.has_play_grant。
func (s *Server) hasPlayGrant(ctx context.Context, user *User) bool {
	if user == nil {
		return false
	}
	if s.viewGrant(ctx, user.ID) {
		return true
	}
	if eff := s.effectiveUserID(ctx, user); eff != user.ID {
		return s.viewGrant(ctx, eff)
	}
	return false
}

// signAllowedForItem 对齐 playback_gate.sign_allowed_for_item
// （binding_required_for_item 现行恒 True）。
func (s *Server) signAllowedForItem(ctx context.Context, user *User) bool {
	if user == nil {
		return false
	}
	return s.hasPlayGrant(ctx, user)
}

// downloadOK 对齐 api._download_ok / subscriptions.download_allowed。
func (s *Server) downloadOK(ctx context.Context) bool {
	raw, found := s.store.GetValueCtx(ctx, "allow_download")
	global := true
	if found {
		global = strings.ToLower(strings.TrimSpace(raw)) == "true"
	}
	if !global {
		return false
	}
	// realm 下载策略：realms.download_policy_of（该服 allow_download 可空）。
	if target := s.scopedRealmID(ctx); target != nil {
		var allow *bool
		err := s.store.pool.QueryRow(ctx,
			`SELECT allow_download FROM server_realms WHERE id = $1`, *target).Scan(&allow)
		if err == nil && allow != nil {
			return *allow
		}
	}
	return true
}
