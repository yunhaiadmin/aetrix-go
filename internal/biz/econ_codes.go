package biz

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
)

// 本文件是第 6 步 S7 的卡码核销面（codes.py）：识别 preview_code、
// 核销 redeem_code / _redeem_found_code、原子占位 claim_code、
// 只读分类 classify_invalid_code。码行结构与生成件复用
// adminops.go 的 regCodeRow / renderCode / newBatchID（S5b 已对
// 拍）；发放走 econ_ledger.go 的 grantMembershipDays，钱包入账走
// walletApply，代理销售归属走 econ_agents_write.go 的
// recordSale——横切只许一套。

const (
	codeTypeRegister  = 1
	codeTypeRenew     = 2
	codeTypeWhitelist = 3
)

const (
	codeErrUsedUp     = "CODE_USED_UP"
	codeErrDisabled   = "CODE_DISABLED"
	codeErrExpired    = "CODE_EXPIRED"
	codeErrNotFound   = "CODE_NOT_FOUND"
	codeErrSelfUsed   = "CODE_SELF_USED"
	codeErrBatchLimit = "CODE_BATCH_LIMIT"
	codeErrNotStarted = "CODE_NOT_STARTED"
	codeErrUserLimit  = "CODE_USER_LIMIT"
	codeErrNamedOther = "CODE_NAMED_OTHER"
	codeErrRegister   = "CODE_REGISTER_ONLY"
	codeUsedUpMessage = "该卡码已被使用"
	codeBatchMessage  = "这批卡码每人只能领一个，你已经领过了"
	codeUserLimitMsg  = "你已达到这批卡码的领取上限"
	registerOnlyMsg   = "注册码已停止使用"
	rewardBalance     = "balance"
	redemptionKindReg = "reg"
)

// clearlyInvalidCodeErrors 对齐 CLEARLY_INVALID_CODE_ERRORS。
var clearlyInvalidCodeErrors = map[string]bool{
	codeErrUsedUp: true, codeErrDisabled: true, codeErrExpired: true,
	codeErrNotFound: true, codeErrSelfUsed: true, codeErrNamedOther: true,
	codeErrBatchLimit: true, codeErrNotStarted: true, codeErrUserLimit: true,
}

// discountPctText 对齐 discount_pct_text（钳 1–99，f"{pct/10:g}折"）。
func discountPctText(pct int64) string {
	if pct < 1 {
		pct = 1
	}
	if pct > 99 {
		pct = 99
	}
	return strconv.FormatFloat(float64(pct)/10, 'g', -1, 64) + "折"
}

// formatDays 对齐 format_days（先 normalize 再渲染）。
func formatDays(days *int64) string {
	return formatCodeDays(normalizeCodeDays(days))
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// scanRegCodeRow 是单行版扫描（adminops 的 scanRegCode 吃 pgx.Rows）。
func scanRegCodeRow(row interface{ Scan(...any) error }) (*regCodeRow, error) {
	c := &regCodeRow{}
	err := row.Scan(&c.id, &c.code, &c.maxUses, &c.useCount, &c.isActive,
		&c.note, &c.usedBy, &c.expiresAt, &c.createdBy, &c.createdAt,
		&c.realmID, &c.codeType, &c.days, &c.targetUsername, &c.source,
		&c.rewardType, &c.pointsValue, &c.balanceValue, &c.discountPct,
		&c.agentID, &c.agentPurchaseID, &c.batchID, &c.batchName,
		&c.startsAt, &c.perUserLimit)
	if err != nil {
		return nil, err
	}
	return c, nil
}

// findRegCode 对齐 find_reg_code（upper(code) == raw.strip().upper()）。
func (s *Server) findRegCode(ctx context.Context, q bizcfg.Querier, raw string) (*regCodeRow, error) {
	if raw == "" {
		return nil, nil
	}
	c, err := scanRegCodeRow(q.QueryRow(ctx,
		`SELECT `+regCodeCols+` FROM registration_codes
		 WHERE upper(code) = $1`, strings.ToUpper(strings.TrimSpace(raw))))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return c, err
}

func codeTypeOf(c *regCodeRow) int64 {
	if c.codeType == nil {
		return codeTypeRenew
	}
	return *c.codeType
}

func codeRewardType(c *regCodeRow) string {
	if c.rewardType == nil || *c.rewardType == "" {
		return "subscription"
	}
	return *c.rewardType
}

func codeIsActive(c *regCodeRow) bool {
	return c.isActive != nil && *c.isActive
}

// notStartedMessage 对齐 not_started_message。
func notStartedMessage(c *regCodeRow) string {
	if c.startsAt != nil {
		return fmt.Sprintf("这批卡码将于 %s 起生效，请到时再来",
			c.startsAt.Format("2006-01-02 15:04"))
	}
	return "这批卡码尚未生效，请稍后再来"
}

// regCodeError 对齐 reg_code_error（停用→未生效→过期→用尽）。
func regCodeError(c *regCodeRow, now time.Time) string {
	if !codeIsActive(c) {
		return "卡码已停用"
	}
	if c.startsAt != nil && c.startsAt.After(now) {
		return notStartedMessage(c)
	}
	if c.expiresAt != nil && c.expiresAt.Before(now) {
		return "卡码已过期"
	}
	if c.maxUses != nil && *c.maxUses != 0 &&
		int64PtrVal(c.useCount) >= *c.maxUses {
		return codeUsedUpMessage
	}
	return ""
}

// regCodeErrorCode 对齐 reg_code_error_code（同序）。
func regCodeErrorCode(c *regCodeRow, now time.Time) string {
	if !codeIsActive(c) {
		return codeErrDisabled
	}
	if c.startsAt != nil && c.startsAt.After(now) {
		return codeErrNotStarted
	}
	if c.expiresAt != nil && c.expiresAt.Before(now) {
		return codeErrExpired
	}
	if c.maxUses != nil && *c.maxUses != 0 &&
		int64PtrVal(c.useCount) >= *c.maxUses {
		return codeErrUsedUp
	}
	return ""
}

// userAlreadyRedeemed 对齐 user_already_redeemed（记录表 + used_by CSV）。
func (s *Server) userAlreadyRedeemed(ctx context.Context, q bizcfg.Querier, kind string, code *regCodeRow, userID int64) (bool, error) {
	var hit bool
	err := q.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM code_redemptions
		 WHERE code_kind = $1 AND code_id = $2 AND user_id = $3)`,
		kind, code.id, userID).Scan(&hit)
	if err != nil {
		return false, err
	}
	if hit {
		return true, nil
	}
	if code.usedBy != nil {
		for _, part := range strings.Split(*code.usedBy, ",") {
			if strings.TrimSpace(part) == strconv.FormatInt(userID, 10) {
				return true, nil
			}
		}
	}
	return false, nil
}

// userAlreadyRedeemedBatch 对齐 user_already_redeemed_batch（双查、排除本码）。
func (s *Server) userAlreadyRedeemedBatch(ctx context.Context, q bizcfg.Querier, code *regCodeRow, userID int64) (bool, error) {
	if code.batchID == nil || *code.batchID == "" {
		return false, nil
	}
	var hit bool
	err := q.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM code_redemptions cr
		   JOIN registration_codes rc ON rc.id = cr.code_id
		   WHERE cr.code_kind = 'reg' AND cr.user_id = $1
		     AND cr.code_id != $2 AND rc.batch_id = $3)`,
		userID, code.id, *code.batchID).Scan(&hit)
	if err != nil {
		return false, err
	}
	if hit {
		return true, nil
	}
	err = q.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM code_batch_claims
		 WHERE batch_id = $1 AND user_id = $2 AND code_id != $3)`,
		*code.batchID, userID, code.id).Scan(&hit)
	if err != nil {
		return false, err
	}
	return hit, nil
}

// userBatchRedeemCount 对齐 user_batch_redeem_count（含本码）。
func (s *Server) userBatchRedeemCount(ctx context.Context, q bizcfg.Querier, code *regCodeRow, userID int64) (int64, error) {
	if code.batchID == nil || *code.batchID == "" {
		return 0, nil
	}
	var cnt int64
	err := q.QueryRow(ctx,
		`SELECT count(cr.id) FROM code_redemptions cr
		 JOIN registration_codes rc ON rc.id = cr.code_id
		 WHERE cr.code_kind = 'reg' AND cr.user_id = $1 AND rc.batch_id = $2`,
		userID, *code.batchID).Scan(&cnt)
	return cnt, err
}

// claimBatch 对齐 claim_batch：保存点隔离冲突（Python 为整事务
// 回滚，调用方随即整笔拒绝，最终落盘状态等价）。
func (s *Server) claimBatch(ctx context.Context, tx pgx.Tx, code *regCodeRow, userID int64) (bool, error) {
	if code.batchID == nil || *code.batchID == "" {
		return true, nil
	}
	if _, err := tx.Exec(ctx, `SAVEPOINT sp_claim_batch`); err != nil {
		return false, err
	}
	_, err := tx.Exec(ctx,
		`INSERT INTO code_batch_claims (batch_id, user_id, code_id)
		 VALUES ($1, $2, $3)`, *code.batchID, userID, code.id)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			_, _ = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_claim_batch`)
			return false, nil
		}
		return false, err
	}
	_, _ = tx.Exec(ctx, `RELEASE SAVEPOINT sp_claim_batch`)
	return true, nil
}

// recordRedemption 对齐 record_redemption（保存点隔离冲突）。
func (s *Server) recordRedemption(ctx context.Context, tx pgx.Tx, kind string, codeID, userID int64) (bool, error) {
	if _, err := tx.Exec(ctx, `SAVEPOINT sp_record_redemption`); err != nil {
		return false, err
	}
	_, err := tx.Exec(ctx,
		`INSERT INTO code_redemptions (code_kind, code_id, user_id, created_at)
		 VALUES ($1, $2, $3, $4)`, kind, codeID, userID, shanghaiNowNaive())
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			_, _ = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_record_redemption`)
			return false, nil
		}
		return false, err
	}
	_, _ = tx.Exec(ctx, `RELEASE SAVEPOINT sp_record_redemption`)
	return true, nil
}

// claimCode 对齐 claim_code：预检 → 批次占位 → 每码登记 → 条件
// UPDATE 占位 → used_by 追加与用满停用。
func (s *Server) claimCode(ctx context.Context, tx pgx.Tx, code *regCodeRow, userID int64) (bool, error) {
	already, err := s.userAlreadyRedeemed(ctx, tx, redemptionKindReg, code, userID)
	if err != nil {
		return false, err
	}
	if already {
		return false, nil
	}
	batchAlready, err := s.userAlreadyRedeemedBatch(ctx, tx, code, userID)
	if err != nil {
		return false, err
	}
	if batchAlready {
		return false, nil
	}
	ok, err := s.claimBatch(ctx, tx, code, userID)
	if err != nil || !ok {
		return ok, err
	}
	ok, err = s.recordRedemption(ctx, tx, redemptionKindReg, code.id, userID)
	if err != nil || !ok {
		return ok, err
	}
	now := shanghaiNowNaive()
	tag, err := tx.Exec(ctx,
		`UPDATE registration_codes
		 SET use_count = coalesce(use_count, 0) + 1
		 WHERE id = $1 AND is_active = true
		   AND (expires_at IS NULL OR expires_at > $2)
		   AND (max_uses IS NULL OR use_count < max_uses)`,
		code.id, now)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	uc := int64PtrVal(code.useCount) + 1
	code.useCount = &uc
	seen := map[string]bool{}
	var parts []string
	if code.usedBy != nil {
		for _, p := range strings.Split(*code.usedBy, ",") {
			p = strings.TrimSpace(p)
			if p != "" && !seen[p] {
				seen[p] = true
				parts = append(parts, p)
			}
		}
	}
	uidText := strconv.FormatInt(userID, 10)
	if !seen[uidText] {
		parts = append(parts, uidText)
	}
	usedBy := truncateRunes(strings.Join(parts, ","), 500)
	isActive := codeIsActive(code)
	if code.maxUses != nil && *code.maxUses != 0 && uc >= *code.maxUses {
		isActive = false
	}
	if _, err := tx.Exec(ctx,
		`UPDATE registration_codes SET used_by = $2, is_active = $3 WHERE id = $1`,
		code.id, usedBy, isActive); err != nil {
		return false, err
	}
	code.usedBy = &usedBy
	code.isActive = &isActive
	return true, nil
}

// grantDaysFor 对齐 grant_days_for（白名单码一律 -1）。
func grantDaysFor(c *regCodeRow) int64 {
	if codeTypeOf(c) == codeTypeWhitelist {
		return -1
	}
	return normalizeCodeDays(c.days)
}

// ---------- preview_code ----------

// previewCode 对齐 codes.preview_code（只读识别）。
func (s *Server) previewCode(ctx context.Context, q bizcfg.Querier, raw string, username *string) (*PyObj, error) {
	raw = strings.TrimSpace(raw)
	out := newPyObj()
	if raw == "" {
		out.Set("valid", false)
		out.Set("kind", "unknown")
		out.Set("message", "请输入卡码")
		return out, nil
	}
	now := shanghaiNowNaive()
	code, err := s.findRegCode(ctx, q, raw)
	if err != nil {
		return nil, err
	}
	if code != nil {
		errText := regCodeError(code, now)
		namedOK := true
		namedAmbiguous := false
		if code.targetUsername != nil && *code.targetUsername != "" {
			namedAmbiguous = len(s.findUsersByUsernameCI(ctx, *code.targetUsername)) > 1
			namedOK = !namedAmbiguous && username != nil &&
				strings.EqualFold(strings.TrimSpace(*code.targetUsername),
					strings.TrimSpace(*username))
		}
		realmID, err := s.codeRealmID(ctx, q, code.realmID)
		if err != nil {
			return nil, err
		}
		rewardType := codeRewardType(code)
		out.Set("valid", errText == "" && namedOK)
		out.Set("kind", "code")
		if code.codeType != nil {
			out.Set("code_type", *code.codeType)
		} else {
			out.Set("code_type", nil)
		}
		typeName, okName := codeTypeNames[codeTypeOf(code)]
		if !okName || code.codeType == nil {
			typeName = "卡码"
		}
		out.Set("type_name", typeName)
		out.Set("reward_type", rewardType)
		out.Set("days", normalizeCodeDays(code.days))
		out.Set("days_text", formatDays(code.days))
		out.Set("is_named", code.targetUsername != nil && *code.targetUsername != "")
		if code.targetUsername != nil {
			out.Set("target_username", *code.targetUsername)
		} else {
			out.Set("target_username", nil)
		}
		remaining := int64PtrVal(code.maxUses) - int64PtrVal(code.useCount)
		if remaining < 0 {
			remaining = 0
		}
		out.Set("remaining_uses", remaining)
		out.Set("realm_id", realmID)
		out.Set("realm_name", s.realmLabel(ctx, q, realmID))
		message := errText
		if message == "" {
			if namedAmbiguous {
				message = "该卡码的指名账号不唯一，请联系管理员处理"
			} else if !namedOK {
				message = "该卡码限指定账号使用"
			} else {
				message = "卡码有效"
			}
		}
		out.Set("message", message)
		if rewardType == "discount" {
			pct := int64PtrVal(code.discountPct)
			out.Set("discount_pct", pct)
			if errText == "" {
				if namedOK {
					out.Set("message", fmt.Sprintf("折扣卡码（%s）", discountPctText(pct)))
				} else {
					out.Set("message", "该卡码限指定账号使用")
				}
			}
		} else if rewardType == rewardBalance {
			value := "0"
			if code.balanceValue != nil {
				value = *code.balanceValue
			}
			out.Set("balance_value", decMoney2(value))
			if errText == "" {
				if namedOK {
					out.Set("message", fmt.Sprintf("余额卡码（到账 $%s）", decMoney2(value)))
				} else {
					out.Set("message", "该卡码限指定账号使用")
				}
			}
		}
		if namedAmbiguous && errText == "" {
			out.Set("message", "该卡码的指名账号不唯一，请联系管理员处理")
		}
		if codeTypeOf(code) == codeTypeRegister && errText == "" && namedOK {
			out.Set("valid", false)
			out.Set("message", "这是注册码，已停止使用")
		}
		ec := regCodeErrorCode(code, now)
		if ec == "" && !namedOK {
			ec = codeErrNamedOther
		}
		if ec != "" {
			out.Set("error_code", ec)
		}
		return out, nil
	}
	var inviteHit bool
	err = q.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM invitation_codes WHERE upper(code) = $1)`,
		strings.ToUpper(raw)).Scan(&inviteHit)
	if err != nil {
		return nil, err
	}
	if inviteHit {
		out.Set("valid", false)
		out.Set("kind", "invite")
		out.Set("days", int64(0))
		out.Set("days_text", "-")
		out.Set("message", "这是邀请码，请在注册页填写")
		return out, nil
	}
	var couponActive *bool
	err = q.QueryRow(ctx,
		`SELECT is_active FROM coupon_codes WHERE upper(code) = $1`,
		strings.ToUpper(raw)).Scan(&couponActive)
	if err != nil && err != pgx.ErrNoRows {
		return nil, err
	}
	if couponActive != nil {
		out.Set("valid", *couponActive)
		out.Set("kind", "coupon")
		out.Set("days", int64(0))
		out.Set("days_text", "-")
		if *couponActive {
			out.Set("message", "这是优惠券，点「使用」按当前商品试算折扣")
		} else {
			out.Set("message", "该优惠券已停用")
		}
		return out, nil
	}
	out.Set("valid", false)
	out.Set("kind", "unknown")
	out.Set("message", "卡码不存在")
	out.Set("error_code", codeErrNotFound)
	return out, nil
}

// ---------- redeem_code ----------

type redeemOutcome struct {
	obj       *PyObj
	honeypot  bool
	whitelist bool
}

func redeemFail(message string, errorCode string) *PyObj {
	out := newPyObj()
	out.Set("success", false)
	out.Set("message", message)
	if errorCode != "" {
		out.Set("error_code", errorCode)
	}
	return out
}

// redeemCode 对齐 codes.redeem_code（不提交；蜜罐分支在 outcome
// 里标记 honeypot，调用方须提交该事务使封禁与安全日志生效，其余
// 失败一律回滚——与 Python 的 commit/rollback 口径等价）。
func (s *Server) redeemCode(ctx context.Context, tx pgx.Tx, user *fullUser, raw string) (*redeemOutcome, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return &redeemOutcome{obj: redeemFail("请输入卡码", "")}, nil
	}
	code, err := s.findRegCode(ctx, tx, raw)
	if err != nil {
		return nil, err
	}
	if code == nil {
		preview, err := s.previewCode(ctx, tx, raw, &user.Username)
		if err != nil {
			return nil, err
		}
		msg, _ := preview.Vals["message"].(string)
		if msg == "" {
			msg = "卡码无效"
		}
		out := redeemFail(msg, "")
		if ec, present := preview.Vals["error_code"]; present {
			out.Set("error_code", ec)
		}
		return &redeemOutcome{obj: out}, nil
	}
	if isHoneypotCode(code.code) {
		if _, err := tx.Exec(ctx,
			`UPDATE web_users SET is_active = false WHERE id = $1`, user.ID); err != nil {
			return nil, err
		}
		uid := user.ID
		detail := fmt.Sprintf("使用了诱饵码 %s，账号已自动封禁", code.code)
		if err := s.recordEventTx(ctx, tx, loginEvent{
			UserID: &uid, Username: user.Username, Success: false,
			Reason: "decoy_code", Detail: detail,
		}); err != nil {
			return nil, err
		}
		return &redeemOutcome{obj: redeemFail("卡码无效", ""), honeypot: true}, nil
	}
	if codeTypeOf(code) == codeTypeRegister {
		return &redeemOutcome{obj: redeemFail(registerOnlyMsg, codeErrRegister)}, nil
	}
	obj, whitelist, err := s.redeemFoundCode(ctx, tx, user, code)
	if err != nil {
		return nil, err
	}
	return &redeemOutcome{obj: obj, whitelist: whitelist}, nil
}

// redeemFoundCode 对齐 _redeem_found_code（不提交）。
func (s *Server) redeemFoundCode(ctx context.Context, tx pgx.Tx, user *fullUser, code *regCodeRow) (*PyObj, bool, error) {
	now := shanghaiNowNaive()
	if errText := regCodeError(code, now); errText != "" {
		return redeemFail(errText, regCodeErrorCode(code, now)), false, nil
	}
	if code.targetUsername != nil && *code.targetUsername != "" {
		if len(s.findUsersByUsernameCI(ctx, *code.targetUsername)) > 1 {
			return redeemFail("该卡码的指名账号不唯一，请联系管理员处理", codeErrNamedOther), false, nil
		}
		if !strings.EqualFold(strings.TrimSpace(*code.targetUsername), user.Username) {
			return redeemFail("该卡码限指定账号使用", codeErrNamedOther), false, nil
		}
	}
	rewardType := codeRewardType(code)
	if rewardType == "points" {
		return redeemFail("能量卡码已下线，无法核销，请联系管理员", ""), false, nil
	}
	if rewardType == rewardBalance {
		value := "0"
		if code.balanceValue != nil {
			value = *code.balanceValue
		}
		if r, _ := ratParse(value); r == nil || r.Sign() <= 0 {
			return redeemFail("该余额卡码面额无效，请联系管理员", ""), false, nil
		}
	}
	days := grantDaysFor(code)
	target, err := s.codeRealmID(ctx, tx, code.realmID)
	if err != nil {
		return nil, false, err
	}
	targetName := s.realmLabel(ctx, tx, target)
	already, err := s.userAlreadyRedeemed(ctx, tx, redemptionKindReg, code, user.ID)
	if err != nil {
		return nil, false, err
	}
	if already {
		return redeemFail("你已经使用过这张卡码（每个账号每张码限用一次）", codeErrSelfUsed), false, nil
	}
	batchAlready, err := s.userAlreadyRedeemedBatch(ctx, tx, code, user.ID)
	if err != nil {
		return nil, false, err
	}
	if batchAlready {
		return redeemFail(codeBatchMessage, codeErrBatchLimit), false, nil
	}
	if code.perUserLimit != nil && *code.perUserLimit > 0 &&
		code.batchID != nil && *code.batchID != "" {
		count, err := s.userBatchRedeemCount(ctx, tx, code, user.ID)
		if err != nil {
			return nil, false, err
		}
		if count >= *code.perUserLimit {
			return redeemFail(codeUserLimitMsg, codeErrUserLimit), false, nil
		}
	}
	claimed, err := s.claimCode(ctx, tx, code, user.ID)
	if err != nil {
		return nil, false, err
	}
	if !claimed {
		batchAlready, err := s.userAlreadyRedeemedBatch(ctx, tx, code, user.ID)
		if err != nil {
			return nil, false, err
		}
		if batchAlready {
			return redeemFail(codeBatchMessage, codeErrBatchLimit), false, nil
		}
		return redeemFail(codeUsedUpMessage, codeErrUsedUp), false, nil
	}
	if code.agentID != nil {
		if err := s.recordSale(ctx, tx, code, user.ID); err != nil {
			return nil, false, err
		}
	}
	typeName, okName := codeTypeNames[codeTypeOf(code)]
	if !okName || code.codeType == nil {
		typeName = "卡码"
	}
	var codeTypeVal any
	if code.codeType != nil {
		codeTypeVal = *code.codeType
	}
	if codeTypeOf(code) == codeTypeWhitelist {
		if _, err := s.grantMembershipDays(ctx, tx, user.ID, days, &target, nil); err != nil {
			return nil, false, err
		}
		out := newPyObj()
		out.Set("success", true)
		out.Set("message", fmt.Sprintf("%s核销成功，账号已置为长期有效（会员长期有效）", typeName))
		out.Set("code_type", codeTypeVal)
		out.Set("reward_type", rewardType)
		out.Set("days", days)
		out.Set("realm_id", target)
		out.Set("realm_name", targetName)
		return out, true, nil
	}
	if rewardType == "discount" {
		pct := int64PtrVal(code.discountPct)
		if pct <= 0 || pct >= 100 {
			return redeemFail("该码的折扣无效", ""), false, nil
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO exchange_discount_credits
			 (user_id, exchange_code_id, discount_pct, status, expires_at, created_at)
			 VALUES ($1, 0, $2, 'unused', $3, $4)`,
			user.ID, pct, code.expiresAt, now); err != nil {
			return nil, false, err
		}
		out := newPyObj()
		out.Set("success", true)
		out.Set("message", fmt.Sprintf("%s核销成功，获得 %s 优惠券一张",
			typeName, discountPctText(pct)))
		out.Set("code_type", codeTypeVal)
		out.Set("reward_type", "discount")
		out.Set("discount_pct", pct)
		return out, false, nil
	}
	if rewardType == rewardBalance {
		amount := decMoney2(*code.balanceValue)
		refID := fmt.Sprintf("code:%d", code.id)
		note := "兑换码入账"
		entry, _, err := s.walletCreditFull(ctx, tx, user.ID, amount,
			"gift_code", &refID, &note, nil, "")
		if err != nil {
			return nil, false, err
		}
		out := newPyObj()
		out.Set("success", true)
		out.Set("message", fmt.Sprintf("%s核销成功，钱包到账 $%s", typeName, amount))
		out.Set("code_type", codeTypeVal)
		out.Set("reward_type", "balance")
		out.Set("balance_value", amount)
		out.Set("balance_after", decMoney2(entry.BalanceAfter))
		out.Set("realm_id", target)
		out.Set("realm_name", targetName)
		return out, false, nil
	}
	sub, err := s.grantMembershipDays(ctx, tx, user.ID, days, &target, nil)
	if err != nil {
		return nil, false, err
	}
	out := newPyObj()
	out.Set("success", true)
	endText := ""
	if sub.EndDate != nil {
		endText = sub.EndDate.Format("2006-01-02 15:04")
	}
	out.Set("message", fmt.Sprintf("%s核销成功，「%s」会员到期时间 %s",
		typeName, targetName, endText))
	out.Set("code_type", codeTypeVal)
	out.Set("reward_type", "subscription")
	out.Set("days", days)
	out.Set("realm_id", target)
	out.Set("realm_name", targetName)
	out.Set("end_date", pyISOPtr(sub.EndDate))
	return out, false, nil
}

// ---------- classify_invalid_code ----------

// classifyInvalidCode 对齐 classify_invalid_code（只读）。
// 命中回 (error_code, message, true)。
func (s *Server) classifyInvalidCode(ctx context.Context, q bizcfg.Querier, user *fullUser, raw string) (string, string, bool, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", false, nil
	}
	code, err := s.findRegCode(ctx, q, raw)
	if err != nil {
		return "", "", false, err
	}
	if code == nil {
		var username *string
		if user != nil {
			username = &user.Username
		}
		preview, err := s.previewCode(ctx, q, raw, username)
		if err != nil {
			return "", "", false, err
		}
		if preview.Vals["kind"] == "unknown" {
			msg, _ := preview.Vals["message"].(string)
			if msg == "" {
				msg = "卡码不存在"
			}
			return msg, codeErrNotFound, true, nil
		}
		return "", "", false, nil
	}
	if isHoneypotCode(code.code) {
		return "", "", false, nil
	}
	now := shanghaiNowNaive()
	if ec := regCodeErrorCode(code, now); ec != "" {
		return regCodeError(code, now), ec, true, nil
	}
	if code.targetUsername != nil && *code.targetUsername != "" && user != nil {
		if len(s.findUsersByUsernameCI(ctx, *code.targetUsername)) > 1 {
			return "该卡码的指名账号不唯一，请联系管理员处理", codeErrNamedOther, true, nil
		}
		if !strings.EqualFold(strings.TrimSpace(*code.targetUsername), user.Username) {
			return "该卡码限指定账号使用", codeErrNamedOther, true, nil
		}
	}
	if user != nil {
		already, err := s.userAlreadyRedeemed(ctx, q, redemptionKindReg, code, user.ID)
		if err != nil {
			return "", "", false, err
		}
		if already {
			return "你已经使用过这张卡码（每个账号每张码限用一次）", codeErrSelfUsed, true, nil
		}
	}
	return "", "", false, nil
}
