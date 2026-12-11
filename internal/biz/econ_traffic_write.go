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
)

// 本文件是第 6 步 S7 的流量写面（traffic_quota 的 exchange /
// buy-balance）。读面（usage_summary / packages / period）复用
// econ_traffic_read.go 既有实现，写账走 econ_ledger.go 的 walletApply。

type trafficErr struct {
	msg  string
	code string
}

func (e *trafficErr) Error() string { return e.msg }

// writeTrafficError 与钱包面 writeDetailCode 同形 {detail, code}
// （批 13b 合一），状态码固定 400。
func writeTrafficError(w http.ResponseWriter, e *trafficErr) {
	writeDetailCode(w, http.StatusBadRequest, e.msg, e.code)
}

type trafficLogRow struct {
	ID             int64
	UserID         int64
	Kind           string
	DaysDeducted   *int64
	BytesCredited  *int64
	QuotaBaseBytes *int64
	QuotaPct       *int64
	SubscriptionID *int64
	SubEndBefore   *time.Time
	SubEndAfter    *time.Time
	PeriodStart    *time.Time
	PeriodEnd      *time.Time
	IdempotencyKey *string
	CreatedAt      *time.Time
}

const trafficLogCols = `id, user_id, kind, days_deducted, bytes_credited, quota_base_bytes, quota_pct, subscription_id, sub_end_before, sub_end_after, period_start, period_end, idempotency_key, created_at`

func scanTrafficLog(row interface{ Scan(...any) error }) (*trafficLogRow, error) {
	l := &trafficLogRow{}
	var kind *string
	err := row.Scan(&l.ID, &l.UserID, &kind, &l.DaysDeducted,
		&l.BytesCredited, &l.QuotaBaseBytes, &l.QuotaPct,
		&l.SubscriptionID, &l.SubEndBefore, &l.SubEndAfter,
		&l.PeriodStart, &l.PeriodEnd, &l.IdempotencyKey, &l.CreatedAt)
	if kind != nil {
		l.Kind = *kind
	}
	return l, err
}

func (s *Server) trafficLogByKey(ctx context.Context, q bizcfg.Querier, key string) (*trafficLogRow, error) {
	l, err := scanTrafficLog(q.QueryRow(ctx,
		`SELECT `+trafficLogCols+` FROM user_traffic_exchange_logs
		 WHERE idempotency_key = $1`, key))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return l, nil
}

// trafficLogDict 对齐 traffic_quota._log_dict。
func trafficLogDict(l *trafficLogRow) *PyObj {
	out := newPyObj()
	out.Set("id", l.ID)
	out.Set("kind", l.Kind)
	out.Set("days_deducted", intPtrOrNil(l.DaysDeducted))
	out.Set("bytes_credited", intPtrOrNil(l.BytesCredited))
	out.Set("quota_base_bytes", intPtrOrNil(l.QuotaBaseBytes))
	out.Set("quota_pct", intPtrOrNil(l.QuotaPct))
	out.Set("subscription_id", intPtrOrNil(l.SubscriptionID))
	out.Set("sub_end_before", pyISOPtr(l.SubEndBefore))
	out.Set("sub_end_after", pyISOPtr(l.SubEndAfter))
	out.Set("period_start", pyDatePtr(l.PeriodStart))
	out.Set("period_end", pyDatePtr(l.PeriodEnd))
	out.Set("created_at", pyISOPtr(l.CreatedAt))
	return out
}

// pyDatePtr 输出 date 的 isoformat（YYYY-MM-DD）。
func pyDatePtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.Format("2006-01-02")
}

func trafficKeyCheck(raw string) (string, *trafficErr) {
	key := strings.TrimSpace(raw)
	if key == "" || len([]rune(key)) > 64 {
		return "", &trafficErr{msg: "缺少有效的确认标识，请重新打开弹窗再试",
			code: "bad_idempotency_key"}
	}
	return key, nil
}

// hTrafficExchange POST /api/user/traffic/exchange
func (s *Server) hTrafficExchange(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	full := s.fullUserByIDOpt(ctx, u.ID)
	if full == nil {
		writeInternalError(w, "traffic_exchange_user_lookup_failed")
		return
	}
	if herr := forbidSubAccount(full); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		strField("package", 1, 32),
		strField("idempotency_key", 1, 64),
	})
	if !ok {
		return
	}
	if allowed, _ := s.limiter.Check(fmt.Sprintf("traffic_exchange:%d", u.ID), 10, 60); !allowed {
		writeDetail(w, http.StatusTooManyRequests, "操作太频繁，请稍后再试")
		return
	}
	pkgKey, _ := fields["package"].(string)
	idemRaw, _ := fields["idempotency_key"].(string)
	key, kerr := trafficKeyCheck(idemRaw)
	if kerr != nil {
		writeTrafficError(w, kerr)
		return
	}
	now := shanghaiNowNaive()
	replay := func(log *trafficLogRow) {
		summary, err := s.trafficUsageSummary(ctx, full, now)
		if err != nil {
			writeInternalError(w, "traffic_exchange_replay_summary_failed")
			return
		}
		out := newPyObj()
		out.Set("ok", true)
		out.Set("replayed", true)
		out.Set("log", trafficLogDict(log))
		out.Set("traffic", summary)
		writeJSON(w, http.StatusOK, out)
	}
	existing, err := s.trafficLogByKey(ctx, s.pool, key)
	if err != nil {
		writeInternalError(w, "traffic_exchange_traffic_log_by_key_failed")
		return
	}
	if existing != nil {
		if existing.UserID != u.ID {
			writeTrafficError(w, &trafficErr{
				msg: "确认标识已被占用，请重新打开弹窗再试", code: "bad_idempotency_key"})
			return
		}
		replay(existing)
		return
	}
	quota, err := s.quotaBytesFor(ctx, full)
	if err != nil {
		writeInternalError(w, "traffic_exchange_quota_bytes_for_failed")
		return
	}
	if quota == nil {
		writeTrafficError(w, &trafficErr{
			msg: "当前套餐没有流量额度，暂不能购买流量", code: "quota_not_enabled"})
		return
	}
	var pkg *PyObj
	for _, item := range s.exchangePackages(ctx) {
		if obj, isObj := item.(*PyObj); isObj {
			if k, _ := obj.Get("key"); k == strings.TrimSpace(pkgKey) {
				pkg = obj
				break
			}
		}
	}
	if pkg == nil {
		writeTrafficError(w, &trafficErr{
			msg: "没有这个流量包，请刷新后再试", code: "bad_option"})
		return
	}
	pctVal, _ := pkg.Get("quota_percent")
	daysVal, _ := pkg.Get("days")
	pct, _ := pctVal.(int64)
	days, _ := daysVal.(int64)
	credited := *quota * pct / 100
	periodStart, periodEnd, err := s.currentPeriod(ctx, u.ID, now)
	if err != nil {
		writeInternalError(w, "traffic_exchange_current_period_failed")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeInternalError(w, "traffic_exchange_tx_begin_failed")
		return
	}
	defer tx.Rollback(ctx)
	sub, err := s.activeSubscription(ctx, tx, u.ID, 0)
	if err != nil {
		writeInternalError(w, "traffic_exchange_active_subscription_failed")
		return
	}
	if sub == nil {
		writeTrafficError(w, &trafficErr{
			msg: "没有生效中的订阅，无法用时长兑换", code: "no_active_subscription"})
		return
	}
	// status 可空口径：指针中转扫，NULL 按空串落值（!= "active"
	// 走状态已变化分支，与 Python None != "active" 同义）（R7 硬化）。
	var lockedStatusPtr *string
	var lockedEnd *time.Time
	err = tx.QueryRow(ctx,
		`SELECT status, end_date FROM user_subscriptions
		 WHERE id = $1 FOR UPDATE`, sub.ID).Scan(&lockedStatusPtr, &lockedEnd)
	lockedStatus := ""
	if lockedStatusPtr != nil {
		lockedStatus = *lockedStatusPtr
	}
	if err != nil || lockedStatus != "active" || lockedEnd == nil {
		writeTrafficError(w, &trafficErr{
			msg: "订阅状态已变化，请刷新后再试", code: "no_active_subscription"})
		return
	}
	after := lockedEnd.AddDate(0, 0, -int(days))
	if !after.After(now) {
		writeTrafficError(w, &trafficErr{
			msg: "订阅剩余时长不足，扣完就过期了，不能兑换", code: "insufficient_days"})
		return
	}
	if _, err := tx.Exec(ctx,
		`UPDATE user_subscriptions SET end_date = $2, updated_at = $3
		 WHERE id = $1`, sub.ID, after, now); err != nil {
		writeInternalError(w, "traffic_exchange_update_user_subscriptions_end_date_failed")
		return
	}
	var logID int64
	err = tx.QueryRow(ctx,
		`INSERT INTO user_traffic_exchange_logs
		 (user_id, kind, days_deducted, bytes_credited, quota_base_bytes,
		  quota_pct, subscription_id, sub_end_before, sub_end_after,
		  period_start, period_end, idempotency_key, created_at)
		 VALUES ($1, 'time_exchange', $2, $3, $4, $5, $6, $7, $8, $9, $10,
		  $11, $12) RETURNING id`,
		u.ID, days, credited, *quota, pct, sub.ID, lockedEnd, after,
		periodStart.Format("2006-01-02"), periodEnd.Format("2006-01-02"),
		key, now).Scan(&logID)
	if err != nil {
		writeInternalError(w, "traffic_exchange_insert_user_traffic_exchange_logs_failed")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		again, _ := s.trafficLogByKey(ctx, s.pool, key)
		if again != nil && again.UserID == u.ID {
			replay(again)
			return
		}
		writeInternalError(w, "traffic_exchange_commit_replay_failed")
		return
	}
	saved, err := s.trafficLogByKey(ctx, s.pool, key)
	if err != nil || saved == nil {
		writeInternalError(w, "traffic_exchange_saved_log_lookup_failed")
		return
	}
	summary, err := s.trafficUsageSummary(ctx, full, now)
	if err != nil {
		writeInternalError(w, "traffic_exchange_traffic_usage_summary_failed")
		return
	}
	out := newPyObj()
	out.Set("ok", true)
	out.Set("replayed", false)
	out.Set("log", trafficLogDict(saved))
	out.Set("traffic", summary)
	writeJSON(w, http.StatusOK, out)
}

// hTrafficBuyBalance POST /api/user/traffic/buy-balance
func (s *Server) hTrafficBuyBalance(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	full := s.fullUserByIDOpt(ctx, u.ID)
	if full == nil {
		writeInternalError(w, "traffic_buy_balance_user_lookup_failed")
		return
	}
	if herr := forbidSubAccount(full); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		{name: "gb", kind: kindInt},
		strField("idempotency_key", 1, 64),
	})
	if !ok {
		return
	}
	gb, _ := fields["gb"].(int64)
	if gb < 100 || gb > 100000 {
		typ := "greater_than_equal"
		msg := "Input should be greater than or equal to 100"
		ctxKey, ctxVal := "ge", int64(100)
		if gb > 100000 {
			typ = "less_than_equal"
			msg = "Input should be less than or equal to 100000"
			ctxKey, ctxVal = "le", int64(100000)
		}
		writeFieldErrors(w, []fieldError{{loc: []any{"body", "gb"}, msg: msg, typ: typ,
			input: gb, ctx: map[string]any{ctxKey: ctxVal}}})
		return
	}
	if allowed, _ := s.limiter.Check(fmt.Sprintf("traffic_buy_balance:%d", u.ID), 10, 60); !allowed {
		writeDetail(w, http.StatusTooManyRequests, "操作太频繁，请稍后再试")
		return
	}
	idemRaw, _ := fields["idempotency_key"].(string)
	key, kerr := trafficKeyCheck(idemRaw)
	if kerr != nil {
		writeTrafficError(w, kerr)
		return
	}
	now := shanghaiNowNaive()
	respond := func(log *trafficLogRow, replayed bool, paidAmount, balanceAfter string, gbOut int64) {
		summary, err := s.trafficUsageSummary(ctx, full, now)
		if err != nil {
			writeInternalError(w, "traffic_buy_balance_traffic_usage_summary_failed")
			return
		}
		out := newPyObj()
		out.Set("ok", true)
		out.Set("replayed", replayed)
		out.Set("log", trafficLogDict(log))
		out.Set("traffic", summary)
		out.Set("paid_amount", paidAmount)
		out.Set("balance_after", balanceAfter)
		out.Set("gb", gbOut)
		writeJSON(w, http.StatusOK, out)
	}
	existing, err := s.trafficLogByKey(ctx, s.pool, key)
	if err != nil {
		writeInternalError(w, "traffic_buy_balance_traffic_log_by_key_failed")
		return
	}
	if existing != nil {
		if existing.UserID != u.ID {
			writeTrafficError(w, &trafficErr{
				msg: "确认标识已被占用，请重新打开弹窗再试", code: "bad_idempotency_key"})
			return
		}
		paidAmount := "0.00"
		balanceAfter, _ := s.walletBalance(ctx, s.pool, u.ID)
		balanceAfter = decMoney2(balanceAfter)
		var amt, bal *string
		if err := s.pool.QueryRow(ctx,
			`SELECT amount::text, balance_after::text FROM wallet_ledger
			 WHERE idempotency_key = $1`, key).Scan(&amt, &bal); err != nil && err != pgx.ErrNoRows {
			writeInternalError(w, "traffic_buy_balance_replay_ledger_lookup_failed")
			return
		}
		if amt != nil {
			neg := new(big.Rat)
			if r, ok2 := ratParse(*amt); ok2 && r != nil {
				neg.Neg(r)
			}
			paidAmount = ratFormat(ratQuantize(neg, 2), 2)
		}
		if bal != nil {
			balanceAfter = decMoney2(*bal)
		}
		gbOut := int64(0)
		if existing.BytesCredited != nil {
			gbOut = *existing.BytesCredited / (1024 * 1024 * 1024)
		}
		respond(existing, true, paidAmount, balanceAfter, gbOut)
		return
	}
	quota, err := s.quotaBytesFor(ctx, full)
	if err != nil {
		writeInternalError(w, "traffic_buy_balance_quota_bytes_for_failed")
		return
	}
	if quota == nil {
		writeTrafficError(w, &trafficErr{
			msg: "当前套餐没有流量额度，暂不能购买流量", code: "quota_not_enabled"})
		return
	}
	cfg := s.walletConfig(ctx, s.pool)
	if cfg.TrafficPrice <= 0 {
		writeTrafficError(w, &trafficErr{
			msg: "余额购流量暂未定价，请联系管理员", code: "balance_price_unset"})
		return
	}
	priceText := ratFormat(ratQuantize(new(big.Rat).Quo(
		new(big.Rat).Mul(new(big.Rat).SetInt64(cfg.TrafficPrice),
			new(big.Rat).SetInt64(gb)),
		new(big.Rat).SetInt64(10000)), 2), 2)
	periodStart, periodEnd, err := s.currentPeriod(ctx, u.ID, now)
	if err != nil {
		writeInternalError(w, "traffic_buy_balance_current_period_failed")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeInternalError(w, "traffic_buy_balance_tx_begin_failed")
		return
	}
	defer tx.Rollback(ctx)
	note := fmt.Sprintf("余额购买流量 %dGB", gb)
	ref := fmt.Sprintf("traffic:%s", key)
	entry, _, derr := s.walletDebitFull(ctx, tx, u.ID, priceText,
		"traffic_purchase", &ref, &note, nil, key, false)
	if derr != nil {
		if derr == errWalletTxDead {
			tx.Rollback(ctx)
			again, _ := s.trafficLogByKey(ctx, s.pool, key)
			if again != nil && again.UserID == u.ID {
				gbOut := int64(0)
				if again.BytesCredited != nil {
					gbOut = *again.BytesCredited / (1024 * 1024 * 1024)
				}
				respond(again, true, priceText, decMoney2(entry.BalanceAfter), gbOut)
				return
			}
			writeInternalError(w, "traffic_buy_balance_dead_tx_replay_failed")
			return
		}
		if we, isWE := derr.(*walletErr); isWE {
			writeTrafficError(w, &trafficErr{msg: we.msg, code: we.code})
			return
		}
		writeInternalError(w, "traffic_buy_balance_wallet_debit_failed")
		return
	}
	// 扣款回放且留痕已在：直接回放（paid/balance 取本次 entry）。
	again, err := s.trafficLogByKey(ctx, tx, key)
	if err != nil {
		writeInternalError(w, "traffic_buy_balance_replay_log_lookup_failed")
		return
	}
	if again != nil {
		if again.UserID != u.ID {
			writeTrafficError(w, &trafficErr{
				msg: "确认标识已被占用，请重新打开弹窗再试", code: "bad_idempotency_key"})
			return
		}
		tx.Rollback(ctx)
		gbOut := int64(0)
		if again.BytesCredited != nil {
			gbOut = *again.BytesCredited / (1024 * 1024 * 1024)
		}
		respond(again, true, priceText, decMoney2(entry.BalanceAfter), gbOut)
		return
	}
	bytesCredited := gb * 1024 * 1024 * 1024
	var logID int64
	err = tx.QueryRow(ctx,
		`INSERT INTO user_traffic_exchange_logs
		 (user_id, kind, days_deducted, bytes_credited, quota_base_bytes,
		  quota_pct, subscription_id, sub_end_before, sub_end_after,
		  period_start, period_end, idempotency_key, created_at)
		 VALUES ($1, 'balance_purchase', 0, $2, NULL, NULL, NULL, NULL,
		  NULL, $3, $4, $5, $6) RETURNING id`,
		u.ID, bytesCredited, periodStart.Format("2006-01-02"),
		periodEnd.Format("2006-01-02"), key, now).Scan(&logID)
	if err != nil {
		writeInternalError(w, "traffic_buy_balance_insert_user_traffic_exchange_logs_failed")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		again2, _ := s.trafficLogByKey(ctx, s.pool, key)
		if again2 != nil && again2.UserID == u.ID {
			respond(again2, true, priceText, decMoney2(entry.BalanceAfter), gb)
			return
		}
		writeInternalError(w, "traffic_buy_balance_commit_replay_failed")
		return
	}
	saved, err := s.trafficLogByKey(ctx, s.pool, key)
	if err != nil || saved == nil {
		writeInternalError(w, "traffic_buy_balance_saved_log_lookup_failed")
		return
	}
	respond(saved, false, priceText, decMoney2(entry.BalanceAfter), gb)
}

var _ = pgx.ErrNoRows
