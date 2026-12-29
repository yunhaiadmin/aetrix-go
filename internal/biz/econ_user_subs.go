package biz

import (
	"fmt"
	"math"
	"net/http"
	"strconv"
	"time"
)

// 本文件是第 6 步 S7 的用户订阅面（api/user.py 订阅段）：
// 我的订阅 / 记录 / 取消 / 自动续费开关 / 公开套餐列表 /
// 会员卡码预检与核销。核销走 econ_codes.go 的 redeemCode。

// hMySubscriptions GET /api/user/subscriptions
func (s *Server) hMySubscriptions(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	full := s.fullUserByIDOpt(ctx, u.ID)
	if full == nil {
		writeInternalError(w, "my_subscriptions_full_user_lookup_failed")
		return
	}
	isSub := isSubAccount(full)
	ownerID := s.effectiveUserID(ctx, s.pool, full)
	rows, err := s.pool.Query(ctx,
		`SELECT `+subCols+` FROM user_subscriptions
		 WHERE user_id = $1 ORDER BY created_at DESC`, ownerID)
	if err != nil {
		writeInternalError(w, "my_subscriptions_query_user_subscriptions_failed")
		return
	}
	defer rows.Close()
	subs := []*subRow{}
	planIDs := []int64{}
	for rows.Next() {
		sub, err := scanSub(rows)
		if err != nil {
			writeInternalError(w, "my_subscriptions_scan_sub_failed")
			return
		}
		subs = append(subs, sub)
		planIDs = append(planIDs, int64PtrVal(sub.PlanID))
	}
	if err := rows.Err(); err != nil {
		writeInternalError(w, "my_subscriptions_rows_err_failed")
		return
	}
	planNames := map[int64]string{}
	if len(planIDs) > 0 {
		prows, err := s.pool.Query(ctx,
			`SELECT id, name FROM subscription_plans WHERE id = ANY($1)`,
			planIDs)
		if err == nil {
			defer prows.Close()
			for prows.Next() {
				var id int64
				var name string
				if err := prows.Scan(&id, &name); err == nil {
					planNames[id] = name
				}
			}
		}
	}
	realmNames := s.realmNamesAll(ctx)
	now := shanghaiNowNaive()
	items := make([]any, 0, len(subs))
	for _, sub := range subs {
		isCurrent := sub.Status == "active" && sub.EndDate != nil &&
			sub.EndDate.After(now)
		status := "expired"
		if isCurrent {
			status = "active"
		}
		planName, ok := planNames[int64PtrVal(sub.PlanID)]
		if !ok {
			planName = "未知套餐"
		}
		realmName := ""
		if sub.RealmID != nil {
			realmName = realmNames[*sub.RealmID]
		}
		daysLeft := int64(0)
		if sub.EndDate != nil {
			d := int64(math.Floor(sub.EndDate.Sub(now).Seconds() / 86400))
			if d > 0 {
				daysLeft = d
			}
		}
		o := newPyObj()
		o.Set("id", sub.ID)
		o.Set("plan_name", planName)
		// 线路大类（订阅页默认分段/续费不误切线）：行内选择优先，
		// 存量为空回缺省大类（国际线路）。
		lineCat := s.subLineCategory(ctx, nil, sub.ID)
		if lineCat == "" {
			lineCat = defaultLineCategory
		}
		o.Set("line_category", lineCat)
		o.Set("realm_id", intPtrOrNil(sub.RealmID))
		o.Set("realm_name", realmName)
		o.Set("start_date", pyISOPtr(sub.StartDate))
		o.Set("end_date", pyISOPtr(sub.EndDate))
		o.Set("status", status)
		o.Set("is_current", isCurrent)
		o.Set("auto_renew", sub.AutoRenew)
		o.Set("days_left", daysLeft)
		o.Set("shared_from_family", isSub)
		items = append(items, o)
	}
	writeJSON(w, http.StatusOK, items)
}

// hMySubscriptionRecords GET /api/user/subscriptions/records
func (s *Server) hMySubscriptionRecords(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	type record struct {
		timeKey string
		obj     *PyObj
	}
	records := []record{}
	orows, err := s.pool.Query(ctx,
		`SELECT `+subOrderCols+` FROM subscription_orders
		 WHERE user_id = $1 ORDER BY created_at DESC LIMIT 100`, u.ID)
	if err != nil {
		writeInternalError(w, "my_subscription_records_query_subscription_orders_failed")
		return
	}
	orders := []*subOrderRow{}
	orderedSubIDs := map[int64]bool{}
	for orows.Next() {
		o, err := scanSubOrder(orows)
		if err != nil {
			orows.Close()
			writeInternalError(w, "my_subscription_records_scan_sub_order_failed")
			return
		}
		orders = append(orders, o)
		if o.SubscriptionID != nil {
			orderedSubIDs[*o.SubscriptionID] = true
		}
	}
	orows.Close()
	if err := orows.Err(); err != nil {
		writeInternalError(w, "my_subscription_records_orders_rows_err_failed")
		return
	}
	subEnds := map[int64]*time.Time{}
	if len(orderedSubIDs) > 0 {
		ids := make([]int64, 0, len(orderedSubIDs))
		for id := range orderedSubIDs {
			ids = append(ids, id)
		}
		srows, err := s.pool.Query(ctx,
			`SELECT id, end_date FROM user_subscriptions WHERE id = ANY($1)`, ids)
		if err == nil {
			defer srows.Close()
			for srows.Next() {
				var id int64
				var end *time.Time
				if err := srows.Scan(&id, &end); err == nil {
					subEnds[id] = end
				}
			}
		}
	}
	for _, o := range orders {
		name := "订阅"
		if o.ItemName != nil && *o.ItemName != "" {
			name = *o.ItemName
		}
		var days any
		if d := int64PtrVal(o.DaysGranted); d != 0 {
			days = d
		}
		var amount any
		if o.Amount != "" {
			amount = decFloat(o.Amount)
		}
		var endPtr *time.Time
		if o.SubscriptionID != nil {
			endPtr = subEnds[*o.SubscriptionID]
		}
		obj := newPyObj()
		obj.Set("kind", "order")
		obj.Set("time", pyISOPtr(o.CreatedAt))
		obj.Set("name", name)
		obj.Set("days", days)
		obj.Set("amount", amount)
		obj.Set("status", o.Status)
		obj.Set("expires_at", pyISOPtr(endPtr))
		tk := ""
		if o.CreatedAt != nil {
			tk = o.CreatedAt.Format("2006-01-02T15:04:05.000000")
		}
		records = append(records, record{timeKey: tk, obj: obj})
	}
	srows2, err := s.pool.Query(ctx,
		`SELECT `+subCols+` FROM user_subscriptions
		 WHERE user_id = $1 ORDER BY created_at DESC LIMIT 100`, u.ID)
	if err != nil {
		writeInternalError(w, "my_subscription_records_query_user_subscriptions_failed")
		return
	}
	defer srows2.Close()
	subs := []*subRow{}
	planIDs := []int64{}
	for srows2.Next() {
		sub, err := scanSub(srows2)
		if err != nil {
			writeInternalError(w, "my_subscription_records_scan_sub_failed")
			return
		}
		subs = append(subs, sub)
		planIDs = append(planIDs, int64PtrVal(sub.PlanID))
	}
	if err := srows2.Err(); err != nil {
		writeInternalError(w, "my_subscription_records_subs_rows_err_failed")
		return
	}
	planNames := map[int64]string{}
	if len(planIDs) > 0 {
		prows, err := s.pool.Query(ctx,
			`SELECT id, name FROM subscription_plans WHERE id = ANY($1)`, planIDs)
		if err == nil {
			defer prows.Close()
			for prows.Next() {
				var id int64
				var name string
				if err := prows.Scan(&id, &name); err == nil {
					planNames[id] = name
				}
			}
		}
	}
	now := shanghaiNowNaive()
	for _, sub := range subs {
		if orderedSubIDs[sub.ID] {
			continue
		}
		planName, ok := planNames[int64PtrVal(sub.PlanID)]
		if !ok {
			planName = "未知套餐"
		}
		var days any
		if sub.StartDate != nil && sub.EndDate != nil {
			days = int64(math.Floor(
				sub.EndDate.Sub(*sub.StartDate).Seconds() / 86400))
		}
		status := "expired"
		if sub.Status == "cancelled" {
			status = "cancelled"
		} else if sub.Status == "active" && sub.EndDate != nil &&
			sub.EndDate.After(now) {
			status = "active"
		}
		obj := newPyObj()
		obj.Set("kind", "grant")
		obj.Set("time", pyISOPtr(sub.CreatedAt))
		obj.Set("name", planName)
		obj.Set("days", days)
		obj.Set("amount", nil)
		obj.Set("status", status)
		obj.Set("expires_at", pyISOPtr(sub.EndDate))
		tk := ""
		if sub.CreatedAt != nil {
			tk = sub.CreatedAt.Format("2006-01-02T15:04:05.000000")
		}
		records = append(records, record{timeKey: tk, obj: obj})
	}
	// 按 time 字符串降序（Python 以 isoformat 字符串排序、None 当 ""）。
	for i := 0; i < len(records); i++ {
		for j := i + 1; j < len(records); j++ {
			if records[j].timeKey > records[i].timeKey {
				records[i], records[j] = records[j], records[i]
			}
		}
	}
	if len(records) > 100 {
		records = records[:100]
	}
	items := make([]any, 0, len(records))
	for _, rec := range records {
		items = append(items, rec.obj)
	}
	out := newPyObj()
	out.Set("records", items)
	writeJSON(w, http.StatusOK, out)
}

// hMySubscriptionCancel POST /api/user/subscriptions/{sub_id}/cancel
func (s *Server) hMySubscriptionCancel(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	subID, err := strconv.ParseInt(params["sub_id"], 10, 64)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "订阅不存在")
		return
	}
	sub, err := scanSub(s.pool.QueryRow(ctx,
		`SELECT `+subCols+` FROM user_subscriptions
		 WHERE id = $1 AND user_id = $2`, subID, u.ID))
	if err != nil || sub == nil {
		writeDetail(w, http.StatusNotFound, "订阅不存在")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	if sub.Status == "cancelled" {
		out.Set("message", "订阅已取消")
		writeJSON(w, http.StatusOK, out)
		return
	}
	now := shanghaiNowNaive()
	if _, err := s.pool.Exec(ctx,
		`UPDATE user_subscriptions SET status = 'cancelled',
		 auto_renew = false, updated_at = $3 WHERE id = $1 AND user_id = $2`,
		subID, u.ID, now); err != nil {
		writeInternalError(w, "my_subscription_cancel_update_user_subscriptions_failed")
		return
	}
	out.Set("message", "订阅已终止")
	writeJSON(w, http.StatusOK, out)
}

// hMySubscriptionAutoRenew POST /api/user/subscriptions/{sub_id}/auto-renew
func (s *Server) hMySubscriptionAutoRenew(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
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
		{Name: "enabled", Kind: KindBool},
	})
	if !ok {
		return
	}
	enabled, _ := fields["enabled"].(bool)
	sub, err := scanSub(s.pool.QueryRow(ctx,
		`SELECT `+subCols+` FROM user_subscriptions
		 WHERE id = $1 AND user_id = $2`, subID, u.ID))
	if err != nil || sub == nil {
		writeDetail(w, http.StatusNotFound, "订阅不存在")
		return
	}
	if sub.Status == "cancelled" {
		writeDetail(w, http.StatusBadRequest, "订阅已终止，不能设置自动续费")
		return
	}
	now := shanghaiNowNaive()
	if _, err := s.pool.Exec(ctx,
		`UPDATE user_subscriptions SET auto_renew = $3, updated_at = $4
		 WHERE id = $1 AND user_id = $2`, subID, u.ID, enabled, now); err != nil {
		writeInternalError(w, "my_subscription_auto_renew_update_user_subscriptions_failed")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("auto_renew", enabled)
	if enabled {
		out.Set("message", "自动续费已开启")
	} else {
		out.Set("message", "自动续费已关闭")
	}
	writeJSON(w, http.StatusOK, out)
}

// hSubscriptionPlans GET /api/user/subscription-plans（公开）
func (s *Server) hSubscriptionPlans(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	var scopeRealm *int64
	if raw := r.URL.Query().Get("realm_id"); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n != 0 {
			scopeRealm = &n
		} else if err != nil {
			writeDetail(w, http.StatusUnprocessableEntity, "realm_id 必须是整数")
			return
		}
	} else {
		active := activeRealmIDOrZero(ctx, s)
		scopeRealm = &active
	}
	q := `SELECT ` + planCols + ` FROM subscription_plans WHERE is_active = true`
	args := []any{}
	if scopeRealm != nil {
		q += ` AND realm_id = $1`
		args = append(args, *scopeRealm)
	}
	q += ` ORDER BY sort_order, id`
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		writeInternalError(w, "subscription_plans_query_subscription_plans_failed")
		return
	}
	defer rows.Close()
	realmNames := s.realmNamesAll(ctx)
	items := []any{}
	for rows.Next() {
		p, err := scanPlan(rows)
		if err != nil {
			writeInternalError(w, "subscription_plans_scan_plan_failed")
			return
		}
		realmName := ""
		if p.RealmID != nil {
			realmName = realmNames[*p.RealmID]
		}
		o := newPyObj()
		o.Set("id", p.ID)
		o.Set("name", p.Name)
		o.Set("description", p.Description)
		o.Set("price", decFloat(p.Price))
		o.Set("duration_days", intPtrOrNil(p.DurationDays))
		o.Set("features", rawJSONValue(p.Features))
		o.Set("is_popular", p.IsPopular)
		o.Set("realm_id", intPtrOrNil(p.RealmID))
		o.Set("realm_name", realmName)
		items = append(items, o)
	}
	if err := rows.Err(); err != nil {
		writeInternalError(w, "subscription_plans_rows_err_failed")
		return
	}
	writeJSON(w, http.StatusOK, items)
}

// rawJSONValue 把 JSON 文本列转回原始 JSON 值（无/坏 → nil）。
func rawJSONValue(text *string) any {
	if text == nil || *text == "" {
		return nil
	}
	v, err := ParsePyJSON([]byte(*text))
	if err != nil {
		return nil
	}
	return v
}

// ---------- 会员卡码预检 / 核销 ----------

// hMembershipRedeemPreview POST /api/user/membership/redeem/preview
func (s *Server) hMembershipRedeemPreview(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		reqStrField("code"),
	})
	if !ok {
		return
	}
	code, _ := fields["code"].(string)
	allowed, _ := s.limiter.Check(fmt.Sprintf("code_preview:%d", u.ID), 60, 60)
	result, err := s.previewCode(ctx, s.pool, code, &u.Username)
	if err != nil {
		writeInternalError(w, "membership_redeem_preview_preview_code_failed")
		return
	}
	if ecVal, present := result.Vals["error_code"]; present {
		if ec, isStr := ecVal.(string); isStr && clearlyInvalidCodeErrors[ec] {
			writeJSON(w, http.StatusOK, result)
			return
		}
	}
	if !allowed {
		writeDetail(w, http.StatusTooManyRequests, "操作过于频繁，请稍后再试")
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// hMembershipRedeem POST /api/user/membership/redeem
func (s *Server) hMembershipRedeem(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	full := s.fullUserByIDOpt(ctx, u.ID)
	if full == nil {
		writeInternalError(w, "membership_redeem_full_user_lookup_failed")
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
		reqStrField("code"),
	})
	if !ok {
		return
	}
	code, _ := fields["code"].(string)
	if allowed, _ := s.limiter.Check(fmt.Sprintf("code_redeem:%d", u.ID), 10, 60); !allowed {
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
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeInternalError(w, "membership_redeem_tx_begin_failed")
		return
	}
	defer tx.Rollback(ctx)
	outcome, rerr := s.redeemCode(ctx, tx, full, code)
	if rerr != nil {
		writeInternalError(w, "membership_redeem_redeem_code_failed")
		return
	}
	successVal, _ := outcome.obj.Get("success")
	if successVal != true {
		if outcome.honeypot {
			if err := tx.Commit(ctx); err != nil {
				writeInternalError(w, "membership_redeem_honeypot_tx_commit_failed")
				return
			}
		}
		msgVal, _ := outcome.obj.Get("message")
		msg, _ := msgVal.(string)
		if msg == "" {
			msg = "卡码无效"
		}
		ecVal, _ := outcome.obj.Get("error_code")
		ec, _ := ecVal.(string)
		writeDetailErrCode(w, http.StatusBadRequest, msg, ec)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeInternalError(w, "membership_redeem_tx_commit_failed")
		return
	}
	if outcome.whitelist {
		_, _ = s.ensureWhitelistSerials(ctx)
	}
	writeJSON(w, http.StatusOK, outcome.obj)
}

var _ = time.Now
