package biz

// 跨年年卡季促销（2026-12-24 用户拍板，活动期默认
// 2026-12-25 00:00 至 2027-01-03 23:59 上海时间）：
//   - 年卡（12 个月档，days_granted=365）额外 +60 天；
//   - 到期 30 天内回归续费任意档额外 +15 天，每人活动期一次；
//   - 两者不叠加取高；
//   - 被邀请人活动期首次付费开通，双方各 +7 天，邀请人无
//     有效订阅时发 7 天兑换码（registration_codes，定向用户名、
//     一人一批一码口径不变），同一被邀请人只触发一次。
// 全部数值走配置键（promo_newyear_*），缺省即本活动窗口；
// 总开关 promo_newyear_enabled=false 即全停。赠送天数落订单
// promo_bonus_days/promo_source，邀请发放落 promo_grants。

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
)

type promoCfg struct {
	Enabled bool
	Start   string
	End     string // 独占上界（默认 2027-01-04 00:00:00）
	Annual  int64
	Return  int64
	Invite  int64
}

func (s *Server) promoConfig(ctx context.Context, q bizcfg.Querier) promoCfg {
	get := func(key, def string) string { return s.ecfgDirect(ctx, q, key, def) }
	intOf := func(key string, def int64) int64 {
		n, err := strconv.ParseInt(strings.TrimSpace(get(key, strconv.FormatInt(def, 10))), 10, 64)
		if err != nil || n < 0 {
			return def
		}
		return n
	}
	return promoCfg{
		Enabled: truthyStr(get("promo_newyear_enabled", "true")),
		Start:   get("promo_newyear_start", "2026-12-25 00:00:00"),
		End:     get("promo_newyear_end", "2027-01-04 00:00:00"),
		Annual:  intOf("promo_newyear_annual_bonus_days", 60),
		Return:  intOf("promo_newyear_return_bonus_days", 15),
		Invite:  intOf("promo_newyear_invite_bonus_days", 7),
	}
}

// promoActive 活动窗口 [start, end)；非法时间 fail-closed。
func promoActive(cfg promoCfg, now time.Time) bool {
	if !cfg.Enabled {
		return false
	}
	start, ok := parseBonusTime(cfg.Start)
	if !ok {
		return false
	}
	end, ok := parseBonusTime(cfg.End)
	if !ok {
		return false
	}
	if !start.IsZero() && now.Before(start) {
		return false
	}
	if !end.IsZero() && !now.Before(end) {
		return false
	}
	return true
}

// promoBonusDecision 纯判定：年卡与回归不叠加取高。
func promoBonusDecision(cfg promoCfg, now time.Time, grantDays int64,
	returnEligible, returnUsed bool) (int64, string) {
	if !promoActive(cfg, now) {
		return 0, ""
	}
	best, src := int64(0), ""
	if grantDays >= 365 && cfg.Annual > best {
		best, src = cfg.Annual, "annual"
	}
	if returnEligible && !returnUsed && cfg.Return > best {
		best, src = cfg.Return, "return"
	}
	return best, src
}

// ensurePromoColumns 幂等建活动列与发放记录表（同赠金口径：
// 启动 Bootstrap 建回，履约入口懒建兜底）。
// 存档见 deploy/migrations/20261224_newyear_promo.sql。
func (s *Server) ensurePromoColumns(ctx context.Context) error {
	s.promoColsMu.Lock()
	defer s.promoColsMu.Unlock()
	if s.promoColsOK {
		return nil
	}
	var tableExists bool
	if err := s.pool.QueryRow(ctx,
		`SELECT to_regclass('subscription_orders') IS NOT NULL`).Scan(&tableExists); err != nil {
		return err
	}
	if !tableExists {
		return nil
	}
	if _, err := dbx.EnsureColumns(ctx, s.pool, "subscription_orders",
		[]string{"promo_bonus_days", "promo_source"},
		`ALTER TABLE subscription_orders
		 ADD COLUMN IF NOT EXISTS promo_bonus_days bigint NOT NULL DEFAULT 0,
		 ADD COLUMN IF NOT EXISTS promo_source text`); err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS promo_grants (
			id bigserial PRIMARY KEY,
			kind text NOT NULL,
			invitee_id bigint NOT NULL,
			inviter_id bigint,
			days bigint NOT NULL DEFAULT 0,
			code_id bigint,
			order_id text,
			created_at timestamp
		);
		CREATE UNIQUE INDEX IF NOT EXISTS promo_grants_invite_once
			ON promo_grants (kind, invitee_id) WHERE kind = 'invite'`); err != nil {
		return err
	}
	s.promoColsOK = true
	return nil
}

// promoReturnState 回归资格：无有效订阅、最近一次到期在 30 天内；
// 且活动期内未用过回归赠送（订单 promo_source='return'）。
func (s *Server) promoReturnState(ctx context.Context, tx pgx.Tx,
	userID int64, now time.Time, cfg promoCfg) (eligible, used bool, err error) {
	var lastEnd *time.Time
	err = tx.QueryRow(ctx,
		`SELECT max(end_date) FROM user_subscriptions WHERE user_id = $1`,
		userID).Scan(&lastEnd)
	if err != nil {
		return false, false, err
	}
	if lastEnd == nil || lastEnd.After(now) ||
		lastEnd.Before(now.AddDate(0, 0, -30)) {
		return false, false, nil
	}
	start, ok := parseBonusTime(cfg.Start)
	if !ok {
		return false, false, nil
	}
	// 已用判定按付款时刻（paid_at，claim 时落）而非下单时刻：
	// 活动开始前创建、活动期内付款的订单同样消耗回归资格，
	// 按 created_at 会漏检并二次发放。
	err = tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM subscription_orders
		 WHERE user_id = $1 AND promo_source = 'return'
		   AND status = 'paid' AND COALESCE(paid_at, created_at) >= $2)`,
		userID, start).Scan(&used)
	if err != nil {
		return false, false, err
	}
	return true, used, nil
}

// promoInviteBonus 被邀请人首次付费开通的双方 +7 天。
// 调用方以 savepoint 隔离；返回待发通知。
func (s *Server) promoInviteBonus(ctx context.Context, tx pgx.Tx,
	order *subOrderRow, sub *subRow, cfg promoCfg, now time.Time) ([]pendingNotify, error) {
	if cfg.Invite <= 0 {
		return nil, nil
	}
	// 首次付费：本单之外无已支付订阅订单。
	var priorPaid bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM subscription_orders
		 WHERE user_id = $1 AND status = 'paid' AND id <> $2)`,
		order.UserID, order.ID).Scan(&priorPaid); err != nil {
		return nil, err
	}
	if priorPaid {
		return nil, nil
	}
	var inviterID *int64
	err := tx.QueryRow(ctx,
		`SELECT inviter_id FROM invitation_records WHERE invitee_id = $1 LIMIT 1`,
		order.UserID).Scan(&inviterID)
	if err == pgx.ErrNoRows || inviterID == nil || *inviterID == order.UserID {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// 占位行即防重：同一被邀请人只触发一次。
	var grantID int64
	err = tx.QueryRow(ctx,
		`INSERT INTO promo_grants (kind, invitee_id, inviter_id, days, order_id, created_at)
		 VALUES ('invite', $1, $2, $3, $4, $5)
		 ON CONFLICT (kind, invitee_id) WHERE kind = 'invite' DO NOTHING
		 RETURNING id`,
		order.UserID, *inviterID, cfg.Invite, order.OrderID, now).Scan(&grantID)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var pending []pendingNotify
	// 被邀请人：当前订阅延长。
	if sub != nil && sub.EndDate != nil {
		newEnd := sub.EndDate.AddDate(0, 0, int(cfg.Invite))
		if _, err := tx.Exec(ctx,
			`UPDATE user_subscriptions SET end_date = $2, updated_at = $3 WHERE id = $1`,
			sub.ID, newEnd, now); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx,
			`DELETE FROM subscription_reminders WHERE subscription_id = $1`,
			sub.ID); err != nil {
			return nil, err
		}
		sub.EndDate = &newEnd
		pending = append(pending, pendingNotify{
			EventType: "economy.promo_invite",
			UserID:    order.UserID,
			Title:     "🎁 跨年活动奖励到账",
			Content:   fmt.Sprintf("首次开通订阅，活动赠送 %d 天已加到你的订阅上。", cfg.Invite),
			RelatedID: &sub.ID,
		})
	}
	// 邀请人：有有效订阅直接延长，否则发定向兑换码。
	inviterSub, err := s.activeSubInRealm(ctx, tx, *inviterID, nil, now)
	if err != nil {
		return nil, err
	}
	if inviterSub != nil && inviterSub.EndDate != nil {
		newEnd := inviterSub.EndDate.AddDate(0, 0, int(cfg.Invite))
		if _, err := tx.Exec(ctx,
			`UPDATE user_subscriptions SET end_date = $2, updated_at = $3 WHERE id = $1`,
			inviterSub.ID, newEnd, now); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx,
			`DELETE FROM subscription_reminders WHERE subscription_id = $1`,
			inviterSub.ID); err != nil {
			return nil, err
		}
		pending = append(pending, pendingNotify{
			EventType: "economy.promo_invite",
			UserID:    *inviterID,
			Title:     "🎁 跨年活动奖励到账",
			Content:   fmt.Sprintf("你邀请的好友已开通订阅，活动赠送 %d 天已加到你的订阅上。", cfg.Invite),
			RelatedID: &inviterSub.ID,
		})
		return pending, nil
	}
	var inviterName *string
	if err := tx.QueryRow(ctx,
		`SELECT username FROM web_users WHERE id = $1`, *inviterID).Scan(&inviterName); err != nil {
		return nil, err
	}
	if inviterName == nil || *inviterName == "" {
		return pending, nil
	}
	expires := now.AddDate(0, 0, 90)
	for attempt := 0; attempt < 20; attempt++ {
		codeStr := renderCode(2, cfg.Invite, "", false, attempt)
		var codeID int64
		err := tx.QueryRow(ctx, `
			INSERT INTO registration_codes
			  (code, max_uses, use_count, is_active, note, expires_at,
			   created_by, created_at, code_type, days, target_username,
			   source, reward_type, batch_id, batch_name, per_user_limit)
			VALUES ($1, 1, 0, true, '跨年年卡季邀请奖励', $2,
			   NULL, $3, 2, $4, $5, 'promo', 'subscription',
			   $6, 'newyear-promo-invite', 1)
			ON CONFLICT (code) DO NOTHING RETURNING id`,
			codeStr, expires, now, cfg.Invite, *inviterName,
			fmt.Sprintf("newyear-promo-invite-%d", grantID)).Scan(&codeID)
		if err == pgx.ErrNoRows {
			continue
		}
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE promo_grants SET code_id = $2 WHERE id = $1`,
			grantID, codeID); err != nil {
			return nil, err
		}
		pending = append(pending, pendingNotify{
			EventType: "economy.promo_invite",
			UserID:    *inviterID,
			Title:     "🎁 跨年活动奖励到账",
			Content: fmt.Sprintf("你邀请的好友已开通订阅，%d 天订阅兑换码 %s 已发给你，兑换后生效。",
				cfg.Invite, codeStr),
			RelatedID: &codeID,
		})
		return pending, nil
	}
	return pending, fmt.Errorf("promo invite code collision")
}
