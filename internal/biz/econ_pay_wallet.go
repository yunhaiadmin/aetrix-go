package biz

import (
	"context"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/notify"
)

// 本文件是第 6 步 S7 的钱包侧支付面（api/wallet.py）：充值下单 /
// 充值回调、余额买订阅、钱包兑换码、礼品卡生成。签名与履约走
// econ_pay.go 的唯一实现，钱包写账走 econ_ledger.go 的
// walletApply，卡码核销走 econ_codes.go 的 redeemCode。

// writeDetailCode 输出 {detail, code} 形（WalletError 转 400 口径）。
func writeDetailCode(w http.ResponseWriter, status int, detail, code string) {
	out := newPyObj()
	out.Set("detail", detail)
	out.Set("code", code)
	writeJSON(w, status, out)
}

// writeDetailErrCode 输出 {detail, error_code} 形（核销端点口径）。
func writeDetailErrCode(w http.ResponseWriter, status int, detail, errorCode string) {
	out := newPyObj()
	out.Set("detail", detail)
	if errorCode != "" {
		out.Set("error_code", errorCode)
	}
	writeJSON(w, status, out)
}

// computeTopup 对齐 wallet_topup.compute_topup。
func computeTopup(amountUsdFen int64, rateText string, feePct int64) (int64, int64, int64, error) {
	rate, ok := ratParse(rateText)
	if !ok || rate == nil || rate.Sign() <= 0 {
		return 0, 0, 0, &walletErr{msg: "汇率异常，请稍后再试", code: "bad_rate"}
	}
	usd := new(big.Rat).SetInt64(amountUsdFen)
	base := ratQuantize(new(big.Rat).Mul(usd, rate), 0)
	withFee := new(big.Rat).Mul(usd, rate)
	withFee.Mul(withFee, new(big.Rat).SetFrac64(100+feePct, 100))
	cny := ratQuantize(withFee, 0)
	cnyFen := ratToInt64(cny)
	feeFen := cnyFen - ratToInt64(base)
	return cnyFen, feeFen, amountUsdFen, nil
}

func ratToInt64(r *big.Rat) int64 {
	return new(big.Int).Quo(r.Num(), r.Denom()).Int64()
}

// newTopupOrderNo 对齐 _new_topup_order_no（WT 前缀）。
func newTopupOrderNo() string {
	id := newOrderID()
	return "WT" + id[2:]
}

// hTopupCreate POST /api/user/wallet/topup/orders
func (s *Server) hTopupCreate(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	if full := s.fullUserByIDOpt(ctx, u.ID); full != nil {
		if herr := forbidSubAccount(full); herr != nil {
			writeDetail(w, herr.status, herr.detail)
			return
		}
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		strField("amount_usd", 0, 16),
		defStrField("payment_method", "alipay", 0, -1),
	})
	if !ok {
		return
	}
	method, _ := fields["payment_method"].(string)
	// 法币三路固定；数字货币方式＝管理员在 crypto_pay_options
	// 里启用的「资产.网络」type（配置驱动，代码不写死币种）。
	isCrypto := false
	for _, opt := range s.cryptoPayOptions(ctx) {
		if opt.Type == method {
			isCrypto = true
			break
		}
	}
	if method != "alipay" && method != "wxpay" && method != "qqpay" && !isCrypto {
		writeFieldErrors(w, []fieldError{{loc: []any{"body", "payment_method"},
			msg: "不支持的支付方式",
			typ: "value_error"}})
		return
	}
	if allowed, _ := s.limiter.Check(fmt.Sprintf("wallet_topup_order:%d", u.ID), 10, 60); !allowed {
		writeDetail(w, http.StatusTooManyRequests, "下单过于频繁，请稍后再试")
		return
	}
	if !u.IsActive {
		writeDetail(w, http.StatusForbidden, "账号已被禁用，请联系管理员")
		return
	}
	cfg := s.walletConfig(ctx, s.pool)
	if !cfg.Enabled {
		writeDetail(w, http.StatusForbidden, "钱包功能暂未开启")
		return
	}
	gateway, pid, key, siteURL := s.payConfig(ctx)
	if isCrypto {
		// 数字货币走自建网关（EPUSDT/GM Pay），三键独立配置。
		gateway, pid, key = s.cryptoPayConfig(ctx)
	}
	if gateway == "" || pid == "" || key == "" {
		writeDetail(w, http.StatusServiceUnavailable, "支付通道未配置，请联系管理员")
		return
	}
	if method == "qqpay" &&
		strings.ToLower(strings.TrimSpace(s.ecfg(ctx, "payment_qqpay_enabled", "false"))) != "true" {
		writeDetail(w, http.StatusBadRequest, "QQ 钱包暂未开启，请选择其他支付方式")
		return
	}
	amountRaw, _ := fields["amount_usd"].(string)
	dollars, parseOK := ratParse(strings.TrimSpace(amountRaw))
	if !parseOK || dollars == nil {
		writeDetail(w, http.StatusBadRequest, "金额格式不正确")
		return
	}
	dollarsText := ratFormat(ratQuantize(dollars, 2), 2)
	if ratQuantize(dollars, 2).Cmp(dollars) != 0 {
		writeDetail(w, http.StatusBadRequest, "金额最多保留两位小数")
		return
	}
	amountUsdFen := ratToInt64(new(big.Rat).Mul(dollars, new(big.Rat).SetInt64(100)))
	if amountUsdFen < cfg.MinTopupAmount {
		writeDetail(w, http.StatusBadRequest,
			fmt.Sprintf("单次充值至少 $%s", fenToUSDText(cfg.MinTopupAmount)))
		return
	}
	if cfg.TopupMaxAmount > 0 && amountUsdFen > cfg.TopupMaxAmount {
		if isCrypto {
			writeDetail(w, http.StatusBadRequest,
				fmt.Sprintf("单笔充值不能超过 $%s", fenToUSDText(cfg.TopupMaxAmount)))
			return
		}
		writeDetail(w, http.StatusBadRequest,
			fmt.Sprintf("法币单笔充值不能超过 $%s", fenToUSDText(cfg.TopupMaxAmount)))
		return
	}
	if maxPending := s.maxPendingOrders(ctx); maxPending > 0 {
		var pending int64
		if err := s.pool.QueryRow(ctx,
			`SELECT count(*) FROM wallet_topup_orders
			 WHERE user_id = $1 AND status = 'pending'`, u.ID).Scan(&pending); err != nil {
			// L-066：计数门禁 fail-closed，计数失败不得按 0 放行。
			s.log.Error("biz: pending topup order count failed", "err", err, "user_id", u.ID)
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		if pending >= maxPending {
			writeDetail(w, http.StatusTooManyRequests,
				fmt.Sprintf("待支付订单过多（%d 笔），请先完成或取消后再下单", pending))
			return
		}
	}
	orderNo := newTopupOrderNo()
	var cnyFen, creditFen int64
	var rate, payURL string
	feeSnapshot := cfg.TopupFeePct
	if isCrypto {
		// 数字货币免手续费（2026-12-06 用户亲令）：下单 money
		// 恒为充值美元额（两位小数）——USDT 与美元 1:1；其余
		// 资产由网关按下单时实时价折算并锁定币额，我方不自算
		// 币价。fee 快照记 0、rate 快照记 "1"；amount_cny_fen
		// 列复用作美元应付额快照，notify 按此逐分对账（不按
		// 币额对账）。type 即订单的「资产.网络」配置值，统一
		// 拼装、无币种专属分支；走网关 EPay 兼容面 submit.php，
		// 签名与回调验签共用 yipaySign/yipayVerify 唯一实现，
		// 只是换网关 key。
		cnyFen = amountUsdFen
		creditFen = amountUsdFen
		rate = "1"
		feeSnapshot = 0
		payURL = buildPayURL(gateway, [][2]string{
			{"pid", pid}, {"type", method}, {"out_trade_no", orderNo},
			{"notify_url", siteURL + "/api/user/wallet/topup/notify/crypto"},
			{"return_url", siteURL + "/wallet?topup=1"},
			{"name", "钱包充值"}, {"money", fenToYuanText(cnyFen)},
		}, key)
	} else {
		var err error
		rate, err = s.topupEffectiveRate(ctx, s.pool)
		if err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		var cerr error
		cnyFen, _, creditFen, cerr = computeTopup(amountUsdFen, rate, cfg.TopupFeePct)
		if cerr != nil {
			if we, isWE := cerr.(*walletErr); isWE {
				writeDetailCode(w, http.StatusBadRequest, we.msg, we.code)
				return
			}
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		payURL = buildPayURL(gateway, [][2]string{
			{"pid", pid}, {"type", method}, {"out_trade_no", orderNo},
			{"notify_url", siteURL + "/api/user/wallet/topup/notify"},
			{"return_url", siteURL + "/wallet?topup=1"},
			{"name", "钱包充值"}, {"money", fenToYuanText(cnyFen)},
		}, key)
	}
	cnyText := fenToYuanText(cnyFen)
	now := shanghaiNowNaive()
	_, err := s.pool.Exec(ctx,
		`INSERT INTO wallet_topup_orders
		 (order_no, user_id, amount_usd_fen, amount_cny_fen,
		  credit_usd_fen, rate_snapshot, fee_pct_snapshot,
		  payment_method, status, payment_url, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6::numeric, $7, $8, 'pending', $9, $10)`,
		orderNo, u.ID, amountUsdFen, cnyFen, creditFen, rate,
		feeSnapshot, method, payURL, now)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	out := newPyObj()
	out.Set("ok", true)
	out.Set("order_no", orderNo)
	out.Set("amount_usd", dollarsText)
	out.Set("amount_usd_fen", amountUsdFen)
	out.Set("amount_cny", cnyText)
	out.Set("amount_cny_fen", cnyFen)
	out.Set("credit_usd", fenToYuanText(creditFen))
	out.Set("rate", decNormalizeF(rate))
	out.Set("fee_pct", feeSnapshot)
	out.Set("pay_url", payURL)
	out.Set("message", "订单已创建，正在跳转支付")
	writeJSON(w, http.StatusOK, out)
}

// fenToYuanText 是 fen/100 的两位小数文本（f"{Decimal(fen)/100:.2f}"）。
func fenToYuanText(fen int64) string {
	return ratFormat(new(big.Rat).SetFrac64(fen, 100), 2)
}

// ---------- 充值回调 ----------

type topupOrderRow struct {
	ID            int64
	OrderNo       string
	UserID        int64
	AmountUsdFen  int64
	AmountCnyFen  int64
	CreditUsdFen  int64
	Status        string
	PaymentMethod string
}

func (s *Server) topupOrderByNo(ctx context.Context, q bizcfg.Querier, orderNo string) (*topupOrderRow, error) {
	o := &topupOrderRow{}
	// status 可空口径：指针中转扫，NULL 按空串落值（R7 硬化）。
	var status *string
	var method *string
	err := q.QueryRow(ctx,
		`SELECT id, order_no, user_id, amount_usd_fen, amount_cny_fen,
		 credit_usd_fen, status, payment_method FROM wallet_topup_orders
		 WHERE order_no = $1`, orderNo).Scan(&o.ID, &o.OrderNo, &o.UserID,
		&o.AmountUsdFen, &o.AmountCnyFen, &o.CreditUsdFen, &status, &method)
	if status != nil {
		o.Status = *status
	}
	if method != nil {
		o.PaymentMethod = *method
	}
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return o, nil
}

// hTopupNotify GET+POST /api/user/wallet/topup/notify
func (s *Server) hTopupNotify(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	_, _, key, _ := s.payConfig(r.Context())
	s.topupNotifyHandle(w, r, key, false)
}

// hTopupNotifyCrypto GET+POST /api/user/wallet/topup/notify/crypto：
// 数字货币网关回调入口，验签换网关 key，入账与幂等仍走
// topupNotifyCore（viaCrypto=true 时核心强制订单通道为数字
// 货币，防跨通道回调串单）。
func (s *Server) hTopupNotifyCrypto(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	_, _, key := s.cryptoPayConfig(r.Context())
	s.topupNotifyHandle(w, r, key, true)
}

func (s *Server) topupNotifyHandle(w http.ResponseWriter, r *http.Request, key string, viaCrypto bool) {
	ctx := r.Context()
	raw := collectNotifyParams(r)
	if key == "" {
		writePlain(w, "fail")
		return
	}
	if !yipayVerify(raw, key) {
		writePlain(w, "fail")
		return
	}
	tradeStatus := raw["trade_status"]
	if tradeStatus != "TRADE_SUCCESS" && tradeStatus != "TRADE_FINISHED" {
		writePlain(w, "success")
		return
	}
	reply, pending := s.topupNotifyCore(ctx, raw, viaCrypto)
	s.sendFulfillNotifications(ctx, pending)
	writePlain(w, reply)
}

// topupNotifyCore 对齐 _topup_notify_core（整核失败回 fail）。
// viaCrypto 标记回调入口：订单通道必须与入口一致（数字货币单
// 只能从数字货币入口凭网关 key 验签入账，法币单反之），不
// 一致直接 fail，防跨通道串单。验额口径不变：回调 money 必须
// 与订单快照逐分相等（法币＝amount_cny_fen 的人民币额；数字
// 货币＝同列存的美元应付额快照——下单 money 恒为美元额，
// 网关折算的币额不进对账）。
func (s *Server) topupNotifyCore(ctx context.Context, raw map[string]string, viaCrypto bool) (string, []pendingNotify) {
	outTradeNo := raw["out_trade_no"]
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "fail", nil
	}
	defer tx.Rollback(ctx)
	order, err := s.topupOrderByNo(ctx, tx, outTradeNo)
	if err != nil || order == nil {
		return "fail", nil
	}
	if isCryptoPayMethod(order.PaymentMethod) != viaCrypto {
		return "fail", nil
	}
	expected := fenToYuanText(order.AmountCnyFen)
	if reported := notifyAmount(raw["money"]); reported != nil && *reported != expected {
		return "fail", nil
	}
	if order.Status == "paid" || order.Status == "refunded" || order.Status == "closed" {
		return "success", nil
	}
	now := shanghaiNowNaive()
	tag, err := tx.Exec(ctx,
		`UPDATE wallet_topup_orders SET status = 'paid', paid_at = $2
		 WHERE id = $1 AND status NOT IN ('paid', 'refunded', 'closed')`,
		order.ID, now)
	if err != nil {
		return "fail", nil
	}
	if tag.RowsAffected() == 0 {
		return "success", nil
	}
	tradeNo := raw["trade_no"]
	var tradePtr *string
	if tradeNo != "" {
		tradePtr = &tradeNo
	}
	if _, err := tx.Exec(ctx,
		`UPDATE wallet_topup_orders SET trade_no = $2 WHERE id = $1`,
		order.ID, tradePtr); err != nil {
		return "fail", nil
	}
	var userExists bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM web_users WHERE id = $1)`,
		order.UserID).Scan(&userExists); err != nil || !userExists {
		return "fail", nil
	}
	creditText := fenToYuanText(order.CreditUsdFen)
	refID := order.OrderNo
	note := "在线充值"
	if _, _, err := s.walletCreditFull(ctx, tx, order.UserID, creditText,
		"recharge", &refID, &note, nil, order.OrderNo); err != nil {
		return "fail", nil
	}
	paidDesc := fmt.Sprintf("实付 ¥%s", expected)
	if isCryptoPayMethod(order.PaymentMethod) {
		asset, _, _ := strings.Cut(order.PaymentMethod, ".")
		paidDesc = fmt.Sprintf("实付 $%s · %s", expected, cryptoAssetLabel(asset))
	}
	pending := []pendingNotify{{
		EventType: "economy.wallet_topup_success",
		UserID:    order.UserID,
		Title:     "💰 充值到账",
		Content:   fmt.Sprintf("充值已到账：余额增加 $%s（%s）。", creditText, paidDesc),
	}}
	if _, err := tx.Exec(ctx, `SAVEPOINT sp_topup_rebate`); err != nil {
		return "fail", nil
	}
	paidText := fenToYuanText(order.AmountUsdFen)
	accrual, rerr := s.recordPaymentRebate(ctx, tx, order.UserID,
		rebateSourceTopup, order.OrderNo, paidText)
	if rerr != nil {
		_, _ = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_topup_rebate`)
		pending = append(pending, pendingNotify{
			EventType: notify.EventFulfillPartial,
			UserID:    order.UserID,
			Title:     "⚠️ 充值成功，邀请返利计提失败",
			Content: fmt.Sprintf("订单 %s 的充值已到账，"+
				"但邀请返利计提失败，请联系客服补发。", order.OrderNo),
		})
	} else {
		_, _ = tx.Exec(ctx, `RELEASE SAVEPOINT sp_topup_rebate`)
		if accrual != nil && accrual.Status == "credited" {
			pending = append(pending, pendingNotify{
				EventType: "economy.invite_rebate",
				UserID:    accrual.InviterID,
				Title:     "💰 邀请返利到账",
				Content: fmt.Sprintf("好友充值 $%s，返利 $%s 已存入你的钱包余额。",
					decMoney2(accrual.PaidAmount), decMoney2(accrual.RebateAmount)),
			})
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return "fail", nil
	}
	return "success", pending
}

// ---------- 余额买订阅 ----------

// paySubReplayResponse 对齐 _pay_subscription_core 的回放响应。
func (s *Server) paySubReplayResponse(ctx context.Context, q bizcfg.Querier,
	order *subOrderRow) (*PyObj, error) {
	balance, err := s.walletBalance(ctx, q, order.UserID)
	if err != nil {
		return nil, err
	}
	var endPtr *time.Time
	if order.SubscriptionID != nil {
		sub, err := s.subByIDQ(ctx, q, *order.SubscriptionID)
		if err == nil && sub != nil {
			endPtr = sub.EndDate
		}
	}
	itemName := ""
	if order.ItemName != nil {
		itemName = *order.ItemName
	}
	out := newPyObj()
	out.Set("ok", true)
	out.Set("replayed", true)
	out.Set("order_id", order.OrderID)
	out.Set("plan_name", itemName)
	out.Set("paid_amount", decMoney2(order.Amount))
	out.Set("list_price", decMoney2(strPtrVal(order.ListPrice)))
	out.Set("discount_amount", decMoney2(strPtrVal(order.DiscountAmount)))
	out.Set("balance_after", decMoney2(balance))
	out.Set("subscription_id", intPtrOrNil(order.SubscriptionID))
	out.Set("end_date", pyISOPtr(endPtr))
	return out, nil
}

// subByIDQ 按 id 查订阅行（q 版）。
func (s *Server) subByIDQ(ctx context.Context, q bizcfg.Querier, id int64) (*subRow, error) {
	row := q.QueryRow(ctx, `SELECT `+subCols+` FROM user_subscriptions WHERE id = $1`, id)
	sub, err := scanSub(row)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return sub, err
}

// hPaySubscription POST /api/user/wallet/pay-subscription
func (s *Server) hPaySubscription(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	full := s.fullUserByIDOpt(ctx, u.ID)
	if full == nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if herr := forbidSubAccount(full); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		{name: "plan_id", kind: kindInt},
		intField("months", 0, true),
		defStrField("coupon_code", "", 0, 64),
		strField("idempotency_key", 1, 60),
	})
	if !ok {
		return
	}
	planID, _ := fields["plan_id"].(int64)
	if planID <= 0 {
		writeFieldErrors(w, []fieldError{{loc: []any{"body", "plan_id"},
			msg: "Input should be greater than 0", typ: "greater_than"}})
		return
	}
	months, _ := fields["months"].(int64)
	if months < 0 || months > 12 {
		typ := "less_than_equal"
		msg := "Input should be less than or equal to 12"
		if months < 0 {
			typ = "greater_than_equal"
			msg = "Input should be greater than or equal to 0"
		}
		writeFieldErrors(w, []fieldError{{loc: []any{"body", "months"}, msg: msg, typ: typ}})
		return
	}
	if allowed, _ := s.limiter.Check(fmt.Sprintf("wallet_pay_sub:%d", u.ID), 10, 60); !allowed {
		writeDetail(w, http.StatusTooManyRequests, "操作过于频繁，请稍后再试")
		return
	}
	couponCode, _ := fields["coupon_code"].(string)
	idemRaw, _ := fields["idempotency_key"].(string)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer tx.Rollback(ctx)
	cfg := s.walletConfig(ctx, tx)
	if !cfg.Enabled {
		writeDetail(w, http.StatusForbidden, "钱包功能暂未开启")
		return
	}
	if !full.IsActive {
		writeDetail(w, http.StatusForbidden, "账号已被禁用，请联系管理员")
		return
	}
	key := strings.TrimSpace(idemRaw)
	orderID := "WB" + key
	existing, err := s.subOrderByOrderID(ctx, tx, orderID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if existing != nil {
		if existing.UserID != u.ID {
			writeDetail(w, http.StatusBadRequest, "确认标识已被占用，请重新操作")
			return
		}
		out, err := s.paySubReplayResponse(ctx, tx, existing)
		if err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	plan, err := s.planByIDQ(ctx, tx, planID)
	if err != nil || plan == nil || !plan.IsActive {
		writeDetail(w, http.StatusNotFound, "套餐不存在")
		return
	}
	price, perr := s.pricePurchaseFull(ctx, u.ID, plan, couponCode, months)
	if perr != nil {
		writeDetail(w, perr.status, perr.detail)
		return
	}
	balanceText, err := s.walletBalance(ctx, tx, u.ID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	paidRat, _ := ratParse(price.PayableAmount)
	balRat, _ := ratParse(balanceText)
	if paidRat != nil && balRat != nil && paidRat.Cmp(balRat) > 0 {
		shortfall := ratFormat(ratQuantize(
			new(big.Rat).Sub(paidRat, balRat), 2), 2)
		writeDetail(w, http.StatusBadRequest,
			fmt.Sprintf("钱包余额不足，还差 $%s，请先充值或更换套餐", shortfall))
		return
	}
	var debitEntry *walletLedgerRow
	if paidRat != nil && paidRat.Sign() > 0 {
		note := fmt.Sprintf("余额购买订阅「%s」", plan.Name)
		ref := orderID
		entry, _, derr := s.walletDebitFull(ctx, tx, u.ID, price.PayableAmount,
			"subscription_purchase", &ref, &note, nil, key, false)
		if derr != nil {
			if derr == errWalletTxDead {
				// 并发同键已落账：整事务回滚后按订单回放（Python 靠
				// _apply 回放语义继续，这里等价收口）。
				tx.Rollback(ctx)
				again, _ := s.subOrderByOrderID(ctx, s.pool, orderID)
				if again != nil && again.UserID == u.ID {
					out, err := s.paySubReplayResponse(ctx, s.pool, again)
					if err == nil {
						writeJSON(w, http.StatusOK, out)
						return
					}
				}
				writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
				return
			}
			if we, isWE := derr.(*walletErr); isWE {
				writeDetailCode(w, http.StatusBadRequest, we.msg, we.code)
				return
			}
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		debitEntry = entry
	}
	now := shanghaiNowNaive()
	itemName := plan.Name
	payMethod := "wallet"
	order := &subOrderRow{
		OrderID:        orderID,
		UserID:         u.ID,
		PlanID:         plan.ID,
		ItemName:       &itemName,
		Amount:         price.PayableAmount,
		ListPrice:      &price.ListPrice,
		DiscountAmount: &price.DiscountAmount,
		PaymentMethod:  &payMethod,
		Status:         "pending",
		DaysGranted:    &price.Days,
	}
	err = tx.QueryRow(ctx,
		`INSERT INTO subscription_orders
		 (order_id, user_id, plan_id, item_name, amount, list_price,
		  discount_amount, payment_method, status, days_granted, created_at)
		 VALUES ($1, $2, $3, $4, $5::numeric, $6::numeric, $7::numeric,
		  'wallet', 'pending', $8, $9) RETURNING id`,
		order.OrderID, order.UserID, plan.ID, itemName, order.Amount,
		price.ListPrice, price.DiscountAmount, price.Days, now).Scan(&order.ID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if price.Credit != nil {
		tag, err := tx.Exec(ctx,
			`UPDATE exchange_discount_credits SET status = 'used',
			 used_order_id = $2
			 WHERE id = $1 AND status = 'unused'`,
			price.Credit.ID, order.OrderID)
		if err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		if tag.RowsAffected() == 0 {
			writeDetail(w, http.StatusConflict, "折扣权益已被使用，请刷新后重试")
			return
		}
	}
	if price.Coupon != nil {
		usageID, cerr := s.couponReserve(ctx, tx, price.Coupon.ID, u.ID,
			order.OrderID, "subscription", price.ListPrice,
			price.CouponDiscountAmount, price.PaidAmount)
		if cerr != nil {
			if he, isHE := cerr.(*httpError); isHE {
				writeDetail(w, he.status, he.detail)
				return
			}
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		if _, err := tx.Exec(ctx,
			`UPDATE subscription_orders SET coupon_usage_id = $2 WHERE id = $1`,
			order.ID, usageID); err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		order.CouponUsageID = &usageID
	}
	pending, ferr := s.fulfillOrder(ctx, tx, order)
	if ferr != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	// 返利补结算（Python 吞异常只记日志；内部逐笔保存点隔离）。
	_, _ = s.settlePendingRebates(ctx, tx, 200)
	balanceAfter := balanceText
	if debitEntry != nil {
		balanceAfter = debitEntry.BalanceAfter
	}
	if err := tx.Commit(ctx); err != nil {
		// commit_with_retry 的唯一冲突回放口径。
		again, _ := s.subOrderByOrderID(ctx, s.pool, orderID)
		if again != nil && again.UserID == u.ID {
			out, err := s.paySubReplayResponse(ctx, s.pool, again)
			if err == nil {
				writeJSON(w, http.StatusOK, out)
				return
			}
		}
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	s.sendFulfillNotifications(ctx, pending)
	var endPtr *time.Time
	if order.SubscriptionID != nil {
		sub, _ := s.subByIDQ(ctx, s.pool, *order.SubscriptionID)
		if sub != nil {
			endPtr = sub.EndDate
		}
	}
	out := newPyObj()
	out.Set("ok", true)
	out.Set("replayed", false)
	out.Set("order_id", orderID)
	out.Set("plan_name", plan.Name)
	out.Set("paid_amount", decMoney2(price.PayableAmount))
	out.Set("list_price", decMoney2(price.ListPrice))
	out.Set("discount_amount", decMoney2(price.DiscountAmount))
	out.Set("switch_credit", decMoney2(price.SwitchCredit))
	out.Set("switch_type", price.SwitchType)
	out.Set("months", price.Months)
	out.Set("balance_after", decMoney2(balanceAfter))
	out.Set("subscription_id", intPtrOrNil(order.SubscriptionID))
	out.Set("end_date", pyISOPtr(endPtr))
	writeJSON(w, http.StatusOK, out)
}

// ---------- 钱包兑换 ----------

// hWalletRedeem POST /api/user/wallet/redeem
func (s *Server) hWalletRedeem(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	full := s.fullUserByIDOpt(ctx, u.ID)
	if full == nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if herr := forbidSubAccount(full); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		strField("code", 1, 64),
	})
	if !ok {
		return
	}
	code, _ := fields["code"].(string)
	if allowed, _ := s.limiter.Check(fmt.Sprintf("wallet_redeem:%d", u.ID), 10, 60); !allowed {
		if msg, ec, hit, _ := s.classifyInvalidCode(ctx, s.pool, full, code); hit {
			writeDetailErrCode(w, http.StatusBadRequest, msg, ec)
			return
		}
		writeDetail(w, http.StatusTooManyRequests, "操作过于频繁，请稍后再试")
		return
	}
	if !u.IsActive {
		writeDetail(w, http.StatusForbidden, "账号已被禁用，请联系管理员")
		return
	}
	if !s.walletConfig(ctx, s.pool).Enabled {
		writeDetail(w, http.StatusForbidden, "钱包功能暂未开启")
		return
	}
	found, err := s.findRegCode(ctx, s.pool, strings.TrimSpace(code))
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if found != nil && !isHoneypotCode(found.code) &&
		codeRewardType(found) != "balance" {
		writeDetailErrCode(w, http.StatusBadRequest,
			"这张卡码不是余额码，请到会员页兑换", "not_balance_code")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer tx.Rollback(ctx)
	outcome, rerr := s.redeemCode(ctx, tx, full, code)
	if rerr != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	successVal, _ := outcome.obj.Get("success")
	if successVal != true {
		if outcome.honeypot {
			// 蜜罐封禁已在 redeemCode 内写好，随本事务提交。
			if err := tx.Commit(ctx); err != nil {
				writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
				return
			}
		}
		msg, _ := outcome.obj.Get("message")
		ec, _ := outcome.obj.Get("error_code")
		msgStr, _ := msg.(string)
		ecStr, _ := ec.(string)
		writeDetailErrCode(w, http.StatusBadRequest, msgStr, ecStr)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if outcome.whitelist {
		_, _ = s.ensureWhitelistSerials(ctx)
	}
	balanceValue, _ := outcome.obj.Get("balance_value")
	balanceAfter, _ := outcome.obj.Get("balance_after")
	msgVal, _ := outcome.obj.Get("message")
	out := newPyObj()
	out.Set("ok", true)
	out.Set("message", msgVal)
	out.Set("balance_value", balanceValue)
	out.Set("balance", balanceAfter)
	writeJSON(w, http.StatusOK, out)
}

// ---------- 礼品卡生成 ----------

// hGiftCodesCreate POST /api/user/wallet/gift-codes
func (s *Server) hGiftCodesCreate(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	full := s.fullUserByIDOpt(ctx, u.ID)
	if full == nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if herr := forbidSubAccount(full); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		strField("amount", 0, 16),
		intField("valid_days", 7, true),
	})
	if !ok {
		return
	}
	if allowed, _ := s.limiter.Check(fmt.Sprintf("wallet_gift_create:%d", u.ID), 10, 60); !allowed {
		writeDetail(w, http.StatusTooManyRequests, "操作过于频繁，请稍后再试")
		return
	}
	if !u.IsActive {
		writeDetail(w, http.StatusForbidden, "账号已被禁用，请联系管理员")
		return
	}
	if !s.walletConfig(ctx, s.pool).Enabled {
		writeDetail(w, http.StatusForbidden, "钱包功能暂未开启")
		return
	}
	validDays, _ := fields["valid_days"].(int64)
	if validDays < 1 || validDays > 7 {
		writeDetail(w, http.StatusBadRequest, "有效期只能选 1 到 7 天")
		return
	}
	amountRaw, _ := fields["amount"].(string)
	amountRat, parseOK := ratParse(strings.TrimSpace(amountRaw))
	if !parseOK || amountRat == nil {
		writeDetail(w, http.StatusBadRequest, "金额格式不正确")
		return
	}
	if ratQuantize(amountRat, 2).Cmp(amountRat) != 0 {
		writeDetail(w, http.StatusBadRequest, "金额最多保留两位小数")
		return
	}
	amountText := ratFormat(ratQuantize(amountRat, 2), 2)
	if amountRat.Sign() <= 0 {
		writeDetail(w, http.StatusBadRequest, "金额必须大于 0")
		return
	}
	balanceText, err := s.walletBalance(ctx, s.pool, u.ID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	balRat, _ := ratParse(balanceText)
	if balRat != nil && amountRat.Cmp(balRat) > 0 {
		writeDetail(w, http.StatusBadRequest,
			fmt.Sprintf("余额不足：当前可用余额 $%s", decMoney2(balanceText)))
		return
	}
	var raw string
	for attempt := 0; attempt < 10; attempt++ {
		candidate := renderCode(codeTypeRenew, 0, "base32-20", false, 1)
		existing, err := s.findRegCode(ctx, s.pool, candidate)
		if err != nil {
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		if existing == nil {
			raw = candidate
			break
		}
	}
	if raw == "" {
		writeDetail(w, http.StatusInternalServerError, "卡码生成冲突，请重试")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer tx.Rollback(ctx)
	now := shanghaiNowNaive()
	expires := now.AddDate(0, 0, int(validDays))
	note := "礼品卡（用户生成）"
	batchID := newBatchID()
	daysZero := int64(0)
	var codeID int64
	err = tx.QueryRow(ctx,
		`INSERT INTO registration_codes
		 (code, max_uses, use_count, is_active, note, used_by, expires_at,
		  created_by, created_at, code_type, days, source, reward_type,
		  balance_value, batch_id, discount_pct)
		 VALUES ($1, 1, 0, true, $2, NULL, $3, $4, $5, 2, 0, 'gift',
		  'balance', $6::numeric, $7, 0) RETURNING id`,
		raw, note, expires, u.ID, now, amountText, batchID).Scan(&codeID)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	_ = daysZero
	ref := fmt.Sprintf("code:%d", codeID)
	debitNote := "生成礼品卡"
	entry, _, derr := s.walletDebitFull(ctx, tx, u.ID, amountText, "gift_code",
		&ref, &debitNote, nil, "", false)
	if derr != nil {
		if we, isWE := derr.(*walletErr); isWE {
			writeDetailCode(w, http.StatusBadRequest, we.msg, we.code)
			return
		}
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	out := newPyObj()
	out.Set("ok", true)
	out.Set("code", raw)
	out.Set("amount", amountText)
	out.Set("valid_days", validDays)
	out.Set("expires_at", pyISOPtr(&expires))
	out.Set("balance", decMoney2(entry.BalanceAfter))
	writeJSON(w, http.StatusOK, out)
}
