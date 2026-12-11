// gov.go 是 governance / governance_report 在 tg_bot 消费面的
// 薄委托层（DV-63 收敛，第 6 步 S5b）：实现本体已收编
// internal/bizcore/governance.go，本文件只保留 bot 侧的签名
// 适配（GovError 形态、BotUser 入参、审计 detail 的既有转储
// 口径），不许再长第二套治理逻辑。
package tgbot

import (
	"context"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcore"
	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
)

// GovError 对齐 governance_report.GovernanceError。与
// bizcore.GovError / httpx.HTTPError 同形，别名合一（批 13c），
// CreateReport 直接透传 bizcore 的错误不再转抄。
type GovError = httpx.HTTPError

func (b *Bot) govCore() *bizcore.GovernanceCap {
	return bizcore.New(b.Pool, b.Log, "").Governance
}

func (b *Bot) govGetBool(ctx context.Context, key string, def bool) bool {
	return bizcore.GovGetBool(ctx, b.Pool, key, def)
}

// RecordGovernanceAudit 对齐 governance.record_governance_audit：
// 只 insert 不 commit——Go 侧在调用方事务里执行（q 可为 tx），
// detail 以本包既有 marshalJSON 形态存文本（收敛前口径不变）。
func RecordGovernanceAudit(ctx context.Context, q Querier, action string, actorUserID *int64, targetUserID *int64, targetRef *string, detail map[string]any) error {
	if detail == nil {
		detail = map[string]any{}
	}
	detailJSON, err := marshalJSON(detail)
	if err != nil {
		return err
	}
	return bizcore.RecordGovernanceAudit(ctx, q, action,
		actorUserID, targetUserID, targetRef, string(detailJSON))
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
	rows := bizcore.ListGovernanceAuditLogs(ctx, b.Pool, limit, nil, nil, nil)
	out := make([]AuditLog, 0, len(rows))
	for _, r := range rows {
		out = append(out, AuditLog{
			ID: r.ID, Action: r.Action, ActorUserID: r.ActorUserID,
			TargetUserID: r.TargetUserID, TargetRef: r.TargetRef,
			CreatedAt: r.CreatedAt,
		})
	}
	return out
}

// IsGovernanceFrozen 对齐 governance.is_governance_frozen。
func (b *Bot) IsGovernanceFrozen(ctx context.Context, userID int64) bool {
	return bizcore.IsGovernanceFrozen(ctx, b.Pool, userID)
}

// ReviewWeight 对齐 governance_report.review_weight。
func ReviewWeight(level int) int {
	return int(bizcore.ReviewWeight(int64(level)))
}

// CreateReport 对齐 governance_report.create_report（bot 只取
// 新行 id）：门禁顺序与文案逐字——举报关闭 403 → 求片不存在
// 404 → 已暂停 403 → 已冻结 403 → 原因无效 400 → 重复 409。
func (b *Bot) CreateReport(ctx context.Context, user *BotUser, targetID int64, reason string, detail *string) (int64, *GovError) {
	r, gerr := b.govCore().CreateReport(ctx, b.Pool, user.ID, targetID, reason, detail)
	if gerr != nil {
		return 0, gerr
	}
	return r.ID, nil
}
