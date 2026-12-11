package biz

// S5b · F12/G5 治理面（DV-63 收敛后的 biz 端点层）：
//   - api/governance_admin.py（挂 /api/admin/governance 的
//     audit-logs / freezes / freeze / freeze/release）；
//   - api/governance_report.py（用户侧 /api/user/governance 与
//     管理侧 /api/admin/governance 的 reports / suspensions）。
// 状态机本体在 bizcore.Governance（单点），本文件只做端点
// 适配、审计落行与响应拼装。

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcore"
)

// queryLimitGov 对齐治理端点的 Query(默认, ge=1, le=200)：
// 越界回 422（FastAPI Query 约束）。
func queryLimitGov(w http.ResponseWriter, r *http.Request, defaultV int64) (int64, bool) {
	raw := r.URL.Query().Get("limit")
	if raw == "" {
		return defaultV, true
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 1 || n > 200 {
		writeDetail(w, http.StatusUnprocessableEntity, "limit 不合法")
		return 0, false
	}
	return n, true
}

func govErrWrite(w http.ResponseWriter, e *bizcore.GovError) {
	writeDetail(w, e.StatusCode, e.Detail)
}

// ---- 举报 dict 拼装 ----

func reportObj(r *bizcore.GovReport, stats *bizcore.GovVoteStats) *PyObj {
	o := newPyObj()
	o.Set("id", r.ID)
	o.Set("reporter_id", r.ReporterID)
	o.Set("target_type", r.TargetType)
	o.Set("target_id", r.TargetID)
	o.Set("reason", r.Reason)
	o.Set("detail", strOrNilVal(r.Detail))
	o.Set("status", r.Status)
	o.Set("admin_note", strOrNilVal(r.AdminNote))
	o.Set("admin_id", int64PtrOrNil(r.AdminID))
	o.Set("escalated_at", isoOrNull(r.EscalatedAt))
	o.Set("decided_at", isoOrNull(r.DecidedAt))
	o.Set("created_at", isoOrNull(r.CreatedAt))
	o.Set("updated_at", isoOrNull(r.UpdatedAt))
	if stats != nil {
		o.Set("ballots", stats.Ballots)
		o.Set("agree_weight", stats.AgreeWeight)
		o.Set("disagree_weight", stats.DisagreeWeight)
	}
	return o
}

func suspensionObj(s *bizcore.GovSuspension) *PyObj {
	o := newPyObj()
	o.Set("id", s.ID)
	o.Set("user_id", s.UserID)
	o.Set("reason", s.Reason)
	o.Set("note", strOrNilVal(s.Note))
	o.Set("created_by_id", int64PtrOrNil(s.CreatedByID))
	o.Set("starts_at", isoOrNull(s.StartsAt))
	o.Set("ends_at", isoOrNull(s.EndsAt))
	o.Set("revoked_at", isoOrNull(s.RevokedAt))
	o.Set("revoked_by_id", int64PtrOrNil(s.RevokedByID))
	o.Set("created_at", isoOrNull(s.CreatedAt))
	return o
}

// ---- 用户侧 ----

func (s *Server) hUserGovReportCreate(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		{name: "target_id", kind: kindInt},
		reqStrField("reason"), optStrField("detail", -1),
	})
	if !ok2 {
		return
	}
	targetID, _ := fields["target_id"].(int64)
	reason, _ := fields["reason"].(string)
	var detail *string
	if v := fields["detail"]; v != nil {
		if sv, isStr := v.(string); isStr {
			detail = &sv
		}
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "user_gov_report_create_tx_begin_failed", "服务繁忙")
		return
	}
	defer tx.Rollback(ctx)
	rep, gerr := s.core.Governance.CreateReport(ctx, tx, user.ID, targetID, reason, detail)
	if gerr != nil {
		govErrWrite(w, gerr)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "user_gov_report_create_tx_commit_failed", "提交失败")
		return
	}
	stats := bizcore.VoteStats(ctx, s.pool, []int64{rep.ID})[rep.ID]
	writeJSON(w, http.StatusCreated, reportObj(rep, &stats))
}

func (s *Server) hUserGovReportsList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	limit, ok := queryLimitGov(w, r, 100)
	if !ok {
		return
	}
	ctx := r.Context()
	reports := bizcore.ListMyReports(ctx, s.pool, user.ID, int(limit))
	ids := make([]int64, len(reports))
	for i, rep := range reports {
		ids[i] = rep.ID
	}
	statsMap := bizcore.VoteStats(ctx, s.pool, ids)
	items := []any{}
	for i := range reports {
		st := statsMap[reports[i].ID]
		items = append(items, reportObj(&reports[i], &st))
	}
	writeJSON(w, http.StatusOK, items)
}

// reportDetail 对齐 governance_report.get_report_detail。
func (s *Server) reportDetail(w http.ResponseWriter, r *http.Request, reportID int64, viewerID int64, isAdmin bool) {
	ctx := r.Context()
	rep := bizcore.GetReport(ctx, s.pool, reportID)
	if rep == nil || (!isAdmin && rep.ReporterID != viewerID) {
		writeDetail(w, http.StatusNotFound, "举报不存在")
		return
	}
	stats := bizcore.VoteStats(ctx, s.pool, []int64{reportID})[reportID]
	o := reportObj(rep, &stats)
	if isAdmin {
		votes := bizcore.ListVotes(ctx, s.pool, reportID)
		voteItems := []any{}
		for _, v := range votes {
			vo := newPyObj()
			vo.Set("id", v.ID)
			vo.Set("reviewer_id", v.ReviewerID)
			vo.Set("decision", v.Decision)
			vo.Set("weight", v.Weight)
			vo.Set("created_at", isoOrNull(v.CreatedAt))
			voteItems = append(voteItems, vo)
		}
		o.Set("votes", voteItems)
	}
	writeJSON(w, http.StatusOK, o)
}

func (s *Server) hUserGovReportGet(w http.ResponseWriter, r *http.Request, params map[string]string) {
	user, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	reportID, ok := intParam(params, "report_id")
	if !ok {
		writeDetail(w, http.StatusUnprocessableEntity, "report_id 不合法")
		return
	}
	s.reportDetail(w, r, reportID, user.ID, false)
}

func (s *Server) hUserGovReviewVote(w http.ResponseWriter, r *http.Request, params map[string]string) {
	user, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	reportID, ok := intParam(params, "report_id")
	if !ok {
		writeDetail(w, http.StatusUnprocessableEntity, "report_id 不合法")
		return
	}
	body, ok2 := parseModelBody(w, r)
	if !ok2 {
		return
	}
	fields, ok3 := validateFields(w, body, []fieldSpec{reqStrField("decision")})
	if !ok3 {
		return
	}
	decision, _ := fields["decision"].(string)
	ctx := r.Context()
	// member_level 当刻等级（web_users.member_level）。
	var level *int64
	if err := s.pool.QueryRow(ctx,
		`SELECT member_level FROM web_users WHERE id = $1`, user.ID).Scan(&level); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "user_gov_review_vote_query_row_web_users_failed", "服务繁忙")
		return
	}
	var lvl int64
	if level != nil {
		lvl = *level
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "user_gov_review_vote_tx_begin_failed", "服务繁忙")
		return
	}
	defer tx.Rollback(ctx)
	rep, stats, pending, gerr := s.core.Governance.CastReviewVote(ctx, tx, reportID, user.ID, lvl, decision)
	if gerr != nil {
		govErrWrite(w, gerr)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "user_gov_review_vote_tx_commit_failed", "提交失败")
		return
	}
	s.core.Governance.FireNotify(ctx, pending)
	writeJSON(w, http.StatusOK, reportObj(rep, &stats))
}

// ---- 管理侧：reports / suspensions ----

func (s *Server) hAdminGovReportQueue(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	limit, ok := queryLimitGov(w, r, 100)
	if !ok {
		return
	}
	status := r.URL.Query().Get("status")
	ctx := r.Context()
	reports := bizcore.AdminListReports(ctx, s.pool, status, int(limit))
	ids := make([]int64, len(reports))
	for i, rep := range reports {
		ids[i] = rep.ID
	}
	statsMap := bizcore.VoteStats(ctx, s.pool, ids)
	items := []any{}
	for i := range reports {
		st := statsMap[reports[i].ID]
		items = append(items, reportObj(&reports[i], &st))
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) hAdminGovReportGet(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	reportID, ok := intParam(params, "report_id")
	if !ok {
		writeDetail(w, http.StatusUnprocessableEntity, "report_id 不合法")
		return
	}
	s.reportDetail(w, r, reportID, admin.ID, true)
}

func (s *Server) hAdminGovReportDecide(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	reportID, ok := intParam(params, "report_id")
	if !ok {
		writeDetail(w, http.StatusUnprocessableEntity, "report_id 不合法")
		return
	}
	body, ok2 := parseModelBody(w, r)
	if !ok2 {
		return
	}
	fields, ok3 := validateFields(w, body, []fieldSpec{
		reqStrField("decision"), optStrField("note", -1),
	})
	if !ok3 {
		return
	}
	decision, _ := fields["decision"].(string)
	var note string
	if v := fields["note"]; v != nil {
		note, _ = v.(string)
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_gov_report_decide_tx_begin_failed", "服务繁忙")
		return
	}
	defer tx.Rollback(ctx)
	rep, susp, pending, gerr := s.core.Governance.AdminDecide(ctx, tx, reportID, admin.ID, decision, note)
	if gerr != nil {
		govErrWrite(w, gerr)
		return
	}
	stats := bizcore.VoteStats(ctx, tx, []int64{reportID})[reportID]
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_gov_report_decide_tx_commit_failed", "提交失败")
		return
	}
	s.core.Governance.FireNotify(ctx, pending)
	s.auditSync(ctx, admin.ID, "governance_report_decide",
		"governance_report", &reportID,
		map[string]any{"decision": decision}, "")
	o := reportObj(rep, &stats)
	if susp != nil {
		o.Set("auto_suspension", suspensionObj(susp))
	}
	writeJSON(w, http.StatusOK, o)
}

func (s *Server) hAdminGovSuspensionsList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	limit, ok := queryLimitGov(w, r, 100)
	if !ok {
		return
	}
	var userID *int64
	if raw := r.URL.Query().Get("user_id"); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			userID = &n
		} else {
			writeDetail(w, http.StatusUnprocessableEntity, "user_id 不合法")
			return
		}
	}
	activeOnly := r.URL.Query().Get("active_only") == "true"
	rows := bizcore.AdminListSuspensions(r.Context(), s.pool, userID, activeOnly, int(limit))
	items := []any{}
	for i := range rows {
		items = append(items, suspensionObj(&rows[i]))
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) hAdminGovSuspensionCreate(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		{name: "user_id", kind: kindInt},
		intField("days", 30, true),
		optStrField("note", -1),
	})
	if !ok2 {
		return
	}
	userID, _ := fields["user_id"].(int64)
	days, _ := fields["days"].(int64)
	var note string
	if v := fields["note"]; v != nil {
		note, _ = v.(string)
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_gov_suspension_create_tx_begin_failed", "服务繁忙")
		return
	}
	defer tx.Rollback(ctx)
	susp, gerr := s.core.Governance.AdminSuspend(ctx, tx, userID, admin.ID, days, note)
	if gerr != nil {
		govErrWrite(w, gerr)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_gov_suspension_create_tx_commit_failed", "提交失败")
		return
	}
	s.auditSync(ctx, admin.ID, "governance_suspension_create", "user",
		&userID, map[string]any{"days": days, "suspension_id": susp.ID},
		"")
	writeJSON(w, http.StatusCreated, suspensionObj(susp))
}

func (s *Server) hAdminGovSuspensionRevoke(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	suspID, ok := intParam(params, "suspension_id")
	if !ok {
		writeDetail(w, http.StatusUnprocessableEntity, "suspension_id 不合法")
		return
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_gov_suspension_revoke_tx_begin_failed", "服务繁忙")
		return
	}
	defer tx.Rollback(ctx)
	susp, gerr := s.core.Governance.AdminUnsuspend(ctx, tx, suspID, admin.ID)
	if gerr != nil {
		govErrWrite(w, gerr)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_gov_suspension_revoke_tx_commit_failed", "提交失败")
		return
	}
	s.auditSync(ctx, admin.ID, "governance_suspension_revoke",
		"governance_suspension", &suspID,
		map[string]any{"user_id": susp.UserID}, "")
	writeJSON(w, http.StatusOK, suspensionObj(susp))
}

// ---- 管理侧：audit-logs / freezes（governance_admin.py） ----

func (s *Server) usernameMap(ctx context.Context, ids map[int64]bool) map[int64]string {
	out := map[int64]string{}
	if len(ids) == 0 {
		return out
	}
	list := make([]int64, 0, len(ids))
	for id := range ids {
		list = append(list, id)
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, username FROM web_users WHERE id = ANY($1)`, list)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err == nil {
			out[id] = name
		}
	}
	return out
}

func (s *Server) hAdminGovAuditLogs(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	limit, ok := queryLimitGov(w, r, 50)
	if !ok {
		return
	}
	ctx := r.Context()
	var action *string
	if raw := r.URL.Query().Get("action"); raw != "" {
		action = &raw
	}
	var actorID, targetID *int64
	if raw := r.URL.Query().Get("actor_id"); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			actorID = &n
		} else {
			writeDetail(w, http.StatusUnprocessableEntity, "actor_id 不合法")
			return
		}
	}
	if raw := r.URL.Query().Get("target_id"); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			targetID = &n
		} else {
			writeDetail(w, http.StatusUnprocessableEntity, "target_id 不合法")
			return
		}
	}
	rows := bizcore.ListGovernanceAuditLogs(ctx, s.pool, int(limit), action, actorID, targetID)
	ids := map[int64]bool{}
	for _, row := range rows {
		if row.ActorUserID != nil {
			ids[*row.ActorUserID] = true
		}
		if row.TargetUserID != nil {
			ids[*row.TargetUserID] = true
		}
	}
	names := s.usernameMap(ctx, ids)
	items := []any{}
	for _, row := range rows {
		o := newPyObj()
		o.Set("id", row.ID)
		o.Set("action", row.Action)
		o.Set("actor_user_id", int64PtrOrNil(row.ActorUserID))
		var actorName any
		if row.ActorUserID != nil {
			if nm, ok := names[*row.ActorUserID]; ok {
				actorName = nm
			}
		}
		o.Set("actor_name", actorName)
		o.Set("target_user_id", int64PtrOrNil(row.TargetUserID))
		var targetName any
		if row.TargetUserID != nil {
			if nm, ok := names[*row.TargetUserID]; ok {
				targetName = nm
			}
		}
		o.Set("target_name", targetName)
		o.Set("target_ref", strOrNilVal(row.TargetRef))
		// detail：Text 列存 JSON 文本，解析回对象；解析失败
		// 回 {"raw": 原文}，空回 {}。
		var detailVal any
		if row.Detail == nil || strings.TrimSpace(*row.Detail) == "" {
			detailVal = newPyObj()
		} else if v, err := ParsePyJSON([]byte(*row.Detail)); err == nil {
			detailVal = v
		} else {
			rawObj := newPyObj()
			rawObj.Set("raw", *row.Detail)
			detailVal = rawObj
		}
		o.Set("detail", detailVal)
		o.Set("created_at", isoOrNull(row.CreatedAt))
		items = append(items, o)
	}
	out := newPyObj()
	out.Set("items", items)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminGovFreezes(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	now := time.Now()
	all := bizcore.ListActiveFreezes(ctx, s.pool)
	var active []bizcore.GovFreeze
	ids := map[int64]bool{}
	for _, f := range all {
		if f.ExpiresAt == nil || f.ExpiresAt.After(now) {
			active = append(active, f)
			ids[f.UserID] = true
			ids[f.CreatedBy] = true
		}
	}
	names := s.usernameMap(ctx, ids)
	items := []any{}
	for _, f := range active {
		o := newPyObj()
		o.Set("id", f.ID)
		o.Set("user_id", f.UserID)
		var uname any
		if nm, ok := names[f.UserID]; ok {
			uname = nm
		}
		o.Set("username", uname)
		o.Set("reason", f.Reason)
		o.Set("expires_at", isoOrNull(f.ExpiresAt))
		o.Set("created_by", f.CreatedBy)
		var cname any
		if nm, ok := names[f.CreatedBy]; ok {
			cname = nm
		}
		o.Set("created_by_name", cname)
		o.Set("created_at", isoOrNull(f.CreatedAt))
		items = append(items, o)
	}
	out := newPyObj()
	out.Set("items", items)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminGovFreeze(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		{name: "user_id", kind: kindInt},
		reqStrField("reason"),
		{name: "days", kind: kindInt, optional: true, hasDef: true, def: nil},
	})
	if !ok2 {
		return
	}
	userID, _ := fields["user_id"].(int64)
	reason, _ := fields["reason"].(string)
	var days *int64
	if v := fields["days"]; v != nil {
		if n, isInt := v.(int64); isInt {
			days = &n
		}
	}
	ctx := r.Context()
	var exists bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM web_users WHERE id = $1)`, userID).Scan(&exists); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_gov_freeze_query_row_web_users_failed", "服务繁忙")
		return
	}
	if !exists {
		writeDetail(w, http.StatusNotFound, "用户不存在")
		return
	}
	if bizcore.ActiveFreeze(ctx, s.pool, userID) != nil {
		writeDetail(w, http.StatusConflict, "该用户治理特权已被冻结")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_gov_freeze_tx_begin_failed", "服务繁忙")
		return
	}
	defer tx.Rollback(ctx)
	frozen, gerr := s.core.Governance.FreezeGovernance(ctx, tx, userID, reason, days, admin.ID)
	if gerr != nil {
		govErrWrite(w, gerr)
		return
	}
	ip := "" // governance 家族对齐 Python：审计不记 ip
	var ipPtr *string
	if ip != "" {
		ipPtr = &ip
	}
	details := map[string]any{"reason": reason}
	if days != nil {
		details["days"] = *days
	} else {
		details["days"] = nil
	}
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "governance_freeze",
		strPtr("user"), &userID, details, ipPtr); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_gov_freeze_audit_write_failed", "冻结失败")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_gov_freeze_tx_commit_failed", "冻结失败")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("freeze_id", frozen.ID)
	out.Set("expires_at", isoOrNull(frozen.ExpiresAt))
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminGovFreezeRelease(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		{name: "user_id", kind: kindInt},
	})
	if !ok2 {
		return
	}
	userID, _ := fields["user_id"].(int64)
	ctx := r.Context()
	if bizcore.ActiveFreeze(ctx, s.pool, userID) == nil {
		writeDetail(w, http.StatusNotFound, "该用户没有生效中的治理停权")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_gov_freeze_release_tx_begin_failed", "服务繁忙")
		return
	}
	defer tx.Rollback(ctx)
	released, gerr := s.core.Governance.ReleaseGovernanceFreeze(ctx, tx, userID, admin.ID)
	if gerr != nil {
		govErrWrite(w, gerr)
		return
	}
	ip := "" // governance 家族对齐 Python：审计不记 ip
	var ipPtr *string
	if ip != "" {
		ipPtr = &ip
	}
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "governance_freeze_release",
		strPtr("user"), &userID,
		map[string]any{"freeze_id": released.ID}, ipPtr); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_gov_freeze_release_audit_write_failed", "解冻失败")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_gov_freeze_release_tx_commit_failed", "解冻失败")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("freeze_id", released.ID)
	writeJSON(w, http.StatusOK, out)
}
