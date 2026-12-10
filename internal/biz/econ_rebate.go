package biz

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
)

// 本文件是第 6 步 S7 的邀请返利写面（invite_rebate.py）：
// 计提 record_payment_rebate、补入账 settle_pending_rebates、
// 推广者档案读（invite_promoter.py）。钱包入账一律走
// econ_ledger.go 的 walletApply 唯一入口；保存点语义用 pgx 的
// SAVEPOINT / ROLLBACK TO SAVEPOINT 复刻 SQLAlchemy begin_nested。

const (
	rebateSourceSubscription = "subscription_order"
	rebateSourceTopup        = "wallet_topup"
	rebateSourcePurchase     = "wallet_purchase"
)

// rebateIntConfigQ 对齐 invite_rebate._int_config（ttl=0 直查，事务内读）。
// 批 10 口径：配置值非法时报错、不许静默回默认（非法阈值按默认 $50
// 计提会悄悄少返利）。键缺失时 ecfgDirect 回默认串，解析成功，不报错。
func (s *Server) rebateIntConfigQ(ctx context.Context, q bizcfg.Querier, key string, def int64) (int64, error) {
	raw := s.ecfgDirect(ctx, q, key, formatInt64(def))
	n, err := parsePyIntStrict(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid rebate config %s=%q: %w", key, raw, err)
	}
	return n, nil
}

func formatInt64(v int64) string {
	return strings.TrimSpace(big.NewInt(v).String())
}

// rebatePercentQ 对齐 rebate_percent（钳 0–100，默认 5）。
func (s *Server) rebatePercentQ(ctx context.Context, q bizcfg.Querier) (int64, error) {
	pct, err := s.rebateIntConfigQ(ctx, q, "wallet_invite_rebate_percent", 5)
	if err != nil {
		return 0, err
	}
	return clampInt64(pct, 0, 100), nil
}

// rebateModeQ 对齐 rebate_mode（坏值回 tiered）。
func (s *Server) rebateModeQ(ctx context.Context, q bizcfg.Querier) string {
	raw := strings.ToLower(strings.TrimSpace(
		s.ecfgDirect(ctx, q, "wallet_invite_rebate_mode", "tiered")))
	if raw != "flat" && raw != "tiered" {
		return "tiered"
	}
	return raw
}

// computeRebate 对齐 compute_rebate（flat）。
func computeRebate(paidText string, percent int64) string {
	paid := decMoney2(paidText)
	pr, _ := ratParse(paid)
	if pr == nil || pr.Sign() <= 0 || percent <= 0 {
		return "0"
	}
	raw := new(big.Rat).Mul(pr, new(big.Rat).SetInt64(percent))
	raw.Quo(raw, new(big.Rat).SetInt64(100))
	return ratFormat(ratQuantize(raw, 2), 2)
}

// computeRebateTiered 对齐 compute_rebate_tiered（整笔最后取整一次）。
func computeRebateTiered(paidText string, basePercent, tierPercent int64, priorText, thresholdText string) string {
	paid := decMoney2(paidText)
	pr, _ := ratParse(paid)
	if pr == nil || pr.Sign() <= 0 {
		return "0"
	}
	prior, _ := ratParse(decMoney2(priorText))
	limit, _ := ratParse(decMoney2(thresholdText))
	room := new(big.Rat).Sub(limit, prior)
	if room.Sign() < 0 {
		room = new(big.Rat)
	}
	basePart := new(big.Rat).Set(pr)
	if basePart.Cmp(room) > 0 {
		basePart.Set(room)
	}
	tierPart := new(big.Rat).Sub(pr, basePart)
	raw := new(big.Rat).Mul(basePart, new(big.Rat).SetInt64(basePercent))
	raw.Quo(raw, new(big.Rat).SetInt64(100))
	t2 := new(big.Rat).Mul(tierPart, new(big.Rat).SetInt64(tierPercent))
	t2.Quo(t2, new(big.Rat).SetInt64(100))
	raw.Add(raw, t2)
	return ratFormat(ratQuantize(raw, 2), 2)
}

// accrualRow / accrualCols / scanAccrual 复用 econ_invite.go
// （S6 定义，S7 扩了 wallet_ledger_id / reversal_owed / reversed_at 三列）。

func (s *Server) accrualBySource(ctx context.Context, q bizcfg.Querier, source, ref string) (*accrualRow, error) {
	a, err := scanAccrual(q.QueryRow(ctx,
		`SELECT `+accrualCols+` FROM invite_rebate_accruals
		 WHERE source = $1 AND source_ref = $2`, source, ref))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return a, err
}

func (s *Server) accrualByID(ctx context.Context, q bizcfg.Querier, id int64) (*accrualRow, error) {
	a, err := scanAccrual(q.QueryRow(ctx,
		`SELECT `+accrualCols+` FROM invite_rebate_accruals WHERE id = $1`, id))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return a, err
}

// promoterIsDisabled 对齐 invite_promoter.is_disabled。
func (s *Server) promoterIsDisabled(ctx context.Context, q bizcfg.Querier, userID int64) (bool, error) {
	var disabled *bool
	err := q.QueryRow(ctx,
		`SELECT is_disabled FROM invite_promoter_profiles WHERE user_id = $1`,
		userID).Scan(&disabled)
	if err == pgx.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return disabled != nil && *disabled, nil
}

// promoterPercentOverride 对齐 invite_promoter.percent_override（钳 0–100）。
func (s *Server) promoterPercentOverride(ctx context.Context, q bizcfg.Querier, userID int64) (*int64, error) {
	var override *int64
	err := q.QueryRow(ctx,
		`SELECT rebate_percent_override FROM invite_promoter_profiles WHERE user_id = $1`,
		userID).Scan(&override)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if override == nil {
		return nil, nil
	}
	v := clampInt64(*override, 0, 100)
	return &v, nil
}

// accruedTotal 对齐 _accrued_total（pending+credited 的 rebate 合计）。
func (s *Server) accruedTotal(ctx context.Context, q bizcfg.Querier, inviterID int64) (string, error) {
	var total string
	err := q.QueryRow(ctx,
		`SELECT coalesce(sum(rebate_amount), 0)::text FROM invite_rebate_accruals
		 WHERE inviter_id = $1 AND status IN ('pending', 'credited')`,
		inviterID).Scan(&total)
	if err != nil {
		return "0", err
	}
	return decMoney2(total), nil
}

// inviteePriorPaid 对齐 _invitee_prior_paid（同邀请人+被邀请人 paid 合计）。
func (s *Server) inviteePriorPaid(ctx context.Context, q bizcfg.Querier, inviterID, inviteeID int64) (string, error) {
	var total string
	err := q.QueryRow(ctx,
		`SELECT coalesce(sum(paid_amount), 0)::text FROM invite_rebate_accruals
		 WHERE inviter_id = $1 AND invitee_id = $2 AND status IN ('pending', 'credited')`,
		inviterID, inviteeID).Scan(&total)
	if err != nil {
		return "0", err
	}
	return decMoney2(total), nil
}

// tryCreditRebate 对齐 _try_credit：钱包关 → false 保持 pending；
// 入账成功回填 credited 状态与流水 id。失败向上抛（保存点由调用方管）。
func (s *Server) tryCreditRebate(ctx context.Context, tx pgx.Tx, a *accrualRow) (bool, error) {
	cfg := s.walletConfig(ctx, tx)
	if !cfg.Enabled {
		return false, nil
	}
	refID := "rebate:" + strPtrVal(a.SourceRef)
	note := "邀请返利（好友付费）"
	idem := "rebate:" + strPtrVal(a.Source) + ":" + strPtrVal(a.SourceRef)
	entry, _, err := s.walletCreditFull(ctx, tx, a.InviterID, a.RebateAmount,
		"rebate", &refID, &note, nil, idem)
	if err != nil {
		return false, err
	}
	now := shanghaiNowNaive()
	if _, err := tx.Exec(ctx,
		`UPDATE invite_rebate_accruals
		 SET status = 'credited', wallet_ledger_id = $2, credited_at = $3
		 WHERE id = $1`, a.ID, entry.ID, now); err != nil {
		return false, err
	}
	a.Status = "credited"
	a.WalletLedgerID = &entry.ID
	a.CreditedAt = &now
	return true, nil
}

// recordPaymentRebate 对齐 record_payment_rebate（不提交，归调用方事务）。
// 返回 (accrual, error)；不计提时 accrual 为 nil。
func (s *Server) recordPaymentRebate(ctx context.Context, tx pgx.Tx,
	payerID int64, source, sourceRef, paidAmount string) (*accrualRow, error) {
	existing, err := s.accrualBySource(ctx, tx, source, sourceRef)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return existing, nil
	}
	var inviterID *int64
	err = tx.QueryRow(ctx,
		`SELECT inviter_id FROM invitation_records WHERE invitee_id = $1 LIMIT 1`,
		payerID).Scan(&inviterID)
	if err == pgx.ErrNoRows || inviterID == nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	disabled, err := s.promoterIsDisabled(ctx, tx, *inviterID)
	if err != nil {
		return nil, err
	}
	if disabled {
		return nil, nil
	}
	if err := lockUserRow(ctx, tx, *inviterID); err != nil {
		return nil, err
	}
	override, err := s.promoterPercentOverride(ctx, tx, *inviterID)
	if err != nil {
		return nil, err
	}
	var percent int64
	var rebate string
	if override != nil {
		percent = *override
		rebate = computeRebate(paidAmount, percent)
	} else {
		percent, err = s.rebatePercentQ(ctx, tx)
		if err != nil {
			return nil, err
		}
		if s.rebateModeQ(ctx, tx) == "tiered" {
			prior, err := s.inviteePriorPaid(ctx, tx, *inviterID, payerID)
			if err != nil {
				return nil, err
			}
			thresholdFen, err := s.rebateIntConfigQ(ctx, tx, "wallet_invite_rebate_tier_threshold", 5000)
			if err != nil {
				return nil, err
			}
			if thresholdFen < 0 {
				thresholdFen = 0
			}
			tierPctRaw, err := s.rebateIntConfigQ(ctx, tx, "wallet_invite_rebate_tier_percent", 1)
			if err != nil {
				return nil, err
			}
			tierPct := clampInt64(tierPctRaw, 0, 100)
			threshold := ratFormat(new(big.Rat).SetFrac(
				big.NewInt(thresholdFen), big.NewInt(100)), 2)
			rebate = computeRebateTiered(paidAmount, percent, tierPct, prior, threshold)
		} else {
			rebate = computeRebate(paidAmount, percent)
		}
	}
	if r, _ := ratParse(rebate); r == nil || r.Sign() <= 0 {
		return nil, nil
	}
	capFen, err := s.rebateIntConfigQ(ctx, tx, "wallet_invite_rebate_cap", 0)
	if err != nil {
		return nil, err
	}
	if capFen < 0 {
		capFen = 0
	}
	if capFen > 0 {
		accrued, err := s.accruedTotal(ctx, tx, *inviterID)
		if err != nil {
			return nil, err
		}
		capText := ratFormat(new(big.Rat).SetFrac(big.NewInt(capFen), big.NewInt(100)), 2)
		rem, _ := ratParse(capText)
		acc, _ := ratParse(accrued)
		remaining := new(big.Rat).Sub(rem, acc)
		if remaining.Sign() <= 0 {
			return nil, nil
		}
		reb, _ := ratParse(rebate)
		if reb.Cmp(remaining) > 0 {
			rebate = ratFormat(ratQuantize(remaining, 2), 2)
		}
	}
	// 插入走保存点：并发同单撞唯一约束只回滚本行，按既有行返回。
	if _, err := tx.Exec(ctx, `SAVEPOINT sp_rebate_insert`); err != nil {
		return nil, err
	}
	now := shanghaiNowNaive()
	var accrualID int64
	err = tx.QueryRow(ctx,
		`INSERT INTO invite_rebate_accruals
		 (inviter_id, invitee_id, source, source_ref, paid_amount,
		  rebate_amount, percent, status, created_at, reversal_owed)
		 VALUES ($1, $2, $3, $4, $5::numeric, $6::numeric, $7, 'pending', $8, false)
		 RETURNING id`,
		*inviterID, payerID, source, sourceRef, decMoney2(paidAmount),
		rebate, percent, now).Scan(&accrualID)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			_, _ = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_rebate_insert`)
			return s.accrualBySource(ctx, tx, source, sourceRef)
		}
		return nil, err
	}
	_, _ = tx.Exec(ctx, `RELEASE SAVEPOINT sp_rebate_insert`)
	accrual, err := s.accrualByID(ctx, tx, accrualID)
	if err != nil {
		return nil, err
	}
	// 入账走保存点：失败只回滚入账尝试，计提行保持 pending。
	if _, err := tx.Exec(ctx, `SAVEPOINT sp_rebate_credit`); err != nil {
		return nil, err
	}
	if _, err := s.tryCreditRebate(ctx, tx, accrual); err != nil {
		_, _ = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_rebate_credit`)
	} else {
		_, _ = tx.Exec(ctx, `RELEASE SAVEPOINT sp_rebate_credit`)
	}
	return accrual, nil
}

// settlePendingRebates 对齐 settle_pending_rebates（不提交）。
func (s *Server) settlePendingRebates(ctx context.Context, tx pgx.Tx, limit int64) (int64, error) {
	if limit < 1 {
		limit = 1
	}
	if limit > 1000 {
		limit = 1000
	}
	rows, err := tx.Query(ctx,
		`SELECT id FROM invite_rebate_accruals WHERE status = 'pending'
		 ORDER BY id ASC LIMIT $1`, limit)
	if err != nil {
		return 0, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	var settled int64
	for _, id := range ids {
		accrual, err := s.accrualByID(ctx, tx, id)
		if err != nil {
			return settled, err
		}
		if accrual == nil {
			continue
		}
		if _, err := tx.Exec(ctx, `SAVEPOINT sp_rebate_settle`); err != nil {
			return settled, err
		}
		ok, err := s.tryCreditRebate(ctx, tx, accrual)
		if err != nil {
			_, _ = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_rebate_settle`)
			continue
		}
		_, _ = tx.Exec(ctx, `RELEASE SAVEPOINT sp_rebate_settle`)
		if ok {
			settled++
		}
	}
	return settled, nil
}
