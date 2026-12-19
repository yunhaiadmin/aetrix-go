package biz

import (
	"context"
	"strconv"
)

// 一起看访问检查（留在 biz：依赖 fullUser / viewGrant / 有效主账号判定；
// 以回调注入 internal/biz/watchtogether.Hub）。
// wtAccessCheck 对齐 db_access_checker。
func (s *Server) wtAccessCheck(ctx context.Context, userID int64, itemGUID string) (string, bool, bool) {
	user := s.fullUserByIDOpt(ctx, userID)
	if user == nil {
		return "", false, false
	}
	var exists bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM emby_items WHERE guid = $1)`,
		itemGUID).Scan(&exists)
	if err != nil || !exists {
		return user.Username, false, false
	}
	return user.Username, true, s.hasPlayGrantBiz(ctx, user)
}

// hasPlayGrantBiz 对齐 playback_gate.has_play_grant：本人
// view_grant，未命中经有效主账号再判。
func (s *Server) hasPlayGrantBiz(ctx context.Context, user *fullUser) bool {
	if ok, err := s.viewGrant(ctx, s.pool, user.ID, 0); err == nil && ok {
		return true
	}
	eff := s.effectiveUserID(ctx, s.pool, user)
	if eff == user.ID {
		return false
	}
	main := s.fullUserByIDOpt(ctx, eff)
	if main == nil {
		return false
	}
	ok, err := s.viewGrant(ctx, s.pool, main.ID, 0)
	return err == nil && ok
}

// pyNumFloat 把保序 JSON 数字（PyNum）按浮点解析（原 watchtogether.go
// 助手，biz 其他调用点沿用：解析失败回 0）。
func pyNumFloat(v any) float64 {
	if n, ok := v.(PyNum); ok {
		f, err := strconv.ParseFloat(n.Raw, 64)
		if err == nil {
			return f
		}
	}
	return 0
}
