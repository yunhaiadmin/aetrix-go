package bizcore

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
)

// 本文件是 governance.py + governance_report.py 的核心单点实现
// （DV-63 收敛，第 6 步 S5b）：冻结/解冻 + 治理审计、举报状态机
// （创建/复核/终审/自动停权）、停权。tgbot 的消费面与 biz 的
// 管理面/用户面都只许经这里，不许第二套实现。
//
// 时间口径：全部用本地墙钟 naive 值（nowWall），与 Python
// datetime.now() 落无时区列一致。

// GovError 对齐 governance_report.GovernanceError 与服务层
// ValueError 的端点映射（status + detail 文案逐字）。与
// httpx.HTTPError 同形（原字段名 StatusCode），别名合一
// （批 13c）；位置字面量构造不变，读点改 .Status。
type GovError = httpx.HTTPError

// GovNotifyFunc 是终审/复核结果通知的注入点（对齐
// governance_report._notify_report_result 经
// notify_admin_event_quiet 的 quiet 语义：失败只记日志）。
// relatedID/fromAdminID 可空；未注入时跳过通知。
type GovNotifyFunc func(ctx context.Context, userID int64, title, content string, relatedID, fromAdminID *int64)

// GovernanceCap governance 子门面（DV-63 起为真实实现）。
type GovernanceCap struct {
	f *Facade

	// Notify 由宿主装配注入（biz.Server 用 notify.Service 填充）。
	Notify GovNotifyFunc
}

func (c *GovernanceCap) pool() Querier { return c.f.pool }

// ---------------- 配置（直查行，非 store 缓存） ----------------

// GovGetBool 对齐 governance(_report)._get_bool：直查一行，
// 1/true/yes/on 开、0/false/no/off 关、缺省/脏值回 default。
func GovGetBool(ctx context.Context, q Querier, key string, def bool) bool {
	var v *string
	err := q.QueryRow(ctx,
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

func govGetInt(ctx context.Context, q Querier, key string, def int64) int64 {
	var v *string
	err := q.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = $1`, key).Scan(&v)
	if err != nil || v == nil {
		return def
	}
	// Python int(str.strip())：全串严格解析，脏值回 default。
	if n, ok := parsePyIntStrict(*v); ok {
		return n
	}
	return def
}

// parsePyIntStrict 复刻 Python int(str)：允许首尾空白与正负号、
// 数字间下划线；返回 (值, 是否成功)。
func parsePyIntStrict(s string) (int64, bool) {
	t := strings.TrimSpace(s)
	if t == "" {
		return 0, false
	}
	neg := false
	if t[0] == '+' || t[0] == '-' {
		neg = t[0] == '-'
		t = t[1:]
	}
	if t == "" {
		return 0, false
	}
	var n int64
	prevDigit := false
	for i, c := range t {
		if c == '_' {
			if !prevDigit || i == len(t)-1 {
				return 0, false
			}
			prevDigit = false
			continue
		}
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int64(c-'0')
		prevDigit = true
	}
	if neg {
		n = -n
	}
	return n, true
}

// ---------------- 治理审计 ----------------

// RecordGovernanceAudit 对齐 governance.record_governance_audit：
// 只 insert 不 commit（调用方事务），detail 为已转储的 JSON 文本。
func RecordGovernanceAudit(ctx context.Context, q Querier, action string, actorUserID, targetUserID *int64, targetRef *string, detailJSON string) error {
	_, err := q.Exec(ctx,
		`INSERT INTO governance_audit_logs
		   (action, actor_user_id, target_user_id, target_ref, detail, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6)`,
		action, actorUserID, targetUserID, targetRef, detailJSON, nowWall())
	return err
}

// GovAuditLog 是 governance_audit_logs 一行（管理面全字段）。
type GovAuditLog struct {
	ID           int64
	Action       string
	ActorUserID  *int64
	TargetUserID *int64
	TargetRef    *string
	Detail       *string
	CreatedAt    *time.Time
}

// ListGovernanceAuditLogs 对齐 governance.list_audit_logs：
// id 倒序、limit 钳 [1,200]、可选过滤。
func ListGovernanceAuditLogs(ctx context.Context, q Querier, limit int, action *string, actorID, targetID *int64) []GovAuditLog {
	if limit < 1 {
		limit = 1
	}
	if limit > 200 {
		limit = 200
	}
	rows, err := q.Query(ctx,
		`SELECT id, action, actor_user_id, target_user_id, target_ref, detail, created_at
		   FROM governance_audit_logs
		  WHERE ($2::text IS NULL OR action = $2)
		    AND ($3::bigint IS NULL OR actor_user_id = $3)
		    AND ($4::bigint IS NULL OR target_user_id = $4)
		  ORDER BY id DESC LIMIT $1`,
		limit, action, actorID, targetID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []GovAuditLog
	for rows.Next() {
		var a GovAuditLog
		if err := rows.Scan(&a.ID, &a.Action, &a.ActorUserID,
			&a.TargetUserID, &a.TargetRef, &a.Detail, &a.CreatedAt); err == nil {
			out = append(out, a)
		}
	}
	return out
}

// ---------------- 冻结（governance.py） ----------------

// GovFreeze 是 governance_freezes 一行。
type GovFreeze struct {
	ID         int64
	UserID     int64
	Reason     string
	ExpiresAt  *time.Time
	CreatedBy  int64
	CreatedAt  *time.Time
	ReleasedAt *time.Time
	ReleasedBy *int64
}

// ActiveFreeze 对齐 governance.active_freeze：未释放且未过期
// 的首行（id 倒序）。
func ActiveFreeze(ctx context.Context, q Querier, userID int64) *GovFreeze {
	row := q.QueryRow(ctx,
		`SELECT id, user_id, reason, expires_at, created_by, created_at, released_at, released_by
		   FROM governance_freezes
		  WHERE user_id = $1 AND released_at IS NULL
		  ORDER BY id DESC LIMIT 1`, userID)
	var f GovFreeze
	if err := row.Scan(&f.ID, &f.UserID, &f.Reason, &f.ExpiresAt,
		&f.CreatedBy, &f.CreatedAt, &f.ReleasedAt, &f.ReleasedBy); err != nil {
		return nil
	}
	if f.ExpiresAt != nil && !f.ExpiresAt.After(nowWall()) {
		return nil
	}
	return &f
}

// IsGovernanceFrozen 对齐 governance.is_governance_frozen。
func IsGovernanceFrozen(ctx context.Context, q Querier, userID int64) bool {
	return ActiveFreeze(ctx, q, userID) != nil
}

// FreezeGovernance 对齐 governance.freeze_governance（服务层）：
// 校验失败回 GovError{400}；成功建行 + 同事务治理审计。
// reason 不 strip 的细节在端点审计侧，服务层收到的已是原文，
// 这里按服务层口径 strip 后落库。
func (c *GovernanceCap) FreezeGovernance(ctx context.Context, q Querier, userID int64, reason string, days *int64, adminID int64) (*GovFreeze, *GovError) {
	if q == nil {
		q = c.pool()
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, &GovError{Status: 400, Detail: "停权理由必填"}
	}
	if days != nil && *days <= 0 {
		return nil, &GovError{Status: 400, Detail: "停权天数须为正数"}
	}
	if ActiveFreeze(ctx, q, userID) != nil {
		return nil, &GovError{Status: 400, Detail: "该用户治理特权已被冻结"}
	}
	now := nowWall()
	var expires *time.Time
	if days != nil {
		e := now.AddDate(0, 0, int(*days))
		expires = &e
	}
	var id int64
	err := q.QueryRow(ctx,
		`INSERT INTO governance_freezes
		   (user_id, reason, expires_at, created_by, created_at)
		 VALUES ($1, $2, $3, $4, $5) RETURNING id`,
		userID, reason, expires, adminID, now).Scan(&id)
	if err != nil {
		return nil, &GovError{Status: 500, Detail: "冻结失败"}
	}
	detail := bizcfg.NewObj()
	detail.Set("reason", reason)
	if days != nil {
		detail.Set("days", *days)
	} else {
		detail.Set("days", nil)
	}
	if expires != nil {
		detail.Set("expires_at", isoOrNil(expires))
	} else {
		detail.Set("expires_at", nil)
	}
	adminPtr := adminID
	if err := RecordGovernanceAudit(ctx, q, "freeze", &adminPtr,
		&userID, nil, detail.Dump()); err != nil {
		return nil, &GovError{Status: 500, Detail: "冻结失败"}
	}
	return &GovFreeze{ID: id, UserID: userID, Reason: reason,
		ExpiresAt: expires, CreatedBy: adminID, CreatedAt: &now}, nil
}

// ReleaseGovernanceFreeze 对齐 governance.release_governance_freeze。
func (c *GovernanceCap) ReleaseGovernanceFreeze(ctx context.Context, q Querier, userID int64, adminID int64) (*GovFreeze, *GovError) {
	if q == nil {
		q = c.pool()
	}
	active := ActiveFreeze(ctx, q, userID)
	if active == nil {
		return nil, &GovError{Status: 400, Detail: "该用户没有生效中的治理停权"}
	}
	now := nowWall()
	if _, err := q.Exec(ctx,
		`UPDATE governance_freezes SET released_at = $2, released_by = $3
		  WHERE id = $1`, active.ID, now, adminID); err != nil {
		return nil, &GovError{Status: 500, Detail: "解冻失败"}
	}
	detail := bizcfg.NewObj()
	detail.Set("freeze_id", active.ID)
	detail.Set("reason", active.Reason)
	adminPtr := adminID
	if err := RecordGovernanceAudit(ctx, q, "release", &adminPtr,
		&userID, nil, detail.Dump()); err != nil {
		return nil, &GovError{Status: 500, Detail: "解冻失败"}
	}
	active.ReleasedAt = &now
	active.ReleasedBy = &adminID
	return active, nil
}

// ListActiveFreezes 对齐 governance_admin.list_freezes 的查询面：
// 未释放全取（id 倒序），过期过滤在调用方按 ActiveFreeze 同口径
// 做（expires_at 为空或 > now）。
func ListActiveFreezes(ctx context.Context, q Querier) []GovFreeze {
	rows, err := q.Query(ctx,
		`SELECT id, user_id, reason, expires_at, created_by, created_at, released_at, released_by
		   FROM governance_freezes WHERE released_at IS NULL ORDER BY id DESC`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []GovFreeze
	for rows.Next() {
		var f GovFreeze
		if err := rows.Scan(&f.ID, &f.UserID, &f.Reason, &f.ExpiresAt,
			&f.CreatedBy, &f.CreatedAt, &f.ReleasedAt, &f.ReleasedBy); err == nil {
			out = append(out, f)
		}
	}
	return out
}

// ---------------- 举报（governance_report.py） ----------------

// ReportReasons 对齐 governance_report.REPORT_REASONS。
var ReportReasons = []string{"spam", "duplicate", "violation"}

func reportReasonOK(r string) bool {
	for _, x := range ReportReasons {
		if x == r {
			return true
		}
	}
	return false
}

// GovReport 是 governance_reports 一行。
type GovReport struct {
	ID          int64
	ReporterID  int64
	TargetType  string
	TargetID    int64
	Reason      string
	Detail      *string
	Status      string
	AdminNote   *string
	AdminID     *int64
	EscalatedAt *time.Time
	DecidedAt   *time.Time
	CreatedAt   *time.Time
	UpdatedAt   *time.Time
}

// GovVoteStats 是 _vote_stats 的一行聚合。
type GovVoteStats struct {
	Ballots        int64
	AgreeWeight    int64
	DisagreeWeight int64
}

// VoteStats 对齐 governance_report._vote_stats（批量）。
func VoteStats(ctx context.Context, q Querier, reportIDs []int64) map[int64]GovVoteStats {
	out := map[int64]GovVoteStats{}
	for _, id := range reportIDs {
		out[id] = GovVoteStats{}
	}
	if len(reportIDs) == 0 {
		return out
	}
	rows, err := q.Query(ctx,
		`SELECT report_id, count(*),
		        COALESCE(SUM(weight) FILTER (WHERE decision = 'agree'), 0),
		        COALESCE(SUM(weight) FILTER (WHERE decision = 'disagree'), 0)
		   FROM governance_review_votes
		  WHERE report_id = ANY($1)
		  GROUP BY report_id`, reportIDs)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id, b, a, d int64
		if err := rows.Scan(&id, &b, &a, &d); err == nil {
			out[id] = GovVoteStats{Ballots: b, AgreeWeight: a, DisagreeWeight: d}
		}
	}
	return out
}

// ReviewWeight 对齐 governance_report.review_weight：
// level or 1（None 与 0 都先归 1），再按档位取权重。
func ReviewWeight(level int64) int64 {
	if level == 0 {
		level = 1
	}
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

// ActiveSuspension 对齐 governance_report.active_suspension。
func ActiveSuspension(ctx context.Context, q Querier, userID int64) *GovSuspension {
	row := q.QueryRow(ctx,
		`SELECT id, user_id, reason, note, created_by_id, starts_at, ends_at, revoked_at, revoked_by_id, created_at
		   FROM governance_suspensions
		  WHERE user_id = $1 AND revoked_at IS NULL AND ends_at > $2
		  ORDER BY id DESC LIMIT 1`, userID, nowWall())
	var s GovSuspension
	if err := row.Scan(&s.ID, &s.UserID, &s.Reason, &s.Note,
		&s.CreatedByID, &s.StartsAt, &s.EndsAt, &s.RevokedAt,
		&s.RevokedByID, &s.CreatedAt); err != nil {
		return nil
	}
	return &s
}

// GovSuspension 是 governance_suspensions 一行。
type GovSuspension struct {
	ID          int64
	UserID      int64
	Reason      string
	Note        *string
	CreatedByID *int64
	StartsAt    *time.Time
	EndsAt      *time.Time
	RevokedAt   *time.Time
	RevokedByID *int64
	CreatedAt   *time.Time
}

func scanReport(row interface{ Scan(...any) error }) (*GovReport, error) {
	var r GovReport
	err := row.Scan(&r.ID, &r.ReporterID, &r.TargetType, &r.TargetID,
		&r.Reason, &r.Detail, &r.Status, &r.AdminNote, &r.AdminID,
		&r.EscalatedAt, &r.DecidedAt, &r.CreatedAt, &r.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

const reportCols = `id, reporter_id, target_type, target_id, reason, detail,
	status, admin_note, admin_id, escalated_at, decided_at, created_at, updated_at`

// CreateReport 对齐 governance_report.create_report（门禁顺序与
// 文案逐字）。q 的事务边界由调用方掌握（Python 自带 commit；
// biz 端点在同一事务里完成后提交）。
func (c *GovernanceCap) CreateReport(ctx context.Context, q Querier, reporterID, targetID int64, reason string, detail *string) (*GovReport, *GovError) {
	if q == nil {
		q = c.pool()
	}
	if !GovGetBool(ctx, q, "governance_report_enabled", true) {
		return nil, &GovError{Status: 403, Detail: "举报功能已关闭"}
	}
	var targetExists bool
	err := q.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM movie_requests WHERE id = $1)`,
		targetID).Scan(&targetExists)
	if err != nil || !targetExists {
		return nil, &GovError{Status: 404, Detail: "求片不存在"}
	}
	if ActiveSuspension(ctx, q, reporterID) != nil {
		return nil, &GovError{Status: 403, Detail: "治理权限已被暂停"}
	}
	if IsGovernanceFrozen(ctx, q, reporterID) {
		return nil, &GovError{Status: 403, Detail: "治理特权已被冻结"}
	}
	if !reportReasonOK(reason) {
		return nil, &GovError{Status: 400, Detail: "举报原因无效"}
	}
	var dup bool
	_ = q.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM governance_reports
		    WHERE reporter_id = $1 AND target_type = 'media_seek'
		      AND target_id = $2)`,
		reporterID, targetID).Scan(&dup)
	if dup {
		return nil, &GovError{Status: 409, Detail: "已举报过该求片"}
	}
	var detailVal *string
	if detail != nil {
		d := strings.TrimSpace(*detail)
		if d != "" {
			detailVal = &d
		}
	}
	now := nowWall()
	row := q.QueryRow(ctx,
		`INSERT INTO governance_reports
		   (reporter_id, target_type, target_id, reason, detail, status, created_at, updated_at)
		 VALUES ($1, 'media_seek', $2, $3, $4, 'pending', $5, $5)
		 RETURNING `+reportCols,
		reporterID, targetID, reason, detailVal, now)
	r, err := scanReport(row)
	if err != nil {
		return nil, &GovError{Status: 500, Detail: "举报提交失败"}
	}
	return r, nil
}

// ListMyReports 对齐 governance_report.list_my_reports。
func ListMyReports(ctx context.Context, q Querier, reporterID int64, limit int) []GovReport {
	if limit < 1 {
		limit = 1
	}
	if limit > 200 {
		limit = 200
	}
	rows, err := q.Query(ctx,
		`SELECT `+reportCols+` FROM governance_reports
		  WHERE reporter_id = $1 ORDER BY id DESC LIMIT $2`,
		reporterID, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []GovReport
	for rows.Next() {
		if r, err := scanReport(rows); err == nil {
			out = append(out, *r)
		}
	}
	return out
}

// GetReport 对齐 governance_report.get_report（仅取行）。
func GetReport(ctx context.Context, q Querier, reportID int64) *GovReport {
	r, err := scanReport(q.QueryRow(ctx,
		`SELECT `+reportCols+` FROM governance_reports WHERE id = $1`, reportID))
	if err != nil {
		return nil
	}
	return r
}

// GovVote 是 governance_review_votes 一行。
type GovVote struct {
	ID         int64
	ReviewerID int64
	Decision   string
	Weight     int64
	CreatedAt  *time.Time
}

// ListVotes 对齐 get_report_detail 的 votes 段（id 升序）。
func ListVotes(ctx context.Context, q Querier, reportID int64) []GovVote {
	rows, err := q.Query(ctx,
		`SELECT id, reviewer_id, decision, weight, created_at
		   FROM governance_review_votes WHERE report_id = $1 ORDER BY id ASC`,
		reportID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []GovVote
	for rows.Next() {
		var v GovVote
		if err := rows.Scan(&v.ID, &v.ReviewerID, &v.Decision,
			&v.Weight, &v.CreatedAt); err == nil {
			out = append(out, v)
		}
	}
	return out
}

// reviewQuorum 对齐 governance_report._review_quorum：
// (agree_num, agree_den)，脏值回 (2, 3)。
func reviewQuorum(ctx context.Context, q Querier) (int64, int64) {
	num := govGetInt(ctx, q, "governance_review_agree_num", 2)
	den := govGetInt(ctx, q, "governance_review_agree_den", 3)
	if den <= 0 || num < 0 || num > den {
		return 2, 3
	}
	return num, den
}

// CastReviewVote 对齐 governance_report.cast_review_vote。
// memberLevel 是投票人当刻等级（web_users.member_level）。
// 返回 (投票后的 report, stats, 待发通知, error)；状态推进到
// review_rejected 时待发通知非空，由端点在提交后触发。
func (c *GovernanceCap) CastReviewVote(ctx context.Context, q Querier, reportID, reviewerID, memberLevel int64, decision string) (*GovReport, GovVoteStats, *GovNotification, *GovError) {
	if q == nil {
		q = c.pool()
	}
	if !GovGetBool(ctx, q, "governance_report_enabled", true) {
		return nil, GovVoteStats{}, nil, &GovError{Status: 403, Detail: "举报功能已关闭"}
	}
	r, err := scanReport(q.QueryRow(ctx,
		`SELECT `+reportCols+` FROM governance_reports WHERE id = $1 FOR UPDATE`,
		reportID))
	if err != nil {
		return nil, GovVoteStats{}, nil, &GovError{Status: 404, Detail: "举报不存在"}
	}
	if r.Status != "pending" {
		return nil, GovVoteStats{}, nil, &GovError{Status: 409, Detail: "该举报已不在复核中"}
	}
	if ActiveSuspension(ctx, q, reviewerID) != nil {
		return nil, GovVoteStats{}, nil, &GovError{Status: 403, Detail: "治理权限已被暂停"}
	}
	if IsGovernanceFrozen(ctx, q, reviewerID) {
		return nil, GovVoteStats{}, nil, &GovError{Status: 403, Detail: "治理特权已被冻结"}
	}
	if decision != "agree" && decision != "disagree" {
		return nil, GovVoteStats{}, nil, &GovError{Status: 400, Detail: "复核决定无效"}
	}
	lvl := memberLevel
	weight := ReviewWeight(lvl)
	if weight <= 0 {
		return nil, GovVoteStats{}, nil, &GovError{Status: 403, Detail: "复核需要 Lv.3 及以上"}
	}
	if r.ReporterID == reviewerID {
		return nil, GovVoteStats{}, nil, &GovError{Status: 403, Detail: "不能复核自己举报的"}
	}
	var voted bool
	_ = q.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM governance_review_votes
		  WHERE report_id = $1 AND reviewer_id = $2)`,
		reportID, reviewerID).Scan(&voted)
	if voted {
		return nil, GovVoteStats{}, nil, &GovError{Status: 409, Detail: "已复核过该举报"}
	}
	now := nowWall()
	if _, err := q.Exec(ctx,
		`INSERT INTO governance_review_votes
		   (report_id, reviewer_id, decision, weight, created_at)
		 VALUES ($1, $2, $3, $4, $5)`,
		reportID, reviewerID, decision, weight, now); err != nil {
		return nil, GovVoteStats{}, nil, &GovError{Status: 500, Detail: "复核失败"}
	}
	stats := VoteStats(ctx, q, []int64{reportID})[reportID]
	quorum := govGetInt(ctx, q, "governance_review_quorum", 3)
	if quorum < 1 {
		quorum = 1
	}
	num, den := reviewQuorum(ctx, q)
	total := stats.AgreeWeight + stats.DisagreeWeight
	newStatus := ""
	if stats.Ballots >= quorum && total > 0 {
		if stats.AgreeWeight*den >= num*total {
			newStatus = "escalated"
		} else if stats.DisagreeWeight*den >= num*total {
			newStatus = "review_rejected"
		}
	}
	if newStatus != "" {
		if newStatus == "escalated" {
			_, _ = q.Exec(ctx,
				`UPDATE governance_reports SET status = $2, escalated_at = $3, updated_at = $3
				  WHERE id = $1`, reportID, newStatus, now)
			r.EscalatedAt = &now
		} else {
			_, _ = q.Exec(ctx,
				`UPDATE governance_reports SET status = $2, updated_at = $3
				  WHERE id = $1`, reportID, newStatus, now)
		}
		r.Status = newStatus
		r.UpdatedAt = &now
	}
	var pending *GovNotification
	if newStatus == "review_rejected" {
		pending = c.buildReportNotification(ctx, q, r, "rejected", nil)
	}
	return r, stats, pending, nil
}

// GovNotification 是一条待发的结果通知（对齐
// governance_report._notify_report_result 的内容拼装）。Python
// 在 commit 后才发通知，故 bizcore 只拼装、由端点在事务提交后
// 经 FireNotify 触发（quiet 语义由注入的 Notify 保证）。
type GovNotification struct {
	UserID      int64
	Title       string
	Content     string
	RelatedID   *int64
	FromAdminID *int64
}

// FireNotify 触发注入的通知实现（未注入则跳过）。
func (c *GovernanceCap) FireNotify(ctx context.Context, n *GovNotification) {
	if n == nil || c.Notify == nil {
		return
	}
	c.Notify(ctx, n.UserID, n.Title, n.Content, n.RelatedID, n.FromAdminID)
}

func (c *GovernanceCap) buildReportNotification(ctx context.Context, q Querier, r *GovReport, outcome string, adminID *int64) *GovNotification {
	var name *string
	_ = q.QueryRow(ctx,
		`SELECT movie_name FROM movie_requests WHERE id = $1`,
		r.TargetID).Scan(&name)
	target := "该内容"
	if name != nil && *name != "" {
		target = "《" + *name + "》"
	}
	var title, content string
	if outcome == "accepted" {
		title = "举报处理结果：已受理"
		content = fmt.Sprintf("你举报的%s已经复核完成：举报成立，已受理。感谢你帮忙维护片库秩序。", target)
	} else {
		title = "举报处理结果：未受理"
		content = fmt.Sprintf("你举报的%s已经复核完成：这次没有受理。感谢你的反馈。", target)
	}
	if r.AdminNote != nil && *r.AdminNote != "" {
		content += "\n处理备注：" + *r.AdminNote
	}
	rid := r.ID
	return &GovNotification{UserID: r.ReporterID, Title: title,
		Content: content, RelatedID: &rid, FromAdminID: adminID}
}

// AdminListReports 对齐 governance_report.admin_list_reports：
// status 给定则等值过滤，否则只 escalated；id 升序。
func AdminListReports(ctx context.Context, q Querier, status string, limit int) []GovReport {
	if limit < 1 {
		limit = 1
	}
	if limit > 200 {
		limit = 200
	}
	pgRows, err := q.Query(ctx,
		`SELECT `+reportCols+` FROM governance_reports
		  WHERE ($2::text IS NOT NULL AND status = $2)
		     OR ($2::text IS NULL AND status = 'escalated')
		  ORDER BY id ASC LIMIT $1`, limit, strOrNil(status))
	if err != nil {
		return nil
	}
	defer pgRows.Close()
	var out []GovReport
	for pgRows.Next() {
		if r, err := scanReport(pgRows); err == nil {
			out = append(out, *r)
		}
	}
	return out
}

func strOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// AdminDecide 对齐 governance_report.admin_decide：终审 + 可能
// 的自动停权 + 结果通知（待发，由端点提交后触发）。
// 返回 (report, 自动停权或 nil, 待发通知, error)。
func (c *GovernanceCap) AdminDecide(ctx context.Context, q Querier, reportID, adminID int64, decision, note string) (*GovReport, *GovSuspension, *GovNotification, *GovError) {
	if q == nil {
		q = c.pool()
	}
	r, err := scanReport(q.QueryRow(ctx,
		`SELECT `+reportCols+` FROM governance_reports WHERE id = $1 FOR UPDATE`,
		reportID))
	if err != nil {
		return nil, nil, nil, &GovError{Status: 404, Detail: "举报不存在"}
	}
	if r.Status != "escalated" {
		return nil, nil, nil, &GovError{Status: 409, Detail: "该举报不在终审队列"}
	}
	if decision != "accepted" && decision != "rejected" {
		return nil, nil, nil, &GovError{Status: 400, Detail: "终审决定无效"}
	}
	now := nowWall()
	var noteVal *string
	if n := strings.TrimSpace(note); n != "" {
		noteVal = &n
	}
	if _, err := q.Exec(ctx,
		`UPDATE governance_reports
		    SET status = $2, admin_id = $3, admin_note = $4, decided_at = $5, updated_at = $5
		  WHERE id = $1`, reportID, decision, adminID, noteVal, now); err != nil {
		return nil, nil, nil, &GovError{Status: 500, Detail: "终审失败"}
	}
	r.Status = decision
	r.AdminID = &adminID
	r.AdminNote = noteVal
	r.DecidedAt = &now
	r.UpdatedAt = &now
	var susp *GovSuspension
	if decision == "rejected" {
		var serr *GovError
		susp, serr = c.maybeAutoSuspend(ctx, q, r.ReporterID, now)
		if serr != nil {
			return nil, nil, nil, serr
		}
	}
	pending := c.buildReportNotification(ctx, q, r, decision, &adminID)
	return r, susp, pending, nil
}

// maybeAutoSuspend 对齐 governance_report._maybe_auto_suspend。
func (c *GovernanceCap) maybeAutoSuspend(ctx context.Context, q Querier, reporterID int64, now time.Time) (*GovSuspension, *GovError) {
	if ActiveSuspension(ctx, q, reporterID) != nil {
		return nil, nil
	}
	window := govGetInt(ctx, q, "governance_abuse_window_days", 30)
	needed := govGetInt(ctx, q, "governance_abuse_reject_count", 5)
	days := govGetInt(ctx, q, "governance_abuse_suspend_days", 30)
	if window <= 0 || needed <= 0 || days <= 0 {
		return nil, nil
	}
	since := now.AddDate(0, 0, -int(window))
	var count int64
	if err := q.QueryRow(ctx,
		`SELECT count(*) FROM governance_reports
		  WHERE reporter_id = $1 AND status = 'rejected' AND decided_at >= $2`,
		reporterID, since).Scan(&count); err != nil {
		// L-066：计数门禁 fail-closed，计数失败不得按 0 放行。
		c.f.log.Error("bizcore: governance abuse reject count failed", "err", err, "reporter_id", reporterID)
		return nil, &GovError{Status: 500, Detail: "终审失败"}
	}
	if count < needed {
		return nil, nil
	}
	note := fmt.Sprintf("%d 天内终审驳回 %d 次，自动暂停治理权限 %d 天", window, count, days)
	ends := now.AddDate(0, 0, int(days))
	var id int64
	err := q.QueryRow(ctx,
		`INSERT INTO governance_suspensions
		   (user_id, reason, note, created_by_id, starts_at, ends_at, created_at)
		 VALUES ($1, 'auto_abuse', $2, NULL, $3, $4, $3) RETURNING id`,
		reporterID, note, now, ends).Scan(&id)
	if err != nil {
		return nil, nil
	}
	return &GovSuspension{ID: id, UserID: reporterID,
		Reason: "auto_abuse", Note: &note, StartsAt: &now,
		EndsAt: &ends, CreatedAt: &now}, nil
}

// AdminListSuspensions 对齐 governance_report.admin_list_suspensions。
func AdminListSuspensions(ctx context.Context, q Querier, userID *int64, activeOnly bool, limit int) []GovSuspension {
	if limit < 1 {
		limit = 1
	}
	if limit > 200 {
		limit = 200
	}
	rows, err := q.Query(ctx,
		`SELECT id, user_id, reason, note, created_by_id, starts_at, ends_at, revoked_at, revoked_by_id, created_at
		   FROM governance_suspensions
		  WHERE ($2::bigint IS NULL OR user_id = $2)
		    AND (NOT $3 OR (revoked_at IS NULL AND ends_at > $4))
		  ORDER BY id DESC LIMIT $1`,
		limit, userID, activeOnly, nowWall())
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []GovSuspension
	for rows.Next() {
		var s GovSuspension
		if err := rows.Scan(&s.ID, &s.UserID, &s.Reason, &s.Note,
			&s.CreatedByID, &s.StartsAt, &s.EndsAt, &s.RevokedAt,
			&s.RevokedByID, &s.CreatedAt); err == nil {
			out = append(out, s)
		}
	}
	return out
}

// AdminSuspend 对齐 governance_report.admin_suspend（手动停权）。
func (c *GovernanceCap) AdminSuspend(ctx context.Context, q Querier, userID, adminID, days int64, note string) (*GovSuspension, *GovError) {
	if q == nil {
		q = c.pool()
	}
	var exists bool
	_ = q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM web_users WHERE id = $1)`, userID).Scan(&exists)
	if !exists {
		return nil, &GovError{Status: 404, Detail: "用户不存在"}
	}
	if days < 1 {
		return nil, &GovError{Status: 400, Detail: "停权天数无效"}
	}
	if ActiveSuspension(ctx, q, userID) != nil {
		return nil, &GovError{Status: 409, Detail: "该用户已有生效中的停权"}
	}
	now := nowWall()
	ends := now.AddDate(0, 0, int(days))
	var noteVal *string
	if n := strings.TrimSpace(note); n != "" {
		noteVal = &n
	}
	var id int64
	err := q.QueryRow(ctx,
		`INSERT INTO governance_suspensions
		   (user_id, reason, note, created_by_id, starts_at, ends_at, created_at)
		 VALUES ($1, 'manual', $2, $3, $4, $5, $4) RETURNING id`,
		userID, noteVal, adminID, now, ends).Scan(&id)
	if err != nil {
		return nil, &GovError{Status: 500, Detail: "停权失败"}
	}
	return &GovSuspension{ID: id, UserID: userID, Reason: "manual",
		Note: noteVal, CreatedByID: &adminID, StartsAt: &now,
		EndsAt: &ends, CreatedAt: &now}, nil
}

// AdminUnsuspend 对齐 governance_report.admin_unsuspend。
func (c *GovernanceCap) AdminUnsuspend(ctx context.Context, q Querier, suspensionID, adminID int64) (*GovSuspension, *GovError) {
	if q == nil {
		q = c.pool()
	}
	row := q.QueryRow(ctx,
		`SELECT id, user_id, reason, note, created_by_id, starts_at, ends_at, revoked_at, revoked_by_id, created_at
		   FROM governance_suspensions WHERE id = $1`, suspensionID)
	var s GovSuspension
	if err := row.Scan(&s.ID, &s.UserID, &s.Reason, &s.Note,
		&s.CreatedByID, &s.StartsAt, &s.EndsAt, &s.RevokedAt,
		&s.RevokedByID, &s.CreatedAt); err != nil {
		return nil, &GovError{Status: 404, Detail: "停权不存在"}
	}
	now := nowWall()
	if s.RevokedAt != nil || (s.EndsAt != nil && !s.EndsAt.After(now)) {
		return nil, &GovError{Status: 409, Detail: "停权已不在生效中"}
	}
	if _, err := q.Exec(ctx,
		`UPDATE governance_suspensions SET revoked_at = $2, revoked_by_id = $3
		  WHERE id = $1`, suspensionID, now, adminID); err != nil {
		return nil, &GovError{Status: 500, Detail: "撤销失败"}
	}
	s.RevokedAt = &now
	s.RevokedByID = &adminID
	return &s, nil
}

// isoOrNil 把时间格式化为 Python datetime.isoformat() 形态。
func isoOrNil(t *time.Time) any {
	if t == nil {
		return nil
	}
	return FormatISO(*t)
}

// FormatISO 对齐 Python datetime.isoformat()（naive 墙钟，
// 微秒非零才带小数）。
func FormatISO(t time.Time) string {
	base := t.Format("2006-01-02T15:04:05")
	if t.Nanosecond() != 0 {
		frac := fmt.Sprintf("%06d", t.Nanosecond()/1000)
		frac = strings.TrimRight(frac, "0")
		return base + "." + frac
	}
	return base
}
