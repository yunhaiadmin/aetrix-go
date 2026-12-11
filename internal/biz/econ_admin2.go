package biz

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
)

// 本文件是 S6 的管理端钱包/优惠券面（api/admin_wallet.py 与
// api/coupons_admin.py 的读端点 + 两处配置写 POST/PUT，归 B13
// 族；api/orders_admin.py 的 GET /economy/refunds）。
// 调账/重试/豁免/券码 CRUD 等写账端点归 S7。

// requiredIntQuery 对齐 FastAPI 必填 int 查询参数（缺失 422）。
func requiredIntQuery(w http.ResponseWriter, r *http.Request, name string) (int64, bool) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		writeFieldErrors(w, []fieldError{{
			typ: "missing", loc: []any{"query", name},
			msg: "Field required", input: nil,
		}})
		return 0, false
	}
	return queryIntBounded(w, r, name, 0, math.MinInt64, math.MaxInt64)
}

// parseISODateTimeLoose 对齐 datetime.fromisoformat（含纯日期）。
func parseISODateTimeLoose(raw string) (time.Time, error) {
	layouts := []string{
		"2006-01-02T15:04:05.999999",
		"2006-01-02 15:04:05.999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, l := range layouts {
		if t, err := time.ParseInLocation(l, raw, time.UTC); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("bad datetime")
}

// ---------- admin_wallet ----------

// hAdminWalletBalance GET /economy/wallet/balance
func (s *Server) hAdminWalletBalance(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	userID, ok := requiredIntQuery(w, r, "user_id")
	if !ok {
		return
	}
	ctx := r.Context()
	var username *string
	err := s.pool.QueryRow(ctx,
		`SELECT username FROM web_users WHERE id = $1`, userID).Scan(&username)
	if err == pgx.ErrNoRows {
		writeDetail(w, http.StatusNotFound, "用户不存在")
		return
	}
	if err != nil {
		writeInternalError(w, "admin_wallet_balance_user_lookup_failed")
		return
	}
	balance, err := s.walletBalance(ctx, s.pool, userID)
	if err != nil {
		writeInternalError(w, "admin_wallet_balance_wallet_balance_failed")
		return
	}
	rows, total, err := s.walletLedgerQuery(ctx, s.pool, userID, "", 1, 20)
	if err != nil {
		writeInternalError(w, "admin_wallet_balance_wallet_ledger_query_failed")
		return
	}
	ledger := []any{}
	for _, l := range rows {
		ledger = append(ledger, walletLedgerDTO(l))
	}
	out := newPyObj()
	out.Set("user_id", userID)
	out.Set("username", strPtrOrNil(username))
	out.Set("balance", balance)
	out.Set("ledger", ledger)
	out.Set("ledger_total", total)
	writeJSON(w, http.StatusOK, out)
}

// hAdminWalletLedger GET /economy/wallet/ledger
func (s *Server) hAdminWalletLedger(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	ctx := r.Context()
	var userID *int64
	if raw := r.URL.Query().Get("user_id"); raw != "" {
		n, ok := queryIntBounded(w, r, "user_id", 0, math.MinInt64, math.MaxInt64)
		if !ok {
			return
		}
		userID = &n
	}
	kind := r.URL.Query().Get("kind")
	var start, end *time.Time
	if raw := r.URL.Query().Get("start"); raw != "" {
		t, err := parseISODateTimeLoose(raw)
		if err != nil {
			writeDetail(w, http.StatusBadRequest, "时间格式不正确")
			return
		}
		start = &t
	}
	if raw := r.URL.Query().Get("end"); raw != "" {
		t, err := parseISODateTimeLoose(raw)
		if err != nil {
			writeDetail(w, http.StatusBadRequest, "时间格式不正确")
			return
		}
		end = &t
	}
	page, ok := queryIntBounded(w, r, "page", 1, math.MinInt64, math.MaxInt64)
	if !ok {
		return
	}
	pageSize, ok := queryIntBounded(w, r, "page_size", 20, math.MinInt64, math.MaxInt64)
	if !ok {
		return
	}
	page, pageSize = clampPage(page, pageSize)
	where := ""
	args := []any{}
	add := func(cond string, v any) {
		args = append(args, v)
		where += fmt.Sprintf(" AND %s $%d", cond, len(args))
	}
	if userID != nil {
		add("user_id =", *userID)
	}
	if kind != "" {
		add("kind =", kind)
	}
	if start != nil {
		add("created_at >=", *start)
	}
	if end != nil {
		add("created_at <=", *end)
	}
	if where != "" {
		where = " WHERE " + strings.TrimPrefix(where, " AND ")
	}
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM wallet_ledger`+where, args...).Scan(&total); err != nil {
		writeInternalError(w, "admin_wallet_ledger_count_query_failed")
		return
	}
	args = append(args, pageSize, (page-1)*pageSize)
	rows, err := s.pool.Query(ctx,
		`SELECT `+walletLedgerCols+` FROM wallet_ledger`+where+
			` ORDER BY id DESC LIMIT $`+strconv.Itoa(len(args)-1)+
			` OFFSET $`+strconv.Itoa(len(args)), args...)
	if err != nil {
		writeInternalError(w, "admin_wallet_ledger_query_wallet_ledger_failed")
		return
	}
	defer rows.Close()
	var ledgers []*walletLedgerRow
	var ids []int64
	for rows.Next() {
		l, err := scanWalletLedger(rows)
		if err != nil {
			writeInternalError(w, "admin_wallet_ledger_scan_wallet_ledger_failed")
			return
		}
		ledgers = append(ledgers, l)
		ids = append(ids, l.UserID)
		if l.OperatorID != nil {
			ids = append(ids, *l.OperatorID)
		}
	}
	if err := rows.Err(); err != nil {
		writeInternalError(w, "admin_wallet_ledger_rows_err_failed")
		return
	}
	names := s.usernameMap(ctx, idSet(ids))
	items := []any{}
	for _, l := range ledgers {
		o := walletLedgerDTO(l)
		if n, ok := names[l.UserID]; ok {
			o.Set("username", n)
		} else {
			o.Set("username", nil)
		}
		if l.OperatorID == nil {
			o.Set("operator_name", nil)
		} else if n, ok := names[*l.OperatorID]; ok {
			o.Set("operator_name", n)
		} else {
			o.Set("operator_name", nil)
		}
		items = append(items, o)
	}
	out := newPyObj()
	out.Set("items", items)
	out.Set("total", total)
	out.Set("page", page)
	out.Set("page_size", pageSize)
	writeJSON(w, http.StatusOK, out)
}

// hAdminWalletSettingsGet GET /economy/wallet/settings
func (s *Server) hAdminWalletSettingsGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	out := newPyObj()
	out.Set("settings", s.walletSettingsPayload(r.Context(), s.pool))
	writeJSON(w, http.StatusOK, out)
}

// hAdminWalletSettingsPost POST /economy/wallet/settings（B13 族）
func (s *Server) hAdminWalletSettingsPost(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{dictField("settings", false)})
	if !ok {
		return
	}
	settings, _ := fields["settings"].(*PyObj)
	if settings == nil {
		settings = newPyObj()
	}
	allowed := map[string]bool{}
	for _, k := range walletConfigKeys {
		allowed[k] = true
	}
	values := []bizcfg.KeyValue{}
	for _, key := range settings.Keys {
		if !allowed[key] {
			writeDetail(w, http.StatusBadRequest, "未知钱包配置键："+key)
			return
		}
		v, _ := settings.Get(key)
		values = append(values, bizcfg.KeyValue{Key: key, Value: nativeCfgValue(v)})
	}
	ctx := r.Context()
	if len(values) > 0 {
		if _, err := s.saveConfigTx(ctx, "economy", values, nil); err != nil {
			writeConfigErr(w, err)
			return
		}
	}
	details := newPyObj()
	saved := []string{}
	for _, kv := range values {
		details.Set(kv.Key, PyStr(kv.Value))
		saved = append(saved, kv.Key)
	}
	sort.Strings(saved)
	s.adminAuditSys(ctx, r, admin.ID, "wallet_update_settings", details)
	savedVals := []any{}
	for _, k := range saved {
		savedVals = append(savedVals, k)
	}
	out := newPyObj()
	out.Set("ok", true)
	out.Set("saved", savedVals)
	writeJSON(w, http.StatusOK, out)
}

// hAdminWalletRebateReversals GET /economy/wallet/rebate-reversals
func (s *Server) hAdminWalletRebateReversals(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	status := r.URL.Query().Get("status")
	limit, ok := queryIntBounded(w, r, "limit", 50, math.MinInt64, math.MaxInt64)
	if !ok {
		return
	}
	if limit == 0 {
		limit = 50
	}
	limit = clampInt64(limit, 1, 200)
	ctx := r.Context()
	where := ""
	switch status {
	case "owed":
		where = " WHERE reversal_owed = true"
	case "reversed":
		where = " WHERE status = 'reversed'"
	default:
		where = " WHERE (reversal_owed = true OR status = 'reversed')"
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, inviter_id, invitee_id, source_ref, rebate_amount::text,
		        status, reversal_owed, created_at, credited_at, reversed_at
		 FROM invite_rebate_accruals`+where+` ORDER BY id DESC LIMIT $1`, limit)
	if err != nil {
		writeInternalError(w, "admin_wallet_rebate_reversals_query_invite_rebate_accruals_failed")
		return
	}
	defer rows.Close()
	type rec struct {
		id, inviter, invitee int64
		sourceRef            *string
		amount               string
		status               *string
		owed                 *bool
		created, credited    *time.Time
		reversed             *time.Time
	}
	var recs []rec
	var ids []int64
	for rows.Next() {
		var rc rec
		if err := rows.Scan(&rc.id, &rc.inviter, &rc.invitee, &rc.sourceRef,
			&rc.amount, &rc.status, &rc.owed, &rc.created, &rc.credited, &rc.reversed); err != nil {
			writeInternalError(w, "admin_wallet_rebate_reversals_scan_failed")
			return
		}
		recs = append(recs, rc)
		ids = append(ids, rc.inviter, rc.invitee)
	}
	if err := rows.Err(); err != nil {
		writeInternalError(w, "admin_wallet_rebate_reversals_rows_err_failed")
		return
	}
	names := s.usernameMap(ctx, idSet(ids))
	nameOr := func(id int64) string {
		if n, ok := names[id]; ok {
			return n
		}
		return fmt.Sprintf("用户 %d", id)
	}
	records := []any{}
	for _, rc := range recs {
		o := newPyObj()
		o.Set("id", rc.id)
		o.Set("order_id", strPtrOrNil(rc.sourceRef))
		o.Set("inviter", nameOr(rc.inviter))
		o.Set("invitee", nameOr(rc.invitee))
		o.Set("rebate_amount", decMoney2(rc.amount))
		o.Set("status", strPtrOrNil(rc.status))
		owed := false
		if rc.owed != nil {
			owed = *rc.owed
		}
		o.Set("reversal_owed", owed)
		o.Set("created_at", pyISOPtr(rc.created))
		o.Set("credited_at", pyISOPtr(rc.credited))
		o.Set("reversed_at", pyISOPtr(rc.reversed))
		records = append(records, o)
	}
	out := newPyObj()
	out.Set("records", records)
	writeJSON(w, http.StatusOK, out)
}

// ---------- coupons_admin ----------

// couponReserveHours 对齐 coupons.reserve_hours（直查行）。
func (s *Server) couponReserveHours(ctx context.Context) int64 {
	var val *string
	err := s.pool.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = 'coupon_reserve_hours'`).Scan(&val)
	if err != nil || val == nil || strings.TrimSpace(*val) == "" {
		return 24
	}
	n, perr := parsePyIntStrict(*val)
	if perr != nil || n < 0 {
		return 24
	}
	return n
}

// moneyFloat 对齐 coupons_admin._money_str（float(Decimal 量化)）。
func moneyFloat(text string) float64 {
	return decFloat(decMoney2(text))
}

// couponUsageStats 对齐 coupons_admin._usage_stats。
func (s *Server) couponUsageStats(ctx context.Context, ids []int64) (map[int64]map[string]int64, error) {
	out := map[int64]map[string]int64{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT coupon_id, status, count(*) FROM coupon_usages
		 WHERE coupon_id = ANY($1) GROUP BY coupon_id, status`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int64
		var status *string
		var cnt int64
		if err := rows.Scan(&cid, &status, &cnt); err != nil {
			return nil, err
		}
		st := "reserved"
		if status != nil && *status != "" {
			st = *status
		}
		if out[cid] == nil {
			out[cid] = map[string]int64{}
		}
		out[cid][st] = cnt
	}
	return out, rows.Err()
}

// couponSerialize 对齐 coupons_admin.serialize。
func (s *Server) couponSerialize(ctx context.Context, c *couponRow, stats map[string]int64) *PyObj {
	o := newPyObj()
	o.Set("id", c.ID)
	o.Set("code", c.Code)
	kind := "all"
	if c.Kind != nil && *c.Kind != "" {
		kind = *c.Kind
	}
	o.Set("kind", kind)
	o.Set("discount_type", c.DiscountType)
	if c.DiscountType == "percent" {
		o.Set("value", ratTruncInt(mustRat(c.Value)))
	} else {
		o.Set("value", moneyFloat(c.Value))
	}
	minA := "0"
	if c.MinAmount != nil {
		minA = *c.MinAmount
	}
	o.Set("min_amount", moneyFloat(minA))
	maxD := "0"
	if c.MaxDiscount != nil {
		maxD = *c.MaxDiscount
	}
	o.Set("max_discount", moneyFloat(maxD))
	o.Set("realm_id", intPtrOrNil(c.RealmID))
	realmName := ""
	planName := ""
	if c.RealmID != nil {
		realmName = s.realmNamesAll(ctx)[*c.RealmID]
	}
	if c.PlanID != nil {
		var pn *string
		if err := s.pool.QueryRow(ctx,
			`SELECT name FROM subscription_plans WHERE id = $1`, *c.PlanID).Scan(&pn); err != nil {
			s.log.Warn("coupon plan name read failed", "plan_id", *c.PlanID, "error", err)
		}
		if pn != nil {
			planName = *pn
		}
	}
	o.Set("realm_name", realmName)
	o.Set("plan_id", intPtrOrNil(c.PlanID))
	o.Set("plan_name", planName)
	o.Set("max_uses", int64OrZero(c.MaxUses))
	o.Set("use_count", int64OrZero(c.UseCount))
	o.Set("per_user_limit", int64OrZero(c.PerUserLimit))
	o.Set("valid_from", pyISOPtr(c.ValidFrom))
	o.Set("valid_until", pyISOPtr(c.ValidUntil))
	active := c.IsActive
	o.Set("is_active", active)
	note := ""
	if c.Note != nil {
		note = *c.Note
	}
	o.Set("note", note)
	o.Set("created_at", pyISOPtr(c.CreatedAt))
	st := newPyObj()
	st.Set("reserved", stats["reserved"])
	st.Set("consumed", stats["consumed"])
	st.Set("released", stats["released"])
	o.Set("stats", st)
	usable := active && (int64OrZero(c.MaxUses) == 0 || int64OrZero(c.UseCount) < int64OrZero(c.MaxUses))
	o.Set("usable", usable)
	return o
}

func int64OrZero(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// hAdminCouponSettingsGet GET /economy/coupons/settings
func (s *Server) hAdminCouponSettingsGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	ctx := r.Context()
	var activeUsage int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM coupon_usages WHERE status = 'reserved'`).Scan(&activeUsage); err != nil {
		s.log.Warn("coupon active usage count read failed", "error", err)
	}
	out := newPyObj()
	out.Set("enabled", s.couponsEnabled(ctx))
	out.Set("reserve_hours", s.couponReserveHours(ctx))
	out.Set("active_usage", activeUsage)
	writeJSON(w, http.StatusOK, out)
}

// hAdminCouponSettingsPut PUT /economy/coupons/settings（B13 族）
func (s *Server) hAdminCouponSettingsPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		optBoolField("enabled"),
		{name: "reserve_hours", kind: kindInt, optional: true, hasDef: true, def: nil, minLen: -1, maxLen: -1},
	})
	if !ok {
		return
	}
	// reserve_hours 的 ge/le 由 pydantic Field 承担（0~720）。
	var reserveHours *int64
	if v, has := fields["reserve_hours"]; has && v != nil {
		n := v.(int64)
		if n < 0 {
			writeFieldErrors(w, []fieldError{{
				typ: "greater_than_equal", loc: []any{"body", "reserve_hours"},
				msg: "Input should be greater than or equal to 0", input: PyNum{Raw: strconv.FormatInt(n, 10)},
				ctx: map[string]any{"ge": PyNum{Raw: "0"}},
			}})
			return
		}
		if n > 720 {
			writeFieldErrors(w, []fieldError{{
				typ: "less_than_equal", loc: []any{"body", "reserve_hours"},
				msg: "Input should be less than or equal to 720", input: PyNum{Raw: strconv.FormatInt(n, 10)},
				ctx: map[string]any{"le": PyNum{Raw: "720"}},
			}})
			return
		}
		reserveHours = &n
	}
	ctx := r.Context()
	if reserveHours != nil {
		if _, err := s.saveConfigTx(ctx, "coupons", []bizcfg.KeyValue{
			{Key: "coupon_reserve_hours", Value: strconv.FormatInt(*reserveHours, 10)},
		}, nil); err != nil {
			writeConfigErr(w, err)
			return
		}
	}
	details := newPyObj()
	if v, has := fields["enabled"]; has {
		details.Set("enabled", v)
	} else {
		details.Set("enabled", nil)
	}
	if reserveHours != nil {
		details.Set("reserve_hours", *reserveHours)
	} else {
		details.Set("reserve_hours", nil)
	}
	s.adminAuditSys(ctx, r, admin.ID, "economy_coupon_settings", details)
	out := newPyObj()
	out.Set("success", true)
	out.Set("enabled", s.couponsEnabled(ctx))
	if reserveHours != nil {
		out.Set("reserve_hours", *reserveHours)
	} else {
		out.Set("reserve_hours", s.couponReserveHours(ctx))
	}
	writeJSON(w, http.StatusOK, out)
}

// couponUsagesPayload 对齐 coupons_admin.coupon_usages_payload。
func (s *Server) couponUsagesPayload(ctx context.Context, limit int64, couponID *int64) (*PyObj, error) {
	if limit == 0 {
		limit = 30
	}
	limit = clampInt64(limit, 1, 200)
	where := ""
	args := []any{}
	if couponID != nil {
		where = " WHERE coupon_id = $1"
		args = append(args, *couponID)
	}
	args = append(args, limit)
	rows, err := s.pool.Query(ctx,
		`SELECT id, coupon_id, user_id, order_id, kind, status,
		        list_price::text, discount_amount::text, paid_amount::text,
		        created_at, closed_at
		 FROM coupon_usages`+where+` ORDER BY id DESC LIMIT $`+strconv.Itoa(len(args)),
		args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type usage struct {
		id, couponID, userID int64
		orderID              *string
		kind, status         *string
		list, discount, paid *string
		created, closed      *time.Time
	}
	var usages []usage
	var userIDs, couponIDs []int64
	for rows.Next() {
		var u usage
		if err := rows.Scan(&u.id, &u.couponID, &u.userID, &u.orderID,
			&u.kind, &u.status, &u.list, &u.discount, &u.paid,
			&u.created, &u.closed); err != nil {
			return nil, err
		}
		usages = append(usages, u)
		userIDs = append(userIDs, u.userID)
		couponIDs = append(couponIDs, u.couponID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	names := s.usernameMap(ctx, idSet(userIDs))
	codes := map[int64]string{}
	if len(couponIDs) > 0 {
		crows, err := s.pool.Query(ctx,
			`SELECT id, code FROM coupon_codes WHERE id = ANY($1)`, couponIDs)
		if err == nil {
			for crows.Next() {
				var id int64
				var code *string
				if err := crows.Scan(&id, &code); err == nil && code != nil {
					codes[id] = *code
				}
			}
			crows.Close()
		}
	}
	records := []any{}
	for _, u := range usages {
		o := newPyObj()
		o.Set("id", u.id)
		o.Set("coupon_id", u.couponID)
		o.Set("code", codes[u.couponID])
		o.Set("user_id", u.userID)
		if n, ok := names[u.userID]; ok {
			o.Set("username", n)
		} else {
			o.Set("username", fmt.Sprintf("用户 %d", u.userID))
		}
		o.Set("order_id", strPtrOrNil(u.orderID))
		o.Set("kind", strPtrOrNil(u.kind))
		o.Set("status", strPtrOrNil(u.status))
		lp := "0"
		if u.list != nil {
			lp = *u.list
		}
		o.Set("list_price", moneyFloat(lp))
		da := "0"
		if u.discount != nil {
			da = *u.discount
		}
		o.Set("discount_amount", moneyFloat(da))
		pa := "0"
		if u.paid != nil {
			pa = *u.paid
		}
		o.Set("paid_amount", moneyFloat(pa))
		o.Set("created_at", pyISOPtr(u.created))
		o.Set("closed_at", pyISOPtr(u.closed))
		records = append(records, o)
	}
	out := newPyObj()
	out.Set("records", records)
	return out, nil
}

func (s *Server) hAdminCouponUsages(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	limit, ok := queryIntBounded(w, r, "limit", 30, math.MinInt64, math.MaxInt64)
	if !ok {
		return
	}
	var couponID *int64
	if raw := r.URL.Query().Get("coupon_id"); raw != "" {
		n, ok := queryIntBounded(w, r, "coupon_id", 0, math.MinInt64, math.MaxInt64)
		if !ok {
			return
		}
		couponID = &n
	}
	payload, err := s.couponUsagesPayload(r.Context(), limit, couponID)
	if err != nil {
		writeInternalError(w, "admin_coupon_usages_coupon_usages_payload_failed")
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) hAdminCouponUsagesByID(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	couponID, ok := parseIntParam(w, params["coupon_id"], []any{"path", "coupon_id"})
	if !ok {
		return
	}
	limit, ok := queryIntBounded(w, r, "limit", 100, math.MinInt64, math.MaxInt64)
	if !ok {
		return
	}
	payload, err := s.couponUsagesPayload(r.Context(), limit, &couponID)
	if err != nil {
		writeInternalError(w, "admin_coupon_usages_by_id_coupon_usages_payload_failed")
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

// hAdminCouponsList GET /economy/coupons
func (s *Server) hAdminCouponsList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	limit, ok := queryIntBounded(w, r, "limit", 200, math.MinInt64, math.MaxInt64)
	if !ok {
		return
	}
	offset, ok := queryIntBounded(w, r, "offset", 0, math.MinInt64, math.MaxInt64)
	if !ok {
		return
	}
	if limit == 0 {
		limit = 200
	}
	limit = clampInt64(limit, 1, 500)
	if offset < 0 {
		offset = 0
	}
	kind := r.URL.Query().Get("kind")
	active := r.URL.Query().Get("active")
	search := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("search")))
	ctx := r.Context()
	where := ""
	args := []any{}
	if kind == "all" || kind == "subscription" || kind == "recharge" {
		args = append(args, kind)
		where += fmt.Sprintf(" AND kind = $%d", len(args))
	}
	if active == "true" || active == "false" {
		args = append(args, active == "true")
		where += fmt.Sprintf(" AND is_active = $%d", len(args))
	}
	if search != "" {
		args = append(args, "%"+search+"%")
		where += fmt.Sprintf(" AND code ILIKE $%d", len(args))
	}
	if where != "" {
		where = " WHERE " + strings.TrimPrefix(where, " AND ")
	}
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM coupon_codes`+where, args...).Scan(&total); err != nil {
		writeInternalError(w, "admin_coupons_list_count_query_failed")
		return
	}
	args = append(args, limit, offset)
	rows, err := s.pool.Query(ctx,
		`SELECT `+couponCols+` FROM coupon_codes`+where+
			` ORDER BY id DESC LIMIT $`+strconv.Itoa(len(args)-1)+
			` OFFSET $`+strconv.Itoa(len(args)), args...)
	if err != nil {
		writeInternalError(w, "admin_coupons_list_query_coupon_codes_failed")
		return
	}
	defer rows.Close()
	var coupons []*couponRow
	var ids []int64
	for rows.Next() {
		c, err := scanCoupon(rows)
		if err != nil {
			writeInternalError(w, "admin_coupons_list_scan_coupon_failed")
			return
		}
		coupons = append(coupons, c)
		ids = append(ids, c.ID)
	}
	if err := rows.Err(); err != nil {
		writeInternalError(w, "admin_coupons_list_rows_err_failed")
		return
	}
	stats, err := s.couponUsageStats(ctx, ids)
	if err != nil {
		writeInternalError(w, "admin_coupons_list_coupon_usage_stats_failed")
		return
	}
	items := []any{}
	for _, c := range coupons {
		items = append(items, s.couponSerialize(ctx, c, stats[c.ID]))
	}
	out := newPyObj()
	out.Set("enabled", s.couponsEnabled(ctx))
	out.Set("total", total)
	out.Set("offset", offset)
	out.Set("limit", limit)
	out.Set("coupons", items)
	writeJSON(w, http.StatusOK, out)
}

// ---------- refunds ----------

// hAdminRefunds GET /economy/refunds
func (s *Server) hAdminRefunds(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	limit, ok := queryIntBounded(w, r, "limit", 20, math.MinInt64, math.MaxInt64)
	if !ok {
		return
	}
	if limit == 0 {
		limit = 20
	}
	limit = clampInt64(limit, 1, 100)
	ctx := r.Context()
	rows, err := s.pool.Query(ctx,
		`SELECT order_id, user_id, status, refund_reason, refunded_at, closed_at
		 FROM subscription_orders
		 WHERE status IN ('refunded', 'closed')
		 ORDER BY created_at DESC LIMIT $1`, limit)
	if err != nil {
		writeInternalError(w, "admin_refunds_query_subscription_orders_failed")
		return
	}
	defer rows.Close()
	type rec struct {
		orderID  string
		userID   int64
		status   string
		reason   *string
		refunded *time.Time
		closed   *time.Time
	}
	var recs []rec
	var ids []int64
	for rows.Next() {
		var rc rec
		if err := rows.Scan(&rc.orderID, &rc.userID, &rc.status,
			&rc.reason, &rc.refunded, &rc.closed); err != nil {
			writeInternalError(w, "admin_refunds_scan_failed")
			return
		}
		recs = append(recs, rc)
		ids = append(ids, rc.userID)
	}
	if err := rows.Err(); err != nil {
		writeInternalError(w, "admin_refunds_rows_err_failed")
		return
	}
	names := s.usernameMap(ctx, idSet(ids))
	type outRec struct {
		obj *PyObj
		at  string
	}
	var outs []outRec
	for _, rc := range recs {
		o := newPyObj()
		o.Set("order_id", rc.orderID)
		o.Set("kind", "subscription")
		o.Set("status", rc.status)
		if n, ok := names[rc.userID]; ok {
			o.Set("username", n)
		} else {
			o.Set("username", fmt.Sprintf("用户 %d", rc.userID))
		}
		reason := ""
		if rc.reason != nil {
			reason = *rc.reason
		}
		o.Set("reason", reason)
		at := rc.refunded
		if at == nil {
			at = rc.closed
		}
		atStr := ""
		if at != nil {
			atStr = pyISOPtr(at).(string)
			o.Set("at", atStr)
		} else {
			o.Set("at", nil)
		}
		outs = append(outs, outRec{o, atStr})
	}
	sort.SliceStable(outs, func(i, j int) bool { return outs[i].at > outs[j].at })
	records := []any{}
	for _, o := range outs {
		records = append(records, o.obj)
	}
	if int64(len(records)) > limit {
		records = records[:limit]
	}
	out := newPyObj()
	out.Set("records", records)
	writeJSON(w, http.StatusOK, out)
}
