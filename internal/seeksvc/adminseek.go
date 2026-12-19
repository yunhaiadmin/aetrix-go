package seeksvc

// api/admin.py 求片段的移植：列表 / 额度 / 推送 / 审核 / 批量批准 /
// 全部批准 / 标记入库。

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// adminSeekStatuses 是管理端求片列表 status_filter 的允许集。
var adminSeekStatuses = map[string]bool{
	"pending": true, "approved": true, "rejected": true,
	"completed": true, "withdrawn": true,
}

// AdminList 对齐 GET /api/admin/media-seek（返回裸数组）。
// statusParam 非空时按状态过滤（#358 深审 P2-5：总览批处理只拉
// pending，不再全量拉回前端过滤——旧口径 LIMIT 200 全状态窗口会把
// pending 挤出）；limit<=0 或 >200 按 200（既有硬上限不放宽），
// offset<0 按 0。过滤在 SQL 层做，窗口只装目标状态的行。
func (s *Service) AdminList(ctx context.Context, realmParam *int64, orderParam, statusParam *string, limit, offset int64) ([]any, error) {
	if statusParam != nil && *statusParam != "" && !adminSeekStatuses[*statusParam] {
		return nil, Errf(400, "status_filter=%s 不在允许集（pending/approved/rejected/completed/withdrawn）", *statusParam)
	}
	if limit <= 0 || limit > 200 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	q := s.deps.Pool
	var scopeID *int64
	if realmParam != nil && *realmParam == 0 {
		scopeID = nil
	} else if realmParam != nil {
		scopeID = realmParam
	} else {
		active, err := s.activeRealmID(ctx, q)
		if err != nil {
			return nil, err
		}
		scopeID = &active
	}
	// 白名单 VIP 集（异常 → 空集，与 Python except 口径一致）
	vip := map[int64]bool{}
	if ids, err := s.whitelistAccountIDs(ctx, q); err == nil {
		vip = ids
	} else {
		s.deps.Log.Warn("管理端求片列表：白名单集合读取失败，按空集处理", "error", err)
	}
	sql := `SELECT ` + requestCols + ` FROM movie_requests WHERE `
	args := []any{}
	n := 1
	if statusParam != nil && *statusParam != "" {
		sql += `status = $` + strconv.Itoa(n)
		args = append(args, *statusParam)
		n++
	} else {
		sql += `status <> 'withdrawn'`
	}
	if scopeID != nil {
		sql += ` AND (realm_id IS NULL OR realm_id = $` + strconv.Itoa(n) + `)`
		args = append(args, *scopeID)
		n++
	}
	if len(vip) > 0 {
		vipIDs := make([]int64, 0, len(vip))
		for id := range vip {
			vipIDs = append(vipIDs, id)
		}
		sql += ` ORDER BY CASE WHEN user_id = ANY($` + strconv.Itoa(n) + `) THEN 0 ELSE 1 END, created_at DESC`
		args = append(args, vipIDs)
		n++
	} else {
		sql += ` ORDER BY created_at DESC`
	}
	sql += ` LIMIT $` + strconv.Itoa(n) + ` OFFSET $` + strconv.Itoa(n+1)
	args = append(args, limit, offset)
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []*RequestRow
	for rows.Next() {
		r, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if orderParam != nil && *orderParam == "hot" {
		sort.SliceStable(list, func(i, j int) bool {
			vi, vj := vip[list[i].UserID], vip[list[j].UserID]
			if vi != vj {
				return vi
			}
			if list[i].VoteCount != list[j].VoteCount {
				return list[i].VoteCount > list[j].VoteCount
			}
			ti, tj := timeVal(list[i].CreatedAt), timeVal(list[j].CreatedAt)
			return ti > tj
		})
		if len(list) > 200 {
			list = list[:200]
		}
	}
	// 用户名批量
	userNames := map[int64]string{}
	if len(list) > 0 {
		uids := []int64{}
		seen := map[int64]bool{}
		for _, r := range list {
			if !seen[r.UserID] {
				seen[r.UserID] = true
				uids = append(uids, r.UserID)
			}
		}
		urows, err := q.Query(ctx,
			`SELECT id, username FROM web_users WHERE id = ANY($1)`, uids)
		if err != nil {
			return nil, err
		}
		defer urows.Close()
		for urows.Next() {
			var id int64
			var name *string
			if err := urows.Scan(&id, &name); err != nil {
				return nil, err
			}
			userNames[id] = strOr(name, "")
		}
		if err := urows.Err(); err != nil {
			return nil, err
		}
	}
	realmNames := map[int64]string{}
	realms, err := s.listRealms(ctx, q, true)
	if err != nil {
		return nil, err
	}
	for _, r := range realms {
		realmNames[r.ID] = r.Name
	}
	out := make([]any, 0, len(list))
	for _, r := range list {
		inLib := false
		if activeStatuses[r.Status] {
			match, err := s.findLibraryMatch(ctx, q, r)
			if err != nil {
				return nil, err
			}
			inLib = match != nil
		}
		userName := userNames[r.UserID]
		if _, ok := userNames[r.UserID]; !ok {
			userName = "未知"
		}
		realmName := ""
		if r.RealmID != nil {
			realmName = realmNames[*r.RealmID]
		}
		out = append(out, NewObj().
			Set("id", r.ID).
			Set("user_id", r.UserID).
			Set("movie_name", r.MovieName).
			Set("in_library", inLib).
			Set("year", strOrNil(r.Year)).
			Set("type", strOrNil(r.Type)).
			Set("season", strOrNil(r.Season)).
			Set("season_label", SeasonLabel(r.Season)).
			Set("tmdb_id", strOrNil(r.TMDBID)).
			Set("title_only", r.TitleOnly).
			Set("emby_item_id", strOrNil(r.EmbyItemID)).
			Set("note", strOrNil(r.Note)).
			Set("status", r.Status).
			Set("admin_note", strOrNil(r.AdminNote)).
			Set("realm_id", int64OrNil(r.RealmID)).
			Set("realm_name", realmName).
			Set("user_name", userName).
			Set("created_at", pyISOOrEmpty(r.CreatedAt)).
			Set("push_target", strOrNil(r.PushTarget)).
			Set("push_status", strOrNil(r.PushStatus)).
			Set("push_message", strOrNil(r.PushMessage)).
			Set("pushed_at", pyISO(r.PushedAt)).
			Set("vote_count", r.VoteCount))
	}
	return out, nil
}

func timeVal(t *time.Time) int64 {
	if t == nil {
		return 0
	}
	return t.UnixNano()
}

// AdminUserQuota 对齐 GET /api/admin/media-seek/user-quota/{user_id}。
func (s *Service) AdminUserQuota(ctx context.Context, userID int64) (*Obj, *Error) {
	q := s.deps.Pool
	user, err := s.LoadUser(ctx, q, userID)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if user == nil {
		return nil, Errf(404, "用户不存在")
	}
	mq, err := s.MonthlyQuota(ctx, q, user)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	return mq, nil
}

// reviewInfo 是审核成功后通知所需的信息面。
type reviewInfo struct {
	ID        int64
	UserID    int64
	MovieName string
	Season    *string
}

// reviewSeekTx 对齐 _review_media_seek_sync 的落库段（事务内：
// 更新 + 审计，调用方提交）。statusValue/note 已由端点 strip。
func (s *Service) reviewSeekTx(ctx context.Context, tx pgx.Tx, admin *UserRef, requestID int64, statusValue, note string) (*reviewInfo, *Error) {
	if statusValue != "approved" && statusValue != "rejected" {
		return nil, Errf(400, "状态只支持 approved / rejected；已入库请用「标记已入库」（会校验片真的进了库）")
	}
	if statusValue == "rejected" && note == "" {
		return nil, Errf(400, "拒绝求片必须填写理由（用户会收到这条说明）")
	}
	req, err := scanRequest(tx.QueryRow(ctx,
		`SELECT `+requestCols+` FROM movie_requests WHERE id = $1`, requestID))
	if err == pgx.ErrNoRows {
		return nil, Errf(404, "求片请求不存在")
	}
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if !activeStatuses[req.Status] {
		word := "已终结"
		switch req.Status {
		case "completed":
			word = "已入库"
		case "withdrawn":
			word = "已撤回"
		case "rejected":
			word = "已拒绝"
		}
		return nil, Errf(400, "该求片%s，不可再审核", word)
	}
	// 同状态重复审核拒绝（#358 深审 P2-1）：approved 在 activeStatuses
	// 里，旧口径连点两次批准会再次落库+审计+通知。状态变更
	// （pending→approved/rejected、approved→rejected 纠正决定）放行。
	if req.Status == statusValue {
		word := "已批准"
		if statusValue == "rejected" {
			word = "已拒绝"
		}
		return nil, Errf(400, "该求片%s，不可重复审核", word)
	}
	var noteVal *string
	if note != "" {
		noteVal = &note
	}
	now := wallNow()
	// 条件 UPDATE 钉住读到的状态：两个并发审核只有一个能落库，
	// 另一个 rows=0 回 409，不许后写覆盖先写再各发一份通知。
	tag, err := tx.Exec(ctx,
		`UPDATE movie_requests SET status = $1, admin_note = $2, updated_at = $3
		 WHERE id = $4 AND status = $5`,
		statusValue, noteVal, now, requestID, req.Status)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if tag.RowsAffected() == 0 {
		return nil, Errf(409, "该求片状态已变化（可能已被处理），请刷新后重试")
	}
	if s.deps.Audit != nil {
		targetType := "media_seek"
		details := map[string]any{"status": statusValue}
		if err := s.deps.Audit(ctx, tx, admin.ID, "update_media_seek", targetType, &requestID, details, ""); err != nil {
			s.deps.Log.Warn("写审核审计失败", "request", requestID, "error", err)
		}
	}
	return &reviewInfo{ID: requestID, UserID: req.UserID, MovieName: req.MovieName, Season: req.Season}, nil
}

// NotifySeekReviewed 对齐 _notify_seek_reviewed（端点后置通知）。
func (s *Service) NotifySeekReviewed(ctx context.Context, adminID int64, info *reviewInfo, statusValue, note string) {
	if s.deps.NotifyUserEvent == nil || info == nil {
		return
	}
	eventType := "media_seek.rejected"
	title := "求片请求已拒绝"
	stateText := "已拒绝"
	if statusValue == "approved" {
		eventType = "media_seek.approved"
		title = "求片请求已批准"
		stateText = "已批准"
	}
	content := fmt.Sprintf("您的求片《%s》", info.MovieName)
	if label := SeasonLabel(info.Season); label != "" {
		content += fmt.Sprintf("（%s）", label)
	}
	content += fmt.Sprintf("状态已更新为：%s", stateText)
	if note != "" {
		content += fmt.Sprintf("\n备注：%s", note)
	}
	// 站内信 in_app 已退役：channels 只用来判断是否走 Telegram 状态卡。
	channels := []string{}
	if s.tgAllowed(ctx, s.deps.Pool, info.UserID) {
		channels = []string{"telegram"}
	}
	s.deps.NotifyUserEvent(ctx, info.UserID, eventType, title, content, channels, &info.ID, &adminID)
}

// ReviewSeek 对齐 PUT /api/admin/media-seek/{id} 的落库段（自带事务）。
func (s *Service) ReviewSeek(ctx context.Context, admin *UserRef, requestID int64, statusValue, note string) (*reviewInfo, *Error) {
	tx, err := s.deps.Pool.Begin(ctx)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()
	info, herr := s.reviewSeekTx(ctx, tx, admin, requestID, statusValue, note)
	if herr != nil {
		return nil, herr
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed = true
	return info, nil
}

// batchOutcome 是批量批准的结果面。
type batchOutcome struct {
	ApprovedIDs []int64
	Approved    []struct {
		ID   int64
		Info *reviewInfo
	}
	Failed []*Obj
}

// BatchApprove 对齐 _batch_approve_media_seek_sync + 端点总账审计
// （通知由调用方逐条发）。rawIDs 为请求原始值（保类型）。
func (s *Service) BatchApprove(ctx context.Context, admin *UserRef, rawIDs []any) (*batchOutcome, *Error) {
	out := &batchOutcome{Failed: []*Obj{}}
	seen := map[int64]bool{}
	for _, raw := range rawIDs {
		id, ok := intOf(raw)
		if !ok {
			out.Failed = append(out.Failed, NewObj().Set("id", raw).Set("reason", "编号不合法"))
			continue
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		tx, err := s.deps.Pool.Begin(ctx)
		if err != nil {
			out.Failed = append(out.Failed, NewObj().Set("id", id).Set("reason", "处理失败，请稍后重试"))
			continue
		}
		info, herr := s.reviewSeekTx(ctx, tx, admin, id, "approved", "")
		if herr != nil {
			_ = tx.Rollback(ctx)
			out.Failed = append(out.Failed, NewObj().Set("id", id).Set("reason", herr.Detail))
			continue
		}
		if err := tx.Commit(ctx); err != nil {
			out.Failed = append(out.Failed, NewObj().Set("id", id).Set("reason", "处理失败，请稍后重试"))
			continue
		}
		out.ApprovedIDs = append(out.ApprovedIDs, id)
		out.Approved = append(out.Approved, struct {
			ID   int64
			Info *reviewInfo
		}{ID: id, Info: info})
	}
	// 总账审计
	if s.deps.Audit != nil {
		tx, err := s.deps.Pool.Begin(ctx)
		if err == nil {
			idsAny := make([]any, len(out.ApprovedIDs))
			for i, id := range out.ApprovedIDs {
				idsAny[i] = id
			}
			details := map[string]any{"approved_ids": idsAny, "failed": int64(len(out.Failed))}
			_ = s.deps.Audit(ctx, tx, admin.ID, "media_seek_batch_approve", "media_seek", nil, details, "")
			_ = tx.Commit(ctx)
		}
	}
	return out, nil
}

// ApproveAllPending 对齐 approve-all-pending 端点全流程（落库段）。
func (s *Service) ApproveAllPending(ctx context.Context, admin *UserRef, realmRaw *int64) (*batchOutcome, *Error) {
	q := s.deps.Pool
	var scopeID *int64
	if realmRaw != nil && *realmRaw == 0 {
		scopeID = nil
	} else if realmRaw != nil {
		scopeID = realmRaw
	} else {
		active, err := s.activeRealmID(ctx, q)
		if err != nil {
			return nil, Errf(500, "%s", err.Error())
		}
		scopeID = &active
	}
	sql := `SELECT id FROM movie_requests WHERE status = 'pending'`
	args := []any{}
	if scopeID != nil {
		sql += ` AND (realm_id IS NULL OR realm_id = $1)`
		args = append(args, *scopeID)
	}
	sql += ` ORDER BY created_at ASC`
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	defer rows.Close()
	var rawIDs []any
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, Errf(500, "%s", err.Error())
		}
		rawIDs = append(rawIDs, id)
	}
	if err := rows.Err(); err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	out, herr := s.BatchApprove(ctx, admin, rawIDs)
	if herr != nil {
		return nil, herr
	}
	if s.deps.Audit != nil {
		tx, err := s.deps.Pool.Begin(ctx)
		if err == nil {
			var realmVal any
			if realmRaw != nil {
				realmVal = *realmRaw
			}
			details := map[string]any{
				"realm_id": realmVal,
				"approved": int64(len(out.ApprovedIDs)),
				"failed":   int64(len(out.Failed)),
			}
			_ = s.deps.Audit(ctx, tx, admin.ID, "media_seek_approve_all", "media_seek", nil, details, "")
			_ = tx.Commit(ctx)
		}
	}
	return out, nil
}

// markOutcome 是标记入库的结果面。
type markOutcome struct {
	Info     *reviewInfo
	Matched  bool
	ItemID   any // match 的 guid（str）或 nil
	VoterIDs []int64
}

// MarkInLibrary 对齐 _mark_media_seek_in_library_sync（自带事务）。
func (s *Service) MarkInLibrary(ctx context.Context, admin *UserRef, requestID int64, force bool) (*markOutcome, *Error) {
	tx, err := s.deps.Pool.Begin(ctx)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()
	req, err := scanRequest(tx.QueryRow(ctx,
		`SELECT `+requestCols+` FROM movie_requests WHERE id = $1`, requestID))
	if err == pgx.ErrNoRows {
		return nil, Errf(404, "求片请求不存在")
	}
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if !activeStatuses[req.Status] {
		return nil, Errf(400, "这条求片当前是「%s」，不能重复标记入库", req.Status)
	}
	match, err := s.findLibraryMatch(ctx, tx, req)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if match == nil && !force {
		return nil, Errf(409, "媒体库里没找到《%s》：等扫描入库后再标记；如果片已入库（但改了名），可以再点一次「强制标记」", req.MovieName)
	}
	var embyID *string
	if match != nil && match.GUID != "" {
		embyID = &match.GUID
	}
	now := wallNow()
	if _, err := tx.Exec(ctx,
		`UPDATE movie_requests SET status = 'completed', emby_item_id = $1, updated_at = $2 WHERE id = $3`,
		embyID, now, requestID); err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	var voterList []int64
	if s.notifyVotersEnabled(ctx, tx) {
		voterList, err = s.voterIDs(ctx, tx, requestID, &req.UserID)
		if err != nil {
			return nil, Errf(500, "%s", err.Error())
		}
	}
	if voterList == nil {
		voterList = []int64{}
	}
	if s.deps.Publish != nil {
		voterAny := make([]any, len(voterList))
		for i, v := range voterList {
			voterAny[i] = v
		}
		s.deps.Publish(ctx, tx, "seek.fulfilled", map[string]any{
			"request_id": requestID, "voter_ids": voterAny,
		})
	}
	if s.deps.Audit != nil {
		targetType := "media_seek"
		var itemType any
		if match != nil {
			itemType = match.ItemType
		}
		details := map[string]any{"matched": match != nil, "force": force, "item_type": itemType}
		if err := s.deps.Audit(ctx, tx, admin.ID, "mark_media_seek_in_library", targetType, &requestID, details, ""); err != nil {
			s.deps.Log.Warn("写标记入库审计失败", "request", requestID, "error", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed = true
	var itemID any
	if match != nil {
		itemID = match.GUID
	}
	return &markOutcome{
		Info:     &reviewInfo{ID: requestID, UserID: req.UserID, MovieName: req.MovieName, Season: req.Season},
		Matched:  match != nil,
		ItemID:   itemID,
		VoterIDs: voterList,
	}, nil
}

// NotifySeekCompleted 对齐 mark 端点的到货通知（请求人 + 附议人，
// 站内信已退役，按各人 tg_notify_seek 走 Telegram 状态卡）。
func (s *Service) NotifySeekCompleted(ctx context.Context, adminID int64, out *markOutcome) {
	if s.deps.NotifyUserEvent == nil || out == nil {
		return
	}
	info := out.Info
	seasonPart := ""
	if label := SeasonLabel(info.Season); label != "" {
		seasonPart = fmt.Sprintf("（%s）", label)
	}
	tail := "已入库（管理员已确认）。"
	if out.Matched {
		tail = "已入库，可以直接观看了。"
	}
	content := fmt.Sprintf("您求的《%s》%s%s", info.MovieName, seasonPart, tail)
	// 第二批：channels 按人算 tgAllowed——请求人与附议人各算各的偏好；
	// 含 telegram 时 biz 接线发求片状态卡（完成态卡替代请求人的
	// proactive 到货文字，见 tgbot.NoteStoreRequestCompleted）。
	s.deps.NotifyUserEvent(ctx, info.UserID, "media_seek.completed", "求片已入库", content, s.seekChannels(ctx, info.UserID), &info.ID, &adminID)
	voterContent := fmt.Sprintf("您附议的《%s》%s已入库，可以直接观看了。", info.MovieName, seasonPart)
	for _, voter := range out.VoterIDs {
		s.deps.NotifyUserEvent(ctx, voter, "media_seek.completed", "求片已入库", voterContent, s.seekChannels(ctx, voter), &info.ID, &adminID)
	}
}

// seekChannels 返回某用户的求片通知通道：站内信 in_app 已退役
// （2026-12-19），只剩 tg_notify_seek 为真时的 telegram。
func (s *Service) seekChannels(ctx context.Context, userID int64) []string {
	channels := []string{}
	if s.tgAllowed(ctx, s.deps.Pool, userID) {
		channels = append(channels, "telegram")
	}
	return channels
}

// PushSeek 对齐 POST /api/admin/media-seek/{id}/push 全流程。
func (s *Service) PushSeek(ctx context.Context, admin *UserRef, requestID int64, targetRaw, link string) (*Obj, *Error) {
	pool := s.deps.Pool
	req, err := s.getRequest(ctx, pool, requestID)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if req == nil {
		return nil, Errf(404, "求片请求不存在")
	}
	if !activeStatuses[req.Status] {
		return nil, Errf(409, "该求片当前状态为 %s，不可再推送", req.Status)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()
	result, err := s.PushMediaSeek(ctx, tx, req, targetRaw, link, nil)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	resultTarget, _ := result.Get("target")
	target := strOf(resultTarget)
	if target == "" {
		target = targetRaw
	}
	okVal, _ := result.Get("ok")
	ok := pyTruthy(okVal)
	serverVal, _ := result.Get("server")
	messageVal, _ := result.Get("message")
	if s.deps.Audit != nil {
		targetType := "media_seek"
		details := map[string]any{"target": target, "ok": ok, "server": serverVal}
		if err := s.deps.Audit(ctx, tx, admin.ID, "push_media_seek", targetType, &requestID, details, ""); err != nil {
			s.deps.Log.Warn("写推送审计失败", "request", requestID, "error", err)
		}
	}
	// _record_seek_push_sync
	pushStatus := "failed"
	if ok {
		pushStatus = "ok"
	}
	message := strOf(messageVal)
	if runes := []rune(message); len(runes) > 300 {
		message = string(runes[:300])
	}
	newStatus := req.Status
	if ok && req.Status == "pending" {
		newStatus = "approved"
	}
	now := wallNow()
	if _, err := tx.Exec(ctx,
		`UPDATE movie_requests SET push_target = $1, push_status = $2,
		 push_message = $3, pushed_at = $4, status = $5 WHERE id = $6`,
		target, pushStatus, message, now, newStatus, requestID); err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed = true
	return NewObj().
		Set("success", ok).
		Set("target", target).
		Set("server", serverVal).
		Set("message", messageVal).
		Set("request_id", requestID).
		Set("status", newStatus), nil
}

// getRequest 按 id 取求片行（不存在回 nil）。
func (s *Service) getRequest(ctx context.Context, q Querier, requestID int64) (*RequestRow, error) {
	r, err := scanRequest(q.QueryRow(ctx,
		`SELECT `+requestCols+` FROM movie_requests WHERE id = $1`, requestID))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return r, err
}
