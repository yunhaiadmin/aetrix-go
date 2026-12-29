package biz

import (
	"context"
	"fmt"
	"math/big"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
)

// 本文件是 S6 的用户端经济读面：api/economy.py 的读端点
// （discount-credit / payment methods|plans|coupon config|quote|
// orders）与 api/wallet.py 的读端点（wallet / ledger /
// gift-codes / topup order）。写账端点（下单/回调/兑换/支付）
// 归 S7，本文件不登记。

// ---------- 通用小件 ----------

// optQueryIntPtr 对齐 FastAPI Optional[int] 查询参数：缺省 nil、
// 非整数 422 int_parsing。
func optQueryIntPtr(w http.ResponseWriter, r *http.Request, name string) (*int64, bool) {
	vals, present := r.URL.Query()[name]
	if !present || len(vals) == 0 || vals[0] == "" {
		if present && len(vals) > 0 && vals[0] == "" {
			// FastAPI：?realm_id= 空串 → int_parsing 422。
			writeFieldErrors(w, []fieldError{{
				typ: "int_parsing", loc: []any{"query", name},
				msg:   "Input should be a valid integer, unable to parse string as an integer",
				input: "",
			}})
			return nil, false
		}
		return nil, true
	}
	n, ok := pyIntStrict(vals[0])
	if !ok {
		writeFieldErrors(w, []fieldError{{
			typ: "int_parsing", loc: []any{"query", name},
			msg:   "Input should be a valid integer, unable to parse string as an integer",
			input: vals[0],
		}})
		return nil, false
	}
	return &n, true
}

// reqQueryInt 对齐 FastAPI int 查询参数（带默认）：非整数 422。
func reqQueryInt(w http.ResponseWriter, r *http.Request, name string, def int64) (int64, bool) {
	vals, present := r.URL.Query()[name]
	if !present || len(vals) == 0 {
		return def, true
	}
	n, ok := pyIntStrict(vals[0])
	if !ok {
		writeFieldErrors(w, []fieldError{{
			typ: "int_parsing", loc: []any{"query", name},
			msg:   "Input should be a valid integer, unable to parse string as an integer",
			input: vals[0],
		}})
		return 0, false
	}
	return n, true
}

// econBoolRealm 对齐 economy._get_bool_realm_config：按服读 bool
// （realm_config 通道），=="true" 判定。
func (s *Server) econBoolRealm(ctx context.Context, base string, realmID *int64, def bool) bool {
	defStr := "false"
	if def {
		defStr = "true"
	}
	raw := s.realmConfigGet(ctx, s.pool, base, realmID, defStr)
	return strings.ToLower(strings.TrimSpace(raw)) == "true"
}

// econConfig 对齐 economy._get_config：env 接管 → system_configs
// 直查（Python 是 ORM 直查；Go 走 bizcfg 直查口径，值等价）。
func (s *Server) econConfig(ctx context.Context, key, def string) string {
	if v, ok := bizcfg.SwitchEnvValue(key); ok {
		return v
	}
	v, err := s.cfg.ReadValue(ctx, s.pool, key, def)
	if err != nil {
		return def
	}
	return v
}

// ---------- 兑换折扣权益 ----------

type discountCreditRow struct {
	ID          int64
	DiscountPct *int64
	ExpiresAt   *time.Time
}

// bestDiscountCredit 对齐 economy._best_discount_credit。
func (s *Server) bestDiscountCredit(ctx context.Context, userID int64) (*discountCreditRow, error) {
	now := shanghaiNowNaive()
	row := &discountCreditRow{}
	err := s.pool.QueryRow(ctx,
		`SELECT id, discount_pct, expires_at FROM exchange_discount_credits
		 WHERE user_id = $1 AND status = 'unused'
		   AND (expires_at IS NULL OR expires_at > $2)
		 ORDER BY discount_pct ASC LIMIT 1`, userID, now).
		Scan(&row.ID, &row.DiscountPct, &row.ExpiresAt)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return row, nil
}

// exchangeDiscountAmount 对齐 economy._exchange_discount_amount：
// pct 钳 [1,99]，优惠 = money(list × (100−pct)/100)，不超原价。
func exchangeDiscountAmount(listPrice string, pct int64) (discount, paid string) {
	if pct < 1 {
		pct = 1
	}
	if pct > 99 {
		pct = 99
	}
	lr, _ := ratParse(listPrice)
	d := new(big.Rat).Mul(lr, new(big.Rat).SetFrac64(100-pct, 100))
	discount = ratFormat(ratQuantize(d, 2), 2)
	if dc, _ := ratParse(discount); dc.Cmp(lr) > 0 {
		discount = decMoney2(listPrice)
	}
	dc, _ := ratParse(discount)
	paid = ratFormat(ratQuantize(new(big.Rat).Sub(lr, dc), 2), 2)
	return discount, paid
}

// hEconDiscountCredit GET /api/user/economy/exchange/discount-credit
func (s *Server) hEconDiscountCredit(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	u, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	credit, err := s.bestDiscountCredit(ctx, u.ID)
	if err != nil {
		writeInternalError(w, "econ_discount_credit_best_discount_credit_failed")
		return
	}
	out := newPyObj()
	if credit == nil {
		out.Set("has_credit", false)
		writeJSON(w, http.StatusOK, out)
		return
	}
	out.Set("has_credit", true)
	out.Set("discount_pct", intPtrOrNil(credit.DiscountPct))
	out.Set("expires_at", pyISOPtr(credit.ExpiresAt))
	writeJSON(w, http.StatusOK, out)
}

// ---------- 支付方式 / 套餐 ----------

// hEconPaymentMethods GET /api/user/economy/payment/methods（公开）
func (s *Server) hEconPaymentMethods(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	active, err := s.activeRealmID(ctx, s.pool)
	if err != nil {
		writeInternalError(w, "econ_payment_methods_active_realm_id_failed")
		return
	}
	enabled := s.econBoolRealm(ctx, "subscription_purchase_enabled", &active, true)
	methods := []any{}
	mk := func(id, name string) *PyObj {
		o := newPyObj()
		o.Set("id", id)
		o.Set("name", name)
		o.Set("enabled", enabled)
		return o
	}
	methods = append(methods, mk("alipay", "支付宝"), mk("wxpay", "微信支付"))
	if strings.ToLower(s.econConfig(ctx, "payment_qqpay_enabled", "false")) == "true" {
		methods = append(methods, mk("qqpay", "QQ 钱包"))
	}
	writeJSON(w, http.StatusOK, methods)
}

type planRow struct {
	ID           int64
	Name         string
	Description  *string
	Price        string
	DurationDays *int64
	Features     *string
	Entitlements *string
	RealmID      *int64
	IsActive     bool
	IsPopular    bool
	SortOrder    *int64
}

const planCols = `id, name, description, price::text, duration_days, features::text, entitlements::text, realm_id, is_active, is_popular, sort_order`

func scanPlan(row interface{ Scan(...any) error }) (*planRow, error) {
	p := &planRow{}
	// is_popular 可空（审计二轮 R2）：指针中转扫，NULL 按 Python
	// falsy 落 false，口径同 scanSub 的 auto_renew。
	var isPopular *bool
	err := row.Scan(&p.ID, &p.Name, &p.Description, &p.Price, &p.DurationDays,
		&p.Features, &p.Entitlements, &p.RealmID, &p.IsActive, &isPopular,
		&p.SortOrder)
	if err == nil && isPopular != nil {
		p.IsPopular = *isPopular
	}
	return p, err
}

// planBaseMonths 对齐 economy.plan_base_months（round 为 Python
// 银行家舍入；days*12/365 无恰 .5 情形，与普通舍入等价）。
func planBaseMonths(p *planRow) int64 {
	var days int64
	if p.DurationDays != nil {
		days = *p.DurationDays
	}
	if days <= 0 {
		return 1
	}
	m := (days*12*2 + 365) / 730
	if m < 1 {
		m = 1
	}
	return m
}

// planMonthlyPrice 对齐 economy.plan_monthly_price：money(价/月数)。
func planMonthlyPrice(p *planRow) string {
	pr, _ := ratParse(p.Price)
	q := new(big.Rat).Quo(pr, new(big.Rat).SetInt64(planBaseMonths(p)))
	return ratFormat(ratQuantize(q, 2), 2)
}

// hEconPaymentPlans GET /api/user/economy/payment/plans（公开）
func (s *Server) hEconPaymentPlans(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	realmParam, ok := optQueryIntPtr(w, r, "realm_id")
	if !ok {
		return
	}
	active, err := s.activeRealmID(ctx, s.pool)
	if err != nil {
		writeInternalError(w, "econ_payment_plans_active_realm_id_failed")
		return
	}
	var scopeID *int64
	if realmParam != nil && *realmParam == 0 {
		scopeID = nil
	} else if realmParam != nil {
		scopeID = realmParam
	} else {
		scopeID = &active
	}
	walletEnabled := s.walletConfig(ctx, s.pool).Enabled
	purchaseRealm := active
	if scopeID != nil {
		purchaseRealm = *scopeID
	}
	purchaseEnabled := s.econBoolRealm(ctx, "subscription_purchase_enabled", &purchaseRealm, true)
	out := newPyObj()
	if !purchaseEnabled && !walletEnabled {
		out.Set("enabled", false)
		out.Set("plans", []any{})
		out.Set("wallet_purchase_enabled", false)
		writeJSON(w, http.StatusOK, out)
		return
	}
	// realms.scope：scope 为空看全部；否则 realm_id 严格相等。
	query := `SELECT ` + planCols + ` FROM subscription_plans WHERE is_active = true`
	args := []any{}
	if scopeID != nil {
		query += ` AND realm_id = $1`
		args = append(args, *scopeID)
	}
	query += ` ORDER BY sort_order`
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		writeInternalError(w, "econ_payment_plans_query_subscription_plans_failed")
		return
	}
	defer rows.Close()
	var plans []*planRow
	for rows.Next() {
		p, err := scanPlan(rows)
		if err != nil {
			writeInternalError(w, "econ_payment_plans_scan_plan_failed")
			return
		}
		plans = append(plans, p)
	}
	if err := rows.Err(); err != nil {
		writeInternalError(w, "econ_payment_plans_rows_err_failed")
		return
	}
	realmNames := map[int64]string{}
	{
		rrows, err := s.pool.Query(ctx, `SELECT id, name FROM server_realms`)
		if err == nil {
			defer rrows.Close()
			for rrows.Next() {
				var id int64
				var name string
				if err := rrows.Scan(&id, &name); err == nil {
					realmNames[id] = name
				}
			}
		}
	}
	lineNames := map[string]string{}
	purchaseByRealm := map[string]bool{}
	keyOf := func(id *int64) string {
		if id == nil {
			return ""
		}
		return strconv.FormatInt(*id, 10)
	}
	planObjs := []any{}
	for _, p := range plans {
		k := keyOf(p.RealmID)
		lineName, seen := lineNames[k]
		if !seen {
			label := ""
			if p.RealmID != nil {
				label = strings.TrimSpace(s.realmConfigGet(ctx, s.pool,
					"subscription_line_name", p.RealmID, ""))
			}
			if label == "" {
				if p.RealmID != nil {
					label = realmNames[*p.RealmID]
				}
			}
			lineName = label
			lineNames[k] = label
		}
		pe, seen := purchaseByRealm[k]
		if !seen {
			pe = s.econBoolRealm(ctx, "subscription_purchase_enabled", p.RealmID, true)
			purchaseByRealm[k] = pe
		}
		o := newPyObj()
		o.Set("id", p.ID)
		o.Set("name", p.Name)
		o.Set("description", strPtrOrNil(p.Description))
		o.Set("price", decFloat(p.Price))
		o.Set("duration_days", intPtrOrNil(p.DurationDays))
		o.Set("monthly_price", decFloat(planMonthlyPrice(p)))
		o.Set("base_months", planBaseMonths(p))
		o.Set("features", jsonTextNorm(p.Features))
		o.Set("is_popular", p.IsPopular)
		ents, _ := s.planEntitlements(ctx, s.pool, p.ID)
		o.Set("entitlements", ents)
		o.Set("realm_id", intPtrOrNil(p.RealmID))
		realmName := ""
		if p.RealmID != nil {
			realmName = realmNames[*p.RealmID]
		}
		o.Set("realm_name", realmName)
		o.Set("line_name", lineName)
		o.Set("purchase_enabled", pe)
		planObjs = append(planObjs, o)
	}
	out.Set("enabled", purchaseEnabled)
	out.Set("wallet_purchase_enabled", walletEnabled)
	// 跨年年卡季活动态（购买页/概览横幅文案数据源）。
	pcfg := s.promoConfig(ctx, s.pool)
	promoObj := newPyObj()
	promoObj.Set("active", promoActive(pcfg, shanghaiNowNaive()))
	promoObj.Set("annual_bonus_days", pcfg.Annual)
	promoObj.Set("return_bonus_days", pcfg.Return)
	promoObj.Set("invite_bonus_days", pcfg.Invite)
	promoObj.Set("end", pcfg.End)
	out.Set("promo", promoObj)
	out.Set("realm_id", intPtrOrNil(scopeID))
	out.Set("device_limit", s.deviceLimit(ctx, s.pool))
	var scopeVal int64
	if scopeID != nil {
		scopeVal = *scopeID
	}
	dl, _ := s.downloadAllowed(ctx, s.pool, scopeVal)
	out.Set("download_allowed", dl)
	out.Set("plans", planObjs)
	// 线路大类全量下发（订阅页分段真源）：只含启用线路的大类，
	// 国内直连停用期间分段自动消失、不留残留入口；与账号卡按
	// 权益过滤的线路清单是两回事（这里是可购买的大类目录）。
	if cats, cerr := s.activeLineCategories(ctx); cerr == nil {
		catObjs := []any{}
		for _, c := range cats {
			co := newPyObj()
			co.Set("category", c[0])
			co.Set("name", c[1])
			mult, _ := s.linePriceMultiplier(ctx, c[0]).Float64()
			co.Set("price_multiplier", mult)
			catObjs = append(catObjs, co)
		}
		out.Set("line_categories", catObjs)
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------- 优惠券 ----------

// couponsEnabled 对齐 coupons.enabled。
func (s *Server) couponsEnabled(ctx context.Context) bool {
	if v, ok := bizcfg.SwitchEnvValue("coupon_enabled"); ok {
		return strings.ToLower(strings.TrimSpace(v)) == "true"
	}
	v, err := s.cfg.ReadValue(ctx, s.pool, "coupon_enabled", "")
	if err != nil {
		return true
	}
	if strings.TrimSpace(v) == "" {
		return true
	}
	return strings.ToLower(strings.TrimSpace(v)) == "true"
}

// hEconCouponConfig GET /api/user/economy/payment/coupon/config
func (s *Server) hEconCouponConfig(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	out := newPyObj()
	out.Set("enabled", s.couponsEnabled(r.Context()))
	writeJSON(w, http.StatusOK, out)
}

type couponRow struct {
	ID           int64
	Code         string
	Kind         *string
	DiscountType string
	Value        string
	MinAmount    *string
	MaxDiscount  *string
	RealmID      *int64
	PlanID       *int64
	MaxUses      *int64
	UseCount     *int64
	PerUserLimit *int64
	ValidFrom    *time.Time
	ValidUntil   *time.Time
	IsActive     bool
	Note         *string
	CreatedAt    *time.Time
}

const couponCols = `id, code, kind, discount_type, value::text, min_amount::text, max_discount::text, realm_id, plan_id, max_uses, use_count, per_user_limit, valid_from, valid_until, is_active, note, created_at`

func scanCoupon(row interface{ Scan(...any) error }) (*couponRow, error) {
	c := &couponRow{}
	err := row.Scan(&c.ID, &c.Code, &c.Kind, &c.DiscountType, &c.Value,
		&c.MinAmount, &c.MaxDiscount, &c.RealmID, &c.PlanID, &c.MaxUses,
		&c.UseCount, &c.PerUserLimit, &c.ValidFrom, &c.ValidUntil,
		&c.IsActive, &c.Note, &c.CreatedAt)
	return c, err
}

func (s *Server) couponByCode(ctx context.Context, code string) (*couponRow, error) {
	c, err := scanCoupon(s.pool.QueryRow(ctx,
		`SELECT `+couponCols+` FROM coupon_codes WHERE code = $1`, code))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return c, err
}

func (s *Server) couponByID(ctx context.Context, id int64) (*couponRow, error) {
	c, err := scanCoupon(s.pool.QueryRow(ctx,
		`SELECT `+couponCols+` FROM coupon_codes WHERE id = $1`, id))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return c, err
}

// couponResolveItem 对齐 coupons.resolve_item（仅 subscription）。
// 返回 (listPrice, realmID, itemName, planID, httpError)。
func (s *Server) couponResolveItem(ctx context.Context, kind string, itemID int64) (string, *int64, string, *int64, *httpError) {
	if kind != "subscription" {
		return "", nil, "", nil, &httpError{Status: 400, Detail: "kind 必须是 subscription"}
	}
	p, err := scanPlan(s.pool.QueryRow(ctx,
		`SELECT `+planCols+` FROM subscription_plans WHERE id = $1 AND is_active = true`, itemID))
	if err != nil || p == nil {
		return "", nil, "", nil, &httpError{Status: 404, Detail: "套餐不存在"}
	}
	return decMoney2(p.Price), p.RealmID, p.Name, &p.ID, nil
}

// couponValidate 对齐 coupons.validate：不合法回 *httpError(400)。
func (s *Server) couponValidate(ctx context.Context, c *couponRow, userID int64,
	kind string, realmID *int64, amount string, planID *int64) *httpError {
	now := shanghaiNowNaive()
	if !c.IsActive {
		return &httpError{Status: 400, Detail: "该优惠券已停用"}
	}
	if c.ValidFrom != nil && now.Before(*c.ValidFrom) {
		return &httpError{Status: 400, Detail: fmt.Sprintf(
			"该优惠券将于 %s 开始可用", c.ValidFrom.Format("2006-01-02 15:04"))}
	}
	if c.ValidUntil != nil && now.After(*c.ValidUntil) {
		return &httpError{Status: 400, Detail: "该优惠券已过期"}
	}
	// allowed_kinds：kind 列为 all/NULL → (subscription, recharge)；
	// 否则只许券面 kind。报错文案：券面 kind != "all" 时用
	// 「不适用于此商品」，=="all" 时用「券类型无效」（NULL 走前者）。
	kindInAllowed := false
	kindIsAll := c.Kind != nil && *c.Kind == "all"
	if c.Kind == nil || kindIsAll {
		kindInAllowed = kind == "subscription" || kind == "recharge"
	} else {
		kindInAllowed = kind == *c.Kind
	}
	if !kindInAllowed {
		if kindIsAll {
			return &httpError{Status: 400, Detail: "券类型无效"}
		}
		return &httpError{Status: 400, Detail: "该优惠券不适用于此商品"}
	}
	if c.RealmID != nil {
		if kind != "subscription" || realmID == nil || *realmID != *c.RealmID {
			return &httpError{Status: 400, Detail: "该优惠券仅适用于指定服的会员购买"}
		}
	}
	if c.PlanID != nil {
		if kind != "subscription" || planID == nil || *planID != *c.PlanID {
			return &httpError{Status: 400, Detail: "该优惠券仅适用于指定套餐"}
		}
	}
	if c.MinAmount != nil {
		minAmt := decMoney2(*c.MinAmount)
		if mr, _ := ratParse(minAmt); mr.Sign() > 0 {
			ar, _ := ratParse(amount)
			if ar.Cmp(mr) < 0 {
				return &httpError{Status: 400, Detail: fmt.Sprintf(
					"该券满 $%s 可用，当前金额不足", minAmt)}
			}
		}
	}
	if c.PerUserLimit != nil && *c.PerUserLimit != 0 {
		var cnt int64
		if err := s.pool.QueryRow(ctx,
			`SELECT count(*) FROM coupon_usages
			 WHERE coupon_id = $1 AND user_id = $2 AND status IN ('reserved','consumed')`,
			c.ID, userID).Scan(&cnt); err != nil {
			// L-066：计数门禁 fail-closed，计数失败不得按 0 放行。
			s.log.Error("biz: coupon per-user usage count failed", "err", err, "coupon_id", c.ID, "user_id", userID)
			return &httpError{Status: 500, Detail: "服务器内部错误"}
		}
		if cnt >= *c.PerUserLimit {
			return &httpError{Status: 400, Detail: fmt.Sprintf(
				"该券每人限用 %d 次，你已用完", *c.PerUserLimit)}
		}
	}
	if c.MaxUses != nil && *c.MaxUses != 0 {
		var cnt int64
		if err := s.pool.QueryRow(ctx,
			`SELECT count(*) FROM coupon_usages
			 WHERE coupon_id = $1 AND status IN ('reserved','consumed')`,
			c.ID).Scan(&cnt); err != nil {
			// L-066：计数门禁 fail-closed，计数失败不得按 0 放行。
			s.log.Error("biz: coupon total usage count failed", "err", err, "coupon_id", c.ID)
			return &httpError{Status: 500, Detail: "服务器内部错误"}
		}
		if cnt >= *c.MaxUses {
			return &httpError{Status: 400, Detail: "该优惠券已被领用完"}
		}
	}
	return nil
}

// couponCompute 对齐 coupons.compute。percent 口径与
// exchangeDiscountAmount 一致，钳 [1,99]（付费比；0/100 越界
// 时两处报价不得各行其是，批 10 拦事故用例钉死）。
func couponCompute(amount string, c *couponRow) (discount, paid string) {
	discount = "0.00"
	if c.DiscountType == "fixed" {
		discount = decMoney2(c.Value)
	} else {
		pct := int64(0)
		if r, ok := ratParse(c.Value); ok {
			pct = ratTruncInt(r)
		}
		if pct < 1 {
			pct = 1
		}
		if pct > 99 {
			pct = 99
		}
		ar, _ := ratParse(amount)
		d := new(big.Rat).Mul(ar, new(big.Rat).SetFrac64(100-pct, 100))
		discount = ratFormat(ratQuantize(d, 2), 2)
		if c.MaxDiscount != nil {
			maxD := decMoney2(*c.MaxDiscount)
			// Python `if coupon.max_discount and ...`：0 视为不封顶。
			if mr, _ := ratParse(maxD); mr.Sign() > 0 {
				if dr, _ := ratParse(discount); dr.Cmp(mustRat(maxD)) > 0 {
					discount = maxD
				}
			}
		}
	}
	ar, _ := ratParse(amount)
	if dr, _ := ratParse(discount); dr.Cmp(ar) > 0 {
		discount = decMoney2(amount)
	}
	dr, _ := ratParse(discount)
	paid = ratFormat(ratQuantize(new(big.Rat).Sub(ar, dr), 2), 2)
	return discount, paid
}

func mustRat(text string) *big.Rat {
	r, _ := ratParse(text)
	return r
}

// couponQuote 对齐 coupons.quote（纯读）。返回结果 PyObj 或错误。
func (s *Server) couponQuote(ctx context.Context, userID int64, code, kind string, itemID int64) (*PyObj, *couponRow, *httpError) {
	if !s.couponsEnabled(ctx) {
		return nil, nil, &httpError{Status: 400, Detail: "优惠券功能未开启"}
	}
	text := strings.TrimSpace(code)
	if text == "" {
		return nil, nil, &httpError{Status: 400, Detail: "请填写优惠码"}
	}
	coupon, err := s.couponByCode(ctx, strings.ToUpper(text))
	if err != nil {
		return nil, nil, &httpError{Status: 500, Detail: "服务器内部错误"}
	}
	if coupon == nil {
		return nil, nil, &httpError{Status: 400, Detail: "优惠码不存在"}
	}
	listPrice, realmID, itemName, planID, herr := s.couponResolveItem(ctx, kind, itemID)
	if herr != nil {
		return nil, nil, herr
	}
	if herr := s.couponValidate(ctx, coupon, userID, kind, realmID, listPrice, planID); herr != nil {
		return nil, nil, herr
	}
	discount, paid := couponCompute(listPrice, coupon)
	out := newPyObj()
	out.Set("valid", true)
	out.Set("code", coupon.Code)
	out.Set("coupon_id", coupon.ID)
	out.Set("item_name", itemName)
	out.Set("list_price", decFloat(listPrice))
	out.Set("discount_amount", decFloat(discount))
	out.Set("paid_amount", decFloat(paid))
	out.Set("discount_type", coupon.DiscountType)
	if coupon.DiscountType == "percent" {
		var pct int64
		if r, ok := ratParse(coupon.Value); ok {
			pct = ratTruncInt(r)
		}
		out.Set("value", pct)
	} else {
		out.Set("value", decFloat(decMoney2(coupon.Value)))
	}
	return out, coupon, nil
}

// switchCreditResult 是现行有效订阅相对「目标套餐 + 目标线路大类」
// 的购买类型判定与剩余价值抵扣（economy._switch_credit 的线路扩展）。
type switchCreditResult struct {
	Credit       string // 剩余价值抵扣（2 位小数字符串）
	SwitchType   string // new / renew / switch（既有 enum 不变）
	SwitchReason string // new / renew / plan / line
	LineSwitch   bool   // 同套餐仅换线路（SwitchReason=line）
	OldSubID     *int64 // 现行订阅行 id（仅 switch 非空）
}

// switchCreditQ 是 switchCredit / switchCreditFull 的统一实现（可走
// 连接池或事务）。targetLine 为本次购买的目标线路大类，空按缺省
// 大类（国际线路）规范化。
//   - 无现行有效订阅 → new；
//   - 同套餐且同线路（存量空 line_category 按国际线路规范化）→ renew，无抵扣；
//   - 换套餐 → switch（SwitchReason=plan）；
//   - 同套餐换线路 → switch（SwitchReason=line，LineSwitch=true）：
//     线路权益分开后国际版与国内直连权益不再共享，不能静默续费把
//     旧行线路覆盖；按旧订阅已付金额 × 剩余时长占比折抵新购
//     （同换套餐口径，履约时关闭旧行、新开目标线路订阅行）。
func (s *Server) switchCreditQ(ctx context.Context, q bizcfg.Querier,
	userID int64, plan *planRow, targetLine string) (*switchCreditResult, error) {
	now := shanghaiNowNaive()
	targetLine = singleLineCategory(targetLine)
	query := `SELECT id, plan_id, start_date, end_date FROM user_subscriptions
		WHERE user_id = $1 AND status = 'active' AND end_date > $2`
	args := []any{userID, now}
	if plan.RealmID != nil {
		query += ` AND realm_id = $3`
		args = append(args, *plan.RealmID)
	}
	query += ` ORDER BY end_date DESC LIMIT 1`
	var subID, subPlanID int64
	var start, end *time.Time
	err := q.QueryRow(ctx, query, args...).Scan(&subID, &subPlanID, &start, &end)
	if err == pgx.ErrNoRows {
		return &switchCreditResult{Credit: "0.00", SwitchType: "new", SwitchReason: "new"}, nil
	}
	if err != nil {
		return nil, err
	}
	oldLine := s.subLineCategoryOrDefault(ctx, q, subID, &subPlanID)
	samePlan := subPlanID == plan.ID
	if samePlan && oldLine == targetLine {
		return &switchCreditResult{Credit: "0.00", SwitchType: "renew", SwitchReason: "renew"}, nil
	}
	reason := "plan"
	if samePlan {
		reason = "line"
	}
	out := &switchCreditResult{
		Credit: "0.00", SwitchType: "switch", SwitchReason: reason,
		LineSwitch: reason == "line", OldSubID: &subID,
	}
	if start == nil || end == nil {
		return out, nil
	}
	totalSeconds := end.Sub(*start).Seconds()
	remainingSeconds := end.Sub(now).Seconds()
	if totalSeconds <= 0 || remainingSeconds <= 0 {
		return out, nil
	}
	var paidSum string
	err = q.QueryRow(ctx,
		`SELECT coalesce(sum(amount), 0)::text FROM subscription_orders
		 WHERE subscription_id = $1 AND status = 'paid'`, subID).Scan(&paidSum)
	if err != nil {
		return nil, err
	}
	paidAmount := paidSum
	if r, _ := ratParse(paidAmount); r == nil || r.Sign() <= 0 {
		var oldPrice *string
		if err := q.QueryRow(ctx,
			`SELECT price::text FROM subscription_plans WHERE id = $1`,
			subPlanID).Scan(&oldPrice); err != nil {
			return nil, err
		}
		if oldPrice != nil {
			paidAmount = *oldPrice
		} else {
			paidAmount = "0"
		}
	}
	pr, _ := ratParse(paidAmount)
	rem, _ := ratParse(pyFloatStr(remainingSeconds))
	tot, _ := ratParse(pyFloatStr(totalSeconds))
	credit := new(big.Rat).Quo(new(big.Rat).Mul(pr, rem), tot)
	creditText := ratFormat(ratQuantize(credit, 2), 2)
	if cr, _ := ratParse(creditText); cr.Sign() < 0 {
		creditText = "0.00"
	}
	out.Credit = creditText
	return out, nil
}

// switchCredit 是 switchCreditQ 的连接池版；返回 (抵扣, switch_type,
// switch_reason, 是否同档线路切换)。
func (s *Server) switchCredit(ctx context.Context, userID int64,
	plan *planRow, targetLine string) (string, string, string, bool, error) {
	res, err := s.switchCreditQ(ctx, s.pool, userID, plan, targetLine)
	if err != nil {
		return "0.00", "", "", false, err
	}
	return res.Credit, res.SwitchType, res.SwitchReason, res.LineSwitch, nil
}

// priceSubscriptionPurchase 对齐 economy._price_subscription_purchase
// 的试算子集（quote 端点消费的字段）。错误以 *httpError 带出。
func (s *Server) priceSubscriptionPurchase(ctx context.Context, userID int64,
	plan *planRow, couponCode string, months int64, lineCategory string) (map[string]any, *httpError) {
	// normalize_months
	normMonths := months
	if normMonths <= 0 {
		normMonths = planBaseMonths(plan)
	}
	if normMonths < 1 {
		normMonths = 1
	}
	if normMonths > 12 {
		normMonths = 12
	}
	monthly := s.applyLineMultiplier(ctx, planMonthlyPrice(plan), lineCategory)
	var listPrice string
	{
		mr, _ := ratParse(monthly)
		if normMonths == 12 {
			listPrice = ratFormat(ratQuantize(new(big.Rat).Mul(mr, new(big.Rat).SetInt64(11)), 2), 2)
		} else {
			listPrice = ratFormat(ratQuantize(new(big.Rat).Mul(mr, new(big.Rat).SetInt64(normMonths)), 2), 2)
		}
	}
	discountAmount := "0.00"
	paidAmount := listPrice
	code := strings.TrimSpace(couponCode)
	if code != "" {
		_, coupon, herr := s.couponQuote(ctx, userID, code, "subscription", plan.ID)
		if herr != nil {
			return nil, herr
		}
		couponObj, err := s.couponByID(ctx, coupon.ID)
		if err != nil || couponObj == nil {
			return nil, &httpError{Status: 400, Detail: "优惠码不存在"}
		}
		d, p := couponCompute(listPrice, couponObj)
		discountAmount = d
		paidAmount = p
	} else {
		credit, err := s.bestDiscountCredit(ctx, userID)
		if err != nil {
			return nil, &httpError{Status: 500, Detail: "服务器内部错误"}
		}
		if credit != nil && credit.DiscountPct != nil {
			d, p := exchangeDiscountAmount(listPrice, *credit.DiscountPct)
			discountAmount = d
			paidAmount = p
		}
	}
	creditText, switchType, switchReason, lineSwitch, err := s.switchCredit(ctx, userID, plan, lineCategory)
	if err != nil {
		return nil, &httpError{Status: 500, Detail: "服务器内部错误"}
	}
	payable := paidAmount
	{
		pr, _ := ratParse(paidAmount)
		cr, _ := ratParse(creditText)
		payable = ratFormat(ratQuantize(new(big.Rat).Sub(pr, cr), 2), 2)
		if pv, _ := ratParse(payable); pv.Sign() < 0 {
			payable = "0.00"
		}
	}
	return map[string]any{
		"list_price":             listPrice,
		"coupon_discount_amount": discountAmount,
		"paid_amount":            paidAmount,
		"payable_amount":         payable,
		"switch_credit":          creditText,
		"switch_type":            switchType,
		"switch_reason":          switchReason,
		"line_switch":            lineSwitch,
		"line_category":          lineCategory,
		"months":                 normMonths,
		"monthly_price":          monthly,
	}, nil
}

// hEconCouponQuote POST /api/user/economy/payment/coupon/quote
func (s *Server) hEconCouponQuote(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	// pydantic 聚合全部字段错误一次返回：先收字段级错误，再按
	// 声明序追加 months 的 ge/le 错误（months 是末位字段）。
	fields, ferrs := validateFieldsCollect(body, []fieldSpec{
		defStrField("code", "", -1, -1),
		reqStrField("kind"),
		intField("item_id", 0, false),
		intField("months", 0, true),
		defStrField("line_category", "", 0, 80),
	})
	months := intFieldVal(fields, "months", 0)
	monthsErrSeen := false
	for _, fe := range ferrs {
		if len(fe.loc) == 2 && fe.loc[1] == "months" {
			monthsErrSeen = true
		}
	}
	if !monthsErrSeen {
		if months < 0 {
			ferrs = append(ferrs, fieldError{
				typ: "greater_than_equal", loc: []any{"body", "months"},
				msg:   "Input should be greater than or equal to 0",
				input: PyNum{Raw: strconv.FormatInt(months, 10)},
				ctx:   map[string]any{"ge": PyNum{Raw: "0"}},
			})
		}
		if months > 12 {
			ferrs = append(ferrs, fieldError{
				typ: "less_than_equal", loc: []any{"body", "months"},
				msg:   "Input should be less than or equal to 12",
				input: PyNum{Raw: strconv.FormatInt(months, 10)},
				ctx:   map[string]any{"le": PyNum{Raw: "12"}},
			})
		}
	}
	if len(ferrs) > 0 {
		writeFieldErrors(w, ferrs)
		return
	}
	u, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	if allowed, _ := s.limiter.Check(fmt.Sprintf("coupon-quote:%d", u.ID), 30, 60); !allowed {
		writeDetail(w, http.StatusTooManyRequests, "操作过于频繁，请稍后再试")
		return
	}
	kind := strFieldVal(fields, "kind")
	itemID := intFieldVal(fields, "item_id", 0)
	code := strings.TrimSpace(strFieldVal(fields, "code"))
	var result *PyObj
	if code != "" {
		res, _, herr := s.couponQuote(ctx, u.ID, code, kind, itemID)
		if herr != nil {
			writeDetail(w, herr.Status, herr.Detail)
			return
		}
		result = res
	} else {
		if kind != "subscription" {
			writeDetail(w, http.StatusBadRequest, "请填写优惠码")
			return
		}
		listPrice, _, itemName, _, herr := s.couponResolveItem(ctx, kind, itemID)
		if herr != nil {
			writeDetail(w, herr.Status, herr.Detail)
			return
		}
		result = newPyObj()
		result.Set("valid", true)
		result.Set("code", "")
		result.Set("coupon_id", int64(0))
		result.Set("item_name", itemName)
		result.Set("list_price", decFloat(listPrice))
		result.Set("discount_amount", 0.0)
		result.Set("paid_amount", decFloat(listPrice))
		result.Set("discount_type", "percent")
		result.Set("value", int64(0))
	}
	exchangePct := int64(0)
	if kind == "subscription" {
		baseText := pyFloatStr(result.Vals["list_price"].(float64))
		if code != "" {
			couponID := result.Vals["coupon_id"].(int64)
			couponObj, err := s.couponByID(ctx, couponID)
			if err == nil && couponObj != nil {
				d, p := couponCompute(baseText, couponObj)
				result.Set("discount_amount", decFloat(d))
				result.Set("paid_amount", decFloat(p))
			}
		} else {
			credit, err := s.bestDiscountCredit(ctx, u.ID)
			if err == nil && credit != nil && credit.DiscountPct != nil {
				exchangePct = *credit.DiscountPct
				d, p := exchangeDiscountAmount(baseText, *credit.DiscountPct)
				result.Set("discount_amount", decFloat(d))
				result.Set("paid_amount", decFloat(p))
			}
		}
	}
	result.Set("member_discount_pct", int64(0))
	result.Set("member_discount_amount", 0.0)
	result.Set("exchange_discount_pct", exchangePct)
	if kind == "subscription" && months != 0 {
		plan, err := scanPlan(s.pool.QueryRow(ctx,
			`SELECT `+planCols+` FROM subscription_plans WHERE id = $1`, itemID))
		if err == nil && plan != nil {
			// 试算与下单同源解析目标线路大类（没带继承现行订阅，
			// 存量空 line_category 按国际线路规范化）。
			lineCategory, lineErr := s.resolvePurchaseLineCategory(ctx, u.ID,
				strFieldVal(fields, "line_category"))
			if lineErr != "" {
				writeDetail(w, http.StatusBadRequest, lineErr)
				return
			}
			result.Set("item_name", planDisplayName(plan.Name, lineCategory, plan.Entitlements))
			result.Set("line_category", lineCategory)
			price, herr := s.priceSubscriptionPurchase(ctx, u.ID, plan, code, months,
				lineCategory)
			if herr != nil {
				writeDetail(w, herr.Status, herr.Detail)
				return
			}
			result.Set("list_price", decFloat(price["list_price"].(string)))
			result.Set("discount_amount", decFloat(price["coupon_discount_amount"].(string)))
			result.Set("paid_amount", decFloat(price["paid_amount"].(string)))
			result.Set("months", price["months"])
			result.Set("monthly_price", decFloat(price["monthly_price"].(string)))
			result.Set("switch_credit", decFloat(price["switch_credit"].(string)))
			result.Set("switch_type", price["switch_type"])
			result.Set("switch_reason", price["switch_reason"])
			result.Set("line_switch", price["line_switch"])
			result.Set("payable_amount", decFloat(price["payable_amount"].(string)))
		}
	}
	writeJSON(w, http.StatusOK, result)
}

// hEconMyOrders GET /api/user/economy/payment/orders
func (s *Server) hEconMyOrders(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	u, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	limit, ok := reqQueryInt(w, r, "limit", 30)
	if !ok {
		return
	}
	ctx := r.Context()
	out := newPyObj()
	orders := []any{}
	kind := r.URL.Query().Get("kind")
	if kind == "" || kind == "subscription" {
		type orderRow struct {
			obj       *PyObj
			createdAt *time.Time
			usageID   *int64
		}
		var rows []orderRow
		if limit != 0 {
			dbRows, err := s.pool.Query(ctx,
				`SELECT order_id, item_name, amount::text, status,
				        list_price::text, discount_amount::text,
				        coupon_usage_id, created_at, paid_at, refunded_at,
				        refund_reason
				 FROM subscription_orders WHERE user_id = $1
				 ORDER BY created_at DESC LIMIT $2`, u.ID, limit)
			if err != nil {
				writeInternalError(w, "econ_my_orders_query_subscription_orders_failed")
				return
			}
			defer dbRows.Close()
			for dbRows.Next() {
				var orderID string
				var itemName, status, refundReason *string
				var amount, listPrice, discountAmount *string
				var usageID *int64
				var createdAt, paidAt, refundedAt *time.Time
				if err := dbRows.Scan(&orderID, &itemName, &amount, &status,
					&listPrice, &discountAmount, &usageID, &createdAt,
					&paidAt, &refundedAt, &refundReason); err != nil {
					writeInternalError(w, "econ_my_orders_scan_failed")
					return
				}
				o := newPyObj()
				o.Set("order_id", orderID)
				o.Set("kind", "subscription")
				name := "None"
				if itemName != nil {
					name = *itemName
				}
				o.Set("item_name", "订阅 - "+name)
				amt := "0"
				if amount != nil {
					amt = *amount
				}
				o.Set("amount", decFloat(amt))
				o.Set("status", strPtrOrNil(status))
				lp := "0"
				if listPrice != nil {
					lp = *listPrice
				}
				o.Set("list_price", decFloat(lp))
				da := "0"
				if discountAmount != nil {
					da = *discountAmount
				}
				o.Set("discount_amount", decFloat(da))
				o.Set("coupon_code", "")
				o.Set("created_at", pyISOPtr(createdAt))
				o.Set("paid_at", pyISOPtr(paidAt))
				o.Set("refunded_at", pyISOPtr(refundedAt))
				reason := ""
				if refundReason != nil {
					reason = *refundReason
				}
				o.Set("refund_reason", reason)
				rows = append(rows, orderRow{obj: o, createdAt: createdAt, usageID: usageID})
			}
			if err := dbRows.Err(); err != nil {
				writeInternalError(w, "econ_my_orders_rows_err_failed")
				return
			}
		}
		// 优惠码回填（一次 IN 查）。
		usageIDs := []int64{}
		for _, row := range rows {
			if row.usageID != nil {
				usageIDs = append(usageIDs, *row.usageID)
			}
		}
		if len(usageIDs) > 0 {
			codeMap := map[int64]string{}
			crows, err := s.pool.Query(ctx,
				`SELECT cu.id, cc.code FROM coupon_usages cu
				 JOIN coupon_codes cc ON cc.id = cu.coupon_id
				 WHERE cu.id = ANY($1)`, usageIDs)
			if err == nil {
				defer crows.Close()
				for crows.Next() {
					var id int64
					var code string
					if err := crows.Scan(&id, &code); err == nil {
						codeMap[id] = code
					}
				}
			}
			for _, row := range rows {
				if row.usageID != nil {
					if code, ok := codeMap[*row.usageID]; ok {
						row.obj.Set("coupon_code", code)
					}
				}
			}
		}
		// Python 侧按 created_at ISO 串稳定再排序后截断。
		sort.SliceStable(rows, func(i, j int) bool {
			ki, kj := "", ""
			if rows[i].createdAt != nil {
				ki = pyISO(*rows[i].createdAt)
			}
			if rows[j].createdAt != nil {
				kj = pyISO(*rows[j].createdAt)
			}
			return ki > kj
		})
		n := int64(len(rows))
		if limit >= 0 && int64(len(rows)) > limit {
			n = limit
		}
		for i := int64(0); i < n; i++ {
			orders = append(orders, rows[i].obj)
		}
	}
	out.Set("orders", orders)
	writeJSON(w, http.StatusOK, out)
}

// ---------- 钱包用户面 ----------

// hWalletGet GET /api/user/wallet
func (s *Server) hWalletGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	u, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	balance, err := s.walletBalance(ctx, s.pool, u.ID)
	if err != nil {
		writeInternalError(w, "wallet_get_wallet_balance_failed")
		return
	}
	ledgerRows, total, err := s.walletLedgerQuery(ctx, s.pool, u.ID, "", 1, 10)
	if err != nil {
		writeInternalError(w, "wallet_get_wallet_ledger_query_failed")
		return
	}
	ledger := []any{}
	for _, l := range ledgerRows {
		ledger = append(ledger, walletLedgerDTO(l))
	}
	cfg := s.walletConfig(ctx, s.pool)
	out := newPyObj()
	out.Set("balance", balance)
	out.Set("wallet_enabled", cfg.Enabled)
	out.Set("ledger", ledger)
	out.Set("ledger_total", total)
	out.Set("topup", s.topupInfo(ctx))
	writeJSON(w, http.StatusOK, out)
}

// topupInfo 对齐 api/wallet._topup_info。
func (s *Server) topupInfo(ctx context.Context) *PyObj {
	gateway := strings.TrimSpace(s.econConfig(ctx, "payment_gateway_url", ""))
	pid := strings.TrimSpace(s.econConfig(ctx, "payment_partner_id", ""))
	key := strings.TrimSpace(s.econConfig(ctx, "payment_partner_key", ""))
	cfg := s.walletConfig(ctx, s.pool)
	methods := []any{"alipay", "wxpay"}
	if strings.ToLower(strings.TrimSpace(
		s.econConfig(ctx, "payment_qqpay_enabled", "false"))) == "true" {
		methods = append(methods, "qqpay")
	}
	// 数字货币通道：网关三键齐备且 crypto_pay_options 至少启用
	// 一项才下发 crypto_options（缺失不留假入口）；清单即管理员
	// 启用的「资产.网络」列表，前端按此动态渲染网络/币种。
	cryptoOK := s.cryptoGatewayReady(ctx)
	cryptoOptions := []any{}
	cryptoTypes := []string{}
	if cryptoOK {
		for _, opt := range s.cryptoPayOptions(ctx) {
			o := newPyObj()
			o.Set("type", opt.Type)
			o.Set("asset", opt.Asset)
			o.Set("network", opt.Network)
			cryptoOptions = append(cryptoOptions, o)
			cryptoTypes = append(cryptoTypes, opt.Type)
		}
	}
	var rate any
	if eff, err := s.topupEffectiveRate(ctx, s.pool); err == nil {
		rate = decNormalizeF(eff)
	}
	out := newPyObj()
	out.Set("enabled", cfg.Enabled && ((gateway != "" && pid != "" && key != "") || cryptoOK))
	out.Set("usd2cny", rate)
	// fee_rate：旧版单一全局费率，保留兼容（小数按数字字面量输出，
	// 如 5.5，无浮点毛刺；旧前端/旧调用方照旧可用）。
	out.Set("fee_rate", feeBpJSON(cfg.TopupFeeBp))
	// fee_rates：按支付方式（payment_method 取值）的展示用百分比数字；
	// fee_bps：同一套费率的整数基点（1bp = 0.01%），前端用它做精确
	// 金额预算，不走浮点。法币渠道未单独配置时已回退全局默认；
	// 数字货币（crypto_options 的 type）恒 0 免手续费。
	feeRates := newPyObj()
	feeBps := newPyObj()
	for _, m := range methods {
		ms, _ := m.(string)
		bp := cfg.topupFeeBpFor(ms, false)
		feeRates.Set(ms, feeBpJSON(bp))
		feeBps.Set(ms, bp)
	}
	for _, t := range cryptoTypes {
		feeRates.Set(t, feeBpJSON(0))
		feeBps.Set(t, int64(0))
	}
	out.Set("fee_rates", feeRates)
	out.Set("fee_bps", feeBps)
	// 充值赠金：只下发当前生效百分比（期外/关闭为 0，前端据此
	// 显隐活动标识）与展示文案（{pct} 由前端替换为生效值）。
	out.Set("bonus_pct", topupBonusActivePct(cfg, shanghaiNowNaive()))
	out.Set("bonus_label", cfg.TopupBonusLabel)
	out.Set("min_usd_fen", cfg.MinTopupAmount)
	out.Set("max_usd_fen", cfg.TopupMaxAmount)
	out.Set("min_usd", fenToUSDText(cfg.MinTopupAmount))
	var maxUSD any
	if cfg.TopupMaxAmount > 0 {
		maxUSD = fenToUSDText(cfg.TopupMaxAmount)
	}
	out.Set("max_usd_epay", maxUSD)
	out.Set("methods", methods)
	out.Set("crypto_options", cryptoOptions)
	return out
}

// hWalletLedger GET /api/user/wallet/ledger
func (s *Server) hWalletLedger(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	u, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	page, ok := reqQueryInt(w, r, "page", 1)
	if !ok {
		return
	}
	pageSize, ok := reqQueryInt(w, r, "page_size", 20)
	if !ok {
		return
	}
	ctx := r.Context()
	kind := r.URL.Query().Get("kind")
	rows, total, err := s.walletLedgerQuery(ctx, s.pool, u.ID, kind, page, pageSize)
	if err != nil {
		writeInternalError(w, "wallet_ledger_wallet_ledger_query_failed")
		return
	}
	items := []any{}
	for _, l := range rows {
		items = append(items, walletLedgerDTO(l))
	}
	outPage, outSize := clampPage(page, pageSize)
	out := newPyObj()
	out.Set("items", items)
	out.Set("total", total)
	out.Set("page", outPage)
	out.Set("page_size", outSize)
	writeJSON(w, http.StatusOK, out)
}

// giftCodeStatus 对齐 api/wallet._gift_code_status。
func giftCodeStatus(useCount, maxUses *int64, expiresAt *time.Time, now time.Time) string {
	uc := int64(0)
	if useCount != nil {
		uc = *useCount
	}
	mu := int64(1)
	if maxUses != nil {
		mu = *maxUses
	}
	if uc >= mu {
		return "used"
	}
	if expiresAt != nil && expiresAt.Before(now) {
		return "expired"
	}
	return "unused"
}

// refundExpiredGiftCodes 对齐 api/wallet._refund_expired_gift_codes
// （在调用方事务内执行）。返回是否有写入。
func (s *Server) refundExpiredGiftCodes(ctx context.Context, q bizcfg.Querier, userID int64) (bool, error) {
	now := shanghaiNowNaive()
	rows, err := q.Query(ctx,
		`SELECT id, use_count, max_uses, is_active, balance_value::text
		 FROM registration_codes
		 WHERE created_by = $1 AND source = 'gift'
		   AND expires_at IS NOT NULL AND expires_at < $2`,
		userID, now)
	if err != nil {
		return false, err
	}
	type giftRow struct {
		id       int64
		useCount *int64
		maxUses  *int64
		isActive bool
		balance  *string
	}
	var gifts []giftRow
	for rows.Next() {
		var g giftRow
		// is_active 可空口径：指针中转扫，NULL 按 falsy 落 false（R7 硬化）。
		var isActive *bool
		if err := rows.Scan(&g.id, &g.useCount, &g.maxUses, &isActive, &g.balance); err != nil {
			rows.Close()
			return false, err
		}
		if isActive != nil {
			g.isActive = *isActive
		}
		gifts = append(gifts, g)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	changed := false
	for _, g := range gifts {
		uc := int64(0)
		if g.useCount != nil {
			uc = *g.useCount
		}
		mu := int64(1)
		if g.maxUses != nil {
			mu = *g.maxUses
		}
		if uc >= mu {
			continue
		}
		refID := fmt.Sprintf("code:%d", g.id)
		var refundedID *int64
		err := q.QueryRow(ctx,
			`SELECT id FROM wallet_ledger
			 WHERE user_id = $1 AND kind = 'gift_code_refund' AND ref_id = $2
			 LIMIT 1`, userID, refID).Scan(&refundedID)
		if err != nil && err != pgx.ErrNoRows {
			return changed, err
		}
		if refundedID == nil {
			amount := "0"
			if g.balance != nil {
				amount = *g.balance
			}
			if r, _ := ratParse(decMoney2(amount)); r != nil && r.Sign() > 0 {
				note := "礼品卡过期未使用，面值退回"
				if _, err := s.walletCredit(ctx, q, userID, amount,
					"gift_code_refund", &refID, &note); err != nil {
					return changed, err
				}
				changed = true
			}
		}
		if g.isActive {
			if _, err := q.Exec(ctx,
				`UPDATE registration_codes SET is_active = false WHERE id = $1`,
				g.id); err != nil {
				return changed, err
			}
			changed = true
		}
	}
	return changed, nil
}

// hWalletGiftCodes GET /api/user/wallet/gift-codes（含惰性退款）
func (s *Server) hWalletGiftCodes(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	u, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	// 惰性退款：独立事务，失败回滚不拖垮列表（Python 口径）。
	func() {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return
		}
		defer tx.Rollback(ctx)
		changed, err := s.refundExpiredGiftCodes(ctx, tx, u.ID)
		if err != nil {
			return
		}
		if changed {
			_ = tx.Commit(ctx)
		}
	}()
	now := shanghaiNowNaive()
	status := r.URL.Query().Get("status")
	if status == "" {
		status = "all"
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, code, balance_value::text, use_count, max_uses,
		        is_active, created_at, expires_at
		 FROM registration_codes
		 WHERE created_by = $1 AND source = 'gift'
		 ORDER BY id DESC LIMIT 200`, u.ID)
	if err != nil {
		writeInternalError(w, "wallet_gift_codes_query_registration_codes_failed")
		return
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		var id int64
		var code string
		var balance *string
		var useCount, maxUses *int64
		// is_active 可空口径：指针中转扫，NULL 按 falsy 落 false（R7 硬化）。
		// 注：本 handler 与 Python 原口径一致，is_active 只扫不读。
		var isActivePtr *bool
		var createdAt, expiresAt *time.Time
		if err := rows.Scan(&id, &code, &balance, &useCount, &maxUses,
			&isActivePtr, &createdAt, &expiresAt); err != nil {
			writeInternalError(w, "wallet_gift_codes_scan_failed")
			return
		}
		st := giftCodeStatus(useCount, maxUses, expiresAt, now)
		if (status == "unused" || status == "used" || status == "expired") && st != status {
			continue
		}
		amount := "0"
		if balance != nil {
			amount = *balance
		}
		o := newPyObj()
		o.Set("id", id)
		o.Set("code", code)
		o.Set("amount", decMoney2(amount))
		o.Set("status", st)
		o.Set("created_at", pyISOPtr(createdAt))
		o.Set("expires_at", pyISOPtr(expiresAt))
		items = append(items, o)
	}
	if err := rows.Err(); err != nil {
		writeInternalError(w, "wallet_gift_codes_rows_err_failed")
		return
	}
	out := newPyObj()
	out.Set("items", items)
	out.Set("total", int64(len(items)))
	writeJSON(w, http.StatusOK, out)
}

// hWalletTopupOrder GET /api/user/wallet/topup/orders/{order_no}
func (s *Server) hWalletTopupOrder(w http.ResponseWriter, r *http.Request, params map[string]string) {
	u, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	if err := s.ensureTopupBonusColumns(ctx); err != nil {
		writeInternalError(w, "wallet_topup_order_ensure_topup_bonus_columns_failed")
		return
	}
	var orderNo, status, method *string
	var usdFen, cnyFen, creditFen, bonusPct, bonusFen, feeBp int64
	var paidAt, createdAt *time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT order_no, status, amount_usd_fen, amount_cny_fen,
		        credit_usd_fen, COALESCE(bonus_pct_snapshot, 0),
		        COALESCE(bonus_usd_fen, 0),
		        COALESCE(fee_bp_snapshot, fee_pct_snapshot * 100, 0),
		        payment_method, paid_at, created_at
		 FROM wallet_topup_orders WHERE order_no = $1 AND user_id = $2`,
		params["order_no"], u.ID).
		Scan(&orderNo, &status, &usdFen, &cnyFen, &creditFen,
			&bonusPct, &bonusFen, &feeBp, &method, &paidAt, &createdAt)
	if err == pgx.ErrNoRows {
		writeDetail(w, http.StatusNotFound, "订单不存在")
		return
	}
	if err != nil {
		writeInternalError(w, "wallet_topup_order_lookup_failed")
		return
	}
	fenText := func(fen int64) string {
		r := new(big.Rat).SetFrac64(fen, 100)
		return ratFormat(ratQuantize(r, 2), 2)
	}
	out := newPyObj()
	out.Set("ok", true)
	out.Set("order_no", strPtrOrNil(orderNo))
	out.Set("status", strPtrOrNil(status))
	out.Set("amount_usd", fenText(usdFen))
	out.Set("amount_usd_fen", usdFen)
	out.Set("amount_cny", fenText(cnyFen))
	out.Set("amount_cny_fen", cnyFen)
	out.Set("credit_usd", fenText(creditFen))
	out.Set("credit_usd_fen", creditFen)
	out.Set("bonus_pct", bonusPct)
	out.Set("bonus_usd", fenText(bonusFen))
	out.Set("bonus_usd_fen", bonusFen)
	out.Set("fee_pct", feeBpJSON(feeBp))
	out.Set("fee_bp", feeBp)
	out.Set("payment_method", strPtrOrNil(method))
	out.Set("paid_at", pyISOPtr(paidAt))
	out.Set("created_at", pyISOPtr(createdAt))
	writeJSON(w, http.StatusOK, out)
}
