package biz

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yunhaiadmin/aetrix-go/internal/notify"
)

// 本文件是第 6 步 S7 的管理端钱面：钱包调账、订单关单 / 退款 /
// 补单、返利欠账重试 / 豁免 / 结算、套餐 CRUD、管理员直发与延期。
// 写账一律走 econ_ledger.go 的 walletApply 家族，履约走
// econ_pay.go 的 fulfillOrder（横切只许一套）。

// quantizeHalfEven 是 Decimal 上下文默认舍入（ROUND_HALF_EVEN）。
func quantizeHalfEven(r *big.Rat, places int) *big.Rat {
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(places)), nil)
	num := new(big.Int).Mul(r.Num(), scale)
	den := r.Denom()
	q, rem := new(big.Int).QuoRem(num, den, new(big.Int))
	twice := new(big.Int).Lsh(new(big.Int).Abs(rem), 1)
	cmp := twice.Cmp(den)
	sign := int64(r.Sign())
	if cmp > 0 || (cmp == 0 && q.Bit(0) == 1) {
		q.Add(q, big.NewInt(sign))
	}
	return new(big.Rat).SetFrac(q, scale)
}

// decFormat2HalfEven 对齐 f"{Decimal(text):.2f}" 的格式化舍入。
func decFormat2HalfEven(text string) string {
	r, ok := ratParse(text)
	if !ok || r == nil {
		return text
	}
	return ratFormat(quantizeHalfEven(r, 2), 2)
}

// pyRepr 复用 econ_admin.go 的既有实现。

func pyTypeName(v any) string {
	switch v.(type) {
	case nil:
		return "NoneType"
	case bool:
		return "bool"
	case string:
		return "str"
	case PyNum:
		if strings.ContainsAny(v.(PyNum).Raw, ".eE") {
			return "float"
		}
		return "int"
	case *PyObj:
		return "dict"
	case []any:
		return "list"
	}
	return "object"
}

// validateEntitlementsStrict 对齐 entitlements.validate_entitlements：
// 非法即返回错误文案（调用方转 400）。
func validateEntitlementsStrict(raw any) (map[string]any, string) {
	if raw == nil {
		return map[string]any{}, ""
	}
	obj, isObj := raw.(*PyObj)
	if !isObj {
		return nil, fmt.Sprintf("entitlements 必须是对象（键值对），收到 %s", pyTypeName(raw))
	}
	keys := make([]string, 0, len(entitlementSpecs))
	for k := range entitlementSpecs {
		keys = append(keys, k)
	}
	// sorted(ENTITLEMENT_SPECS)
	for i := 0; i < len(keys); i++ {
		for j := i + 1; j < len(keys); j++ {
			if keys[j] < keys[i] {
				keys[i], keys[j] = keys[j], keys[i]
			}
		}
	}
	out := map[string]any{}
	for _, key := range obj.Keys {
		spec, known := entitlementSpecs[key]
		if !known {
			return nil, fmt.Sprintf("未知权益键: %s（已登记: %s）",
				key, strings.Join(keys, ", "))
		}
		value := obj.Vals[key]
		if spec.typ == "str" {
			str, isStr := value.(string)
			if !isStr || strings.TrimSpace(str) == "" {
				return nil, fmt.Sprintf("权益 %s 的值必须是非空字符串，收到 %s",
					key, pyRepr(value))
			}
			trimmed := strings.TrimSpace(str)
			if len([]rune(trimmed)) > spec.maxLen {
				return nil, fmt.Sprintf("权益 %s 的值过长（≤%d 字）", key, spec.maxLen)
			}
			out[key] = trimmed
			continue
		}
		num, isNum := value.(PyNum)
		if !isNum || strings.ContainsAny(num.Raw, ".eE") {
			return nil, fmt.Sprintf("权益 %s 的值必须是整数，收到 %s",
				key, pyRepr(value))
		}
		n, ok := num.Int64()
		if !ok {
			return nil, fmt.Sprintf("权益 %s 的值必须是整数，收到 %s",
				key, pyRepr(value))
		}
		if n < spec.min || n > spec.max {
			return nil, fmt.Sprintf("权益 %s 的值 %d 超出允许区间 %d–%d",
				key, n, spec.min, spec.max)
		}
		out[key] = n
	}
	return out, ""
}

// entitlementsJSON 把校验后的权益 map 编成落库 JSON 文本（空 → nil）。
func entitlementsJSON(m map[string]any) *string {
	if len(m) == 0 {
		return nil
	}
	obj := newPyObj()
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	for i := 0; i < len(keys); i++ {
		for j := i + 1; j < len(keys); j++ {
			if keys[j] < keys[i] {
				keys[i], keys[j] = keys[j], keys[i]
			}
		}
	}
	for _, k := range keys {
		obj.Set(k, m[k])
	}
	raw, err := json.Marshal(obj)
	if err != nil {
		return nil
	}
	text := string(raw)
	return &text
}

// ---------- 钱包调账 ----------

// hAdminWalletAdjust POST /api/admin/economy/wallet/adjust
func (s *Server) hAdminWalletAdjust(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		{name: "user_id", kind: kindInt},
		strField("amount", 1, 32),
		strField("reason", 1, 255),
	})
	if !ok {
		return
	}
	userID, _ := fields["user_id"].(int64)
	if s.fullUserByIDOpt(ctx, userID) == nil {
		writeDetail(w, http.StatusNotFound, "用户不存在")
		return
	}
	amountRaw, _ := fields["amount"].(string)
	amountRat, parseOK := ratParse(strings.TrimSpace(amountRaw))
	if !parseOK || amountRat == nil {
		writeDetail(w, http.StatusBadRequest, "金额格式不正确")
		return
	}
	amountText := ratFormat(amountRat, 10)
	reason, _ := fields["reason"].(string)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer tx.Rollback(ctx)
	entry, _, aerr := s.walletAdminAdjust(ctx, tx, userID, amountText, reason, admin.ID)
	if aerr != nil {
		if we, isWE := aerr.(*walletErr); isWE {
			writeDetail(w, http.StatusBadRequest, we.msg)
			return
		}
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	amountFmt := decFormat2HalfEven(amountText)
	s.auditSync(ctx, admin.ID, "wallet_adjust", "web_user", &userID,
		map[string]any{"amount": amountFmt, "reason": strings.TrimSpace(reason),
			"balance_after": decMoney2(entry.BalanceAfter)}, clientIP(r))
	out := newPyObj()
	out.Set("ok", true)
	out.Set("user_id", userID)
	out.Set("amount", amountFmt)
	out.Set("balance", decMoney2(entry.BalanceAfter))
	out.Set("ledger_id", entry.ID)
	writeJSON(w, http.StatusOK, out)
}

// ---------- 订单关单 / 退款 / 补单 ----------

// restoreDiscountCredit 对齐 orders_admin._restore_discount_credit。
func (s *Server) restoreDiscountCredit(ctx context.Context, tx pgx.Tx, orderID string) (bool, error) {
	tag, err := tx.Exec(ctx,
		`UPDATE exchange_discount_credits SET status = 'unused',
		 used_order_id = NULL
		 WHERE used_order_id = $1 AND status = 'used'`, orderID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// hAdminOrderClose POST /api/admin/economy/orders/{order_id}/close
func (s *Server) hAdminOrderClose(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	orderID := params["order_id"]
	order, err := s.subOrderByOrderID(ctx, s.pool, orderID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if order == nil {
		writeDetail(w, http.StatusNotFound, "订单不存在")
		return
	}
	if order.Status != "pending" {
		writeDetail(w, http.StatusBadRequest,
			fmt.Sprintf("只有待支付订单可以关闭（当前状态：%s）；已支付订单请用退款。",
				order.Status))
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer tx.Rollback(ctx)
	now := shanghaiNowNaive()
	tag, err := tx.Exec(ctx,
		`UPDATE subscription_orders SET status = 'closed', closed_at = $2
		 WHERE id = $1 AND status = 'pending'`, order.ID, now)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if tag.RowsAffected() == 0 {
		writeDetail(w, http.StatusConflict,
			"订单状态已变化（可能已被支付或处理），请刷新后重试")
		return
	}
	if err := s.couponRelease(ctx, tx, order.CouponUsageID); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if _, err := s.restoreDiscountCredit(ctx, tx, orderID); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	s.auditSync(ctx, admin.ID, "economy_close_order", "order", nil,
		map[string]any{"order_id": orderID, "kind": "subscription"}, clientIP(r))
	out := newPyObj()
	out.Set("success", true)
	out.Set("order_id", orderID)
	out.Set("kind", "subscription")
	out.Set("status", "closed")
	writeJSON(w, http.StatusOK, out)
}

// rollbackSubscription 对齐 orders_admin._rollback_subscription。
// 返回 (sub, days, cancelled)。
func (s *Server) rollbackSubscription(ctx context.Context, tx pgx.Tx,
	order *subOrderRow, now time.Time) (*subRow, int64, bool, error) {
	days := int64PtrVal(order.DaysGranted)
	var plan *planRow
	if order.PlanID != 0 {
		plan, _ = s.planByIDQ(ctx, tx, order.PlanID)
	}
	if days <= 0 && plan != nil {
		days = int64PtrVal(plan.DurationDays)
	}
	var sub *subRow
	if order.SubscriptionID != nil {
		sub, _ = s.subByIDQ(ctx, tx, *order.SubscriptionID)
	}
	if sub == nil {
		var realmPtr *int64
		if plan != nil {
			realmPtr = plan.RealmID
		}
		q := `SELECT ` + subCols + ` FROM user_subscriptions
		 WHERE user_id = $1 AND end_date > $2`
		args := []any{order.UserID, now}
		if realmPtr != nil {
			q += ` AND realm_id = $3`
			args = append(args, *realmPtr)
		}
		q += ` ORDER BY end_date DESC LIMIT 1`
		row := tx.QueryRow(ctx, q, args...)
		found, err := scanSub(row)
		if err != nil && err != pgx.ErrNoRows {
			return nil, 0, false, err
		}
		if err == nil {
			sub = found
		}
	}
	if sub == nil || days <= 0 || sub.EndDate == nil {
		return sub, 0, false, nil
	}
	newEnd := sub.EndDate.AddDate(0, 0, -int(days))
	cancelled := false
	newStatus := sub.Status
	if !newEnd.After(now) {
		newStatus = "cancelled"
		cancelled = true
	}
	if _, err := tx.Exec(ctx,
		`UPDATE user_subscriptions SET end_date = $2, status = $3,
		 updated_at = $4 WHERE id = $1`,
		sub.ID, newEnd, newStatus, now); err != nil {
		return nil, 0, false, err
	}
	sub.EndDate = &newEnd
	sub.Status = newStatus
	return sub, days, cancelled, nil
}

// reverseRebateForOrder 对齐 orders_admin._reverse_rebate。
// 返回 (reversedText, owed, error)；钱包拒绝（walletErr）转 owed。
func (s *Server) reverseRebateForOrder(ctx context.Context, tx pgx.Tx,
	orderID string, allowNegative bool) (string, bool, error) {
	accrual, err := s.accrualBySource(ctx, tx, rebateSourceSubscription, orderID)
	if err != nil {
		return "0", false, err
	}
	if accrual == nil || accrual.Status != "credited" {
		return "0", false, nil
	}
	inviter := s.fullUserByIDOpt(ctx, accrual.InviterID)
	if inviter == nil {
		// 邀请人行不存在（此处走池查询近似行存在性判定）。
		return "0", false, nil
	}
	note := fmt.Sprintf("订单退款撤回返利（订单 %s）", orderID)
	ref := fmt.Sprintf("rebate:%s", orderID)
	idem := fmt.Sprintf("rebate-reversal:%s", orderID)
	_, _, derr := s.walletDebitFull(ctx, tx, accrual.InviterID,
		accrual.RebateAmount, "rebate_reversal", &ref, &note, nil, idem,
		allowNegative)
	if derr != nil {
		if _, isWE := derr.(*walletErr); isWE {
			if _, uerr := tx.Exec(ctx,
				`UPDATE invite_rebate_accruals SET reversal_owed = true
				 WHERE id = $1`, accrual.ID); uerr != nil {
				return "0", false, uerr
			}
			return "0", true, nil
		}
		return "0", false, derr
	}
	now := shanghaiNowNaive()
	if _, err := tx.Exec(ctx,
		`UPDATE invite_rebate_accruals SET status = 'reversed',
		 reversal_owed = false, reversed_at = $2 WHERE id = $1`,
		accrual.ID, now); err != nil {
		return "0", false, err
	}
	return accrual.RebateAmount, false, nil
}

// hAdminOrderRefund POST /api/admin/economy/orders/{order_id}/refund
func (s *Server) hAdminOrderRefund(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	orderID := params["order_id"]
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		defStrField("reason", "", 0, -1),
		boolField("revoke_entitlement", true),
		boolField("allow_negative", false),
		boolField("reverse_rebate", true),
	})
	if !ok {
		return
	}
	reason, _ := fields["reason"].(string)
	revoke, _ := fields["revoke_entitlement"].(bool)
	allowNeg, _ := fields["allow_negative"].(bool)
	reverseRebate, _ := fields["reverse_rebate"].(bool)

	order, err := s.subOrderByOrderID(ctx, s.pool, orderID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if order == nil {
		writeDetail(w, http.StatusNotFound, "订单不存在")
		return
	}
	if order.Status == "refunded" {
		writeDetail(w, http.StatusBadRequest, "该订单已经退款，不能重复退款")
		return
	}
	if order.Status != "paid" {
		writeDetail(w, http.StatusBadRequest,
			fmt.Sprintf("只有已支付订单可以退款（当前状态：%s）；未支付订单请用关闭。",
				order.Status))
		return
	}
	if s.fullUserByIDOpt(ctx, order.UserID) == nil {
		writeDetail(w, http.StatusNotFound, "订单用户不存在")
		return
	}
	baseResult := func() *PyObj {
		out := newPyObj()
		out.Set("success", true)
		out.Set("order_id", orderID)
		out.Set("kind", "subscription")
		out.Set("status", "refunded")
		out.Set("revoked_points", int64(0))
		out.Set("revoked_days", int64(0))
		out.Set("revoked_xp", int64(0))
		out.Set("rebate_reversed", PyNum{Raw: "0"})
		out.Set("rebate_reversal_failed", false)
		out.Set("cancelled", false)
		out.Set("coupon_released", false)
		return out
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer tx.Rollback(ctx)
	now := shanghaiNowNaive()
	tag, err := tx.Exec(ctx,
		`UPDATE subscription_orders SET status = 'refunded', refunded_at = $2
		 WHERE id = $1 AND status = 'paid'`, order.ID, now)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if tag.RowsAffected() == 0 {
		out := baseResult()
		out.Set("already_processed", true)
		out.Set("message", "该订单已处理（并发退款只有一次生效）")
		writeJSON(w, http.StatusOK, out)
		return
	}
	result := baseResult()
	if revoke {
		sub, days, cancelled, rerr := s.rollbackSubscription(ctx, tx, order, now)
		if rerr != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		result.Set("revoked_days", days)
		result.Set("cancelled", cancelled)
		if sub != nil && days > 0 {
			result.Set("subscription_end", pyISOPtr(sub.EndDate))
		}
		if reverseRebate {
			reversed, owed, rerr := s.reverseRebateForOrder(ctx, tx, orderID, allowNeg)
			if rerr != nil {
				writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
				return
			}
			if reversed != "0" {
				result.Set("rebate_reversed", decFloat(reversed))
			}
			result.Set("rebate_reversal_failed", owed)
		}
	}
	result.Set("refund_to_wallet", false)
	result.Set("refund_amount", "0.00")
	cfg := s.walletConfig(ctx, tx)
	if cfg.RefundToBalance {
		refundMoney := decMoney2(order.Amount)
		if r, _ := ratParse(refundMoney); r != nil && r.Sign() > 0 {
			ref := fmt.Sprintf("refund:%s", orderID)
			note := fmt.Sprintf("订单退款（订单 %s）", orderID)
			entry, _, cerr := s.walletCreditFull(ctx, tx, order.UserID,
				refundMoney, "refund", &ref, &note, nil, ref)
			if cerr != nil {
				if we, isWE := cerr.(*walletErr); isWE {
					writeDetail(w, http.StatusInternalServerError,
						fmt.Sprintf("退款入账钱包失败，请稍后重试（%s）", we.msg))
					return
				}
				writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
				return
			}
			result.Set("refund_to_wallet", true)
			result.Set("refund_amount", refundMoney)
			result.Set("wallet_balance_after", decMoney2(entry.BalanceAfter))
		}
	}
	refundReason := truncateRunes(strings.TrimSpace(reason), 255)
	var reasonPtr *string
	if refundReason != "" {
		reasonPtr = &refundReason
	} else {
		empty := ""
		reasonPtr = &empty
	}
	if _, err := tx.Exec(ctx,
		`UPDATE subscription_orders SET refund_reason = $2 WHERE id = $1`,
		order.ID, reasonPtr); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if err := s.couponRelease(ctx, tx, order.CouponUsageID); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	result.Set("coupon_released", order.CouponUsageID != nil)
	restored, err := s.restoreDiscountCredit(ctx, tx, orderID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	result.Set("credit_restored", restored)
	if err := tx.Commit(ctx); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	revokedDays, _ := result.Get("revoked_days")
	rebateReversedVal, _ := result.Get("rebate_reversed")
	rebateReversedStr := "0"
	if n, isNum := rebateReversedVal.(PyNum); isNum {
		rebateReversedStr = n.Raw
	} else if f, isFloat := rebateReversedVal.(float64); isFloat {
		rebateReversedStr = decMoney2(strconv.FormatFloat(f, 'f', -1, 64))
	}
	refundToWallet, _ := result.Get("refund_to_wallet")
	refundAmount, _ := result.Get("refund_amount")
	couponReleased, _ := result.Get("coupon_released")
	s.auditSync(ctx, admin.ID, "economy_refund_order", "order", nil,
		map[string]any{
			"order_id": orderID, "kind": "subscription",
			"reason":           refundReason,
			"revoked_points":   int64(0),
			"revoked_days":     revokedDays,
			"revoked_xp":       int64(0),
			"rebate_reversed":  rebateReversedStr,
			"refund_to_wallet": refundToWallet,
			"refund_amount":    refundAmount,
			"coupon_released":  couponReleased,
			"allow_negative":   allowNeg,
		}, clientIP(r))
	// 退款通知（提交后发）。
	bits := []string{}
	if d, isInt := revokedDays.(int64); isInt && d > 0 {
		bits = append(bits, fmt.Sprintf("已回滚 %d 天会员", d))
	}
	if refundToWallet == true {
		if amt, isStr := refundAmount.(string); isStr {
			bits = append(bits, fmt.Sprintf("已退回钱包 $%s", amt))
		}
	}
	if failed, _ := result.Get("rebate_reversal_failed"); failed == true {
		bits = append(bits, "邀请返利未能撤回（邀请人余额不足，已挂欠账）")
	}
	content := fmt.Sprintf("订单 %s 已退款。", orderID)
	if len(bits) > 0 {
		content += strings.Join(bits, "；") + "。"
	}
	if refundReason != "" {
		content += fmt.Sprintf("\n原因：%s", refundReason)
	}
	s.notify.NotifyAdminEventQuiet(ctx, notify.EventOrderRefunded,
		fmt.Sprintf("refund order_id=%s", orderID), order.UserID,
		"↩️ 订单已退款", content, notify.AdminEventOptions{})
	writeJSON(w, http.StatusOK, result)
}

// hAdminOrderMarkPaid POST /api/admin/economy/orders/{order_id}/mark-paid
func (s *Server) hAdminOrderMarkPaid(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	orderID := params["order_id"]
	order, err := s.subOrderByOrderID(ctx, s.pool, orderID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if order == nil {
		writeDetail(w, http.StatusNotFound, "订单不存在")
		return
	}
	if order.Status == "paid" {
		writeDetail(w, http.StatusBadRequest, "订单已是已支付状态")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer tx.Rollback(ctx)
	pending, ferr := s.fulfillOrder(ctx, tx, order)
	if ferr != nil {
		if fe, isFE := ferr.(*fulfillmentError); isFE {
			writeDetail(w, http.StatusBadRequest, fmt.Sprintf("履约失败：%s", fe.msg))
			return
		}
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	s.auditSync(ctx, admin.ID, "economy_mark_order_paid", "order", nil,
		map[string]any{"order_id": orderID}, clientIP(r))
	if len(pending) == 0 {
		out := newPyObj()
		out.Set("success", true)
		out.Set("already_processed", true)
		out.Set("message", "订单已被处理（并发补单只有一次生效）")
		writeJSON(w, http.StatusOK, out)
		return
	}
	s.sendFulfillNotifications(ctx, pending)
	out := newPyObj()
	out.Set("success", true)
	out.Set("message", "订单已标记支付并发货")
	writeJSON(w, http.StatusOK, out)
}

var _ = pgx.ErrNoRows

// ---------- 返利欠账重试 / 豁免 / 结算 ----------

// claimOwedAccrual 认领一条 owed 计提行（FOR UPDATE）。
func (s *Server) claimOwedAccrual(ctx context.Context, tx pgx.Tx, accrualID int64) (*accrualRow, error) {
	row := tx.QueryRow(ctx,
		`SELECT `+accrualCols+` FROM invite_rebate_accruals
		 WHERE id = $1 AND reversal_owed = true FOR UPDATE`, accrualID)
	a, err := scanAccrual(row)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return a, nil
}

// hAdminRebateRetry POST /api/admin/economy/wallet/rebate-reversals/{accrual_id}/retry
func (s *Server) hAdminRebateRetry(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	accrualID, err := strconv.ParseInt(params["accrual_id"], 10, 64)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "欠账不存在或已处理")
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		boolField("allow_negative", false),
	})
	if !ok {
		return
	}
	allowNeg, _ := fields["allow_negative"].(bool)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer tx.Rollback(ctx)
	accrual, err := s.claimOwedAccrual(ctx, tx, accrualID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if accrual == nil {
		writeDetail(w, http.StatusNotFound, "欠账不存在或已处理")
		return
	}
	sourceRef := strPtrVal(accrual.SourceRef)
	note := fmt.Sprintf("欠账重试撤回返利（订单 %s）", sourceRef)
	ref := fmt.Sprintf("rebate:%s", sourceRef)
	idem := fmt.Sprintf("rebate-reversal:%s", sourceRef)
	_, _, derr := s.walletDebitFull(ctx, tx, accrual.InviterID,
		accrual.RebateAmount, "rebate_reversal", &ref, &note, nil, idem, allowNeg)
	if derr != nil {
		if we, isWE := derr.(*walletErr); isWE {
			tx.Rollback(ctx)
			out := newPyObj()
			out.Set("success", false)
			out.Set("accrual_id", accrualID)
			out.Set("status", "owed")
			out.Set("reason", we.msg)
			writeJSON(w, http.StatusOK, out)
			return
		}
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	now := shanghaiNowNaive()
	if _, err := tx.Exec(ctx,
		`UPDATE invite_rebate_accruals SET status = 'reversed',
		 reversal_owed = false, reversed_at = $2 WHERE id = $1`,
		accrualID, now); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	s.auditSync(ctx, admin.ID, "wallet_retry_rebate_reversal",
		"invite_rebate_accrual", &accrualID,
		map[string]any{"status": "reversed",
			"amount":         decMoney2(accrual.RebateAmount),
			"allow_negative": allowNeg}, clientIP(r))
	out := newPyObj()
	out.Set("success", true)
	out.Set("accrual_id", accrualID)
	out.Set("status", "reversed")
	out.Set("reversed_amount", decMoney2(accrual.RebateAmount))
	writeJSON(w, http.StatusOK, out)
}

// hAdminRebateWaive POST /api/admin/economy/wallet/rebate-reversals/{accrual_id}/waive
func (s *Server) hAdminRebateWaive(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	accrualID, err := strconv.ParseInt(params["accrual_id"], 10, 64)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "欠账不存在或已处理")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer tx.Rollback(ctx)
	accrual, err := s.claimOwedAccrual(ctx, tx, accrualID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if accrual == nil {
		writeDetail(w, http.StatusNotFound, "欠账不存在或已处理")
		return
	}
	if _, err := tx.Exec(ctx,
		`UPDATE invite_rebate_accruals SET reversal_owed = false WHERE id = $1`,
		accrualID); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	s.auditSync(ctx, admin.ID, "wallet_waive_rebate_reversal",
		"invite_rebate_accrual", &accrualID,
		map[string]any{"status": "waived",
			"amount": decMoney2(accrual.RebateAmount)}, clientIP(r))
	out := newPyObj()
	out.Set("success", true)
	out.Set("accrual_id", accrualID)
	out.Set("status", "waived")
	writeJSON(w, http.StatusOK, out)
}

// hAdminRebatesSettle POST /api/admin/invite/rebates/settle
func (s *Server) hAdminRebatesSettle(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer tx.Rollback(ctx)
	settled, err := s.settlePendingRebates(ctx, tx, 200)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	s.auditSync(ctx, admin.ID, "invite_rebate_settle", "invite_rebate", nil,
		map[string]any{"settled": settled}, clientIP(r))
	var remaining int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM invite_rebate_accruals WHERE status = 'pending'`).Scan(&remaining); err != nil {
		s.log.Warn("rebate pending remaining read failed", "error", err)
	}
	out := newPyObj()
	out.Set("settled", settled)
	out.Set("pending_remaining", remaining)
	writeJSON(w, http.StatusOK, out)
}

// ---------- 套餐 CRUD ----------

type planUpsertInput struct {
	Name         string
	Description  *string
	Price        string // Decimal(str(float)) 文本
	DurationDays int64
	Features     any // 原始 JSON 值（nil = 未传/ null）
	IsActive     bool
	IsPopular    bool
	SortOrder    int64
	RealmID      *int64
	Entitlements any
}

func parsePlanUpsert(w http.ResponseWriter, r *http.Request) (*planUpsertInput, bool) {
	body, ok := parseModelBody(w, r)
	if !ok {
		return nil, false
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		strField("name", 1, 100),
		optStrField("description", -1),
		{name: "price", kind: kindAny},
		{name: "duration_days", kind: kindInt},
		{name: "features", kind: kindAny, optional: true},
		boolField("is_active", true),
		boolField("is_popular", false),
		intField("sort_order", 0, true),
		{name: "realm_id", kind: kindInt, optional: true},
		{name: "entitlements", kind: kindAny, optional: true},
	})
	if !ok {
		return nil, false
	}
	priceVal := fields["price"]
	priceNum, isNum := priceVal.(PyNum)
	if !isNum {
		writeFieldErrors(w, []fieldError{{loc: []any{"body", "price"},
			msg: "Input should be a valid number", typ: "float_parsing"}})
		return nil, false
	}
	priceRat, parseOK := ratParse(priceNum.Raw)
	if !parseOK || priceRat == nil || priceRat.Sign() < 0 {
		writeFieldErrors(w, []fieldError{{loc: []any{"body", "price"},
			msg: "Input should be greater than or equal to 0",
			typ: "greater_than_equal"}})
		return nil, false
	}
	// Decimal(str(float))：float 的最短 repr 文本。
	priceText := strconv.FormatFloat(pyNumFloat(priceNum), 'g', -1, 64)
	if !strings.ContainsAny(priceText, ".eE") {
		// 整数形态保持 "13" 而非 "13.0"（Decimal(str(13.0)) = "13.0"，
		// 落库 numeric 后 ::text 归一为 "13"，对拍以数值比对为准）
	}
	days, _ := fields["duration_days"].(int64)
	if days < 1 || days > 3650 {
		typ := "greater_than_equal"
		msg := "Input should be greater than or equal to 1"
		if days > 3650 {
			typ = "less_than_equal"
			msg = "Input should be less than or equal to 3650"
		}
		writeFieldErrors(w, []fieldError{{loc: []any{"body", "duration_days"},
			msg: msg, typ: typ}})
		return nil, false
	}
	in := &planUpsertInput{}
	in.Name, _ = fields["name"].(string)
	if v, present := fields["description"]; present && v != nil {
		d, _ := v.(string)
		in.Description = &d
	}
	in.Price = priceText
	in.DurationDays = days
	if v, present := body.Vals["features"]; present {
		in.Features = v
	}
	in.IsActive, _ = fields["is_active"].(bool)
	in.IsPopular, _ = fields["is_popular"].(bool)
	in.SortOrder, _ = fields["sort_order"].(int64)
	if v, present := fields["realm_id"]; present && v != nil {
		rid, _ := v.(int64)
		in.RealmID = &rid
	}
	if v, present := body.Vals["entitlements"]; present {
		in.Entitlements = v
	}
	return in, true
}

// featuresJSON 把 features 原始值编为落库 JSON（nil → nil）。
func featuresJSON(v any) *string {
	if v == nil {
		return nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	text := string(raw)
	return &text
}

// hAdminPlanCreate POST /api/admin/economy/plans
func (s *Server) hAdminPlanCreate(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	in, ok := parsePlanUpsert(w, r)
	if !ok {
		return
	}
	var realmID int64
	if in.RealmID != nil {
		realmID = *in.RealmID
	} else {
		realmID = activeRealmIDOrZero(ctx, s)
	}
	if realm, _ := s.realmByID(ctx, s.pool, realmID); realm == nil {
		writeDetail(w, http.StatusBadRequest, fmt.Sprintf("服不存在: #%d", realmID))
		return
	}
	ent, errMsg := validateEntitlementsStrict(in.Entitlements)
	if errMsg != "" {
		writeDetail(w, http.StatusBadRequest, errMsg)
		return
	}
	now := shanghaiNowNaive()
	var planID int64
	err := s.pool.QueryRow(ctx,
		`INSERT INTO subscription_plans
		 (name, description, price, duration_days, features, is_active,
		  is_popular, sort_order, realm_id, entitlements, created_at,
		  updated_at)
		 VALUES ($1, $2, $3::numeric, $4, $5::jsonb, $6, $7, $8, $9,
		  $10::jsonb, $11, $11) RETURNING id`,
		in.Name, in.Description, in.Price, in.DurationDays,
		featuresJSON(in.Features), in.IsActive, in.IsPopular, in.SortOrder,
		realmID, entitlementsJSON(ent), now).Scan(&planID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	var entAudit any
	if len(ent) > 0 {
		entAudit = ent
	}
	s.auditSync(ctx, admin.ID, "economy_create_plan", "plan", &planID,
		map[string]any{"name": in.Name, "price": pyNumFloat(PyNum{Raw: in.Price}),
			"realm_id": realmID, "entitlements": entAudit}, clientIP(r))
	out := newPyObj()
	out.Set("success", true)
	out.Set("id", planID)
	writeJSON(w, http.StatusOK, out)
}

// hAdminPlanUpdate PUT /api/admin/economy/plans/{plan_id}
func (s *Server) hAdminPlanUpdate(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	planID, err := strconv.ParseInt(params["plan_id"], 10, 64)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "套餐不存在")
		return
	}
	plan, err := s.planByIDQ(ctx, s.pool, planID)
	if err != nil || plan == nil {
		writeDetail(w, http.StatusNotFound, "套餐不存在")
		return
	}
	in, ok := parsePlanUpsert(w, r)
	if !ok {
		return
	}
	ent, errMsg := validateEntitlementsStrict(in.Entitlements)
	if errMsg != "" {
		writeDetail(w, http.StatusBadRequest, errMsg)
		return
	}
	realmID := plan.RealmID
	if in.RealmID != nil {
		if realm, _ := s.realmByID(ctx, s.pool, *in.RealmID); realm == nil {
			writeDetail(w, http.StatusBadRequest,
				fmt.Sprintf("服不存在: #%d", *in.RealmID))
			return
		}
		realmID = in.RealmID
	} else if realmID == nil {
		active := activeRealmIDOrZero(ctx, s)
		realmID = &active
	}
	now := shanghaiNowNaive()
	_, err = s.pool.Exec(ctx,
		`UPDATE subscription_plans SET name = $2, description = $3,
		 price = $4::numeric, duration_days = $5, features = $6::jsonb,
		 entitlements = $7::jsonb, is_active = $8, is_popular = $9,
		 sort_order = $10, realm_id = $11, updated_at = $12 WHERE id = $1`,
		planID, in.Name, in.Description, in.Price, in.DurationDays,
		featuresJSON(in.Features), entitlementsJSON(ent), in.IsActive,
		in.IsPopular, in.SortOrder, realmID, now)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	var entAudit any
	if len(ent) > 0 {
		entAudit = ent
	}
	s.auditSync(ctx, admin.ID, "economy_update_plan", "plan", &planID,
		map[string]any{"entitlements": entAudit}, clientIP(r))
	out := newPyObj()
	out.Set("success", true)
	writeJSON(w, http.StatusOK, out)
}

// hAdminPlanDelete DELETE /api/admin/economy/plans/{plan_id}
func (s *Server) hAdminPlanDelete(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	planID, err := strconv.ParseInt(params["plan_id"], 10, 64)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "套餐不存在")
		return
	}
	plan, err := s.planByIDQ(ctx, s.pool, planID)
	if err != nil || plan == nil {
		writeDetail(w, http.StatusNotFound, "套餐不存在")
		return
	}
	var inUse bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM subscription_orders WHERE plan_id = $1)`,
		planID).Scan(&inUse); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if inUse {
		if _, err := s.pool.Exec(ctx,
			`UPDATE subscription_plans SET is_active = false WHERE id = $1`,
			planID); err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		out := newPyObj()
		out.Set("success", true)
		out.Set("soft_deleted", true)
		out.Set("message", "套餐已有订单引用，已停用而非删除")
		writeJSON(w, http.StatusOK, out)
		return
	}
	if _, err := s.pool.Exec(ctx,
		`DELETE FROM subscription_plans WHERE id = $1`, planID); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	s.auditSync(ctx, admin.ID, "economy_delete_plan", "plan", &planID, nil,
		clientIP(r))
	out := newPyObj()
	out.Set("success", true)
	writeJSON(w, http.StatusOK, out)
}

// ---------- 管理员直发 / 延期 ----------

// hAdminGrantSubscription POST /api/admin/users/{user_id}/subscriptions
func (s *Server) hAdminGrantSubscription(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	userID, err := strconv.ParseInt(params["user_id"], 10, 64)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "用户不存在")
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		{name: "plan_id", kind: kindInt},
		{name: "duration_days", kind: kindInt},
		{name: "realm_id", kind: kindInt, optional: true},
	})
	if !ok {
		return
	}
	user := s.fullUserByIDOpt(ctx, userID)
	if user == nil {
		writeDetail(w, http.StatusNotFound, "用户不存在")
		return
	}
	planID, _ := fields["plan_id"].(int64)
	days, _ := fields["duration_days"].(int64)
	plan, err := s.planByIDQ(ctx, s.pool, planID)
	if err != nil || plan == nil {
		writeDetail(w, http.StatusNotFound, "套餐不存在")
		return
	}
	var realmID int64
	if v, present := fields["realm_id"]; present && v != nil {
		realmID, _ = v.(int64)
	} else if plan.RealmID != nil {
		realmID = *plan.RealmID
	} else {
		realmID = activeRealmIDOrZero(ctx, s)
	}
	if realm, _ := s.realmByID(ctx, s.pool, realmID); realm == nil {
		writeDetail(w, http.StatusBadRequest, fmt.Sprintf("服不存在: #%d", realmID))
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer tx.Rollback(ctx)
	sub, gerr := s.grantSubscription(ctx, tx, userID, plan, days, &realmID)
	if gerr != nil || sub == nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	s.auditSync(ctx, admin.ID, "grant_subscription", "subscription", &sub.ID,
		map[string]any{"user_id": userID, "plan_id": planID,
			"duration_days": days, "realm_id": realmID,
			"source": "admin_grant"}, clientIP(r))
	endText := ""
	if sub.EndDate != nil {
		endText = sub.EndDate.Format("2006-01-02")
	}
	s.notify.NotifyAdminEventQuiet(ctx, notify.EventSubscriptionManual,
		fmt.Sprintf("admin grant user_id=%d", userID), userID,
		"🎉 恭喜获得订阅",
		fmt.Sprintf("管理员已为您开通「%s」订阅，有效期 %d 天\n到期时间：%s",
			plan.Name, days, endText),
		notify.AdminEventOptions{RelatedID: &sub.ID, FromAdminID: &admin.ID})
	out := newPyObj()
	out.Set("success", true)
	out.Set("subscription_id", sub.ID)
	out.Set("message", "订阅授予成功并已通知用户")
	writeJSON(w, http.StatusOK, out)
}

// hAdminExtendSubscription POST /api/admin/subscriptions/{sub_id}/extend
func (s *Server) hAdminExtendSubscription(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	subID, err := strconv.ParseInt(params["sub_id"], 10, 64)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "订阅不存在")
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		{name: "days", kind: kindInt},
	})
	if !ok {
		return
	}
	days, _ := fields["days"].(int64)
	if days < 1 || days > 3650 {
		typ := "greater_than_equal"
		msg := "Input should be greater than or equal to 1"
		if days > 3650 {
			typ = "less_than_equal"
			msg = "Input should be less than or equal to 3650"
		}
		writeFieldErrors(w, []fieldError{{loc: []any{"body", "days"},
			msg: msg, typ: typ}})
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer tx.Rollback(ctx)
	row := tx.QueryRow(ctx,
		`SELECT `+subCols+` FROM user_subscriptions WHERE id = $1 FOR UPDATE`,
		subID)
	sub, err := scanSub(row)
	if err == pgx.ErrNoRows || sub == nil {
		writeDetail(w, http.StatusNotFound, "订阅不存在")
		return
	}
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	now := shanghaiNowNaive()
	base := now
	if sub.EndDate != nil && sub.EndDate.After(now) {
		base = *sub.EndDate
	}
	newEnd := base.AddDate(0, 0, int(days))
	if _, err := tx.Exec(ctx,
		`UPDATE user_subscriptions SET end_date = $2, updated_at = $3
		 WHERE id = $1`, subID, newEnd, now); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM subscription_reminders WHERE subscription_id = $1`,
		subID); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	s.auditSync(ctx, admin.ID, "extend_subscription", "subscription", &subID,
		map[string]any{"days": days}, clientIP(r))
	s.notify.NotifyAdminEventQuiet(ctx, notify.EventSubscriptionExtended,
		fmt.Sprintf("admin extend sub_id=%d", subID), sub.UserID,
		"订阅已延长",
		fmt.Sprintf("您的订阅已延长 %d 天，新到期时间：%s",
			days, newEnd.Format("2006-01-02")),
		notify.AdminEventOptions{RelatedID: &subID, FromAdminID: &admin.ID})
	out := newPyObj()
	out.Set("success", true)
	out.Set("message", "订阅延长成功")
	writeJSON(w, http.StatusOK, out)
}

// activeRealmIDOrZero 是 activeRealmID 的便捷封装（错误时回 0）。
func activeRealmIDOrZero(ctx context.Context, s *Server) int64 {
	id, err := s.activeRealmID(ctx, s.pool)
	if err != nil {
		return 0
	}
	return id
}
