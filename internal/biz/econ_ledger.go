package biz

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
)

// 本文件是第 6 步 S7 的账本与发放地基（横切只许一套）：
//   - walletApply 对齐 wallet._apply——全站钱包写账唯一入口，
//     walletCredit / walletDebit / walletAdminAdjust 都是它的薄包装；
//   - 订阅发放对齐 economy._grant_subscription 与
//     codes.grant_membership_days（advisory 锁口径一致）；
//   - 易支付签名在 econ_pay.go，同样只此一份实现。

// ---------- 钱包错误（wallet.WalletError） ----------

type walletErr struct {
	msg  string
	code string
}

func (e *walletErr) Error() string { return e.msg }

func walletInsufficientErr() *walletErr {
	return &walletErr{msg: "钱包余额不足", code: "insufficient_balance"}
}

// errWalletTxDead 表示 _apply 在 flush 时撞幂等键唯一约束：Python
// 侧此时整事务 rollback 后按回放返回。Go 侧 pgx 事务一旦出错即
// 不可用，walletApply 改走池连接查到既有行并回传本哨兵错误——
// 调用方必须回滚当前事务，再按 (entry, replayed=true) 继续。
var errWalletTxDead = errors.New("wallet apply: tx rolled back on idempotency conflict")

var ledgerKinds = map[string]bool{
	"recharge": true, "admin_adjust": true, "gift_code": true,
	"gift_code_refund": true, "rebate": true, "subscription_purchase": true,
	"traffic_purchase": true, "refund": true, "rebate_reversal": true,
	"pool_reward": true, "team_purchase": true,
}

// lockUserRow 对齐 economy.lock_user_row（PG 支）：
// SELECT id FROM web_users WHERE id = ? FOR UPDATE（无行不报错）。
func lockUserRow(ctx context.Context, q bizcfg.Querier, userID int64) error {
	var id int64
	err := q.QueryRow(ctx,
		`SELECT id FROM web_users WHERE id = $1 FOR UPDATE`, userID).Scan(&id)
	if err == pgx.ErrNoRows {
		return nil
	}
	return err
}

const walletLedgerFullCols = `id, user_id, kind, amount::text, balance_after::text, ref_id, note, operator_id, created_at`

func (s *Server) walletLedgerByIdemKey(ctx context.Context, q bizcfg.Querier, key string) (*walletLedgerRow, error) {
	row := q.QueryRow(ctx,
		`SELECT `+walletLedgerFullCols+` FROM wallet_ledger WHERE idempotency_key = $1`, key)
	l, err := scanWalletLedger(row)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return l, nil
}

// normalizeIdemKey 对齐 wallet._normalize_key。
func normalizeIdemKey(raw string) (*string, *walletErr) {
	key := strings.TrimSpace(raw)
	if key == "" {
		return nil, nil
	}
	if len([]rune(key)) > 64 {
		return nil, &walletErr{msg: "确认标识过长，请重新操作", code: "bad_idempotency_key"}
	}
	return &key, nil
}

// walletApply 对齐 wallet._apply：账本变动的唯一写入口（在调用方
// 事务内执行，不自提交）。signedAmount 为带符号金额文本（正入账 /
// 负出账，已按 money 口径量化由包装层负责——_apply 本身不再量化，
// 与 Python 一致：credit/debit/admin_adjust 先 money() 再进来）。
// 返回 (流水行, 是否回放, 错误)；错误为 *walletErr 表示业务拒绝，
// 为 errWalletTxDead 表示事务已死、entry 是池连接查到的回放行。
func (s *Server) walletApply(ctx context.Context, q bizcfg.Querier,
	userID int64, signedAmount, kind string, refID, note *string,
	operatorID *int64, idemKeyRaw string, allowNegative bool) (*walletLedgerRow, bool, error) {
	if !ledgerKinds[kind] {
		return nil, false, &walletErr{msg: fmt.Sprintf("未知流水类型：%s", kind), code: "bad_kind"}
	}
	idemKey, werr := normalizeIdemKey(idemKeyRaw)
	if werr != nil {
		return nil, false, werr
	}
	// 幂等回放前查（_replay）：命中同人回放、他人占用拒绝。
	if idemKey != nil {
		existing, err := s.walletLedgerByIdemKey(ctx, q, *idemKey)
		if err != nil {
			return nil, false, err
		}
		if existing != nil {
			if existing.UserID != userID {
				return nil, false, &walletErr{msg: "确认标识已被占用，请重新操作", code: "bad_idempotency_key"}
			}
			return existing, true, nil
		}
	}
	if err := lockUserRow(ctx, q, userID); err != nil {
		return nil, false, err
	}
	now := shanghaiNowNaive()
	if _, err := q.Exec(ctx,
		`INSERT INTO user_wallet_balances (user_id, balance, updated_at)
		 VALUES ($1, 0, $2) ON CONFLICT (user_id) DO NOTHING`,
		userID, now); err != nil {
		return nil, false, err
	}
	amtRat, _ := ratParse(signedAmount)
	var cmd pgconn.CommandTag
	var err error
	if amtRat != nil && amtRat.Sign() > 0 {
		cmd, err = q.Exec(ctx,
			`UPDATE user_wallet_balances
			 SET balance = balance + $2::numeric, updated_at = $3
			 WHERE user_id = $1`, userID, signedAmount, now)
	} else if allowNegative {
		cmd, err = q.Exec(ctx,
			`UPDATE user_wallet_balances
			 SET balance = balance + $2::numeric, updated_at = $3
			 WHERE user_id = $1`, userID, signedAmount, now)
	} else {
		cmd, err = q.Exec(ctx,
			`UPDATE user_wallet_balances
			 SET balance = balance + $2::numeric, updated_at = $3
			 WHERE user_id = $1 AND balance >= -($2::numeric)`,
			userID, signedAmount, now)
	}
	if err != nil {
		return nil, false, err
	}
	if cmd.RowsAffected() == 0 {
		return nil, false, walletInsufficientErr()
	}
	balAfter, err := s.walletBalance(ctx, q, userID)
	if err != nil {
		return nil, false, err
	}
	var lastHash *string
	err = q.QueryRow(ctx,
		`SELECT record_hash FROM wallet_ledger WHERE user_id = $1
		 ORDER BY id DESC LIMIT 1`, userID).Scan(&lastHash)
	if err != nil && err != pgx.ErrNoRows {
		return nil, false, err
	}
	prevHash := ""
	if lastHash != nil {
		prevHash = *lastHash
	}
	ref := ""
	if refID != nil {
		ref = *refID
	}
	payload := strings.Join([]string{
		strconv.FormatInt(userID, 10), kind, decMoney2(signedAmount),
		balAfter, ref, prevHash,
	}, "|")
	sum := sha256.Sum256([]byte(payload))
	recordHash := hex.EncodeToString(sum[:])
	var ledgerID int64
	err = q.QueryRow(ctx,
		`INSERT INTO wallet_ledger
		 (user_id, kind, amount, balance_after, ref_id, note, operator_id,
		  idempotency_key, prev_hash, record_hash, created_at)
		 VALUES ($1, $2, $3::numeric, $4::numeric, $5, $6, $7, $8, $9, $10, $11)
		 RETURNING id`,
		userID, kind, decMoney2(signedAmount), balAfter, refID, note,
		operatorID, idemKey, prevHash, recordHash, now).Scan(&ledgerID)
	if err != nil {
		var pgErr *pgconn.PgError
		if idemKey != nil && errors.As(err, &pgErr) && pgErr.Code == "23505" {
			// 幂等键唯一约束兜底（并发同键）：整事务回滚后按回放
			// 返回——走池连接查既有行，调用方回滚后按回放继续。
			existing, qerr := s.walletLedgerByIdemKey(ctx, s.pool, *idemKey)
			if qerr == nil && existing != nil {
				if existing.UserID != userID {
					return nil, false, &walletErr{msg: "确认标识已被占用，请重新操作", code: "bad_idempotency_key"}
				}
				return existing, true, errWalletTxDead
			}
		}
		return nil, false, err
	}
	return &walletLedgerRow{
		ID: ledgerID, UserID: userID, Kind: kind,
		Amount: decMoney2(signedAmount), BalanceAfter: balAfter,
		RefID: refID, Note: note, OperatorID: operatorID,
		CreatedAt: &now,
	}, false, nil
}

// walletCreditFull 对齐 wallet.credit（金额为正数，元）。
func (s *Server) walletCreditFull(ctx context.Context, q bizcfg.Querier,
	userID int64, amountText, kind string, refID, note *string,
	operatorID *int64, idemKey string) (*walletLedgerRow, bool, error) {
	amt := decMoney2(amountText)
	if r, _ := ratParse(amt); r == nil || r.Sign() <= 0 {
		return nil, false, &walletErr{msg: "入账金额必须大于 0", code: "bad_amount"}
	}
	return s.walletApply(ctx, q, userID, amt, kind, refID, note, operatorID, idemKey, false)
}

// walletDebitFull 对齐 wallet.debit（金额为正数，元；落账为负数行）。
func (s *Server) walletDebitFull(ctx context.Context, q bizcfg.Querier,
	userID int64, amountText, kind string, refID, note *string,
	operatorID *int64, idemKey string, allowNegative bool) (*walletLedgerRow, bool, error) {
	amt := decMoney2(amountText)
	if r, _ := ratParse(amt); r == nil || r.Sign() <= 0 {
		return nil, false, &walletErr{msg: "扣款金额必须大于 0", code: "bad_amount"}
	}
	neg := ratFormat(new(big.Rat).Neg(mustRat(amt)), 2)
	return s.walletApply(ctx, q, userID, neg, kind, refID, note, operatorID, idemKey, allowNegative)
}

// walletAdminAdjust 对齐 wallet.admin_adjust。
func (s *Server) walletAdminAdjust(ctx context.Context, q bizcfg.Querier,
	userID int64, amountText, note string, operatorID int64) (*walletLedgerRow, bool, error) {
	amt := decMoney2(amountText)
	if r, _ := ratParse(amt); r == nil || r.Sign() == 0 {
		return nil, false, &walletErr{msg: "调整金额不能为 0", code: "bad_amount"}
	}
	trimmed := strings.TrimSpace(note)
	if trimmed == "" {
		return nil, false, &walletErr{msg: "调账必须填写原因", code: "bad_note"}
	}
	if operatorID == 0 {
		return nil, false, &walletErr{msg: "调账必须记录操作人", code: "bad_operator"}
	}
	return s.walletApply(ctx, q, userID, amt, "admin_adjust", nil, &trimmed, &operatorID, "", false)
}

// ---------- 订阅发放（economy._grant_subscription / codes） ----------

type subRow struct {
	ID        int64
	UserID    int64
	PlanID    *int64
	RealmID   *int64
	StartDate *time.Time
	EndDate   *time.Time
	Status    string
	AutoRenew bool
	CreatedAt *time.Time
	UpdatedAt *time.Time
}

const subCols = `id, user_id, plan_id, realm_id, start_date, end_date, status, auto_renew, created_at, updated_at`

func scanSub(row interface{ Scan(...any) error }) (*subRow, error) {
	s := &subRow{}
	// auto_renew 可空（审计 R2）：指针中转扫，NULL 按 Python
	// falsy 落 false，口径同 accounts.scanSubscription。
	var autoRenew *bool
	err := row.Scan(&s.ID, &s.UserID, &s.PlanID, &s.RealmID, &s.StartDate,
		&s.EndDate, &s.Status, &autoRenew, &s.CreatedAt, &s.UpdatedAt)
	if err != nil {
		return nil, err
	}
	if autoRenew != nil {
		s.AutoRenew = *autoRenew
	}
	return s, nil
}

// grantRealmForKey 对齐 economy._grant_realm_for_key：锁 key 用的
// 服 id，纯读快照（不建服）。target 非空用之；否则读
// active_realm_id 配置指向且启用的服；再回退 legacy（最小 id）；
// 都没有回 0。
func (s *Server) grantRealmForKey(ctx context.Context, q bizcfg.Querier, target *int64) (int64, error) {
	if target != nil {
		return *target, nil
	}
	v, err := s.configValueDirect(ctx, q, "active_realm_id")
	if err != nil {
		return 0, err
	}
	if v != nil {
		t := strings.TrimSpace(*v)
		if t != "" && isAllDigits(t) {
			if id, perr := strconv.ParseInt(t, 10, 64); perr == nil {
				r, rerr := s.realmByID(ctx, q, id)
				if rerr != nil {
					return 0, rerr
				}
				if r != nil && r.IsActive {
					return r.ID, nil
				}
			}
		}
	}
	legacy, err := s.legacyRealmID(ctx, q)
	if err != nil {
		return 0, err
	}
	return legacy, nil
}

func isAllDigits(t string) bool {
	for _, c := range t {
		if !unicode.IsDigit(c) {
			return false
		}
	}
	return len(t) > 0
}

// subscriptionGrantLock 对齐 economy.subscription_grant_lock：
// 按（用户，服）派生 64 位 key 取事务级 advisory lock。
func subscriptionGrantLock(ctx context.Context, q bizcfg.Querier, userID, realmID int64) error {
	raw := sha256.Sum256([]byte(fmt.Sprintf("aetrix-sub-grant:%d:%d", userID, realmID)))
	key := int64(uint64(raw[0])<<56 | uint64(raw[1])<<48 | uint64(raw[2])<<40 |
		uint64(raw[3])<<32 | uint64(raw[4])<<24 | uint64(raw[5])<<16 |
		uint64(raw[6])<<8 | uint64(raw[7]))
	_, err := q.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, key)
	return err
}

// activeSubInRealm 对齐 economy._active_sub_in_realm：该套餐所属
// 服内当前生效订阅（realm 为空则跨服取 end 最大的一份）。
func (s *Server) activeSubInRealm(ctx context.Context, q bizcfg.Querier,
	userID int64, planRealm *int64, now time.Time) (*subRow, error) {
	query := `SELECT ` + subCols + ` FROM user_subscriptions
		WHERE user_id = $1 AND status = 'active' AND end_date > $2`
	args := []any{userID, now}
	if planRealm != nil {
		query += ` AND realm_id = $3`
		args = append(args, *planRealm)
	}
	query += ` ORDER BY end_date DESC LIMIT 1`
	sub, err := scanSub(q.QueryRow(ctx, query, args...))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return sub, nil
}

// grantSubscription 对齐 economy._grant_subscription：同服已有
// 有效订阅则顺延（plan_id 跟随、清提醒去重行），否则新建。
// entitlements.invalidate 在 Go 侧无对应物（读面直查现算），按
// 无操作等价处理。
func (s *Server) grantSubscription(ctx context.Context, q bizcfg.Querier,
	userID int64, plan *planRow, days int64, realmID *int64) (*subRow, error) {
	now := shanghaiNowNaive()
	target := realmID
	if target == nil {
		target = plan.RealmID
	}
	grantRealm, err := s.grantRealmForKey(ctx, q, target)
	if err != nil {
		return nil, err
	}
	if err := subscriptionGrantLock(ctx, q, userID, grantRealm); err != nil {
		return nil, err
	}
	query := `SELECT ` + subCols + ` FROM user_subscriptions
		WHERE user_id = $1 AND status = 'active' AND end_date > $2`
	args := []any{userID, now}
	if target != nil {
		query += ` AND realm_id = $3`
		args = append(args, *target)
	}
	query += ` ORDER BY end_date DESC LIMIT 1 FOR UPDATE`
	active, err := scanSub(q.QueryRow(ctx, query, args...))
	if err == pgx.ErrNoRows {
		active = nil
	} else if err != nil {
		return nil, err
	}
	if active != nil {
		newEnd := active.EndDate.AddDate(0, 0, int(days))
		if _, err := q.Exec(ctx,
			`UPDATE user_subscriptions
			 SET end_date = $2, updated_at = $3, plan_id = $4 WHERE id = $1`,
			active.ID, newEnd, now, plan.ID); err != nil {
			return nil, err
		}
		if _, err := q.Exec(ctx,
			`DELETE FROM subscription_reminders WHERE subscription_id = $1`,
			active.ID); err != nil {
			return nil, err
		}
		active.EndDate = &newEnd
		active.UpdatedAt = &now
		pid := plan.ID
		active.PlanID = &pid
		return active, nil
	}
	realmForNew := target
	if realmForNew == nil {
		id, err := s.activeRealmID(ctx, q)
		if err != nil {
			return nil, err
		}
		realmForNew = &id
	}
	end := now.AddDate(0, 0, int(days))
	var newID int64
	err = q.QueryRow(ctx,
		`INSERT INTO user_subscriptions
		 (user_id, plan_id, realm_id, start_date, end_date, status, auto_renew, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, 'active', false, $4, $4) RETURNING id`,
		userID, plan.ID, realmForNew, now, end).Scan(&newID)
	if err != nil {
		return nil, err
	}
	pid := plan.ID
	return &subRow{
		ID: newID, UserID: userID, PlanID: &pid, RealmID: realmForNew,
		StartDate: &now, EndDate: &end, Status: "active",
		CreatedAt: &now, UpdatedAt: &now,
	}, nil
}

// resolvePlan 对齐 codes._resolve_plan：配置默认套餐（须属本服）
// → 本服启用套餐 sort_order 首行 → 隐藏「卡码开通」套餐（无则建）。
func (s *Server) resolvePlan(ctx context.Context, q bizcfg.Querier, target int64) (*planRow, error) {
	var cfgVal *string
	err := q.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = 'code_default_plan_id'`).Scan(&cfgVal)
	if err != nil && err != pgx.ErrNoRows {
		return nil, err
	}
	if cfgVal != nil {
		t := strings.TrimSpace(*cfgVal)
		if t != "" && isAllDigits(t) {
			if pid, perr := strconv.ParseInt(t, 10, 64); perr == nil {
				plan, err := s.planByIDQ(ctx, q, pid)
				if err != nil {
					return nil, err
				}
				if plan != nil && (plan.RealmID == nil || *plan.RealmID == target) {
					return plan, nil
				}
			}
		}
	}
	plan, err := scanPlan(q.QueryRow(ctx,
		`SELECT `+planCols+` FROM subscription_plans
		 WHERE realm_id = $1 AND is_active = true ORDER BY sort_order LIMIT 1`, target))
	if err == pgx.ErrNoRows {
		plan = nil
	} else if err != nil {
		return nil, err
	}
	if plan != nil {
		return plan, nil
	}
	plan, err = scanPlan(q.QueryRow(ctx,
		`SELECT `+planCols+` FROM subscription_plans
		 WHERE name = '卡码开通' AND realm_id = $1 LIMIT 1`, target))
	if err == pgx.ErrNoRows {
		plan = nil
	} else if err != nil {
		return nil, err
	}
	if plan != nil {
		return plan, nil
	}
	now := shanghaiNowNaive()
	var newID int64
	err = q.QueryRow(ctx,
		`INSERT INTO subscription_plans
		 (name, description, price, duration_days, is_active, is_popular, sort_order, realm_id, created_at, updated_at)
		 VALUES ('卡码开通', '卡码开通/续期自动创建（不在商店展示）', 0, 30, false, false, 999, $1, $2, $2)
		 RETURNING id`, target, now).Scan(&newID)
	if err != nil {
		return nil, err
	}
	days := int64(30)
	sortOrder := int64(999)
	price := "0"
	return &planRow{
		ID: newID, Name: "卡码开通", Price: price, DurationDays: &days,
		RealmID: &target, IsActive: false, SortOrder: &sortOrder,
	}, nil
}

// resolveSpecifiedPlan 对齐 codes._resolve_specified_plan：指定
// 套餐存在且归属与目标服一致（未标注服视为全服通用）才用，不
// 要求 is_active；否则回退现行解析（返回 nil 表示走 resolvePlan）。
func (s *Server) resolveSpecifiedPlan(ctx context.Context, q bizcfg.Querier, planID, target int64) (*planRow, error) {
	plan, err := s.planByIDQ(ctx, q, planID)
	if err != nil {
		return nil, err
	}
	if plan == nil {
		return nil, nil
	}
	if plan.RealmID != nil && *plan.RealmID != target {
		return nil, nil
	}
	return plan, nil
}

// planByIDQ 是 planByID 的事务版（按 q 查套餐行）。
func (s *Server) planByIDQ(ctx context.Context, q bizcfg.Querier, id int64) (*planRow, error) {
	plan, err := scanPlan(q.QueryRow(ctx,
		`SELECT `+planCols+` FROM subscription_plans WHERE id = $1`, id))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return plan, nil
}

// codeRealmID 对齐 codes.code_realm_id：码自带 realm 用之，
// 否则 claim(None)＝当前服。
func (s *Server) codeRealmID(ctx context.Context, q bizcfg.Querier, codeRealm *int64) (int64, error) {
	if codeRealm != nil {
		return *codeRealm, nil
	}
	return s.activeRealmID(ctx, q)
}

// realmLabel 对齐 codes.realm_label：服名，查不到回 #{id}。
func (s *Server) realmLabel(ctx context.Context, q bizcfg.Querier, realmID int64) string {
	r, err := s.realmByID(ctx, q, realmID)
	if err == nil && r != nil {
		return r.Name
	}
	return fmt.Sprintf("#%d", realmID)
}

// grantMembershipDays 对齐 codes.grant_membership_days：同服已有
// 生效订阅叠加天数（plan_id 不变），否则按 resolvePlan / 指定
// 套餐新建。days<0 按 PERMANENT_DAYS=36500；其余至少 1 天。
func (s *Server) grantMembershipDays(ctx context.Context, q bizcfg.Querier,
	userID int64, days int64, realmID *int64, planID *int64) (*subRow, error) {
	total := days
	if total < 0 {
		total = 36500
	}
	if total < 1 {
		total = 1
	}
	now := shanghaiNowNaive()
	keyRealm, err := s.grantRealmForKey(ctx, q, realmID)
	if err != nil {
		return nil, err
	}
	var target int64
	if realmID != nil {
		target = *realmID
	} else {
		target, err = s.activeRealmID(ctx, q)
		if err != nil {
			return nil, err
		}
	}
	if err := subscriptionGrantLock(ctx, q, userID, keyRealm); err != nil {
		return nil, err
	}
	sub, err := scanSub(q.QueryRow(ctx,
		`SELECT `+subCols+` FROM user_subscriptions
		 WHERE user_id = $1 AND realm_id = $2 AND status = 'active' AND end_date > $3
		 ORDER BY end_date DESC LIMIT 1 FOR UPDATE`, userID, target, now))
	if err == pgx.ErrNoRows {
		sub = nil
	} else if err != nil {
		return nil, err
	}
	if sub != nil {
		newEnd := sub.EndDate.AddDate(0, 0, int(total))
		if _, err := q.Exec(ctx,
			`UPDATE user_subscriptions SET end_date = $2, status = 'active', updated_at = $3 WHERE id = $1`,
			sub.ID, newEnd, now); err != nil {
			return nil, err
		}
		sub.EndDate = &newEnd
		sub.Status = "active"
		return sub, nil
	}
	var plan *planRow
	if planID != nil {
		plan, err = s.resolveSpecifiedPlan(ctx, q, *planID, target)
		if err != nil {
			return nil, err
		}
	}
	if plan == nil {
		plan, err = s.resolvePlan(ctx, q, target)
		if err != nil {
			return nil, err
		}
	}
	end := now.AddDate(0, 0, int(total))
	var newID int64
	err = q.QueryRow(ctx,
		`INSERT INTO user_subscriptions
		 (user_id, plan_id, realm_id, start_date, end_date, status, auto_renew, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, 'active', false, $4, $4) RETURNING id`,
		userID, plan.ID, target, now, end).Scan(&newID)
	if err != nil {
		return nil, err
	}
	pid := plan.ID
	return &subRow{
		ID: newID, UserID: userID, PlanID: &pid, RealmID: &target,
		StartDate: &now, EndDate: &end, Status: "active",
		CreatedAt: &now, UpdatedAt: &now,
	}, nil
}
