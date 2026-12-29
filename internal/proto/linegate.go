package proto

// 线路入口鉴权（2026-12-30 用户追加定版）：国际版只含国际线路、
// 移动直连版只含国内直连。经某条线路入口（emby.aetrix.love=
// 国内直连、cdn.aetrix.love=国际线路）登录/播放时，校验订阅
// 所选大类与入口大类一致，不一致连接失效。
//
// 口径：
//   - 入口大类由请求 Host 匹配启用线路表（server_realm_lines）
//     的 URL 主机决定，数据驱动不写死域名；Host 只经
//     requestEntryHost 取（X-Forwarded-Host 仅可信代理/基础设施
//     对端才认，伪造头绕不过）。
//   - Host 不命中任何启用线路（如 www 网页端、根域）→ 不做线路
//     鉴权，网页播放不误伤；线路停用期间其入口同样不命中
//     （藏起来口径，恢复启用后鉴权自动生效）。
//   - 用户大类：有效订阅行 line_category 优先，存量为空回落
//     套餐 entitlements 首段（=国际线路）；子账号看主账号；
//     团队资格用户看其任意有效订阅大类，都没有则不判（播放
//     付费墙另行把关，登录不因无订阅被线路门拦）。
//   - 管理员不豁免（与第二层资格门同口径，用户本人亦按订阅
//     大类走）。

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

const lineGateDefaultCategory = "国际线路"

// entryLineCategory 请求入口所属线路大类；不命中启用线路回 ""。
func (s *Server) entryLineCategory(ctx context.Context, r *http.Request) string {
	if r == nil {
		return ""
	}
	key := normalizeEntryHost(s.requestEntryHost(r))
	if key == "" {
		return ""
	}
	rows, err := s.pool.Query(ctx,
		`SELECT COALESCE(NULLIF(TRIM(l.category), ''), $1), COALESCE(l.url, '')
		   FROM server_realm_lines l
		   JOIN server_realms r ON r.id = l.realm_id
		  WHERE r.is_active AND l.is_active
		  ORDER BY r.sort_order, r.id, l.sort_order, l.id`, lineGateDefaultCategory)
	if err != nil {
		return ""
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var cat, rawURL string
		if err := rows.Scan(&cat, &rawURL); err != nil {
			continue
		}
		hk := hostKeyOfURL(rawURL)
		if hk == "" || seen[hk] {
			continue
		}
		seen[hk] = true
		if hk == key {
			return strings.TrimSpace(cat)
		}
	}
	return ""
}

// singleCategoryOf 声明收敛单值（多值只取首段，空回缺省）。
func singleCategoryOf(declared string) string {
	parts := strings.FieldsFunc(declared, func(r rune) bool {
		return r == ',' || r == '，' || r == '、' || r == ';' || r == '；'
	})
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			return t
		}
	}
	return lineGateDefaultCategory
}

// userLineCategoryForGate 用户订阅所选大类；无有效订阅回 ""。
// line_category 列未建（旧库/夹具）时查询报错，回落套餐口径。
func (s *Server) userLineCategoryForGate(ctx context.Context, userID int64) string {
	now := readapi.NowWall()
	var cat *string
	err := s.pool.QueryRow(ctx,
		`SELECT line_category FROM user_subscriptions
		  WHERE user_id = $1 AND status = 'active' AND end_date > $2
		  ORDER BY end_date DESC LIMIT 1`, userID, now).Scan(&cat)
	if err == nil && cat != nil && strings.TrimSpace(*cat) != "" {
		return singleCategoryOf(*cat)
	}
	var raw *string
	err = s.pool.QueryRow(ctx,
		`SELECT p.entitlements::text FROM user_subscriptions sub
		   JOIN subscription_plans p ON p.id = sub.plan_id
		  WHERE sub.user_id = $1 AND sub.status = 'active' AND sub.end_date > $2
		  ORDER BY sub.end_date DESC LIMIT 1`, userID, now).Scan(&raw)
	if err != nil {
		return ""
	}
	if raw == nil {
		return lineGateDefaultCategory
	}
	ent := parsePyJSONMap(*raw)
	if v, ok := ent["line_category"]; ok {
		if text, ok := v.(string); ok {
			return singleCategoryOf(text)
		}
	}
	return lineGateDefaultCategory
}

// lineGateError 入口大类与用户大类不一致时回 403；其余放行。
func (s *Server) lineGateError(ctx context.Context, r *http.Request, user *readapi.User) *gateError {
	if user == nil || r == nil {
		return nil
	}
	entry := s.entryLineCategory(ctx, r)
	if entry == "" {
		return nil
	}
	eff := s.effectiveUserID(ctx, user)
	if eff == 0 {
		eff = user.ID
	}
	owned := s.userLineCategoryForGate(ctx, eff)
	if owned == "" {
		// 无有效订阅：登录/浏览不拦，播放由付费墙把关。
		return nil
	}
	if owned == entry {
		return nil
	}
	return &gateError{http.StatusForbidden, fmt.Sprintf(
		"当前订阅为「%s」，不含「%s」线路，请改用订阅包含的线路入口连接，或在订阅页切换线路后重试",
		owned, entry)}
}

// ensurePlaybackAllowedReq 付费墙 + 线路入口鉴权（播放面统一入口）。
func (s *Server) ensurePlaybackAllowedReq(ctx context.Context, r *http.Request, user *readapi.User) *gateError {
	if ge := s.ensurePlaybackAllowed(ctx, user); ge != nil {
		return ge
	}
	return s.lineGateError(ctx, r, user)
}
