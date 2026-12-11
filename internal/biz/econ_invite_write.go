package biz

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// 本文件是第 6 步 S7 的邀请写面：福利码生成 / 领取、邀请码
// 重置、管理端推广者档案与试用政策（边界五件之二）。

type trialErr struct {
	msg  string
	code string
}

func (e *trialErr) Error() string { return e.msg }

const trialLinkPath = "/login?trial="

// generateTrialCode 对齐 invite_trial.generate_trial_code（不提交）。
func (s *Server) generateTrialCode(ctx context.Context, tx pgx.Tx,
	creatorID int64) (*trialCodeRow, error) {
	cfg := s.trialConfig(ctx)
	enabled, _ := cfg.Vals["enabled"].(bool)
	days, _ := cfg.Vals["days"].(int64)
	limit, _ := cfg.Vals["monthly_limit"].(int64)
	minPaid, _ := cfg.Vals["min_paid_fen"].(int64)
	planID, _ := cfg.Vals["plan_id"].(int64)
	if !enabled || days <= 0 || limit <= 0 {
		return nil, &trialErr{msg: "福利试用暂未开启", code: "trial_inactive"}
	}
	now := shanghaiNowNaive()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	var generated int64
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM invite_trial_codes
		 WHERE creator_id = $1 AND created_at >= $2`,
		creatorID, monthStart).Scan(&generated); err != nil {
		return nil, err
	}
	if generated >= limit {
		return nil, &trialErr{msg: "本月福利次数已用完，下个月再来", code: "monthly_limit"}
	}
	var paidFen int64
	if err := tx.QueryRow(ctx,
		`SELECT coalesce(sum(credit_usd_fen), 0) FROM wallet_topup_orders
		 WHERE user_id = $1 AND status = 'paid'`, creatorID).Scan(&paidFen); err != nil {
		return nil, err
	}
	if paidFen < minPaid {
		return nil, &trialErr{msg: "累计付费未达到福利邀请资格门槛", code: "below_threshold"}
	}
	var code string
	for {
		candidate := randomFromAlphabet(inviteAlphabet, 10)
		var exists bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM invite_trial_codes WHERE code = $1)`,
			candidate).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			code = candidate
			break
		}
	}
	var planPtr *int64
	if planID != 0 {
		planPtr = &planID
	}
	expires := now.AddDate(0, 0, 30)
	row := &trialCodeRow{}
	err := tx.QueryRow(ctx,
		`INSERT INTO invite_trial_codes
		 (code, creator_id, plan_id, days, status, created_at, expires_at)
		 VALUES ($1, $2, $3, $4, 'pending', $5, $6) RETURNING id`,
		code, creatorID, planPtr, days, now, expires).Scan(&row.ID)
	if err != nil {
		return nil, err
	}
	row.Code = code
	row.CreatorID = creatorID
	row.PlanID = planPtr
	row.Days = &days
	row.Status = "pending"
	row.CreatedAt = &now
	row.ExpiresAt = &expires
	return row, nil
}

// hInviteTrialGenerate POST /api/user/invite/trial-codes
func (s *Server) hInviteTrialGenerate(w http.ResponseWriter, r *http.Request, _ map[string]string) {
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
	var created *trialCodeRow
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			writeInternalError(w, "invite_trial_generate_tx_begin_failed")
			return
		}
		row, gerr := s.generateTrialCode(ctx, tx, u.ID)
		if gerr != nil {
			tx.Rollback(ctx)
			if te, isTE := gerr.(*trialErr); isTE {
				writeDetail(w, http.StatusBadRequest, te.msg)
				return
			}
			var pgErr *pgconn.PgError
			if attempt == 0 && isUniqueViolation(gerr, pgErr) {
				lastErr = gerr
				continue
			}
			writeInternalError(w, "invite_trial_generate_generate_trial_code_failed")
			return
		}
		if err := tx.Commit(ctx); err != nil {
			var pgErr *pgconn.PgError
			if attempt == 0 && isUniqueViolation(err, pgErr) {
				lastErr = err
				continue
			}
			writeInternalError(w, "invite_trial_generate_tx_commit_failed")
			return
		}
		created = row
		break
	}
	if created == nil {
		_ = lastErr
		writeDetail(w, http.StatusBadRequest, "福利码生成失败，请重试")
		return
	}
	now := shanghaiNowNaive()
	dto := trialCodeDTO(created, &u.Username, nil, now)
	dto.Set("link_path", trialLinkPath+created.Code)
	welfare, err := s.welfareStatus(ctx, u.ID)
	if err != nil {
		writeInternalError(w, "invite_trial_generate_welfare_status_failed")
		return
	}
	out := newPyObj()
	out.Set("code", dto)
	out.Set("welfare", welfare)
	writeJSON(w, http.StatusOK, out)
}

func isUniqueViolation(err error, target *pgconn.PgError) bool {
	for err != nil {
		if pe, ok := err.(*pgconn.PgError); ok {
			return pe.Code == "23505"
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	_ = target
	return false
}

// claimInviteTrialCode 对齐 invite_trial.claim_trial_code（不提交）。
func (s *Server) claimInviteTrialCode(ctx context.Context, tx pgx.Tx,
	claimer *fullUser, raw string) (int64, int64, error) {
	code := strings.ToUpper(strings.TrimSpace(raw))
	row := &trialCodeRow{}
	err := tx.QueryRow(ctx,
		`SELECT `+trialCodeCols+` FROM invite_trial_codes WHERE code = $1`,
		code).Scan(&row.ID, &row.Code, &row.CreatorID, &row.PlanID,
		&row.Days, &row.Status, &row.UsedBy, &row.CreatedAt, &row.UsedAt,
		&row.ExpiresAt)
	if err == pgx.ErrNoRows {
		return 0, 0, &trialErr{msg: "福利码不存在", code: "not_found"}
	}
	if err != nil {
		return 0, 0, err
	}
	if row.CreatorID == claimer.ID {
		return 0, 0, &trialErr{msg: "不能领取自己生成的福利码", code: "self_claim"}
	}
	now := shanghaiNowNaive()
	status := trialEffectiveStatus(row, now)
	if status == "expired" && row.Status == "pending" {
		if _, err := tx.Exec(ctx,
			`UPDATE invite_trial_codes SET status = 'expired' WHERE id = $1`,
			row.ID); err != nil {
			return 0, 0, err
		}
		row.Status = "expired"
	}
	if row.Status == "used" {
		return 0, 0, &trialErr{msg: "这个福利码已经被领取过了", code: "already_used"}
	}
	if row.Status == "expired" {
		return 0, 0, &trialErr{msg: "这个福利码已过期", code: "expired"}
	}
	var grantExists bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM invite_trial_grants WHERE invitee_id = $1)`,
		claimer.ID).Scan(&grantExists); err != nil {
		return 0, 0, err
	}
	if grantExists {
		return 0, 0, &trialErr{msg: "你已经领取过试用了", code: "already_granted"}
	}
	tag, err := tx.Exec(ctx,
		`UPDATE invite_trial_codes SET status = 'used', used_by = $2,
		 used_at = $3 WHERE id = $1 AND status = 'pending'`,
		row.ID, claimer.ID, now)
	if err != nil {
		return 0, 0, err
	}
	if tag.RowsAffected() == 0 {
		return 0, 0, &trialErr{msg: "这个福利码已经被领取过了", code: "already_used"}
	}
	days := int64PtrVal(row.Days)
	sub, err := s.grantMembershipDays(ctx, tx, claimer.ID, days, nil, row.PlanID)
	if err != nil || sub == nil {
		if err != nil {
			return 0, 0, err
		}
		return 0, 0, fmt.Errorf("grant failed")
	}
	var grantID int64
	err = tx.QueryRow(ctx,
		`INSERT INTO invite_trial_grants
		 (inviter_id, invitee_id, days, realm_id, code_id, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`,
		row.CreatorID, claimer.ID, days, sub.RealmID, row.ID, now).Scan(&grantID)
	if err != nil {
		return 0, 0, err
	}
	return grantID, days, nil
}

// hInviteTrialClaim POST /api/user/invite/trial-codes/claim
func (s *Server) hInviteTrialClaim(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	full := s.fullUserByIDOpt(ctx, u.ID)
	if full == nil {
		writeInternalError(w, "invite_trial_claim_full_user_lookup_failed")
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		strField("code", 1, 32),
	})
	if !ok {
		return
	}
	code, _ := fields["code"].(string)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeInternalError(w, "invite_trial_claim_tx_begin_failed")
		return
	}
	defer tx.Rollback(ctx)
	grantID, days, cerr := s.claimInviteTrialCode(ctx, tx, full, code)
	if cerr != nil {
		if te, isTE := cerr.(*trialErr); isTE {
			writeDetail(w, http.StatusBadRequest, te.msg)
			return
		}
		writeInternalError(w, "invite_trial_claim_claim_invite_trial_code_failed")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeInternalError(w, "invite_trial_claim_tx_commit_failed")
		return
	}
	out := newPyObj()
	out.Set("claimed", true)
	out.Set("days", days)
	out.Set("grant_id", grantID)
	writeJSON(w, http.StatusOK, out)
}

// hInviteMyCodeRegenerate POST /api/user/invite/my-code/regenerate
func (s *Server) hInviteMyCodeRegenerate(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE invitation_codes SET is_active = false
		 WHERE user_id = $1 AND is_active = true`, u.ID); err != nil {
		writeInternalError(w, "invite_my_code_regenerate_update_invitation_codes_failed")
		return
	}
	s.hInviteMyCode(w, r, params)
}

// ---------- 管理端：推广者档案 / 试用政策 ----------

// hAdminPromoterUpdate PUT /api/admin/invite/promoters/{user_id}
func (s *Server) hAdminPromoterUpdate(w http.ResponseWriter, r *http.Request, params map[string]string) {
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
	if s.fullUserByIDOpt(ctx, userID) == nil {
		writeDetail(w, http.StatusNotFound, "用户不存在")
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		{name: "rebate_percent_override", kind: kindInt, optional: true},
		boolField("is_disabled", false),
		defStrField("note", "", 0, -1),
	})
	if !ok {
		return
	}
	var override *int64
	if v, present := fields["rebate_percent_override"]; present && v != nil {
		n, _ := v.(int64)
		if n < 0 || n > 100 {
			writeDetail(w, http.StatusBadRequest, "专属返利比例须在 0–100 之间")
			return
		}
		override = &n
	}
	isDisabled, _ := fields["is_disabled"].(bool)
	note, _ := fields["note"].(string)
	note = strings.TrimSpace(note)
	if len([]rune(note)) > 1000 {
		writeDetail(w, http.StatusBadRequest, "备注过长（上限 1000 字）")
		return
	}
	var notePtr *string
	if note != "" {
		notePtr = &note
	}
	now := shanghaiNowNaive()
	_, err = s.pool.Exec(ctx,
		`INSERT INTO invite_promoter_profiles
		 (user_id, rebate_percent_override, is_disabled, note, updated_by,
		  created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $6)
		 ON CONFLICT (user_id) DO UPDATE SET
		  rebate_percent_override = EXCLUDED.rebate_percent_override,
		  is_disabled = EXCLUDED.is_disabled,
		  note = EXCLUDED.note,
		  updated_by = EXCLUDED.updated_by,
		  updated_at = EXCLUDED.updated_at`,
		userID, override, isDisabled, notePtr, admin.ID, now)
	if err != nil {
		writeInternalError(w, "admin_promoter_update_insert_invite_promoter_profiles_failed")
		return
	}
	s.auditSync(ctx, admin.ID, "invite_promoter_update", "invite_promoter",
		&userID, map[string]any{"rebate_percent_override": intPtrOrNil(override),
			"is_disabled": isDisabled, "note": note}, clientIP(r))
	rows, err := s.promoterSummaryRows(ctx)
	if err != nil {
		writeInternalError(w, "admin_promoter_update_promoter_summary_rows_failed")
		return
	}
	var promoter *PyObj
	snap := s.rebateConfigSnapshot(ctx)
	modeVal, _ := snap.Get("mode")
	mode, _ := modeVal.(string)
	for _, row := range rows {
		if row.UserID == userID {
			promoter = promoterDTO(row, mode)
			break
		}
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("promoter", promoter)
	writeJSON(w, http.StatusOK, out)
}

// trialPolicyKeys 是 write_policy 的白名单与钳制区间。
var trialPolicyKeys = []struct {
	key    string
	lo, hi int64
	isBool bool
}{
	{"invite_trial_enabled", 0, 0, true},
	{"invite_trial_days", 0, 3650, false},
	{"invite_welfare_monthly_limit", 0, 1000, false},
	{"invite_welfare_min_paid_fen", 0, 100000000, false},
	{"invite_trial_plan_id", 0, 100000000, false},
}

// writeTrialPolicy 对齐 invite_trial.write_policy（不提交）。
func (s *Server) writeTrialPolicy(ctx context.Context, tx pgx.Tx,
	updates map[string]any) (map[string]string, error) {
	applied := map[string]string{}
	now := shanghaiNowNaive()
	for _, spec := range trialPolicyKeys {
		v, present := updates[spec.key]
		if !present || v == nil {
			continue
		}
		var text string
		if spec.isBool {
			lower := strings.ToLower(pyValueStr(v))
			if lower == "1" || lower == "true" || lower == "yes" || lower == "on" {
				text = "true"
			} else {
				text = "false"
			}
		} else {
			str := strings.TrimSpace(pyValueStr(v))
			if str == "" {
				str = "0"
			}
			f, ferr := parsePyFloat(str)
			if ferr != nil {
				continue
			}
			n := clampInt64(int64(f), spec.lo, spec.hi)
			text = strconv.FormatInt(n, 10)
		}
		applied[spec.key] = text
	}
	for _, spec := range trialPolicyKeys {
		text, ok := applied[spec.key]
		if !ok {
			continue
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO system_configs (key, value, updated_at)
			 VALUES ($1, $2, $3)
			 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value,
			  updated_at = EXCLUDED.updated_at`,
			spec.key, text, now); err != nil {
			return nil, err
		}
	}
	return applied, nil
}

// pyValueStr 对齐 Python str(value) 的常用形态。
func pyValueStr(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	case PyNum:
		return t.Raw
	case int64:
		return strconv.FormatInt(t, 10)
	case nil:
		return "None"
	}
	return fmt.Sprintf("%v", v)
}

// hAdminTrialPolicyUpdate PUT /api/admin/invite/trial-policy
func (s *Server) hAdminTrialPolicyUpdate(w http.ResponseWriter, r *http.Request, _ map[string]string) {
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
	updates := map[string]any{}
	for _, spec := range trialPolicyKeys {
		if v, present := body.Vals[spec.key]; present {
			updates[spec.key] = v
		}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeInternalError(w, "admin_trial_policy_update_tx_begin_failed")
		return
	}
	defer tx.Rollback(ctx)
	applied, err := s.writeTrialPolicy(ctx, tx, updates)
	if err != nil {
		writeInternalError(w, "admin_trial_policy_update_write_trial_policy_failed")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeInternalError(w, "admin_trial_policy_update_tx_commit_failed")
		return
	}
	appliedObj := newPyObj()
	keys := []string{}
	for _, spec := range trialPolicyKeys {
		if _, ok := applied[spec.key]; ok {
			keys = append(keys, spec.key)
		}
	}
	for _, k := range keys {
		appliedObj.Set(k, applied[k])
	}
	appliedAny := map[string]any{}
	for k, v := range applied {
		appliedAny[k] = v
	}
	s.auditSync(ctx, admin.ID, "invite_trial_policy_update", "system",
		nil, appliedAny, clientIP(r))
	out := newPyObj()
	out.Set("success", true)
	out.Set("applied", appliedObj)
	out.Set("policy", s.trialPolicyPayload(ctx))
	writeJSON(w, http.StatusOK, out)
}
