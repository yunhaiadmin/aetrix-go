// gov.go 是 governance / governance_report 在 tg_bot 消费面的
// 最小移植（审计写入、审计列表、停权判定、举报创建、复核权重）。
// bizcore 的 Governance 门面仍是 S5 面的占位，本片不扩它；本包
// 实现与 Python 逐口径对齐，收敛债登记 §16。
package tgbot

import (
	"context"
	"strings"
	"time"
)

// GovError 对齐 governance_report.GovernanceError。
type GovError struct {
	StatusCode int
	Detail     string
}

func (e *GovError) Error() string { return e.Detail }

// govGetBool 对齐 governance(_report)._get_bool：直查一行，
// 1/true/yes/on 开、0/false/no/off 关、缺省/脏值回 default。
func (b *Bot) govGetBool(ctx context.Context, key string, def bool) bool {
	var v *string
	err := b.Pool.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = $1`, key).Scan(&v)
	if err != nil || v == nil {
		return def
	}
	switch strings.ToLower(strings.TrimSpace(*v)) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return def
}

// RecordGovernanceAudit 对齐 governance.record_governance_audit：
// 只 insert 不 commit——Go 侧在调用方事务里执行（q 可为 tx），
// detail 以 json.dumps(ensure_ascii=False) 形态存文本。
func RecordGovernanceAudit(ctx context.Context, q Querier, action string, actorUserID *int64, targetUserID *int64, targetRef *string, detail map[string]any) error {
	if detail == nil {
		detail = map[string]any{}
	}
	detailJSON, err := marshalJSON(detail)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx,
		`INSERT INTO governance_audit_logs
		   (action, actor_user_id, target_user_id, target_ref, detail)
		 VALUES ($1, $2, $3, $4, $5)`,
		action, actorUserID, targetUserID, targetRef, string(detailJSON))
	return err
}

// AuditLog 是 governance_audit_logs 一行（govlog 消费列）。
type AuditLog struct {
	ID           int64
	Action       string
	ActorUserID  *int64
	TargetUserID *int64
	TargetRef    *string
	CreatedAt    *time.Time
}

// ListAuditLogs 对齐 governance.list_audit_logs（id 倒序、
// limit 钳 1..200；bot 只用无过滤形态）。
func (b *Bot) ListAuditLogs(ctx context.Context, limit int) []AuditLog {
	if limit < 1 {
		limit = 1
	}
	if limit > 200 {
		limit = 200
	}
	rows, err := b.Pool.Query(ctx,
		`SELECT id, action, actor_user_id, target_user_id, target_ref, created_at
		   FROM governance_audit_logs ORDER BY id DESC LIMIT $1`, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []AuditLog
	for rows.Next() {
		var a AuditLog
		if err := rows.Scan(&a.ID, &a.Action, &a.ActorUserID,
			&a.TargetUserID, &a.TargetRef, &a.CreatedAt); err == nil {
			out = append(out, a)
		}
	}
	return out
}

// IsGovernanceFrozen 对齐 governance.is_governance_frozen：
// released_at 为空且（expires_at 为空或未过期）的行存在。
func (b *Bot) IsGovernanceFrozen(ctx context.Context, userID int64) bool {
	var exists bool
	err := b.Pool.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM governance_freezes
		    WHERE user_id = $1 AND released_at IS NULL
		      AND (expires_at IS NULL OR expires_at > $2))`,
		userID, wallNow()).Scan(&exists)
	return err == nil && exists
}

// ReviewWeight 对齐 governance_report.review_weight。
func ReviewWeight(level int) int {
	if level >= 6 {
		return 3
	}
	if level >= 4 {
		return 2
	}
	if level == 3 {
		return 1
	}
	return 0
}

// CreateReport 对齐 governance_report.create_report（bot 只取
// 新行 id）：门禁顺序与文案逐字——举报关闭 403 → 求片不存在
// 404 → 已暂停 403 → 已冻结 403 → 原因无效 400 → 重复 409。
func (b *Bot) CreateReport(ctx context.Context, user *BotUser, targetID int64, reason string, detail *string) (int64, *GovError) {
	if !b.govGetBool(ctx, "governance_report_enabled", true) {
		return 0, &GovError{403, "举报功能已关闭"}
	}
	var targetExists bool
	err := b.Pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM movie_requests WHERE id = $1)`,
		targetID).Scan(&targetExists)
	if err != nil || !targetExists {
		return 0, &GovError{404, "求片不存在"}
	}
	var suspended bool
	_ = b.Pool.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM governance_suspensions
		    WHERE user_id = $1 AND revoked_at IS NULL AND ends_at > $2)`,
		user.ID, wallNow()).Scan(&suspended)
	if suspended {
		return 0, &GovError{403, "治理权限已被暂停"}
	}
	if b.IsGovernanceFrozen(ctx, user.ID) {
		return 0, &GovError{403, "治理特权已被冻结"}
	}
	if reason != "spam" && reason != "duplicate" && reason != "violation" {
		return 0, &GovError{400, "举报原因无效"}
	}
	var dup bool
	_ = b.Pool.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM governance_reports
		    WHERE reporter_id = $1 AND target_type = 'media_seek'
		      AND target_id = $2)`,
		user.ID, targetID).Scan(&dup)
	if dup {
		return 0, &GovError{409, "已举报过该求片"}
	}
	var detailVal *string
	if detail != nil {
		d := strings.TrimSpace(*detail)
		if d != "" {
			detailVal = &d
		}
	}
	var id int64
	err = b.Pool.QueryRow(ctx,
		`INSERT INTO governance_reports
		   (reporter_id, target_type, target_id, reason, detail, status)
		 VALUES ($1, 'media_seek', $2, $3, $4, 'pending') RETURNING id`,
		user.ID, targetID, reason, detailVal).Scan(&id)
	if err != nil {
		return 0, &GovError{500, "举报提交失败"}
	}
	return id, nil
}
