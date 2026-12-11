package biz

import (
	"context"
	"crypto/rand"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// 本文件是 S6 的邀请用户面（api/invitation.py 读端点）：
// /api/user/invite/config|my-code|records|rebates|trial-codes。
// 写端点（regenerate / 生成码 / 领取）归 S7。my-code 的无码自动
// 生成是该 GET 的既有语义（任务书列入范围），1:1 复刻。

// ---------- invite_rebate.config_snapshot ----------

// rebateIntConfig 对齐 invite_rebate._int_config（ttl=0 直查，
// 缺行用 str(default) 作默认再 int() 解析）。
func (s *Server) rebateIntConfig(ctx context.Context, key string, def int64) int64 {
	raw := s.ecfgDirect(ctx, s.pool, key, strconv.FormatInt(def, 10))
	n, err := parsePyIntStrict(raw)
	if err != nil {
		return def
	}
	return n
}

// parsePyIntStrict 对齐 Python int(str.strip())（十进制整数串）。
func parsePyIntStrict(raw string) (int64, error) {
	t := strings.TrimSpace(raw)
	neg := false
	if strings.HasPrefix(t, "+") {
		t = t[1:]
	} else if strings.HasPrefix(t, "-") {
		neg = true
		t = t[1:]
	}
	if t == "" {
		return 0, errBadInt
	}
	var n int64
	for _, c := range t {
		if c < '0' || c > '9' {
			return 0, errBadInt
		}
		n = n*10 + int64(c-'0')
	}
	if neg {
		n = -n
	}
	return n, nil
}

var errBadInt = &simpleError{msg: "bad int"}

type simpleError struct{ msg string }

func (e *simpleError) Error() string { return e.msg }

func clampInt64(v, lo, hi int64) int64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// rebateConfigSnapshot 对齐 invite_rebate.config_snapshot。
func (s *Server) rebateConfigSnapshot(ctx context.Context) *PyObj {
	mode := strings.ToLower(strings.TrimSpace(
		s.ecfgDirect(ctx, s.pool, "wallet_invite_rebate_mode", "tiered")))
	if mode != "flat" && mode != "tiered" {
		mode = "tiered"
	}
	out := newPyObj()
	out.Set("mode", mode)
	out.Set("percent", clampInt64(s.rebateIntConfig(ctx,
		"wallet_invite_rebate_percent", 5), 0, 100))
	out.Set("cap_fen", maxInt64(s.rebateIntConfig(ctx,
		"wallet_invite_rebate_cap", 0), 0))
	out.Set("tier_threshold_fen", maxInt64(s.rebateIntConfig(ctx,
		"wallet_invite_rebate_tier_threshold", 5000), 0))
	out.Set("tier_percent", clampInt64(s.rebateIntConfig(ctx,
		"wallet_invite_rebate_tier_percent", 1), 0, 100))
	return out
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// ---------- invite_trial.config / welfare_status ----------

var trialDefaults = map[string]string{
	"invite_trial_enabled":         "true",
	"invite_trial_days":            "0",
	"invite_welfare_monthly_limit": "2",
	"invite_welfare_min_paid_fen":  "1000",
	"invite_trial_plan_id":         "0",
}

// trialRaw 对齐 invite_trial._raw（ttl=0、strip）。
func (s *Server) trialRaw(ctx context.Context, key string) string {
	return strings.TrimSpace(s.ecfgDirect(ctx, s.pool, key, trialDefaults[key]))
}

// trialInt 对齐 invite_trial._int：int(float(raw)) 后钳制。
func (s *Server) trialInt(ctx context.Context, key string, lo, hi int64) int64 {
	raw := s.trialRaw(ctx, key)
	if raw == "" {
		raw = trialDefaults[key]
	}
	f, err := parsePyFloat(raw)
	if err != nil {
		d, _ := parsePyIntStrict(trialDefaults[key])
		return clampInt64(d, lo, hi)
	}
	return clampInt64(int64(f), lo, hi)
}

// trialConfig 对齐 invite_trial.config。
func (s *Server) trialConfig(ctx context.Context) *PyObj {
	out := newPyObj()
	out.Set("enabled", truthyStr(s.trialRaw(ctx, "invite_trial_enabled")))
	out.Set("days", s.trialInt(ctx, "invite_trial_days", 0, 3650))
	out.Set("monthly_limit", s.trialInt(ctx, "invite_welfare_monthly_limit", 0, 1000))
	out.Set("min_paid_fen", s.trialInt(ctx, "invite_welfare_min_paid_fen", 0, 100000000))
	out.Set("plan_id", s.trialInt(ctx, "invite_trial_plan_id", 0, 100000000))
	return out
}

// trialPolicyPayload 对齐 invite_trial.policy_payload。
func (s *Server) trialPolicyPayload(ctx context.Context) *PyObj {
	cfg := s.trialConfig(ctx)
	out := newPyObj()
	for _, k := range cfg.Keys {
		out.Set(k, cfg.Vals[k])
	}
	enabled := cfg.Vals["enabled"].(bool)
	days := cfg.Vals["days"].(int64)
	limit := cfg.Vals["monthly_limit"].(int64)
	out.Set("active", enabled && days > 0 && limit > 0)
	return out
}

// trialPlanSummary 对齐 invite_trial.trial_plan_summary。
func (s *Server) trialPlanSummary(ctx context.Context, cfg *PyObj) *PyObj {
	planID := cfg.Vals["plan_id"].(int64)
	out := newPyObj()
	if planID != 0 {
		var name *string
		var entsText *string
		err := s.pool.QueryRow(ctx,
			`SELECT name, entitlements::text FROM subscription_plans WHERE id = $1`,
			planID).Scan(&name, &entsText)
		if err == nil && name != nil {
			out.Set("plan_id", planID)
			out.Set("plan_name", *name)
			var traffic any
			if entsText != nil {
				if v, jerr := ParsePyJSON([]byte(*entsText)); jerr == nil {
					if obj, ok := v.(*PyObj); ok {
						if tv, present := obj.Vals["monthly_traffic_bytes"]; present {
							switch t := tv.(type) {
							case PyNum:
								if n, ok2 := t.Int64(); ok2 {
									if n != 0 {
										traffic = n
									}
								} else if f, ferr := parsePyFloat(t.Raw); ferr == nil && f != 0 {
									traffic = int64(f)
								}
							case bool:
								if t {
									traffic = int64(1)
								}
							case string:
								if n, nerr := parsePyIntStrict(t); nerr == nil && n != 0 {
									traffic = n
								}
							}
						}
					}
				}
			}
			out.Set("monthly_traffic_bytes", traffic)
			return out
		}
	}
	var planIDOut any
	if planID != 0 {
		planIDOut = planID
	}
	out.Set("plan_id", planIDOut)
	out.Set("plan_name", "试用套餐")
	out.Set("monthly_traffic_bytes", nil)
	return out
}

// welfareStatus 对齐 invite_trial.welfare_status。
func (s *Server) welfareStatus(ctx context.Context, userID int64) (*PyObj, error) {
	cfg := s.trialConfig(ctx)
	var paidFen int64
	err := s.pool.QueryRow(ctx,
		`SELECT coalesce(sum(credit_usd_fen), 0) FROM wallet_topup_orders
		 WHERE user_id = $1 AND status = 'paid'`, userID).Scan(&paidFen)
	if err != nil {
		return nil, err
	}
	now := shanghaiNowNaive()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	var generated int64
	err = s.pool.QueryRow(ctx,
		`SELECT count(*) FROM invite_trial_codes
		 WHERE creator_id = $1 AND created_at >= $2`, userID, monthStart).Scan(&generated)
	if err != nil {
		return nil, err
	}
	split := map[string]int64{"pending": 0, "used": 0}
	rows, err := s.pool.Query(ctx,
		`SELECT status, count(*) FROM invite_trial_codes
		 WHERE creator_id = $1 AND created_at >= $2 GROUP BY status`,
		userID, monthStart)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var st string
		var cnt int64
		if err := rows.Scan(&st, &cnt); err != nil {
			return nil, err
		}
		if _, ok := split[st]; ok {
			split[st] = cnt
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	limit := cfg.Vals["monthly_limit"].(int64)
	days := cfg.Vals["days"].(int64)
	enabled := cfg.Vals["enabled"].(bool)
	minPaid := cfg.Vals["min_paid_fen"].(int64)
	remaining := limit - generated
	if remaining < 0 {
		remaining = 0
	}
	out := newPyObj()
	for _, k := range cfg.Keys {
		out.Set(k, cfg.Vals[k])
	}
	out.Set("used_this_month", generated)
	out.Set("pending_this_month", split["pending"])
	out.Set("used_codes_this_month", split["used"])
	out.Set("remaining_this_month", remaining)
	out.Set("inviter_paid_fen", paidFen)
	out.Set("eligible", enabled && days > 0 && limit > 0 &&
		generated < limit && paidFen >= minPaid)
	out.Set("plan", s.trialPlanSummary(ctx, cfg))
	return out, nil
}

// ---------- 邀请配置 ----------

// inviteConfig 对齐 api/invitation.get_invite_config。
func (s *Server) inviteConfig(ctx context.Context) *PyObj {
	out := newPyObj()
	enabledRaw := s.econConfig(ctx, "invitation_enabled", "true")
	out.Set("enabled", strings.ToLower(strings.TrimSpace(enabledRaw)) == "true")
	out.Set("rebate", s.rebateConfigSnapshot(ctx))
	out.Set("trial", s.trialConfig(ctx))
	return out
}

// hInviteConfig GET /api/user/invite/config（公开）
func (s *Server) hInviteConfig(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	writeJSON(w, http.StatusOK, s.inviteConfig(r.Context()))
}

// ---------- 返利汇总 ----------

type rebateTotals struct {
	Credited string
	Pending  string
	Reversed string
	Count    int64
}

// totalsForInviter 对齐 invite_rebate.totals_for_inviter。
func (s *Server) totalsForInviter(ctx context.Context, inviterID int64) (rebateTotals, error) {
	t := rebateTotals{Credited: "0.00", Pending: "0.00", Reversed: "0.00"}
	rows, err := s.pool.Query(ctx,
		`SELECT status, coalesce(sum(rebate_amount), 0)::text, count(id)
		 FROM invite_rebate_accruals WHERE inviter_id = $1 GROUP BY status`,
		inviterID)
	if err != nil {
		return t, err
	}
	defer rows.Close()
	for rows.Next() {
		var status, total string
		var cnt int64
		if err := rows.Scan(&status, &total, &cnt); err != nil {
			return t, err
		}
		t.Count += cnt
		switch status {
		case "credited":
			t.Credited = decMoney2(total)
		case "pending":
			t.Pending = decMoney2(total)
		case "reversed":
			t.Reversed = decMoney2(total)
		}
	}
	return t, rows.Err()
}

// maskUsername 对齐 api/invitation._mask_username。
func maskUsername(name *string) string {
	s := ""
	if name != nil {
		s = strings.TrimSpace(*name)
	}
	if s == "" {
		return "已注销"
	}
	runes := []rune(s)
	switch {
	case len(runes) == 1:
		return "*"
	case len(runes) == 2:
		return string(runes[0]) + "*"
	default:
		return string(runes[0]) + "***" + string(runes[len(runes)-1])
	}
}

// accrualDTO 对齐 invite_rebate.accrual_dto。
func accrualDTO(id, inviterID, inviteeID int64, inviteeName string,
	source, sourceRef *string, paidAmount, rebateAmount string,
	percent *int64, status string, createdAt, creditedAt *time.Time) *PyObj {
	o := newPyObj()
	o.Set("id", id)
	o.Set("inviter_id", inviterID)
	o.Set("invitee_id", inviteeID)
	o.Set("invitee_username", inviteeName)
	o.Set("source", strPtrOrNil(source))
	o.Set("source_ref", strPtrOrNil(sourceRef))
	o.Set("paid_amount", decMoney2(paidAmount))
	o.Set("rebate_amount", decMoney2(rebateAmount))
	o.Set("amount", decMoney2(rebateAmount))
	var pct int64
	if percent != nil {
		pct = *percent
	}
	o.Set("percent", pct)
	o.Set("status", status)
	o.Set("created_at", pyISOPtr(createdAt))
	o.Set("credited_at", pyISOPtr(creditedAt))
	return o
}

const accrualCols = `id, inviter_id, invitee_id, source, source_ref, paid_amount::text, rebate_amount::text, percent, status, created_at, credited_at, wallet_ledger_id, reversal_owed, reversed_at`

type accrualRow struct {
	ID             int64
	InviterID      int64
	InviteeID      int64
	Source         *string
	SourceRef      *string
	PaidAmount     string
	RebateAmount   string
	Percent        *int64
	Status         string
	CreatedAt      *time.Time
	CreditedAt     *time.Time
	WalletLedgerID *int64
	ReversalOwed   bool
	ReversedAt     *time.Time
}

func scanAccrual(row interface{ Scan(...any) error }) (*accrualRow, error) {
	a := &accrualRow{}
	var owed *bool
	err := row.Scan(&a.ID, &a.InviterID, &a.InviteeID, &a.Source, &a.SourceRef,
		&a.PaidAmount, &a.RebateAmount, &a.Percent, &a.Status, &a.CreatedAt,
		&a.CreditedAt, &a.WalletLedgerID, &owed, &a.ReversedAt)
	if err == nil && owed != nil {
		a.ReversalOwed = *owed
	}
	return a, err
}

func (a *accrualRow) dto(inviteeName string) *PyObj {
	return accrualDTO(a.ID, a.InviterID, a.InviteeID, inviteeName, a.Source,
		a.SourceRef, a.PaidAmount, a.RebateAmount, a.Percent, a.Status,
		a.CreatedAt, a.CreditedAt)
}

// ---------- my-code ----------

const inviteAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

func genInviteCode() string {
	out := make([]byte, 6)
	for i := range out {
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(inviteAlphabet))))
		out[i] = inviteAlphabet[n.Int64()]
	}
	return string(out)
}

// hInviteMyCode GET /api/user/invite/my-code（无码自动生成）
func (s *Server) hInviteMyCode(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	u, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	ctx := r.Context()
	var codeStr string
	var useCount, maxUses *int64
	err := s.pool.QueryRow(ctx,
		`SELECT code, use_count, max_uses FROM invitation_codes
		 WHERE user_id = $1 AND is_active = true`, u.ID).
		Scan(&codeStr, &useCount, &maxUses)
	if err == pgx.ErrNoRows {
		// _create_self_code：生成 + 提交，撞号重试一次。
		created := false
		for attempt := 0; attempt < 2 && !created; attempt++ {
			candidate := genInviteCode()
			var newID int64
			err := s.pool.QueryRow(ctx,
				`INSERT INTO invitation_codes
				 (code, user_id, reward_points, use_count, max_uses, is_active, created_at)
				 VALUES ($1, $2, 0, 0, 100, true, $3) RETURNING id`,
				candidate, u.ID, shanghaiNowNaive()).Scan(&newID)
			if err == nil {
				codeStr = candidate
				zero := int64(0)
				useCount = &zero
				hundred := int64(100)
				maxUses = &hundred
				created = true
			}
		}
		if !created {
			writeCodedError(w, http.StatusInternalServerError, "invite_my_code_code_generate_failed", "邀请码生成失败，请重试")
			return
		}
	} else if err != nil {
		writeInternalError(w, "invite_my_code_lookup_failed")
		return
	}
	var invitedCount int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM invitation_records WHERE inviter_id = $1`,
		u.ID).Scan(&invitedCount); err != nil {
		writeInternalError(w, "invite_my_code_invited_count_query_failed")
		return
	}
	totals, err := s.totalsForInviter(ctx, u.ID)
	if err != nil {
		writeInternalError(w, "invite_my_code_totals_for_inviter_failed")
		return
	}
	welfare, err := s.welfareStatus(ctx, u.ID)
	if err != nil {
		writeInternalError(w, "invite_my_code_welfare_status_failed")
		return
	}
	uc := int64(0)
	if useCount != nil {
		uc = *useCount
	}
	out := newPyObj()
	out.Set("code", codeStr)
	out.Set("use_count", uc)
	out.Set("max_uses", intPtrOrNil(maxUses))
	out.Set("invited_count", invitedCount)
	out.Set("username", u.Username)
	out.Set("config", s.inviteConfig(ctx))
	rt := newPyObj()
	rt.Set("credited", totals.Credited)
	rt.Set("pending", totals.Pending)
	rt.Set("count", totals.Count)
	out.Set("rebate_totals", rt)
	out.Set("welfare", welfare)
	writeJSON(w, http.StatusOK, out)
}

// ---------- records ----------

// hInviteRecords GET /api/user/invite/records
func (s *Server) hInviteRecords(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	u, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	limit, ok := reqQueryInt(w, r, "limit", 50)
	if !ok {
		return
	}
	if limit > 200 {
		limit = 200
	}
	ctx := r.Context()
	type recRow struct {
		id           int64
		inviteeID    int64
		rewardPoints *int64
		createdAt    *time.Time
	}
	var recs []recRow
	rows, err := s.pool.Query(ctx,
		`SELECT id, invitee_id, reward_points, created_at
		 FROM invitation_records WHERE inviter_id = $1
		 ORDER BY created_at DESC LIMIT $2`, u.ID, limit)
	if err != nil {
		writeInternalError(w, "invite_records_query_invitation_records_failed")
		return
	}
	defer rows.Close()
	inviteeIDs := []int64{}
	for rows.Next() {
		var rec recRow
		if err := rows.Scan(&rec.id, &rec.inviteeID, &rec.rewardPoints, &rec.createdAt); err != nil {
			writeInternalError(w, "invite_records_scan_failed")
			return
		}
		recs = append(recs, rec)
		inviteeIDs = append(inviteeIDs, rec.inviteeID)
	}
	if err := rows.Err(); err != nil {
		writeInternalError(w, "invite_records_rows_err_failed")
		return
	}
	names := s.usernamesByID(ctx, s.pool, inviteeIDs)
	paidSet := map[int64]bool{}
	rebateByInvitee := map[int64]string{}
	if len(inviteeIDs) > 0 {
		prows, err := s.pool.Query(ctx,
			`SELECT DISTINCT user_id FROM subscription_orders
			 WHERE user_id = ANY($1) AND status = 'paid'`, inviteeIDs)
		if err == nil {
			defer prows.Close()
			for prows.Next() {
				var id int64
				if err := prows.Scan(&id); err == nil {
					paidSet[id] = true
				}
			}
		}
		// totals_by_invitee 现行实现无 status 过滤（docstring 写
		// pending+credited、代码全状态合计——按代码对齐）。
		rrows, err := s.pool.Query(ctx,
			`SELECT invitee_id, coalesce(sum(rebate_amount), 0)::text
			 FROM invite_rebate_accruals
			 WHERE inviter_id = $1 AND invitee_id = ANY($2)
			 GROUP BY invitee_id`, u.ID, inviteeIDs)
		if err == nil {
			defer rrows.Close()
			for rrows.Next() {
				var id int64
				var total string
				if err := rrows.Scan(&id, &total); err == nil {
					rebateByInvitee[id] = decMoney2(total)
				}
			}
		}
	}
	items := []any{}
	for _, rec := range recs {
		o := newPyObj()
		o.Set("id", rec.id)
		var namePtr *string
		if n, ok := names[rec.inviteeID]; ok {
			namePtr = &n
		}
		o.Set("invitee_username", maskUsername(namePtr))
		o.Set("reward_points", intPtrOrNil(rec.rewardPoints))
		o.Set("paid", paidSet[rec.inviteeID])
		total := "0.00"
		if t, ok := rebateByInvitee[rec.inviteeID]; ok {
			total = t
		}
		o.Set("rebate_total", decFloat(total))
		o.Set("created_at", pyISOPtr(rec.createdAt))
		items = append(items, o)
	}
	out := newPyObj()
	out.Set("total", int64(len(items)))
	out.Set("records", items)
	writeJSON(w, http.StatusOK, out)
}

// ---------- rebates ----------

// hInviteRebates GET /api/user/invite/rebates
func (s *Server) hInviteRebates(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	u, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	limit, ok := reqQueryInt(w, r, "limit", 50)
	if !ok {
		return
	}
	if limit > 200 {
		limit = 200
	}
	ctx := r.Context()
	rows, err := s.pool.Query(ctx,
		`SELECT `+accrualCols+` FROM invite_rebate_accruals
		 WHERE inviter_id = $1 ORDER BY id DESC LIMIT $2`, u.ID, limit)
	if err != nil {
		writeInternalError(w, "invite_rebates_query_invite_rebate_accruals_failed")
		return
	}
	defer rows.Close()
	var accs []*accrualRow
	inviteeIDs := []int64{}
	for rows.Next() {
		a, err := scanAccrual(rows)
		if err != nil {
			writeInternalError(w, "invite_rebates_scan_accrual_failed")
			return
		}
		accs = append(accs, a)
		inviteeIDs = append(inviteeIDs, a.InviteeID)
	}
	if err := rows.Err(); err != nil {
		writeInternalError(w, "invite_rebates_rows_err_failed")
		return
	}
	names := s.usernamesByID(ctx, s.pool, inviteeIDs)
	totals, err := s.totalsForInviter(ctx, u.ID)
	if err != nil {
		writeInternalError(w, "invite_rebates_totals_for_inviter_failed")
		return
	}
	rebates := []any{}
	for _, a := range accs {
		var namePtr *string
		if n, ok := names[a.InviteeID]; ok {
			namePtr = &n
		}
		rebates = append(rebates, a.dto(maskUsername(namePtr)))
	}
	// total_rebate = float(credited + pending)（两位 Decimal 相加）。
	cr, _ := ratParse(totals.Credited)
	pr, _ := ratParse(totals.Pending)
	sumText := ratFormat(ratQuantize(new(big.Rat).Add(cr, pr), 2), 2)
	out := newPyObj()
	out.Set("total_rebate", decFloat(sumText))
	out.Set("credited", totals.Credited)
	out.Set("pending", totals.Pending)
	out.Set("rebates", rebates)
	writeJSON(w, http.StatusOK, out)
}

// ---------- trial-codes ----------

type trialCodeRow struct {
	ID        int64
	Code      string
	CreatorID int64
	PlanID    *int64
	Days      *int64
	Status    string
	UsedBy    *int64
	CreatedAt *time.Time
	UsedAt    *time.Time
	ExpiresAt *time.Time
}

const trialCodeCols = `id, code, creator_id, plan_id, days, status, used_by, created_at, used_at, expires_at`

func scanTrialCode(row interface{ Scan(...any) error }) (*trialCodeRow, error) {
	t := &trialCodeRow{}
	err := row.Scan(&t.ID, &t.Code, &t.CreatorID, &t.PlanID, &t.Days, &t.Status,
		&t.UsedBy, &t.CreatedAt, &t.UsedAt, &t.ExpiresAt)
	return t, err
}

// trialEffectiveStatus 对齐 invite_trial.effective_status。
func trialEffectiveStatus(t *trialCodeRow, now time.Time) string {
	if t.Status == "pending" && t.ExpiresAt != nil && !t.ExpiresAt.After(now) {
		return "expired"
	}
	return t.Status
}

// trialCodeDTO 对齐 invite_trial.trial_code_dto。
func trialCodeDTO(t *trialCodeRow, creatorName, claimerName *string, now time.Time) *PyObj {
	o := newPyObj()
	o.Set("id", t.ID)
	o.Set("code", t.Code)
	o.Set("creator_id", t.CreatorID)
	o.Set("creator_username", strPtrOrNil(creatorName))
	o.Set("plan_id", intPtrOrNil(t.PlanID))
	o.Set("days", intPtrOrNil(t.Days))
	o.Set("status", trialEffectiveStatus(t, now))
	o.Set("used_by", intPtrOrNil(t.UsedBy))
	o.Set("used_by_username", strPtrOrNil(claimerName))
	o.Set("created_at", pyISOPtr(t.CreatedAt))
	o.Set("used_at", pyISOPtr(t.UsedAt))
	o.Set("expires_at", pyISOPtr(t.ExpiresAt))
	return o
}

// hInviteTrialCodes GET /api/user/invite/trial-codes
func (s *Server) hInviteTrialCodes(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	u, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	limit, ok := reqQueryInt(w, r, "limit", 50)
	if !ok {
		return
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 200 {
		limit = 200
	}
	ctx := r.Context()
	now := shanghaiNowNaive()
	rows, err := s.pool.Query(ctx,
		`SELECT `+trialCodeCols+` FROM invite_trial_codes
		 WHERE creator_id = $1 ORDER BY id DESC LIMIT $2`, u.ID, limit)
	if err != nil {
		writeInternalError(w, "invite_trial_codes_query_invite_trial_codes_failed")
		return
	}
	defer rows.Close()
	var codes []*trialCodeRow
	usedByIDs := []int64{}
	for rows.Next() {
		t, err := scanTrialCode(rows)
		if err != nil {
			writeInternalError(w, "invite_trial_codes_scan_trial_code_failed")
			return
		}
		codes = append(codes, t)
		if t.UsedBy != nil {
			usedByIDs = append(usedByIDs, *t.UsedBy)
		}
	}
	if err := rows.Err(); err != nil {
		writeInternalError(w, "invite_trial_codes_rows_err_failed")
		return
	}
	names := s.usernamesByID(ctx, s.pool, usedByIDs)
	codeObjs := []any{}
	for _, t := range codes {
		var claimer *string
		if t.UsedBy != nil {
			if n, ok := names[*t.UsedBy]; ok {
				claimer = &n
			}
		}
		codeObjs = append(codeObjs, trialCodeDTO(t, nil, claimer, now))
	}
	welfare, err := s.welfareStatus(ctx, u.ID)
	if err != nil {
		writeInternalError(w, "invite_trial_codes_welfare_status_failed")
		return
	}
	out := newPyObj()
	out.Set("codes", codeObjs)
	out.Set("welfare", welfare)
	writeJSON(w, http.StatusOK, out)
}
