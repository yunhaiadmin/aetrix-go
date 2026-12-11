package biz

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// 本文件是注册尾巴：注册模式/限流配置（emby_portal 口径）、
// 邀请码应用（api/invitation.apply_invitation）、福利试用码
// 领取（invite_trial.claim_trial_code）与注册渠道归因
// （register_channel）。邀请/试用均「失败静默不阻塞注册」——
// Go 侧以独立事务等价 Python 的 session 回滚语义（用户行已先
// 行提交，互不影响）。

// ---- 注册模式 ----

// normalizeRegistrationMode 对齐 _normalize_registration_mode。
func normalizeRegistrationMode(raw *string) string {
	v := ""
	if raw != nil {
		v = strings.ToLower(strings.TrimSpace(*raw))
	}
	if v == "" {
		return "open"
	}
	if v == "code" {
		return "open"
	}
	if v == "open" || v == "closed" {
		return v
	}
	return "closed"
}

func (s *Server) registrationMode(ctx context.Context) string {
	v, err := s.configValueDirect(ctx, nil, "registration_mode")
	if err != nil {
		// Python 直查异常冒泡；注册端点在 FastAPI 层 500。此处
		// 按异常路径处理：回 closed 是错的——调用方在端点层已
		// 先行限流，读失败极罕见；保守回 open 与未配置同形，
		// 差异见规格 §14。
		return "open"
	}
	return normalizeRegistrationMode(v)
}

// ---- 注册限流配置 ----

// registerRatelimit 对齐 _get_register_ratelimit：一次查 3 键
// （只收 value 真值的行）、enabled 经 env 接管、int 解析失败
// 或 <1 回默认；读异常整体回默认。
func (s *Server) registerRatelimit(ctx context.Context) (bool, int64, int64) {
	enabled := true
	maxEvents := int64(5)
	windowSeconds := int64(3600)
	values := map[string]string{}
	rows, err := s.pool.Query(ctx,
		`SELECT key, value FROM system_configs
		 WHERE key IN ('register_ratelimit_enabled', 'register_ratelimit_max', 'register_ratelimit_window')`)
	if err == nil {
		for rows.Next() {
			var k string
			var v *string
			if err := rows.Scan(&k, &v); err == nil && v != nil && *v != "" {
				values[k] = *v
			}
		}
		rows.Close()
		_ = rows.Err()
	}
	if v, ok := panelRemovedEnvValue("register_ratelimit_enabled"); ok {
		values["register_ratelimit_enabled"] = v
	}
	if v, present := values["register_ratelimit_enabled"]; present {
		enabled = strings.ToLower(strings.TrimSpace(v)) == "true"
	}
	if v, present := values["register_ratelimit_max"]; present {
		if n, ok := webauth.PyIntFromString(v); ok {
			if n >= 1 {
				maxEvents = n
			}
		}
	}
	if v, present := values["register_ratelimit_window"]; present {
		if n, ok := webauth.PyIntFromString(v); ok {
			if n >= 1 {
				windowSeconds = n
			}
		}
	}
	return enabled, maxEvents, windowSeconds
}

// registerSuccessRatelimit 对齐 _get_register_success_ratelimit。
func (s *Server) registerSuccessRatelimit(ctx context.Context) (int64, int64) {
	maxEvents := int64(3)
	windowSeconds := int64(3600)
	values := map[string]string{}
	rows, err := s.pool.Query(ctx,
		`SELECT key, value FROM system_configs
		 WHERE key IN ('register_success_ratelimit_max', 'register_success_ratelimit_window')`)
	if err == nil {
		for rows.Next() {
			var k string
			var v *string
			if err := rows.Scan(&k, &v); err == nil && v != nil && *v != "" {
				values[k] = *v
			}
		}
		rows.Close()
		_ = rows.Err()
	}
	if v, present := values["register_success_ratelimit_max"]; present {
		if n, ok := webauth.PyIntFromString(v); ok && n >= 1 {
			maxEvents = n
		}
	}
	if v, present := values["register_success_ratelimit_window"]; present {
		if n, ok := webauth.PyIntFromString(v); ok && n >= 1 {
			windowSeconds = n
		}
	}
	return maxEvents, windowSeconds
}

// ---- 注册渠道归因（register_channel） ----

func registerChannelNormalize(value string) string {
	v := strings.ToLower(strings.TrimSpace(value))
	switch v {
	case "admin", "code", "invitation", "open":
		return v
	}
	return ""
}

// registerChannelResolve 对齐 register_channel.resolve。
func registerChannelResolve(entry string, invitationApplied bool) string {
	v := registerChannelNormalize(entry)
	switch v {
	case "admin", "code", "invitation":
		return v
	}
	if invitationApplied {
		return "invitation"
	}
	if v == "open" {
		return "open"
	}
	return ""
}

// maskInviteCode 对齐 invitation._mask_invite_code（日志掩码，
// 按码点计长）。
func maskInviteCode(codeStr string) string {
	s := strings.TrimSpace(codeStr)
	if s == "" {
		return ""
	}
	r := []rune(s)
	if len(r) <= 2 {
		return "****"
	}
	return string(r[:1]) + strings.Repeat("*", len(r)-2) + string(r[len(r)-1:])
}

// ---- 邀请码应用 ----

// applyInvitation 对齐 api/invitation.apply_invitation（不提交
// 语义 → Go 独立事务）：返回 applied。失败静默（applied=false），
// 内部回滚不影响已落库的用户行。
func (s *Server) applyInvitation(ctx context.Context, user *fullUser, inviteCode string) bool {
	if !s.inviteEnabled(ctx, nil) || inviteCode == "" {
		return false
	}
	codeStr := strings.ToUpper(strings.TrimSpace(inviteCode))
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false
	}
	defer tx.Rollback(ctx)

	var codeID, codeUserID int64
	var maxUses, useCount *int64
	var expiresAt *time.Time
	var whitelist *string
	err = tx.QueryRow(ctx,
		`SELECT id, user_id, max_uses, use_count, expires_at, whitelist
		 FROM invitation_codes WHERE code = $1 AND is_active IS TRUE`, codeStr).
		Scan(&codeID, &codeUserID, &maxUses, &useCount, &expiresAt, &whitelist)
	if err != nil {
		return false
	}
	if codeUserID == user.ID {
		return false
	}
	now := webauth.NowWall()
	if maxUses != nil && *maxUses != 0 {
		if useCount == nil {
			// Python: None >= int 抛 TypeError → 注册端点捕获
			// 回滚、applied 视为未成。与崩溃路同终态。
			return false
		}
		if *useCount >= *maxUses {
			return false
		}
	}
	if expiresAt != nil && expiresAt.Before(now) {
		return false
	}
	if whitelist != nil && strings.TrimSpace(*whitelist) != "" {
		allowed := map[string]bool{}
		for _, w := range strings.Split(*whitelist, ",") {
			if t := strings.TrimSpace(w); t != "" {
				allowed[strings.ToLower(t)] = true
			}
		}
		if !allowed[strings.ToLower(strings.TrimSpace(user.Username))] {
			return false
		}
	}
	// inviter 必须存在。
	var inviterExists bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM web_users WHERE id = $1)`, codeUserID).
		Scan(&inviterExists); err != nil || !inviterExists {
		return false
	}
	// 推广者停用检查（invite_promoter.is_disabled）。
	var promoterDisabled bool
	err = tx.QueryRow(ctx,
		`SELECT is_disabled FROM invite_promoter_profiles WHERE user_id = $1`,
		codeUserID).Scan(&promoterDisabled)
	if err != nil && err != pgx.ErrNoRows {
		return false
	}
	if err == nil && promoterDisabled {
		return false
	}
	// 幂等：invitee 已有邀请关系。
	var hasRecord bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM invitation_records WHERE invitee_id = $1)`,
		user.ID).Scan(&hasRecord); err != nil || hasRecord {
		return false
	}
	// 原子占位（_claim_invitation_use 的条件 UPDATE）。
	tag, err := tx.Exec(ctx,
		`UPDATE invitation_codes SET use_count = coalesce(use_count, 0) + 1
		 WHERE id = $1 AND is_active IS TRUE
		   AND (expires_at IS NULL OR expires_at > $2)
		   AND (max_uses IS NULL OR max_uses = 0 OR coalesce(use_count, 0) < max_uses)`,
		codeID, now)
	if err != nil || tag.RowsAffected() == 0 {
		return false
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO invitation_records (inviter_id, invitee_id, code_id, reward_points, created_at)
		 VALUES ($1, $2, $3, 0, $4)`, codeUserID, user.ID, codeID, now); err != nil {
		return false // 唯一冲突等 → 回滚（defer）
	}
	if err := tx.Commit(ctx); err != nil {
		return false
	}
	return true
}

// ---- 福利试用码领取 ----

// MembershipGranter 是 codes.grant_membership_days 的接口桩：
// 发放本体是 S7 账目核心。S2 默认实现返回错误（领取整体回滚、
// 注册照常成功，与 Python 发放失败路同形）；S7 落地后注入真
// 实现。返回值为发放出的订阅 realm_id（grant 行落值用）。
type MembershipGranter interface {
	GrantMembershipDays(ctx context.Context, q webauth.Querier, claimer *fullUser, days int64, planID *int64) (realmID *int64, err error)
}

type failingGranter struct{}

func (failingGranter) GrantMembershipDays(_ context.Context, _ webauth.Querier, _ *fullUser, _ int64, _ *int64) (*int64, error) {
	return nil, errors.New("grant_membership_days not yet ported (S7)")
}

// granter 是当前生效的发放实现（S7 注入点）。
var granter MembershipGranter = failingGranter{}

// claimTrialCode 对齐 invite_trial.claim_trial_code（保存点
// 语义 → Go 独立事务）：成功返回 true；任一业务拒绝/发放失败
// 返回 false（注册端点静默记日志）。
func (s *Server) claimTrialCode(ctx context.Context, codeStr string, claimer *fullUser) bool {
	code := strings.ToUpper(strings.TrimSpace(codeStr))
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false
	}
	defer tx.Rollback(ctx)

	var rowID, creatorID int64
	var planID *int64
	var days int64
	var status string
	var expiresAt *time.Time
	err = tx.QueryRow(ctx,
		`SELECT id, creator_id, plan_id, days, status, expires_at
		 FROM invite_trial_codes WHERE code = $1`, code).
		Scan(&rowID, &creatorID, &planID, &days, &status, &expiresAt)
	if err != nil {
		return false // not_found
	}
	if creatorID == claimer.ID {
		return false // self_claim
	}
	// refresh_code_status：pending 且 expires_at <= now → 落库 expired。
	now := webauth.NowWall()
	effective := status
	if status == "pending" && expiresAt != nil && !expiresAt.After(now) {
		effective = "expired"
		if _, err := tx.Exec(ctx,
			`UPDATE invite_trial_codes SET status = 'expired' WHERE id = $1`, rowID); err != nil {
			return false
		}
	}
	if effective == "used" || effective == "expired" {
		return false
	}
	var hasGrant bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM invite_trial_grants WHERE invitee_id = $1)`,
		claimer.ID).Scan(&hasGrant); err != nil || hasGrant {
		return false // already_granted
	}
	tag, err := tx.Exec(ctx,
		`UPDATE invite_trial_codes SET status = 'used', used_by = $2, used_at = $3
		 WHERE id = $1 AND status = 'pending'`, rowID, claimer.ID, now)
	if err != nil || tag.RowsAffected() == 0 {
		return false // already_used（并发）
	}
	realmID, err := granter.GrantMembershipDays(ctx, tx, claimer, days, planID)
	if err != nil {
		s.log.Warn("trial grant failed (S7 stub or error)", "code_id", rowID, "error", err)
		return false
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO invite_trial_grants (inviter_id, invitee_id, days, realm_id, code_id, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6)`, creatorID, claimer.ID, days, realmID, rowID, now); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return false
		}
		return false
	}
	return tx.Commit(ctx) == nil
}
