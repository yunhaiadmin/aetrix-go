package biz

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/notify"
)

// 本文件是第 6 步 S7 的支付面（api/economy.py 的下单 / 回调 /
// 履约）：易支付签名全站唯一实现（yipaySign / yipayVerify）、
// 订阅全量计价 pricePurchaseFull、抢单 claimOrder、履约
// fulfillOrder。钱包侧的充值下单 / 回调与余额购买在
// econ_pay_wallet.go，同样只经这里的签名与履约件。

// ---------- 易支付签名（唯一实现） ----------

// yipaySign 对齐 economy._yipay_sign：过滤 None/"" 与 sign /
// sign_type，键 ASCII 升序 k=v 以 & 拼（值不做 URL 编码），末尾
// 直拼商户 key，MD5 小写 hex。
func yipaySign(params map[string]string, key string) string {
	keys := make([]string, 0, len(params))
	for k, v := range params {
		if v == "" || k == "sign" || k == "sign_type" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+params[k])
	}
	sum := md5.Sum([]byte(strings.Join(parts, "&") + key))
	return hex.EncodeToString(sum[:])
}

// yipayVerify 对齐 _verify_yipay_notify（两侧 lower 后恒时比较）。
func yipayVerify(params map[string]string, key string) bool {
	sign := strings.ToLower(params["sign"])
	expected := yipaySign(params, key)
	return subtle.ConstantTimeCompare([]byte(sign), []byte(strings.ToLower(expected))) == 1
}

// newOrderID 对齐 _new_order_id：RB + 毫秒戳 + 6 位大写 hex。
func newOrderID() string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("RB%d%s", time.Now().UnixMilli(),
		strings.ToUpper(hex.EncodeToString(b[:])))
}

// notifyAmount 对齐 _notify_amount：解析不了回 nil（不是 0）。
func notifyAmount(raw string) *string {
	t := strings.TrimSpace(raw)
	if t == "" {
		return nil
	}
	r, ok := ratParse(t)
	if !ok || r == nil {
		return nil
	}
	out := ratFormat(ratQuantize(r, 2), 2)
	return &out
}

// ---------- 订单行 ----------

type subOrderRow struct {
	ID             int64
	OrderID        string
	UserID         int64
	PlanID         int64
	ItemName       *string
	Amount         string
	ListPrice      *string
	DiscountAmount *string
	PaymentMethod  *string
	Status         string
	PaymentURL     *string
	PaidAt         *time.Time
	SubscriptionID *int64
	DaysGranted    *int64
	ClosedAt       *time.Time
	RefundedAt     *time.Time
	RefundReason   *string
	CouponUsageID  *int64
	CreatedAt      *time.Time
}

const subOrderCols = `id, order_id, user_id, plan_id, item_name,
	amount::text, list_price::text, discount_amount::text,
	payment_method, status, payment_url, paid_at, subscription_id,
	days_granted, closed_at, refunded_at, refund_reason,
	coupon_usage_id, created_at`

func scanSubOrder(row interface{ Scan(...any) error }) (*subOrderRow, error) {
	o := &subOrderRow{}
	err := row.Scan(&o.ID, &o.OrderID, &o.UserID, &o.PlanID, &o.ItemName,
		&o.Amount, &o.ListPrice, &o.DiscountAmount, &o.PaymentMethod,
		&o.Status, &o.PaymentURL, &o.PaidAt, &o.SubscriptionID,
		&o.DaysGranted, &o.ClosedAt, &o.RefundedAt, &o.RefundReason,
		&o.CouponUsageID, &o.CreatedAt)
	if err != nil {
		return nil, err
	}
	return o, nil
}

func (s *Server) subOrderByOrderID(ctx context.Context, q bizcfg.Querier, orderID string) (*subOrderRow, error) {
	o, err := scanSubOrder(q.QueryRow(ctx,
		`SELECT `+subOrderCols+` FROM subscription_orders WHERE order_id = $1`, orderID))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return o, err
}

func (s *Server) subOrderByID(ctx context.Context, q bizcfg.Querier, id int64) (*subOrderRow, error) {
	o, err := scanSubOrder(q.QueryRow(ctx,
		`SELECT `+subOrderCols+` FROM subscription_orders WHERE id = $1`, id))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return o, err
}

// ---------- 全量计价 ----------

type priceResult struct {
	ListPrice            string
	MemberDiscountAmount string
	DiscountAmount       string // 券优惠 + 换套餐抵扣（订单快照口径）
	CouponDiscountAmount string
	PaidAmount           string // 券后价
	PayableAmount        string // 券后价 − 抵扣（实付）
	SwitchCredit         string
	SwitchType           string
	SwitchReason         string // new / renew / plan / line
	LineSwitch           bool   // 同套餐仅换线路
	Months               int64
	MonthlyPrice         string
	Days                 int64
	Coupon               *couponRow // 填了码且试算通过时的券行
	Credit               *discountCreditRow
	CouponCode           string // 归一化后的码
}

// pricePurchaseFull 对齐 _price_subscription_purchase 全量版（下单 /
// 余额购买共用；试算端点走 S6 的 priceSubscriptionPurchase 子集，
// 两者共用 couponQuote / couponCompute / bestDiscountCredit /
// switchCredit 原子件，不另起计价实现）。
func (s *Server) pricePurchaseFull(ctx context.Context, userID int64,
	plan *planRow, couponCode string, months int64, lineCategory string) (*priceResult, *httpError) {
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
		mult := normMonths
		if normMonths == 12 {
			mult = 11
		}
		listPrice = ratFormat(ratQuantize(
			new(big.Rat).Mul(mr, new(big.Rat).SetInt64(mult)), 2), 2)
	}
	res := &priceResult{
		ListPrice:            listPrice,
		MemberDiscountAmount: "0.00",
		PaidAmount:           listPrice,
		Months:               normMonths,
		MonthlyPrice:         monthly,
	}
	if normMonths == 12 {
		res.Days = 365
	} else {
		res.Days = normMonths * 30
	}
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
		res.CouponDiscountAmount = d
		res.PaidAmount = p
		res.Coupon = couponObj
		res.CouponCode = couponObj.Code
	} else {
		credit, err := s.bestDiscountCredit(ctx, userID)
		if err != nil {
			return nil, &httpError{Status: 500, Detail: "服务器内部错误"}
		}
		res.CouponDiscountAmount = "0.00"
		if credit != nil && credit.DiscountPct != nil {
			d, p := exchangeDiscountAmount(listPrice, *credit.DiscountPct)
			res.CouponDiscountAmount = d
			res.PaidAmount = p
			res.Credit = credit
		}
	}
	creditText, switchType, switchReason, lineSwitch, err := s.switchCredit(ctx, userID, plan, lineCategory)
	if err != nil {
		return nil, &httpError{Status: 500, Detail: "服务器内部错误"}
	}
	res.SwitchCredit = creditText
	res.SwitchType = switchType
	res.SwitchReason = switchReason
	res.LineSwitch = lineSwitch
	{
		pr, _ := ratParse(res.PaidAmount)
		cr, _ := ratParse(creditText)
		payable := ratFormat(ratQuantize(new(big.Rat).Sub(pr, cr), 2), 2)
		if pv, _ := ratParse(payable); pv.Sign() < 0 {
			payable = "0.00"
		}
		res.PayableAmount = payable
		dr, _ := ratParse(res.CouponDiscountAmount)
		res.DiscountAmount = ratFormat(ratQuantize(
			new(big.Rat).Add(dr, cr), 2), 2)
	}
	return res, nil
}

// ---------- 抢单与履约 ----------

// claimSubOrder 对齐 _claim_order（SubscriptionOrder 版）：
// status 已是 paid/refunded/closed 直接 false；否则条件 UPDATE。
func (s *Server) claimSubOrder(ctx context.Context, q bizcfg.Querier, o *subOrderRow) (bool, error) {
	if o.Status == "paid" || o.Status == "refunded" || o.Status == "closed" {
		return false, nil
	}
	now := shanghaiNowNaive()
	tag, err := q.Exec(ctx,
		`UPDATE subscription_orders SET status = 'paid', paid_at = $2
		 WHERE id = $1 AND status NOT IN ('paid', 'refunded', 'closed')`,
		o.ID, now)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	o.Status = "paid"
	o.PaidAt = &now
	return true, nil
}

type fulfillmentError struct{ msg string }

func (e *fulfillmentError) Error() string { return e.msg }

type pendingNotify struct {
	EventType string
	UserID    int64
	Title     string
	Content   string
	RelatedID *int64
}

// sendFulfillNotifications 对齐 send_fulfill_notifications（提交后发）。
func (s *Server) sendFulfillNotifications(ctx context.Context, pending []pendingNotify) {
	for _, item := range pending {
		s.notify.NotifyAdminEventQuiet(ctx, item.EventType,
			fmt.Sprintf("fulfill user_id=%d", item.UserID),
			item.UserID, item.Title, item.Content,
			notify.AdminEventOptions{RelatedID: item.RelatedID})
	}
}

// fulfillOrder 对齐 _fulfill_order：抢单成功才履约；缺料抛
// *fulfillmentError（调用方回滚）。返回待发通知（提交后发）。
func (s *Server) fulfillOrder(ctx context.Context, tx pgx.Tx, order *subOrderRow) ([]pendingNotify, error) {
	var pending []pendingNotify
	if order == nil {
		return pending, nil
	}
	claimed, err := s.claimSubOrder(ctx, tx, order)
	if err != nil {
		s.paymentLog(ctx, slog.LevelError, "订阅履约抢单失败",
			"order_id", order.OrderID, "user_id", order.UserID, "error", err)
		return nil, err
	}
	if !claimed {
		s.paymentLog(ctx, slog.LevelInfo, "订阅履约跳过（订单已处理）",
			"order_id", order.OrderID, "user_id", order.UserID, "status", order.Status)
		return pending, nil
	}
	plan, err := s.planByIDQ(ctx, tx, order.PlanID)
	if err != nil {
		s.paymentLog(ctx, slog.LevelError, "订阅履约套餐查询失败",
			"order_id", order.OrderID, "user_id", order.UserID, "error", err)
		return nil, err
	}
	var userExists bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM web_users WHERE id = $1)`,
		order.UserID).Scan(&userExists); err != nil {
		s.paymentLog(ctx, slog.LevelError, "订阅履约用户查询失败",
			"order_id", order.OrderID, "user_id", order.UserID, "error", err)
		return nil, err
	}
	if !userExists || plan == nil {
		planState := "已删除"
		if plan != nil {
			planState = "正常"
		}
		userState := "已删除"
		if userExists {
			userState = "正常"
		}
		s.paymentLog(ctx, slog.LevelError, "订阅履约缺料",
			"order_id", order.OrderID, "user_id", order.UserID,
			"plan_state", planState, "user_state", userState)
		return nil, &fulfillmentError{msg: fmt.Sprintf(
			"订阅履约缺料：订单 %s（套餐 %s、用户 %s）",
			order.OrderID, planState, userState)}
	}
	grantDays := int64(0)
	if order.DaysGranted != nil {
		grantDays = *order.DaysGranted
	}
	if grantDays == 0 {
		if plan.DurationDays != nil {
			grantDays = *plan.DurationDays
		} else {
			grantDays = 0
		}
	}
	grantRealm, err := s.grantRealmForKey(ctx, tx, plan.RealmID)
	if err != nil {
		s.paymentLog(ctx, slog.LevelError, "订阅履约失败",
			"order_id", order.OrderID, "user_id", order.UserID,
			"stage", "grant_realm", "error", err)
		return nil, err
	}
	if err := subscriptionGrantLock(ctx, tx, order.UserID, grantRealm); err != nil {
		s.paymentLog(ctx, slog.LevelError, "订阅履约失败",
			"order_id", order.OrderID, "user_id", order.UserID,
			"stage", "grant_lock", "error", err)
		return nil, err
	}
	now := shanghaiNowNaive()
	current, err := s.activeSubInRealm(ctx, tx, order.UserID, plan.RealmID, now)
	if err != nil {
		s.paymentLog(ctx, slog.LevelError, "订阅履约失败",
			"order_id", order.OrderID, "user_id", order.UserID,
			"stage", "active_sub_lookup", "error", err)
		return nil, err
	}
	// 跨年年卡季：年卡 +60 / 回归 +15 不叠加取高，赠送天数
	// 并入本次发放并落订单标记。列未建回（ensure 未成功）时
	// 整段跳过，履约口径与活动前一致。
	// 回归资格必须在关旧订阅之前判定：换套餐时旧订阅会被关到 now，
	// 关完再看 max(end_date) 会把「有效期内换购」误判成「刚到期回归」，
	// 白送 15 天并消耗回归资格（2026-12-28 审查实证）。
	promoCfgNow := s.promoConfig(ctx, tx)
	promoBonus, promoSource := int64(0), ""
	if s.promoColsOK && promoActive(promoCfgNow, now) {
		elig, used, perr := s.promoReturnState(ctx, tx, order.UserID, now, promoCfgNow)
		if perr != nil {
			s.paymentLog(ctx, slog.LevelError, "订阅履约失败",
				"order_id", order.OrderID, "user_id", order.UserID,
				"stage", "promo_return_state", "error", perr)
			return nil, perr
		}
		promoBonus, promoSource = promoBonusDecision(promoCfgNow, now, grantDays, elig, used)
	}
	// 线路大类：订单选择优先，没带继承现行订阅（换档关旧行也不丢），
	// 都没有回套餐口径（存量=国际线路）。
	fulfillCategory := s.orderLineCategory(ctx, tx, order.ID)
	if fulfillCategory == "" && current != nil {
		fulfillCategory = s.subLineCategory(ctx, tx, current.ID)
	}
	if fulfillCategory == "" {
		if cat, cerr := s.categoryOfPlanQ(ctx, tx, &plan.ID); cerr == nil &&
			strings.TrimSpace(cat) != "" {
			fulfillCategory = singleLineCategory(cat)
		} else {
			fulfillCategory = defaultLineCategory
		}
	}
	fulfillCategory = singleLineCategory(fulfillCategory)
	// 当前订阅线路（存量空 line_category 按国际线路规范化），用于
	// 判定是否「同套餐换线路」：线路权益分开后不能再顺延同一订阅
	// 行并覆盖线路，需关旧行、新开目标线路订阅行。
	currentCategory := ""
	if current != nil {
		currentCategory = s.subLineCategoryOrDefault(ctx, tx, current.ID, current.PlanID)
	}
	samePlan := current != nil && current.PlanID != nil && *current.PlanID == plan.ID
	lineSwitch := current != nil && samePlan && currentCategory != fulfillCategory
	if current != nil && (!samePlan || lineSwitch) {
		if _, err := tx.Exec(ctx,
			`UPDATE user_subscriptions SET end_date = $2, updated_at = $2 WHERE id = $1`,
			current.ID, now); err != nil {
			s.paymentLog(ctx, slog.LevelError, "订阅履约失败",
				"order_id", order.OrderID, "user_id", order.UserID,
				"stage", "close_current_sub", "error", err)
			return nil, err
		}
	}
	sub, err := s.grantSubscription(ctx, tx, order.UserID, plan, grantDays+promoBonus, plan.RealmID)
	if err != nil {
		s.paymentLog(ctx, slog.LevelError, "订阅履约失败",
			"order_id", order.OrderID, "user_id", order.UserID,
			"stage", "grant_subscription", "error", err)
		return nil, err
	}
	linkSQL := `UPDATE subscription_orders SET subscription_id = $2, days_granted = $3 WHERE id = $1`
	linkArgs := []any{order.ID, sub.ID, grantDays}
	if s.promoColsOK {
		linkSQL = `UPDATE subscription_orders
			SET subscription_id = $2, days_granted = $3,
			    promo_bonus_days = $4, promo_source = $5
			WHERE id = $1`
		var srcPtr *string
		if promoSource != "" {
			srcPtr = &promoSource
		}
		linkArgs = append(linkArgs, promoBonus, srcPtr)
	}
	if _, err := tx.Exec(ctx, linkSQL, linkArgs...); err != nil {
		s.paymentLog(ctx, slog.LevelError, "订阅履约失败",
			"order_id", order.OrderID, "user_id", order.UserID,
			"stage", "link_subscription", "error", err)
		return nil, err
	}
	s.setSubLineCategory(ctx, tx, sub.ID, fulfillCategory)
	order.SubscriptionID = &sub.ID
	dg := grantDays
	order.DaysGranted = &dg
	endText := ""
	if sub.EndDate != nil {
		endText = sub.EndDate.Format("2006-01-02")
	}
	successText := fmt.Sprintf("「%s」已开通，到期时间 %s。", plan.Name, endText)
	if promoBonus > 0 {
		successText = fmt.Sprintf("「%s」已开通，跨年活动赠送 %d 天已包含在内，到期时间 %s。",
			plan.Name, promoBonus, endText)
	}
	pending = append(pending, pendingNotify{
		EventType: notify.EventSubscriptionSuccess,
		UserID:    order.UserID,
		Title:     "🎉 订阅购买成功",
		Content:   successText,
		RelatedID: &sub.ID,
	})
	// 邀请返利：保存点隔离，失败给付款人 partial 通知。
	if _, err := tx.Exec(ctx, `SAVEPOINT sp_fulfill_rebate`); err != nil {
		s.paymentLog(ctx, slog.LevelError, "订阅履约失败",
			"order_id", order.OrderID, "user_id", order.UserID,
			"stage", "rebate_savepoint", "error", err)
		return nil, err
	}
	accrual, rerr := s.recordPaymentRebate(ctx, tx, order.UserID,
		rebateSourceSubscription, order.OrderID, order.Amount)
	if rerr != nil {
		_, _ = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_fulfill_rebate`)
		s.paymentLog(ctx, slog.LevelError, "订阅履约返利计提失败",
			"order_id", order.OrderID, "user_id", order.UserID, "error", rerr)
		pending = append(pending, pendingNotify{
			EventType: notify.EventFulfillPartial,
			UserID:    order.UserID,
			Title:     "⚠️ 订阅成功，邀请返利计提失败",
			Content: fmt.Sprintf("订单 %s 的订阅已开通，"+
				"但邀请返利计提失败，请联系客服补发。", order.OrderID),
		})
	} else {
		_, _ = tx.Exec(ctx, `RELEASE SAVEPOINT sp_fulfill_rebate`)
		if accrual != nil && accrual.Status == "credited" {
			inviter := accrual.InviterID
			pending = append(pending, pendingNotify{
				EventType: "economy.invite_rebate",
				UserID:    inviter,
				Title:     "💰 邀请返利到账",
				Content: fmt.Sprintf("好友付费 $%s，返利 $%s 已存入你的钱包余额。",
					decMoney2(order.Amount), decMoney2(accrual.RebateAmount)),
			})
		}
	}
	// 跨年活动邀请奖励：保存点隔离，失败不拖垮履约。
	if s.promoColsOK && promoActive(promoCfgNow, now) {
		if _, err := tx.Exec(ctx, `SAVEPOINT sp_fulfill_promo_invite`); err != nil {
			return nil, err
		}
		invitePending, ierr := s.promoInviteBonus(ctx, tx, order, sub, promoCfgNow, now)
		if ierr != nil {
			_, _ = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_fulfill_promo_invite`)
			s.paymentLog(ctx, slog.LevelError, "跨年活动邀请奖励失败",
				"order_id", order.OrderID, "user_id", order.UserID, "error", ierr)
		} else {
			_, _ = tx.Exec(ctx, `RELEASE SAVEPOINT sp_fulfill_promo_invite`)
			pending = append(pending, invitePending...)
		}
	}
	if err := s.couponConsume(ctx, tx, order.CouponUsageID); err != nil {
		s.paymentLog(ctx, slog.LevelError, "订阅履约失败",
			"order_id", order.OrderID, "user_id", order.UserID,
			"stage", "coupon_consume", "error", err)
		return nil, err
	}
	// 事务尚未提交：记「已备妥」，提交成功由回调入口记终局行，
	// 避免回滚后日志里留一条假到账。
	s.paymentLog(ctx, slog.LevelInfo, "订阅履约已备妥",
		"order_id", order.OrderID, "user_id", order.UserID,
		"plan_id", plan.ID, "subscription_id", sub.ID,
		"days_granted", grantDays, "end_date", endText)
	return pending, nil
}

// amountMismatch 对齐 _amount_mismatch：回调带金额且与订单应付
// 不符时回说明串；未带金额（或解析不了）时回拒绝说明串，
// 不再回 ""（照常发货）。
func amountMismatch(order *subOrderRow, raw map[string]string) string {
	expected := decMoney2(order.Amount)
	reported := notifyAmount(raw["money"])
	if reported == nil {
		return "回调未带金额，拒绝履约"
	}
	if *reported != expected {
		return fmt.Sprintf("金额不符：订单应付 %s，回调报 %s", expected, *reported)
	}
	return ""
}

// ---------- 下单 ----------

// payConfig 读取支付三键（_get_config 口径：env 摘面板优先、再 DB）。
func (s *Server) payConfig(ctx context.Context) (gateway, pid, key, siteURL string) {
	gateway = strings.TrimRight(strings.TrimSpace(s.ecfg(ctx, "payment_gateway_url", "")), "/")
	pid = strings.TrimSpace(s.ecfg(ctx, "payment_partner_id", ""))
	key = strings.TrimSpace(s.ecfg(ctx, "payment_partner_key", ""))
	siteURL = strings.TrimRight(strings.TrimSpace(s.ecfg(ctx, "site_url", "")), "/")
	return
}

// cryptoPayConfig 读取数字货币网关（EPUSDT/GM Pay）三键，
// 与易支付三键独立配置、互不回退。gateway 口径与 buildPayURL
// 一致：填到 submit.php 之前为止（EPUSDT 为
// …/payments/epay/v1/order/create-transaction）。
func (s *Server) cryptoPayConfig(ctx context.Context) (gateway, pid, key string) {
	gateway = strings.TrimRight(strings.TrimSpace(s.ecfg(ctx, "usdt_gateway_url", "")), "/")
	pid = strings.TrimSpace(s.ecfg(ctx, "usdt_gateway_pid", ""))
	key = strings.TrimSpace(s.ecfg(ctx, "usdt_gateway_key", ""))
	return
}

// cryptoPayOption 是一个启用的数字货币收款选项：EPay 的 type
// 值即「资产.网络」（usdt.tron / usdt.ton / ton.ton 同一拼装
// 规则），由管理员在 crypto_pay_options 里配置——新增网络或
// 币种只改配置、不改代码，代码不写死任何具体币种/网络/地址。
type cryptoPayOption struct {
	Type    string // 资产.网络，即 EPay type 值
	Asset   string // 资产标识（如 usdt、ton）
	Network string // 网络标识（如 tron、ton）
}

// validCryptoTypeToken 校验单个「资产.网络」词元：恰两段、
// 每段为小写字母数字。
func validCryptoTypeToken(tok string) bool {
	parts := strings.Split(tok, ".")
	if len(parts) != 2 {
		return false
	}
	for _, p := range parts {
		if p == "" {
			return false
		}
		for _, c := range p {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
				return false
			}
		}
	}
	return true
}

// parseCryptoPayOptions 解析 crypto_pay_options 配置串
// （逗号分隔的「资产.网络」列表）：非法词元跳过、去重、
// 保序。空串/全非法 → 空列表（数字货币不启用）。
func parseCryptoPayOptions(raw string) []cryptoPayOption {
	out := []cryptoPayOption{}
	seen := map[string]bool{}
	for _, tok := range strings.Split(raw, ",") {
		tok = strings.TrimSpace(tok)
		if tok == "" || seen[tok] || !validCryptoTypeToken(tok) {
			continue
		}
		seen[tok] = true
		parts := strings.SplitN(tok, ".", 2)
		out = append(out, cryptoPayOption{Type: tok, Asset: parts[0], Network: parts[1]})
	}
	return out
}

func (s *Server) cryptoPayOptions(ctx context.Context) []cryptoPayOption {
	return parseCryptoPayOptions(s.ecfg(ctx, "crypto_pay_options", ""))
}

// cryptoGatewayReady 网关三键齐备且至少启用一个收款选项。
func (s *Server) cryptoGatewayReady(ctx context.Context) bool {
	gateway, pid, key := s.cryptoPayConfig(ctx)
	return gateway != "" && pid != "" && key != "" &&
		len(s.cryptoPayOptions(ctx)) > 0
}

// isCryptoPayMethod 订单 payment_method 是否为数字货币 type
// （「资产.网络」形态；法币三名不含点号，天然可分）。
func isCryptoPayMethod(m string) bool {
	return validCryptoTypeToken(m)
}

// cryptoAssetLabel 资产展示名（仅展示口径，不决定可用性——
// 可用性一律由 crypto_pay_options 配置决定）：网关内标识
// ton 的资产对外名 GRAM，usdt 即 USDT，其余回落大写标识。
func cryptoAssetLabel(asset string) string {
	switch asset {
	case "usdt":
		return "USDT"
	case "ton":
		return "GRAM"
	}
	return strings.ToUpper(asset)
}

func (s *Server) maxPendingOrders(ctx context.Context) int64 {
	raw := s.ecfg(ctx, "max_pending_orders_per_user", "5")
	n, err := parsePyIntStrict(raw)
	if err != nil {
		return 5
	}
	return n
}

// topupOrderExpireMinutes 充值待支付订单有效期（分钟）：
// 超过即在建单上限判定前置 expired（L-068——此前 pending
// 永不过期、无取消入口，弃单攒满上限即永久锁死充值）。
// 缺省 30 分钟（支付网关订单时效量级）；配 0 或负数＝
// 永不过期（旧行为）；配错回落缺省。
func (s *Server) topupOrderExpireMinutes(ctx context.Context) int64 {
	raw := s.ecfg(ctx, "topup_order_expire_minutes", "30")
	n, err := parsePyIntStrict(raw)
	if err != nil {
		return 30
	}
	return n
}

// buildPayURL 拼易支付提交 URL（参数序与 Python dict 插入序一致）。
func buildPayURL(gateway string, params [][2]string, key string) string {
	m := make(map[string]string, len(params))
	for _, kv := range params {
		m[kv[0]] = kv[1]
	}
	sign := yipaySign(m, key)
	var b strings.Builder
	b.WriteString(gateway)
	b.WriteString("/submit.php?")
	parts := make([]string, 0, len(params)+2)
	for _, kv := range params {
		parts = append(parts, url.QueryEscape(kv[0])+"="+url.QueryEscape(kv[1]))
	}
	parts = append(parts, "sign="+url.QueryEscape(sign), "sign_type=MD5")
	b.WriteString(strings.Join(parts, "&"))
	return b.String()
}

// hPaymentCreateOrder POST /api/user/economy/payment/order
func (s *Server) hPaymentCreateOrder(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	if full := s.fullUserByIDOpt(ctx, u.ID); full != nil {
		if herr := forbidSubAccount(full); herr != nil {
			writeDetail(w, herr.Status, herr.Detail)
			return
		}
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		reqStrField("kind"),
		{Name: "item_id", Kind: KindInt, Optional: true},
		defStrField("payment_method", "alipay", 0, -1),
		defStrField("coupon_code", "", 0, -1),
		defStrField("line_category", "", 0, 80),
		intField("months", 0, true),
	})
	if !ok {
		return
	}
	// payment_method 正则 ^(alipay|wxpay|qqpay)$（pydantic pattern）
	method, _ := fields["payment_method"].(string)
	if method != "alipay" && method != "wxpay" && method != "qqpay" {
		writeFieldErrors(w, []fieldError{{loc: []any{"body", "payment_method"},
			msg: "String should match pattern '^(alipay|wxpay|qqpay)$'",
			typ: "string_pattern_mismatch"}})
		return
	}
	months, _ := fields["months"].(int64)
	if months < 0 {
		writeFieldErrors(w, []fieldError{{loc: []any{"body", "months"},
			msg: "Input should be greater than or equal to 0", typ: "greater_than_equal"}})
		return
	}
	if months > 12 {
		writeFieldErrors(w, []fieldError{{loc: []any{"body", "months"},
			msg: "Input should be less than or equal to 12", typ: "less_than_equal"}})
		return
	}
	if allowed, _ := s.limiter.Check(fmt.Sprintf("order:%d", u.ID), 10, 60); !allowed {
		writeDetail(w, http.StatusTooManyRequests, "下单过于频繁，请稍后再试")
		return
	}
	if maxPending := s.maxPendingOrders(ctx); maxPending > 0 {
		var pending int64
		if err := s.pool.QueryRow(ctx,
			`SELECT count(*) FROM subscription_orders
			 WHERE user_id = $1 AND status = 'pending'`, u.ID).Scan(&pending); err != nil {
			// L-066：计数门禁 fail-closed，计数失败不得按 0 放行。
			s.log.Error("biz: pending subscription order count failed", "err", err, "user_id", u.ID)
			writeInternalError(w, "biz_pending_subscription_order_count_failed")
			return
		}
		if pending >= maxPending {
			writeDetail(w, http.StatusTooManyRequests,
				fmt.Sprintf("待支付订单过多（%d 笔），请先完成或取消后再下单", pending))
			return
		}
	}
	gateway, pid, key, siteURL := s.payConfig(ctx)
	if gateway == "" || pid == "" || key == "" {
		writeDetail(w, http.StatusServiceUnavailable, "支付通道未配置，请联系管理员")
		return
	}
	kind, _ := fields["kind"].(string)
	if kind != "subscription" {
		writeDetail(w, http.StatusBadRequest, "kind 必须是 subscription")
		return
	}
	var itemID int64
	if v, present := fields["item_id"]; present && v != nil {
		itemID, _ = v.(int64)
	}
	plan, err := scanPlan(s.pool.QueryRow(ctx,
		`SELECT `+planCols+` FROM subscription_plans WHERE id = $1 AND is_active = true`, itemID))
	if err != nil || plan == nil {
		writeDetail(w, http.StatusNotFound, "套餐不存在")
		return
	}
	if !s.econBoolRealm(ctx, "subscription_purchase_enabled", plan.RealmID, true) {
		writeDetail(w, http.StatusForbidden, "订阅购买未开启")
		return
	}
	couponCode, _ := fields["coupon_code"].(string)
	_ = s.ensureLineCategoryColumns(ctx)
	lineCategory, lineErr := s.resolvePurchaseLineCategory(ctx, u.ID,
		fields["line_category"].(string))
	if lineErr != "" {
		writeDetail(w, http.StatusBadRequest, lineErr)
		return
	}
	price, pherr := s.pricePurchaseFull(ctx, u.ID, plan, couponCode, months, lineCategory)
	if pherr != nil {
		writeDetail(w, pherr.Status, pherr.Detail)
		return
	}
	orderID := newOrderID()
	// 落单展示名按线路大类：国内直连叫「移动直连版 / 移动家庭版」
	// （与前端 planDisplayName 同口径），国际线路保持套餐原名。
	displayName := planDisplayName(plan.Name, lineCategory, plan.Entitlements)
	orderItemName := displayName
	payItemName := "订阅购买 - " + displayName
	now := shanghaiNowNaive()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeInternalError(w, "payment_create_order_tx_begin_failed")
		return
	}
	defer tx.Rollback(ctx)
	var orderPK int64
	err = tx.QueryRow(ctx,
		`INSERT INTO subscription_orders
		 (order_id, user_id, plan_id, item_name, amount, list_price,
		  discount_amount, payment_method, status, days_granted, created_at)
		 VALUES ($1, $2, $3, $4, $5::numeric, $6::numeric, $7::numeric,
		  $8, 'pending', $9, $10) RETURNING id`,
		orderID, u.ID, plan.ID, orderItemName, price.PayableAmount,
		price.ListPrice, price.DiscountAmount, method, price.Days, now).Scan(&orderPK)
	if err != nil {
		writeInternalError(w, "payment_create_order_insert_subscription_orders_failed")
		return
	}
	s.setOrderLineCategory(ctx, tx, orderPK, lineCategory)
	if price.Credit != nil {
		tag, err := tx.Exec(ctx,
			`UPDATE exchange_discount_credits SET status = 'used', used_order_id = $2
			 WHERE id = $1 AND status = 'unused'`, price.Credit.ID, orderID)
		if err != nil {
			writeInternalError(w, "payment_create_order_update_exchange_discount_credits_failed")
			return
		}
		if tag.RowsAffected() == 0 {
			writeDetail(w, http.StatusConflict, "折扣权益已被使用，请刷新后重试")
			return
		}
	}
	if price.Coupon != nil {
		usageID, err := s.couponReserve(ctx, tx, price.Coupon.ID, u.ID,
			orderID, kind, price.ListPrice,
			resCouponDiscountOnly(price), price.PaidAmount)
		if err != nil {
			if he, isHE := err.(*httpError); isHE {
				writeDetail(w, he.Status, he.Detail)
				return
			}
			writeInternalError(w, "payment_create_order_coupon_reserve_failed")
			return
		}
		if _, err := tx.Exec(ctx,
			`UPDATE subscription_orders SET coupon_usage_id = $2 WHERE id = $1`,
			orderPK, usageID); err != nil {
			writeInternalError(w, "payment_create_order_update_subscription_orders_coupon_usage_id_failed")
			return
		}
	}
	notifyURL := siteURL + "/api/user/economy/payment/notify"
	returnURL := siteURL + "/wallet?paid=1"
	payURL := buildPayURL(gateway, [][2]string{
		{"pid", pid}, {"type", method}, {"out_trade_no", orderID},
		{"notify_url", notifyURL}, {"return_url", returnURL},
		{"name", payItemName}, {"money", price.PayableAmount},
	}, key)
	if _, err := tx.Exec(ctx,
		`UPDATE subscription_orders SET payment_url = $2 WHERE id = $1`,
		orderPK, payURL); err != nil {
		writeInternalError(w, "payment_create_order_update_subscription_orders_payment_url_failed")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeInternalError(w, "payment_create_order_tx_commit_failed")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("order_id", orderID)
	out.Set("amount", decFloat(price.PayableAmount))
	out.Set("list_price", decFloat(price.ListPrice))
	out.Set("discount_amount", decFloat(price.DiscountAmount))
	out.Set("member_discount_pct", PyNum{Raw: "0"})
	out.Set("member_discount_amount", decFloat(price.MemberDiscountAmount))
	out.Set("coupon_code", price.CouponCode)
	out.Set("exchange_discount_pct", exchangePctOf(price))
	out.Set("line_category", lineCategory)
	out.Set("switch_type", price.SwitchType)
	out.Set("switch_reason", price.SwitchReason)
	out.Set("line_switch", price.LineSwitch)
	out.Set("pay_url", payURL)
	out.Set("message", "订单已创建，正在跳转支付")
	writeJSON(w, http.StatusOK, out)
}

// resCouponDiscountOnly 是 reserve 落账的 discount 口径：仅优惠券
// 部分（总券优惠 − 会员折扣 0）＝ CouponDiscountAmount。
func resCouponDiscountOnly(p *priceResult) string { return p.CouponDiscountAmount }

// exchangePctOf 对齐下单响应 exchange_discount_pct：用了自动折扣
// 权益时为权益 pct，否则 0。
func exchangePctOf(p *priceResult) any {
	if p.Credit != nil && p.Credit.DiscountPct != nil {
		return PyNum{Raw: formatInt64(*p.Credit.DiscountPct)}
	}
	return PyNum{Raw: "0"}
}

// ---------- 支付回调 ----------

// collectNotifyParams 对齐 payment_notify / topup_notify 的 raw
// 收集：query 参数 + POST form 覆盖（仅 str 值）。
func collectNotifyParams(r *http.Request) map[string]string {
	raw := map[string]string{}
	for k, vs := range r.URL.Query() {
		if len(vs) > 0 {
			raw[k] = vs[0]
		}
	}
	if r.Method == http.MethodPost {
		if err := r.ParseForm(); err == nil {
			for k, vs := range r.PostForm {
				if len(vs) > 0 {
					raw[k] = vs[0]
				}
			}
		}
	}
	return raw
}

func writePlain(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(text))
}

// hPaymentNotify GET+POST /api/user/economy/payment/notify
func (s *Server) hPaymentNotify(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	raw := collectNotifyParams(r)
	orderID := safeOrderID(raw["out_trade_no"])
	s.paymentLog(ctx, slog.LevelInfo, "订阅支付回调到达",
		"order_id", orderID, "trade_status", raw["trade_status"])
	_, _, key, _ := s.payConfig(ctx)
	if key == "" {
		s.paymentLog(ctx, slog.LevelError, "订阅支付回调拒绝：支付未配置",
			"order_id", orderID)
		writePlain(w, "fail")
		return
	}
	if !yipayVerify(raw, key) {
		s.paymentLog(ctx, slog.LevelWarn, "订阅支付回调验签失败",
			"order_id", orderID)
		writePlain(w, "fail")
		return
	}
	tradeStatus := raw["trade_status"]
	if tradeStatus != "TRADE_SUCCESS" && tradeStatus != "TRADE_FINISHED" {
		s.paymentLog(ctx, slog.LevelInfo, "订阅支付回调非成功状态，忽略",
			"order_id", orderID, "trade_status", tradeStatus)
		writePlain(w, "success")
		return
	}
	outTradeNo := raw["out_trade_no"]
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.paymentLog(ctx, slog.LevelError, "订阅支付回调开事务失败",
			"order_id", orderID, "error", err)
		writePlain(w, "fail")
		return
	}
	defer tx.Rollback(ctx)
	order, err := s.subOrderByOrderID(ctx, tx, outTradeNo)
	if err != nil {
		s.paymentLog(ctx, slog.LevelError, "订阅支付回调订单查询失败",
			"order_id", orderID, "error", err)
		writePlain(w, "fail")
		return
	}
	if order == nil {
		s.paymentLog(ctx, slog.LevelWarn, "订阅支付回调订单不存在",
			"order_id", orderID)
		writePlain(w, "fail")
		return
	}
	if mismatch := amountMismatch(order, raw); mismatch != "" {
		s.paymentLog(ctx, slog.LevelError, "订阅支付回调金额校验拒绝",
			"order_id", order.OrderID, "user_id", order.UserID, "reason", mismatch)
		writePlain(w, "fail")
		return
	}
	pending, ferr := s.fulfillOrder(ctx, tx, order)
	if ferr != nil {
		// 履约内各阶段已记 Error，此处记回调终局便于按订单串联。
		s.paymentLog(ctx, slog.LevelError, "订阅支付回调履约失败",
			"order_id", order.OrderID, "user_id", order.UserID, "error", ferr)
		writePlain(w, "fail")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.paymentLog(ctx, slog.LevelError, "订阅支付回调提交失败",
			"order_id", order.OrderID, "user_id", order.UserID, "error", err)
		writePlain(w, "fail")
		return
	}
	s.paymentLog(ctx, slog.LevelInfo, "订阅支付回调履约完成",
		"order_id", order.OrderID, "user_id", order.UserID,
		"notifications", len(pending))
	s.sendFulfillNotifications(ctx, pending)
	writePlain(w, "success")
}

// hPaymentReturn GET /api/user/economy/payment/return
func (s *Server) hPaymentReturn(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	orderID := r.URL.Query().Get("out_trade_no")
	out := newPyObj()
	out.Set("success", true)
	out.Set("order_id", orderID)
	out.Set("redirect", "/wallet?order="+orderID)
	writeJSON(w, http.StatusOK, out)
}
