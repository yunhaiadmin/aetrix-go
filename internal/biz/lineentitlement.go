package biz

// 线路权益分开（2026-12-30 用户追加定版）：国际版只含国际线路、
// 移动直连版只含国内直连，不再是同一订阅两条线都能用。
// 口径：
//   - 订阅行 user_subscriptions.line_category 记所选大类（单值）；
//     订单 subscription_orders.line_category 同步记录下单选择。
//   - 存量订阅该列为空 → 按原套餐口径 = 国际线路（不凭空加直连）。
//   - 套餐 entitlements.line_category 回单值语义：多值声明只取
//     首段（上一单生产多值改动由此自动失效，部署后另行回写单值）。
//   - 续费/换档/活动赠送不丢大类：履约时订单未带选择则继承
//     现行订阅大类；赠送天数只顺延同一订阅行、不动该列。

import (
	"context"
	"math/big"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
)

// ensureLineCategoryColumns 幂等建线路大类列（启动 Bootstrap 建回，
// 下单/履约入口懒建兜底，同 promo 列口径）。
func (s *Server) ensureLineCategoryColumns(ctx context.Context) error {
	s.lineCatColsMu.Lock()
	defer s.lineCatColsMu.Unlock()
	if s.lineCatColsOK {
		return nil
	}
	for _, table := range []string{"user_subscriptions", "subscription_orders"} {
		var exists bool
		if err := s.pool.QueryRow(ctx,
			`SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			continue
		}
		if _, err := dbx.EnsureColumns(ctx, s.pool, table,
			[]string{"line_category"},
			`ALTER TABLE `+table+` ADD COLUMN IF NOT EXISTS line_category text`); err != nil {
			return err
		}
	}
	s.lineCatColsOK = true
	return nil
}

// singleLineCategory 把声明收敛为单值：多值分隔只取首段，
// 空回缺省大类。权益单值语义的唯一收口。
func singleLineCategory(declared string) string {
	parts := strings.FieldsFunc(declared, func(r rune) bool {
		return r == ',' || r == '，' || r == '、' || r == ';' || r == '；'
	})
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			return t
		}
	}
	return defaultLineCategory
}

// subLineCategoryOrDefault 读订阅行所选线路大类；存量为空（列未建/
// 空值）回落套餐口径 categoryOfPlan，再空按缺省大类（国际线路）。
// 「存量空 line_category 视作国际线路」的跨线路判定与展示名都靠它。
func (s *Server) subLineCategoryOrDefault(ctx context.Context, q bizcfg.Querier,
	subID int64, planID *int64) string {
	if cat := s.subLineCategory(ctx, q, subID); cat != "" {
		return cat
	}
	if planID != nil {
		if cat, err := s.categoryOfPlanQ(ctx, q, planID); err == nil &&
			strings.TrimSpace(cat) != "" {
			return singleLineCategory(cat)
		}
	}
	return defaultLineCategory
}

// planDisplayName 按线路大类取套餐展示名（与 user_frontend/src/utils/
// subscriptionDisplay.ts 的 planDisplayName 完全同口径，落单 item_name
// 与试算 item_name 用）：只有国内直连改名——按套餐 entitlements 的
// sub_account_limit 分档（>0 = 家庭共享 →「移动家庭版」，否则
// 「移动直连版」）；权益缺失/非法回退看原名是否含「家庭」。国际线路
// 与未知大类一律保持原名，不虚构叫法。
func planDisplayName(name, lineCategory string, entitlements *string) string {
	if strings.TrimSpace(lineCategory) != "国内直连" {
		return name
	}
	family := strings.Contains(name, "家庭")
	if limit, ok := planSubAccountLimit(entitlements); ok {
		family = limit > 0
	}
	if family {
		return "移动家庭版"
	}
	return "移动直连版"
}

// planSubAccountLimit 从套餐 entitlements JSON 读 sub_account_limit
// （与 plans 接口的 planEntitlements/parseEntitlements 同一归一）；
// 未声明/非法 → ok=false。
func planSubAccountLimit(entitlements *string) (int64, bool) {
	if entitlements == nil {
		return 0, false
	}
	v, err := ParsePyJSON([]byte(*entitlements))
	if err != nil {
		return 0, false
	}
	ents := parseEntitlements(v)
	n, ok := ents["sub_account_limit"].(int64)
	return n, ok
}

// hasLineCategoryColumn 列是否存在（information_schema 查询在事务内
// 不报错；直接 SELECT 缺失列会把整个事务打成 aborted，静默忽略
// 也救不回来——履约事务里读大类必须先过这道）。
func hasLineCategoryColumn(ctx context.Context, q bizcfg.Querier, table string) bool {
	var ok bool
	err := q.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM information_schema.columns
		  WHERE table_name = $1 AND column_name = 'line_category')`, table).Scan(&ok)
	return err == nil && ok
}

// subLineCategory 读订阅行所选大类；列未建/为空回 ""（调用方回落
// 套餐口径）。读失败同样回 ""，不把账号卡打挂。
func (s *Server) subLineCategory(ctx context.Context, q bizcfg.Querier, subID int64) string {
	if q == nil {
		q = s.pool
	}
	if !hasLineCategoryColumn(ctx, q, "user_subscriptions") {
		return ""
	}
	var cat *string
	err := q.QueryRow(ctx,
		`SELECT line_category FROM user_subscriptions WHERE id = $1`, subID).Scan(&cat)
	if err != nil || cat == nil {
		return ""
	}
	if t := strings.TrimSpace(*cat); t != "" {
		return singleLineCategory(t)
	}
	return ""
}

// orderLineCategory 读订单所选大类（履约用）；无列/为空回 ""。
func (s *Server) orderLineCategory(ctx context.Context, q bizcfg.Querier, orderID int64) string {
	if q == nil {
		q = s.pool
	}
	if !hasLineCategoryColumn(ctx, q, "subscription_orders") {
		return ""
	}
	var cat *string
	err := q.QueryRow(ctx,
		`SELECT line_category FROM subscription_orders WHERE id = $1`, orderID).Scan(&cat)
	if err != nil || cat == nil {
		return ""
	}
	if t := strings.TrimSpace(*cat); t != "" {
		return singleLineCategory(t)
	}
	return ""
}

// setSubLineCategory 把大类落到订阅行（列未建时静默跳过，
// 由 ensure 兜底建回后下一次履约补落）。
func (s *Server) setSubLineCategory(ctx context.Context, q bizcfg.Querier, subID int64, category string) {
	if q == nil {
		q = s.pool
	}
	if !hasLineCategoryColumn(ctx, q, "user_subscriptions") {
		return
	}
	_, _ = q.Exec(ctx,
		`UPDATE user_subscriptions SET line_category = $2 WHERE id = $1`,
		subID, category)
}

// setOrderLineCategory 把下单选择落到订单行（同上静默口径）。
func (s *Server) setOrderLineCategory(ctx context.Context, q bizcfg.Querier, orderID int64, category string) {
	if q == nil {
		q = s.pool
	}
	if !hasLineCategoryColumn(ctx, q, "subscription_orders") {
		return
	}
	_, _ = q.Exec(ctx,
		`UPDATE subscription_orders SET line_category = $2 WHERE id = $1`,
		orderID, category)
}

// activeLineCategories 现行启用线路的大类清单（大类→首条线路名），
// 订阅页分段与下单校验共用真源；大类为空的线路按缺省大类计。
func (s *Server) activeLineCategories(ctx context.Context) ([][2]string, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT COALESCE(NULLIF(TRIM(l.category), ''), $1), l.name
		   FROM server_realm_lines l
		   JOIN server_realms r ON r.id = l.realm_id
		  WHERE r.is_active AND l.is_active
		  ORDER BY r.sort_order, r.id, l.sort_order, l.id`, defaultLineCategory)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][2]string
	seen := map[string]bool{}
	for rows.Next() {
		var cat, name string
		if err := rows.Scan(&cat, &name); err != nil {
			return nil, err
		}
		cat = strings.TrimSpace(cat)
		if cat == "" || seen[cat] {
			continue
		}
		seen[cat] = true
		out = append(out, [2]string{cat, name})
	}
	return out, rows.Err()
}

// resolvePurchaseLineCategory 下单大类定版：
//   - 请求带了选择 → 必须是现行启用大类之一，否则报错文案；
//   - 没带 → 继承现行有效订阅大类（续费/换档不丢），无订阅
//     回缺省大类（国际线路，存量与旧客户端口径）。
func (s *Server) resolvePurchaseLineCategory(ctx context.Context, userID int64, requested string) (string, string) {
	requested = strings.TrimSpace(requested)
	if requested != "" {
		cats, err := s.activeLineCategories(ctx)
		if err == nil && len(cats) > 0 {
			for _, c := range cats {
				if c[0] == requested {
					return requested, ""
				}
			}
			return "", "所选线路不存在或已停用，请刷新后重试"
		}
		// 线路表读不到时不拦下单，按请求值落单（履约/鉴权再判）。
		return singleLineCategory(requested), ""
	}
	if sub, err := s.activeSubscription(ctx, nil, userID, 0); err == nil && sub != nil {
		if cat := s.subLineCategory(ctx, nil, sub.ID); cat != "" {
			return cat, ""
		}
		if cat, err := s.categoryOfPlan(ctx, &sub.PlanID); err == nil && cat != "" {
			return singleLineCategory(cat), ""
		}
	}
	return defaultLineCategory, ""
}

// linePriceMultiplier 线路大类价格倍率（2026-12-30 用户定价：
// 移动直连版 $1.8/月、移动家庭版 $5.4/月 = 国际版涨 50%，
// 年付仍 11 个月价）。倍率走配置键
// subscription_line_price_multiplier_domestic（缺省 1.5），
// 其余大类恒 1；服务端计价为准，前端只按 plans 接口下发的
// price_multiplier 展示，改价改配置不用发版。
func (s *Server) linePriceMultiplier(ctx context.Context, category string) *big.Rat {
	if strings.TrimSpace(category) != "国内直连" {
		return big.NewRat(1, 1)
	}
	if v, err := s.configValueDirect(ctx, nil,
		"subscription_line_price_multiplier_domestic"); err == nil && v != nil {
		if r, ok := ratParse(strings.TrimSpace(*v)); ok && r.Sign() > 0 {
			return r
		}
	}
	return big.NewRat(3, 2)
}

// applyLineMultiplier 月价按大类倍率缩放（2 位量化，与计价同口径）。
func (s *Server) applyLineMultiplier(ctx context.Context, monthly, category string) string {
	mr, ok := ratParse(monthly)
	if !ok {
		return monthly
	}
	return ratFormat(ratQuantize(
		new(big.Rat).Mul(mr, s.linePriceMultiplier(ctx, category)), 2), 2)
}
