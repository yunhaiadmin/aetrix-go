package biz

import (
	"context"
	"fmt"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// 本文件是第 6 步 S7 的管理端优惠券写面（coupons_admin 的
// create / update / delete）；serialize 复用 econ_admin2.go 的
// couponSerialize（横切只许一套）。

const couponCodeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// parseCouponDT 对齐 coupons_admin._parse_dt。
func parseCouponDT(value *string) (*time.Time, string) {
	if value == nil {
		return nil, ""
	}
	text := strings.TrimSpace(*value)
	if text == "" {
		return nil, ""
	}
	text = strings.ReplaceAll(text, "T", " ")
	text = strings.ReplaceAll(text, "Z", "")
	layouts := []struct {
		layout string
		size   int
	}{
		{"2006-01-02 15:04:05", 19},
		{"2006-01-02 15:04", 16},
		{"2006-01-02", 10},
	}
	for _, l := range layouts {
		s := text
		if len(s) > l.size {
			s = s[:l.size]
		}
		if t, err := time.ParseInLocation(l.layout, s, time.Local); err == nil {
			return &t, ""
		}
	}
	return nil, fmt.Sprintf("时间格式无法识别：%s", *value)
}

// validateCouponKind 对齐 _validate_kind。
func validateCouponKind(kind string) string {
	if kind == "recharge" {
		return "充值类优惠券已下线：在线充值暂未开放，优惠券目前仅适用于订阅购买"
	}
	if kind != "all" && kind != "subscription" {
		return "适用范围必须是 all / subscription"
	}
	return ""
}

// validateCouponDiscount 对齐 _validate_discount。
func validateCouponDiscount(discountType string, value float64) string {
	if discountType != "percent" && discountType != "fixed" {
		return "折扣类型必须是 percent 或 fixed"
	}
	if discountType == "percent" {
		if value != float64(int64(value)) || value < 1 || value > 99 {
			return "百分比折扣的 value 必须在 1~99 之间（90 = 九折；100 = 实付 100%、优惠为 0，无意义）"
		}
		return ""
	}
	if value <= 0 {
		return "固定减免的 value 必须大于 0（单位：美元）"
	}
	return ""
}

// couponValueForStorage 对齐 _value_for_storage。
func couponValueForStorage(discountType string, value float64) string {
	if discountType == "percent" {
		return strconv.FormatInt(int64(value), 10)
	}
	text := strconv.FormatFloat(value, 'g', -1, 64)
	r, ok := ratParse(text)
	if !ok || r == nil {
		return text
	}
	return ratFormat(quantizeHalfEven(r, 2), 2)
}

// floatText 对齐 Decimal(str(float)) 的文本（落库 numeric 用）。
func floatText(v float64) string {
	return strconv.FormatFloat(v, 'g', -1, 64)
}

// genCouponCode 对齐 _gen_code（12 次重试）。
func (s *Server) genCouponCode(ctx context.Context) (string, error) {
	for i := 0; i < 12; i++ {
		code := randomFromAlphabet(couponCodeAlphabet, 10)
		existing, err := s.couponByCode(ctx, code)
		if err != nil {
			return "", err
		}
		if existing == nil {
			return code, nil
		}
	}
	return "", fmt.Errorf("exhausted")
}

// hAdminCouponCreate POST /api/admin/economy/coupons
func (s *Server) hAdminCouponCreate(w http.ResponseWriter, r *http.Request, _ map[string]string) {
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
		intField("count", 1, true),
		defStrField("code", "", 0, -1),
		defStrField("kind", "all", 0, -1),
		defStrField("discount_type", "percent", 0, -1),
		{name: "value", kind: kindAny, optional: true},
		{name: "min_amount", kind: kindAny, optional: true},
		{name: "max_discount", kind: kindAny, optional: true},
		{name: "realm_id", kind: kindInt, optional: true},
		{name: "plan_id", kind: kindInt, optional: true},
		intField("max_uses", 0, true),
		intField("per_user_limit", 1, true),
		optStrField("valid_from", -1),
		optStrField("valid_until", -1),
		intField("valid_days", 0, true),
		defStrField("note", "", 0, -1),
	})
	if !ok {
		return
	}
	count, _ := fields["count"].(int64)
	if count < 1 || count > 200 {
		typ := "greater_than_equal"
		msg := "Input should be greater than or equal to 1"
		if count > 200 {
			typ = "less_than_equal"
			msg = "Input should be less than or equal to 200"
		}
		writeFieldErrors(w, []fieldError{{loc: []any{"body", "count"}, msg: msg, typ: typ}})
		return
	}
	kind, _ := fields["kind"].(string)
	if msg := validateCouponKind(kind); msg != "" {
		writeDetail(w, http.StatusBadRequest, msg)
		return
	}
	discountType, _ := fields["discount_type"].(string)
	value := 90.0
	if v, present := body.Vals["value"]; present && v != nil {
		if n, isNum := v.(PyNum); isNum {
			value = pyNumFloat(n)
		}
	}
	if msg := validateCouponDiscount(discountType, value); msg != "" {
		writeDetail(w, http.StatusBadRequest, msg)
		return
	}
	var realmID, planID *int64
	if v, present := fields["realm_id"]; present && v != nil {
		id, _ := v.(int64)
		realmID = &id
		if realm, _ := s.realmByID(ctx, s.pool, id); realm == nil {
			writeDetail(w, http.StatusNotFound, "指定的服不存在")
			return
		}
	}
	if v, present := fields["plan_id"]; present && v != nil {
		id, _ := v.(int64)
		planID = &id
		plan, err := s.planByIDQ(ctx, s.pool, id)
		if err != nil || plan == nil {
			writeDetail(w, http.StatusNotFound, "指定的套餐不存在")
			return
		}
	}
	var validFrom, validUntil *time.Time
	if v, present := fields["valid_from"]; present && v != nil {
		str, _ := v.(string)
		t, errMsg := parseCouponDT(&str)
		if errMsg != "" {
			writeDetail(w, http.StatusBadRequest, errMsg)
			return
		}
		validFrom = t
	}
	if v, present := fields["valid_until"]; present && v != nil {
		str, _ := v.(string)
		t, errMsg := parseCouponDT(&str)
		if errMsg != "" {
			writeDetail(w, http.StatusBadRequest, errMsg)
			return
		}
		validUntil = t
	}
	validDays, _ := fields["valid_days"].(int64)
	if validUntil == nil && validDays > 0 {
		t := shanghaiNowNaive().AddDate(0, 0, int(validDays))
		validUntil = &t
	}
	if validFrom != nil && validUntil != nil && validUntil.Before(*validFrom) {
		writeDetail(w, http.StatusBadRequest, "失效时间不能早于生效时间")
		return
	}
	codeRaw, _ := fields["code"].(string)
	explicit := strings.ToUpper(strings.TrimSpace(codeRaw))
	if explicit != "" && count > 1 {
		writeDetail(w, http.StatusBadRequest, "指定优惠码时只能建一张，批量请用随机码")
		return
	}
	if explicit != "" && len([]rune(explicit)) > 32 {
		writeDetail(w, http.StatusBadRequest, "优惠码最长 32 个字符")
		return
	}
	codes := []string{}
	if explicit != "" {
		codes = append(codes, explicit)
	}
	for int64(len(codes)) < count {
		code, err := s.genCouponCode(ctx)
		if err != nil {
			writeCodedError(w, http.StatusInternalServerError, "admin_coupon_create_gen_coupon_code_failed", "优惠码生成失败，请重试")
			return
		}
		codes = append(codes, code)
	}
	for _, code := range codes {
		existing, err := s.couponByCode(ctx, code)
		if err != nil {
			writeInternalError(w, "admin_coupon_create_coupon_by_code_failed")
			return
		}
		if existing != nil {
			writeDetail(w, http.StatusBadRequest, fmt.Sprintf("优惠码 %s 已存在", code))
			return
		}
	}
	minAmount := 0.0
	if v, present := body.Vals["min_amount"]; present && v != nil {
		if n, isNum := v.(PyNum); isNum {
			minAmount = pyNumFloat(n)
		}
	}
	maxDiscount := 0.0
	if v, present := body.Vals["max_discount"]; present && v != nil {
		if n, isNum := v.(PyNum); isNum {
			maxDiscount = pyNumFloat(n)
		}
	}
	maxUses, _ := fields["max_uses"].(int64)
	perUserLimit, _ := fields["per_user_limit"].(int64)
	noteRaw, _ := fields["note"].(string)
	note := truncateRunes(strings.TrimSpace(noteRaw), 255)
	valueStored := couponValueForStorage(discountType, value)
	now := shanghaiNowNaive()
	createdIDs := []int64{}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeInternalError(w, "admin_coupon_create_tx_begin_failed")
		return
	}
	defer tx.Rollback(ctx)
	for _, code := range codes {
		var id int64
		err := tx.QueryRow(ctx,
			`INSERT INTO coupon_codes
			 (code, kind, discount_type, value, min_amount, max_discount,
			  realm_id, plan_id, max_uses, use_count, per_user_limit,
			  valid_from, valid_until, is_active, note, created_by,
			  created_at)
			 VALUES ($1, $2, $3, $4::numeric, $5::numeric, $6::numeric,
			  $7, $8, $9, 0, $10, $11, $12, true, $13, $14, $15)
			 RETURNING id`,
			code, kind, discountType, valueStored, floatText(minAmount),
			floatText(maxDiscount), realmID, planID, maxUses, perUserLimit,
			validFrom, validUntil, note, admin.ID, now).Scan(&id)
		if err != nil {
			writeInternalError(w, "admin_coupon_create_insert_coupon_codes_failed")
			return
		}
		createdIDs = append(createdIDs, id)
	}
	if err := tx.Commit(ctx); err != nil {
		writeInternalError(w, "admin_coupon_create_tx_commit_failed")
		return
	}
	s.auditSync(ctx, admin.ID, "economy_create_coupons", "coupon", nil,
		map[string]any{"codes": codes, "kind": kind,
			"discount_type": discountType, "value": value,
			"max_uses": maxUses, "per_user_limit": perUserLimit,
			"realm_id": realmID, "plan_id": planID}, clientIP(r))
	stats, _ := s.couponUsageStats(ctx, createdIDs)
	items := make([]any, 0, len(createdIDs))
	for _, id := range createdIDs {
		c, err := s.couponByID(ctx, id)
		if err != nil || c == nil {
			writeInternalError(w, "admin_coupon_create_coupon_by_id_failed")
			return
		}
		items = append(items, s.couponSerialize(ctx, c, stats[id]))
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("count", int64(len(createdIDs)))
	out.Set("coupons", items)
	writeJSON(w, http.StatusOK, out)
}

// hAdminCouponUpdate PUT /api/admin/economy/coupons/{coupon_id}
func (s *Server) hAdminCouponUpdate(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	couponID, err := strconv.ParseInt(params["coupon_id"], 10, 64)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "优惠券不存在")
		return
	}
	coupon, err := s.couponByID(ctx, couponID)
	if err != nil || coupon == nil {
		writeDetail(w, http.StatusNotFound, "优惠券不存在")
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		optStrField("kind", -1),
		optStrField("discount_type", -1),
		{name: "value", kind: kindAny, optional: true},
		{name: "min_amount", kind: kindAny, optional: true},
		{name: "max_discount", kind: kindAny, optional: true},
		{name: "realm_id", kind: kindInt, optional: true},
		{name: "plan_id", kind: kindInt, optional: true},
		{name: "max_uses", kind: kindInt, optional: true},
		{name: "per_user_limit", kind: kindInt, optional: true},
		optStrField("valid_from", -1),
		optStrField("valid_until", -1),
		optBoolField("is_active"),
		optStrField("note", -1),
	})
	if !ok {
		return
	}
	changed := map[string]any{}
	sets := []string{}
	args := []any{couponID}
	addSet := func(col string, val any) {
		args = append(args, val)
		sets = append(sets, fmt.Sprintf("%s = $%d", col, len(args)))
	}
	if v, present := fields["kind"]; present && v != nil {
		kind, _ := v.(string)
		if msg := validateCouponKind(kind); msg != "" {
			writeDetail(w, http.StatusBadRequest, msg)
			return
		}
		addSet("kind", kind)
		changed["kind"] = kind
	}
	_, typePresent := body.Vals["discount_type"]
	_, valuePresent := body.Vals["value"]
	if typePresent || valuePresent {
		newType := coupon.DiscountType
		if v, present := fields["discount_type"]; present && v != nil {
			newType, _ = v.(string)
		}
		newValue := decFloat(coupon.Value)
		if v, present := body.Vals["value"]; present && v != nil {
			if n, isNum := v.(PyNum); isNum {
				newValue = pyNumFloat(n)
			}
		}
		if msg := validateCouponDiscount(newType, newValue); msg != "" {
			writeDetail(w, http.StatusBadRequest, msg)
			return
		}
		addSet("discount_type", newType)
		changed["discount_type"] = newType
		stored := couponValueForStorage(newType, newValue)
		args = append(args, stored)
		sets = append(sets, fmt.Sprintf("value = $%d::numeric", len(args)))
		changed["value"] = moneyFloat(stored)
	}
	if v, present := body.Vals["min_amount"]; present && v != nil {
		f := 0.0
		if n, isNum := v.(PyNum); isNum {
			f = pyNumFloat(n)
		}
		if f < 0 {
			f = 0
		}
		args = append(args, floatText(f))
		sets = append(sets, fmt.Sprintf("min_amount = $%d::numeric", len(args)))
		changed["min_amount"] = moneyFloat(floatText(f))
	}
	if v, present := body.Vals["max_discount"]; present && v != nil {
		f := 0.0
		if n, isNum := v.(PyNum); isNum {
			f = pyNumFloat(n)
		}
		if f < 0 {
			f = 0
		}
		args = append(args, floatText(f))
		sets = append(sets, fmt.Sprintf("max_discount = $%d::numeric", len(args)))
		changed["max_discount"] = moneyFloat(floatText(f))
	}
	if v, present := fields["realm_id"]; present && v != nil {
		{
			id, _ := v.(int64)
			if id != 0 {
				if realm, _ := s.realmByID(ctx, s.pool, id); realm == nil {
					writeDetail(w, http.StatusNotFound, "指定的服不存在")
					return
				}
				addSet("realm_id", id)
				changed["realm_id"] = id
			} else {
				addSet("realm_id", nil)
				changed["realm_id"] = nil
			}
		}
	}
	if _, present := body.Vals["plan_id"]; present {
		v := body.Vals["plan_id"]
		if v == nil {
			addSet("plan_id", nil)
			changed["plan_id"] = nil
		} else if n, isNum := v.(PyNum); isNum {
			id, _ := n.Int64()
			if id != 0 {
				plan, err := s.planByIDQ(ctx, s.pool, id)
				if err != nil || plan == nil {
					writeDetail(w, http.StatusNotFound, "指定的套餐不存在")
					return
				}
				addSet("plan_id", id)
				changed["plan_id"] = id
			} else {
				addSet("plan_id", nil)
				changed["plan_id"] = nil
			}
		}
	}
	newFrom, newUntil := coupon.ValidFrom, coupon.ValidUntil
	if v, present := fields["max_uses"]; present && v != nil {
		mu, _ := v.(int64)
		var activeUse int64
		if err := s.pool.QueryRow(ctx,
			`SELECT count(*) FROM coupon_usages
			 WHERE coupon_id = $1 AND status IN ('reserved', 'consumed')`,
			couponID).Scan(&activeUse); err != nil {
			writeInternalError(w, "admin_coupon_update_active_use_count_failed")
			return
		}
		if mu != 0 && mu < activeUse {
			writeDetail(w, http.StatusBadRequest,
				fmt.Sprintf("该券已有 %d 次占用（含未支付订单），总次数不能低于这个数", activeUse))
			return
		}
		addSet("max_uses", mu)
		changed["max_uses"] = mu
	}
	if v, present := fields["per_user_limit"]; present && v != nil {
		pul, _ := v.(int64)
		addSet("per_user_limit", pul)
		changed["per_user_limit"] = pul
	}
	if v, present := fields["valid_from"]; present && v != nil {
		str, _ := v.(string)
		parsed, errMsg := parseCouponDT(&str)
		if errMsg != "" {
			writeDetail(w, http.StatusBadRequest, errMsg)
			return
		}
		t := parsed
		addSet("valid_from", t)
		newFrom = t
		changed["valid_from"] = pyISOPtr(t)
	}
	if v, present := fields["valid_until"]; present && v != nil {
		str, _ := v.(string)
		parsed, errMsg := parseCouponDT(&str)
		if errMsg != "" {
			writeDetail(w, http.StatusBadRequest, errMsg)
			return
		}
		t := parsed
		addSet("valid_until", t)
		newUntil = t
		changed["valid_until"] = pyISOPtr(t)
	}
	if newFrom != nil && newUntil != nil && newUntil.Before(*newFrom) {
		writeDetail(w, http.StatusBadRequest, "失效时间不能早于生效时间")
		return
	}
	if v, present := body.Vals["is_active"]; present && v != nil {
		if b, isBool := v.(bool); isBool {
			addSet("is_active", b)
			changed["is_active"] = b
		}
	}
	if v, present := fields["note"]; present && v != nil {
		note, _ := v.(string)
		note = truncateRunes(strings.TrimSpace(note), 255)
		addSet("note", note)
		changed["note"] = note
	}
	if len(sets) > 0 {
		q := `UPDATE coupon_codes SET ` + strings.Join(sets, ", ") + ` WHERE id = $1`
		if _, err := s.pool.Exec(ctx, q, args...); err != nil {
			writeInternalError(w, "admin_coupon_update_update_coupon_codes_failed")
			return
		}
	}
	s.auditSync(ctx, admin.ID, "economy_update_coupon", "coupon", &couponID,
		changed, clientIP(r))
	updated, err := s.couponByID(ctx, couponID)
	if err != nil || updated == nil {
		writeInternalError(w, "admin_coupon_update_coupon_by_id_failed")
		return
	}
	stats, _ := s.couponUsageStats(ctx, []int64{couponID})
	out := newPyObj()
	out.Set("success", true)
	out.Set("coupon", s.couponSerialize(ctx, updated, stats[couponID]))
	writeJSON(w, http.StatusOK, out)
}

// hAdminCouponDelete DELETE /api/admin/economy/coupons/{coupon_id}
func (s *Server) hAdminCouponDelete(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	couponID, err := strconv.ParseInt(params["coupon_id"], 10, 64)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "优惠券不存在")
		return
	}
	var code *string
	if err := s.pool.QueryRow(ctx,
		`SELECT code FROM coupon_codes WHERE id = $1`, couponID).Scan(&code); err != nil && err != pgx.ErrNoRows {
		writeInternalError(w, "admin_coupon_delete_code_lookup_failed")
		return
	}
	if code == nil {
		writeDetail(w, http.StatusNotFound, "优惠券不存在")
		return
	}
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM coupon_codes WHERE id = $1
		 AND NOT EXISTS (SELECT 1 FROM coupon_usages WHERE coupon_id = $1)`,
		couponID)
	if err != nil {
		writeInternalError(w, "admin_coupon_delete_delete_coupon_codes_failed")
		return
	}
	if tag.RowsAffected() == 0 {
		writeDetail(w, http.StatusBadRequest,
			"该优惠券已有核销记录，不能删除；请改为停用（历史订单需要保留优惠来源）")
		return
	}
	s.auditSync(ctx, admin.ID, "economy_delete_coupon", "coupon", &couponID,
		map[string]any{"code": *code}, clientIP(r))
	out := newPyObj()
	out.Set("success", true)
	out.Set("message", fmt.Sprintf("优惠券 %s 已删除", *code))
	writeJSON(w, http.StatusOK, out)
}

var _ = big.NewRat
var _ = pgx.ErrNoRows
