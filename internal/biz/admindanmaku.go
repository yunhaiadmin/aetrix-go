package biz

// S5b · F13 杂项（R-12 弹幕双侧）：
//   - 站内弹幕（backend/danmaku.py + api/danmaku.py +
//     api/admin_danmaku.py）：开关/敏感词/限流/禁言，管理面与
//     用户面共用同一服务口径；
//   - 弹幕 API（backend/danmu_api.py + api/danmu_api.py +
//     api/admin_danmu_api.py）：专职 token、线路表、公开下发
//     （XML）与外部弹幕源聚合；
//   - 安装应用页（api/install_app.py）；
//   - 首次运行向导（api/setup.py）。

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/http"
	neturl "net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// ---- 站内弹幕服务口径（backend/danmaku.py） ----

type danmakuSettings struct {
	enabled         bool
	blockedWordsRaw string
	minInterval     int64
	maxTextLength   int64
}

func danmakuIntValue(raw string, def int64) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return def
	}
	return n
}

func (s *Server) danmakuGetSettings(ctx context.Context) danmakuSettings {
	get := func(key, def string) string {
		return s.cfg.GetString(ctx, key, def)
	}
	return danmakuSettings{
		enabled:         get("danmaku_enabled", "false") == "true",
		blockedWordsRaw: get("danmaku_blocked_words", ""),
		minInterval:     danmakuIntValue(get("danmaku_min_interval_seconds", ""), 5),
		maxTextLength:   danmakuIntValue(get("danmaku_max_text_length", ""), 100),
	}
}

func (st danmakuSettings) payload() *PyObj {
	out := newPyObj()
	out.Set("enabled", st.enabled)
	out.Set("blocked_words", st.blockedWordsRaw)
	out.Set("min_interval_seconds", st.minInterval)
	out.Set("max_text_length", st.maxTextLength)
	return out
}

func parseBlockedWords(raw string) []string {
	text := strings.ReplaceAll(raw, "，", ",")
	out := []string{}
	seen := map[string]bool{}
	for _, p := range strings.Split(text, ",") {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

func findBlockedWord(text string, words []string) (string, bool) {
	lower := strings.ToLower(text)
	for _, w := range words {
		if strings.Contains(lower, strings.ToLower(w)) {
			return w, true
		}
	}
	return "", false
}

type danmakuRow struct {
	id              int64
	userID          int64
	itemID          int64
	positionSeconds float64
	text            string
	createdAt       *time.Time
}

func danmakuSerialize(row *danmakuRow, username string, currentUserID int64) *PyObj {
	out := newPyObj()
	out.Set("id", row.id)
	out.Set("position_seconds", pyNumOfFloat(row.positionSeconds))
	out.Set("text", row.text)
	out.Set("username", username)
	out.Set("mine", row.userID == currentUserID)
	out.Set("created_at", isoOrNull(row.createdAt))
	return out
}

func (s *Server) listDanmaku(ctx context.Context, itemID int64, start, end float64, limit int, currentUserID int64) ([]any, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT c.id, c.user_id, c.item_id, c.position_seconds, c.text,
		  c.created_at, u.username
		FROM danmaku_comments c
		LEFT JOIN web_users u ON u.id = c.user_id
		WHERE c.item_id = $1 AND c.position_seconds >= $2
		  AND c.position_seconds <= $3
		ORDER BY c.position_seconds ASC, c.id ASC LIMIT $4`,
		itemID, start, end, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []any{}
	for rows.Next() {
		row := &danmakuRow{}
		var username *string
		if err := rows.Scan(&row.id, &row.userID, &row.itemID,
			&row.positionSeconds, &row.text, &row.createdAt,
			&username); err != nil {
			return nil, err
		}
		out = append(out, danmakuSerialize(row, strPtrVal(username), currentUserID))
	}
	return out, nil
}

type danmakuMuteRow struct {
	id         int64
	userID     int64
	mutedUntil *time.Time
	reason     *string
	createdBy  *int64
	createdAt  *time.Time
	updatedAt  *time.Time
}

func muteIsActive(row *danmakuMuteRow, now time.Time) bool {
	if row == nil {
		return false
	}
	if row.mutedUntil == nil {
		return true
	}
	return row.mutedUntil.After(now)
}

func (s *Server) danmakuMuteByUser(ctx context.Context, userID int64) *danmakuMuteRow {
	row := &danmakuMuteRow{}
	err := s.pool.QueryRow(ctx,
		`SELECT id, user_id, muted_until, reason, created_by, created_at, updated_at
		 FROM danmaku_mutes WHERE user_id = $1`, userID).Scan(
		&row.id, &row.userID, &row.mutedUntil, &row.reason,
		&row.createdBy, &row.createdAt, &row.updatedAt)
	if err != nil {
		return nil
	}
	return row
}

func (s *Server) danmakuActiveMute(ctx context.Context, userID int64) *danmakuMuteRow {
	row := s.danmakuMuteByUser(ctx, userID)
	if muteIsActive(row, webauth.NowWall()) {
		return row
	}
	return nil
}

// ---- 弹幕管理面 ----

var danmakuConfigDescriptions = map[string]string{
	"danmaku_enabled":              "站内弹幕站点开关（默认关）",
	"danmaku_blocked_words":        "弹幕敏感词表（逗号分隔，空 = 不过滤）",
	"danmaku_min_interval_seconds": "弹幕最小发送间隔（秒）",
	"danmaku_max_text_length":      "弹幕单条字数上限",
}

func (s *Server) hAdminDanmakuConfigGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	writeJSON(w, http.StatusOK, s.danmakuGetSettings(r.Context()).payload())
}

func (s *Server) hAdminDanmakuConfigPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		boolField("enabled", false),
		defStrField("blocked_words", "", 0, -1),
		intField("min_interval_seconds", 5, true),
		intField("max_text_length", 100, true),
	})
	if !ok2 {
		return
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_danmaku_config_put_tx_begin_failed", "保存失败")
		return
	}
	defer tx.Rollback(ctx)
	saved, serr := s.cfg.SaveConfig(ctx, tx, "danmaku", []bizcfg.KeyValue{
		{Key: "danmaku_enabled", Value: boolFieldVal(fields, "enabled", false)},
		{Key: "danmaku_blocked_words", Value: strFieldVal(fields, "blocked_words")},
		{Key: "danmaku_min_interval_seconds", Value: intFieldVal(fields, "min_interval_seconds", 5)},
		{Key: "danmaku_max_text_length", Value: intFieldVal(fields, "max_text_length", 100)},
	}, danmakuConfigDescriptions)
	if serr != nil {
		var ve *bizcfg.ValueError
		if errors.As(serr, &ve) {
			writeDetail(w, http.StatusBadRequest, ve.Msg)
			return
		}
		writeCodedError(w, http.StatusInternalServerError, "admin_danmaku_config_put_save_config_failed", "保存失败")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_danmaku_config_put_tx_commit_failed", "保存失败")
		return
	}
	s.cfg.Invalidate()
	// 响应与审计 details 的 enabled 都走提交后回读（store.get_value
	// 口径，含 env 接管层）。
	payload := s.danmakuGetSettings(ctx).payload()
	details := newPyObj()
	savedArr := []any{}
	for _, k := range saved {
		savedArr = append(savedArr, k)
	}
	details.Set("keys", savedArr)
	enabledVal, _ := payload.Get("enabled")
	details.Set("enabled", enabledVal)
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "danmaku_update_config",
		strPtr("system"), nil, details, strPtr(clientIP(r)))
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) hAdminDanmakuComments(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	ctx := r.Context()
	q := r.URL.Query()
	args := []any{}
	where := []string{}
	addArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	if raw := q.Get("item_id"); raw != "" {
		if n, perr := strconv.ParseInt(raw, 10, 64); perr == nil {
			where = append(where, "c.item_id = "+addArg(n))
		}
	}
	if raw := q.Get("user_id"); raw != "" {
		if n, perr := strconv.ParseInt(raw, 10, 64); perr == nil {
			where = append(where, "c.user_id = "+addArg(n))
		}
	}
	if kw := strings.TrimSpace(q.Get("keyword")); kw != "" {
		pattern := "%" + kw + "%"
		userIDs := []int64{}
		urows, uerr := s.pool.Query(ctx,
			`SELECT id FROM web_users WHERE username LIKE $1`, pattern)
		if uerr == nil {
			for urows.Next() {
				var id int64
				if err := urows.Scan(&id); err == nil {
					userIDs = append(userIDs, id)
				}
			}
			urows.Close()
		}
		itemIDs := []int64{}
		irows, ierr := s.pool.Query(ctx,
			`SELECT id FROM emby_items WHERE name LIKE $1`, pattern)
		if ierr == nil {
			for irows.Next() {
				var id int64
				if err := irows.Scan(&id); err == nil {
					itemIDs = append(itemIDs, id)
				}
			}
			irows.Close()
		}
		p := addArg(pattern)
		cond := fmt.Sprintf("(c.text LIKE %s OR c.user_id = ANY(%s) OR c.item_id = ANY(%s))",
			p, addArg(userIDs), addArg(itemIDs))
		where = append(where, cond)
	}
	whereSQL := ""
	if len(where) > 0 {
		whereSQL = " WHERE " + strings.Join(where, " AND ")
	}
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM danmaku_comments c`+whereSQL,
		args...).Scan(&total); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_danmaku_comments_count_danmaku_comments_failed", "查询失败")
		return
	}
	limit, offset := pgParams(r, 50, 200)
	pageArgs := append(append([]any{}, args...), limit, offset)
	rows, err := s.pool.Query(ctx,
		`SELECT c.id, c.user_id, c.item_id, c.position_seconds, c.text, c.created_at
		 FROM danmaku_comments c`+whereSQL+
			` ORDER BY c.created_at DESC, c.id DESC LIMIT $`+
			strconv.Itoa(len(pageArgs)-1)+` OFFSET $`+strconv.Itoa(len(pageArgs)),
		pageArgs...)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_danmaku_comments_query_danmaku_comments_failed", "查询失败")
		return
	}
	type commentRow struct {
		row danmakuRow
	}
	comments := []*danmakuRow{}
	for rows.Next() {
		row := &danmakuRow{}
		if err := rows.Scan(&row.id, &row.userID, &row.itemID,
			&row.positionSeconds, &row.text, &row.createdAt); err != nil {
			rows.Close()
			writeCodedError(w, http.StatusInternalServerError, "admin_danmaku_comments_scan_danmaku_comments_failed", "查询失败")
			return
		}
		comments = append(comments, row)
	}
	rows.Close()
	userSet := map[int64]bool{}
	itemSet := map[int64]bool{}
	for _, c := range comments {
		userSet[c.userID] = true
		itemSet[c.itemID] = true
	}
	usernames := s.usernameMap(ctx, userSet)
	itemNames := map[int64][2]string{}
	if len(itemSet) > 0 {
		ids := []int64{}
		for id := range itemSet {
			ids = append(ids, id)
		}
		irows, ierr := s.pool.Query(ctx,
			`SELECT id, name, guid FROM emby_items WHERE id = ANY($1)`, ids)
		if ierr == nil {
			for irows.Next() {
				var id int64
				var name, guid *string
				if err := irows.Scan(&id, &name, &guid); err == nil {
					itemNames[id] = [2]string{strPtrVal(name), strPtrVal(guid)}
				}
			}
			irows.Close()
		}
	}
	items := []any{}
	for _, c := range comments {
		item := newPyObj()
		item.Set("id", c.id)
		item.Set("user_id", c.userID)
		item.Set("username", usernames[c.userID])
		item.Set("item_id", c.itemID)
		ng := itemNames[c.itemID]
		item.Set("item_name", ng[0])
		item.Set("item_guid", ng[1])
		item.Set("position_seconds", pyNumOfFloat(c.positionSeconds))
		item.Set("text", c.text)
		item.Set("created_at", isoOrNull(c.createdAt))
		items = append(items, item)
	}
	out := newPyObj()
	out.Set("total", total)
	out.Set("items", items)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminDanmakuCommentDelete(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	commentID, _ := strconv.ParseInt(params["comment_id"], 10, 64)
	ctx := r.Context()
	row := &danmakuRow{}
	err := s.pool.QueryRow(ctx,
		`SELECT id, user_id, item_id, position_seconds, text, created_at
		 FROM danmaku_comments WHERE id = $1`, commentID).Scan(
		&row.id, &row.userID, &row.itemID, &row.positionSeconds,
		&row.text, &row.createdAt)
	if err == pgx.ErrNoRows {
		writeDetail(w, http.StatusNotFound, "弹幕不存在")
		return
	}
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_danmaku_comment_delete_query_danmaku_comments_failed", "查询失败")
		return
	}
	details := newPyObj()
	details.Set("user_id", row.userID)
	details.Set("item_id", row.itemID)
	details.Set("position_seconds", pyNumOfFloat(row.positionSeconds))
	details.Set("text", truncateRunesBiz(row.text, 100))
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "danmaku_delete_comment",
		strPtr("danmaku_comment"), &row.id, details, strPtr(clientIP(r)))
	if _, err := s.pool.Exec(ctx,
		`DELETE FROM danmaku_comments WHERE id = $1`, commentID); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_danmaku_comment_delete_delete_danmaku_comments_failed", "删除失败")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("comment_id", commentID)
	writeJSON(w, http.StatusOK, out)
}

func muteOut(row *danmakuMuteRow, username string, now time.Time) *PyObj {
	out := newPyObj()
	out.Set("id", row.id)
	out.Set("user_id", row.userID)
	out.Set("username", username)
	out.Set("muted_until", isoOrNull(row.mutedUntil))
	out.Set("permanent", row.mutedUntil == nil)
	out.Set("active", muteIsActive(row, now))
	out.Set("reason", strPtrVal(row.reason))
	out.Set("created_by", row.createdBy)
	out.Set("created_at", isoOrNull(row.createdAt))
	out.Set("updated_at", isoOrNull(row.updatedAt))
	return out
}

func (s *Server) hAdminDanmakuMutes(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	ctx := r.Context()
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM danmaku_mutes`).Scan(&total); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_danmaku_mutes_count_danmaku_mutes_failed", "查询失败")
		return
	}
	limit, offset := pgParams(r, 50, 200)
	rows, err := s.pool.Query(ctx,
		`SELECT id, user_id, muted_until, reason, created_by, created_at, updated_at
		 FROM danmaku_mutes ORDER BY updated_at DESC, id DESC
		 LIMIT $1 OFFSET $2`, limit, offset)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_danmaku_mutes_query_danmaku_mutes_failed", "查询失败")
		return
	}
	mutes := []*danmakuMuteRow{}
	for rows.Next() {
		row := &danmakuMuteRow{}
		if err := rows.Scan(&row.id, &row.userID, &row.mutedUntil,
			&row.reason, &row.createdBy, &row.createdAt,
			&row.updatedAt); err != nil {
			rows.Close()
			writeCodedError(w, http.StatusInternalServerError, "admin_danmaku_mutes_scan_danmaku_mutes_failed", "查询失败")
			return
		}
		mutes = append(mutes, row)
	}
	rows.Close()
	userSet := map[int64]bool{}
	for _, m := range mutes {
		userSet[m.userID] = true
	}
	usernames := s.usernameMap(ctx, userSet)
	now := webauth.NowWall()
	items := []any{}
	for _, m := range mutes {
		items = append(items, muteOut(m, usernames[m.userID], now))
	}
	out := newPyObj()
	out.Set("total", total)
	out.Set("items", items)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAdminDanmakuMuteCreate(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		intField("user_id", 0, false),
		boolField("permanent", false),
		{name: "duration_hours", kind: kindInt, optional: true},
		defStrField("reason", "", 0, -1),
	})
	if !ok2 {
		return
	}
	userID := intFieldVal(fields, "user_id", 0)
	ctx := r.Context()
	username := s.usernameOf(ctx, userID)
	var userExists bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM web_users WHERE id = $1)`, userID).Scan(&userExists); err != nil {
		writeInternalError(w, "admin_danmaku_mute_create_exists_web_users_failed")
		return
	}
	if !userExists {
		writeDetail(w, http.StatusNotFound, "用户不存在")
		return
	}
	now := webauth.NowWall()
	var mutedUntil *time.Time
	permanent := boolFieldVal(fields, "permanent", false)
	if permanent {
		mutedUntil = nil
	} else {
		var hours *int64
		if v := fields["duration_hours"]; v != nil {
			if n, isInt := v.(int64); isInt {
				hours = &n
			}
		}
		if hours == nil || *hours < 1 || *hours > 8760 {
			writeDetail(w, http.StatusBadRequest,
				"定时禁言必须给 1~8760 小时的时长，或选择永久禁言")
			return
		}
		t := now.Add(time.Duration(*hours) * time.Hour)
		mutedUntil = &t
	}
	reason := truncateRunesBiz(strings.TrimSpace(strFieldVal(fields, "reason")), 255)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_danmaku_mute_create_tx_begin_failed", "操作失败")
		return
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		INSERT INTO danmaku_mutes (user_id, muted_until, reason, created_by, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $5)
		ON CONFLICT (user_id) DO UPDATE SET
		  muted_until = EXCLUDED.muted_until, reason = EXCLUDED.reason,
		  created_by = EXCLUDED.created_by, updated_at = EXCLUDED.updated_at`,
		userID, mutedUntil, reason, admin.ID, now); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_danmaku_mute_create_insert_danmaku_mutes_failed", "操作失败")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_danmaku_mute_create_tx_commit_failed", "操作失败")
		return
	}
	row := s.danmakuMuteByUser(ctx, userID)
	details := newPyObj()
	details.Set("username", username)
	details.Set("permanent", mutedUntil == nil)
	details.Set("muted_until", isoOrNull(mutedUntil))
	details.Set("reason", row.reason)
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "danmaku_mute_user",
		strPtr("user"), &userID, details, strPtr(clientIP(r)))
	writeJSON(w, http.StatusOK, muteOut(row, username, webauth.NowWall()))
}

func (s *Server) hAdminDanmakuMuteDelete(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	userID, _ := strconv.ParseInt(params["user_id"], 10, 64)
	ctx := r.Context()
	row := s.danmakuMuteByUser(ctx, userID)
	if row == nil {
		writeDetail(w, http.StatusNotFound, "该用户未被禁言")
		return
	}
	details := newPyObj()
	details.Set("muted_until", isoOrNull(row.mutedUntil))
	details.Set("reason", strPtrVal(row.reason))
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "danmaku_unmute_user",
		strPtr("user"), &userID, details, strPtr(clientIP(r)))
	if _, err := s.pool.Exec(ctx,
		`DELETE FROM danmaku_mutes WHERE user_id = $1`, userID); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_danmaku_mute_delete_delete_danmaku_mutes_failed", "删除失败")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("user_id", userID)
	writeJSON(w, http.StatusOK, out)
}

// ---- 弹幕用户侧（api/danmaku.py） ----

func (s *Server) danmakuRequireEnabled(ctx context.Context) (danmakuSettings, bool) {
	st := s.danmakuGetSettings(ctx)
	return st, st.enabled
}

func (s *Server) danmakuResolveItem(ctx context.Context, guid string) (int64, bool) {
	var id int64
	err := s.pool.QueryRow(ctx,
		`SELECT id FROM emby_items WHERE guid = $1`, guid).Scan(&id)
	return id, err == nil
}

func (s *Server) hUserDanmakuList(w http.ResponseWriter, r *http.Request, params map[string]string) {
	user, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	ctx := r.Context()
	st, enabled := s.danmakuRequireEnabled(ctx)
	if !enabled {
		writeDetail(w, http.StatusNotFound, "弹幕功能未开启")
		return
	}
	itemID, found := s.danmakuResolveItem(ctx, params["item_guid"])
	if !found {
		writeDetail(w, http.StatusNotFound, "条目不存在")
		return
	}
	q := r.URL.Query()
	start := 0.0
	if raw := q.Get("start"); raw != "" {
		f, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			validationError(w, "float_parsing", []any{"query", "start"},
				"Input should be a valid number, unable to parse string as a number", raw, "")
			return
		}
		start = f
	}
	if start < 0 {
		validationError(w, "greater_than_equal", []any{"query", "start"},
			"Input should be greater than or equal to 0", PyNum{Raw: strconv.FormatFloat(start, 'g', -1, 64)}, "")
		return
	}
	var end float64
	if raw := q.Get("end"); raw != "" {
		f, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			validationError(w, "float_parsing", []any{"query", "end"},
				"Input should be a valid number, unable to parse string as a number", raw, "")
			return
		}
		end = f
	} else {
		end = start + 3600.0
	}
	limit := 500
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			validationError(w, "int_parsing", []any{"query", "limit"},
				"Input should be a valid integer, unable to parse string as an integer", raw, "")
			return
		}
		limit = n
	}
	if limit < 1 {
		validationError(w, "greater_than_equal", []any{"query", "limit"},
			"Input should be greater than or equal to 1", int64(limit), "")
		return
	}
	if limit > 1000 {
		validationError(w, "less_than_equal", []any{"query", "limit"},
			"Input should be less than or equal to 1000", int64(limit), "")
		return
	}
	if end < start {
		writeDetail(w, http.StatusBadRequest, "时间窗不合法")
		return
	}
	items, err := s.listDanmaku(ctx, itemID, start, end, limit, user.ID)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "user_danmaku_list_list_danmaku_failed", "查询失败")
		return
	}
	out := newPyObj()
	out.Set("enabled", true)
	out.Set("max_text_length", st.maxTextLength)
	out.Set("min_interval_seconds", st.minInterval)
	out.Set("items", items)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hUserDanmakuPost(w http.ResponseWriter, r *http.Request, params map[string]string) {
	user, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	ctx := r.Context()
	st, enabled := s.danmakuRequireEnabled(ctx)
	if !enabled {
		writeDetail(w, http.StatusNotFound, "弹幕功能未开启")
		return
	}
	itemID, found := s.danmakuResolveItem(ctx, params["item_guid"])
	if !found {
		writeDetail(w, http.StatusNotFound, "条目不存在")
		return
	}
	if mute := s.danmakuActiveMute(ctx, user.ID); mute != nil {
		if mute.mutedUntil == nil {
			writeDetail(w, http.StatusForbidden, "你已被永久禁言，无法发送弹幕")
			return
		}
		writeDetail(w, http.StatusForbidden,
			fmt.Sprintf("你已被禁言至 %s，期间无法发送弹幕",
				mute.mutedUntil.Format("2006-01-02 15:04")))
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	posRaw, hasPos := body.Get("position_seconds")
	textRaw, hasText := body.Get("text")
	if !hasPos || posRaw == nil {
		validationError(w, "missing", []any{"body", "position_seconds"},
			"Field required", nil, "")
		return
	}
	if !hasText || textRaw == nil {
		validationError(w, "missing", []any{"body", "text"},
			"Field required", nil, "")
		return
	}
	position, perr := pyFloatOfAny(posRaw)
	if perr != nil {
		validationError(w, "float_type", []any{"body", "position_seconds"},
			"Input should be a valid number", posRaw, "")
		return
	}
	text, tok := textRaw.(string)
	if !tok {
		validationError(w, "string_type", []any{"body", "text"},
			"Input should be a valid string", textRaw, "")
		return
	}
	if math.IsNaN(position) || math.IsInf(position, 0) ||
		position < 0 || position > 604800 {
		writeDetail(w, http.StatusBadRequest, "弹幕时间点不合法")
		return
	}
	text = strings.TrimSpace(text)
	if text == "" {
		writeDetail(w, http.StatusBadRequest, "弹幕内容不能为空")
		return
	}
	if int64(len([]rune(text))) > st.maxTextLength {
		writeDetail(w, http.StatusBadRequest,
			fmt.Sprintf("弹幕最多 %d 个字", st.maxTextLength))
		return
	}
	if _, hit := findBlockedWord(text, parseBlockedWords(st.blockedWordsRaw)); hit {
		writeDetail(w, http.StatusBadRequest, "弹幕包含敏感词，发送失败")
		return
	}
	if st.minInterval > 0 {
		allowed, _ := s.limiter.Check(
			fmt.Sprintf("danmaku_post:%d", user.ID), 1, float64(st.minInterval))
		if !allowed {
			writeDetail(w, http.StatusTooManyRequests, "发送太频繁，请稍后再试")
			return
		}
	}
	now := webauth.NowWall()
	var newID int64
	err := s.pool.QueryRow(ctx, `
		INSERT INTO danmaku_comments (user_id, item_id, position_seconds, text, created_at)
		VALUES ($1, $2, $3, $4, $5) RETURNING id`,
		user.ID, itemID, position, text, now).Scan(&newID)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "user_danmaku_post_insert_danmaku_comments_failed", "发送失败")
		return
	}
	row := &danmakuRow{id: newID, userID: user.ID, itemID: itemID,
		positionSeconds: position, text: text, createdAt: &now}
	out := newPyObj()
	out.Set("ok", true)
	out.Set("item", danmakuSerialize(row, user.Username, user.ID))
	writeJSON(w, http.StatusOK, out)
}

// ---- 弹幕 API 服务口径（backend/danmu_api.py） ----

var danmuTokenRe = regexp.MustCompile(`^[0-9a-f]{32}$`)
var danmuLineIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
var danmuHostRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

// danmuValidHost 对齐 Python 主机名正则（含 (?:.{1,253}) 全长
// 先行断言，RE2 不支持，拆为长度检查 + 形态正则）。
func danmuValidHost(host string) bool {
	if len(host) < 1 || len(host) > 253 {
		return false
	}
	return danmuHostRe.MatchString(host)
}

type danmuLine struct {
	id      string
	name    string
	note    string
	host    string
	enabled bool
}

func (l *danmuLine) toPyObj() *PyObj {
	out := newPyObj()
	out.Set("id", l.id)
	out.Set("name", l.name)
	out.Set("note", l.note)
	out.Set("host", l.host)
	out.Set("enabled", l.enabled)
	return out
}

func danmuDefaultLines() []*danmuLine {
	return []*danmuLine{
		{id: "intl", name: "国际方向", note: "CloudFlare CDN 加速的优质海外线路", host: "cdn.aetrix.love", enabled: true},
		{id: "intl_backup", name: "国际方向-备用", note: "国际主线路不稳定时可使用", host: "www.aetrix.love", enabled: true},
	}
}

// validateDanmuLines 对齐 danmu_api.validate_lines（错误文案含
// Python repr 的单引号形态）。
func validateDanmuLines(raw any) ([]*danmuLine, error) {
	arr, isArr := raw.([]any)
	if !isArr || len(arr) == 0 {
		return nil, errors.New("线路表必须是非空数组")
	}
	seen := map[string]bool{}
	out := []*danmuLine{}
	for i, entry := range arr {
		obj, isObj := entry.(*PyObj)
		if !isObj {
			return nil, fmt.Errorf("第 %d 条线路不是对象", i+1)
		}
		getStr := func(key string) string {
			v, has := obj.Get(key)
			if !has || v == nil {
				return ""
			}
			if sv, isStr := v.(string); isStr {
				return strings.TrimSpace(sv)
			}
			return strings.TrimSpace(pyStrOfAny(v))
		}
		lineID := getStr("id")
		name := getStr("name")
		note := getStr("note")
		host := strings.ToLower(getStr("host"))
		enabled := true
		if ev, has := obj.Get("enabled"); has {
			b, isBool := ev.(bool)
			if !isBool {
				return nil, fmt.Errorf("线路 %s 的 enabled 必须是布尔值", lineID)
			}
			enabled = b
		}
		if !danmuLineIDRe.MatchString(lineID) {
			return nil, fmt.Errorf("第 %d 条线路 id 不合法：%s", i+1, pyReprStr(lineID))
		}
		if seen[lineID] {
			return nil, fmt.Errorf("线路 id 重复：%s", lineID)
		}
		seen[lineID] = true
		if name == "" {
			return nil, fmt.Errorf("线路 %s 缺少名称", lineID)
		}
		if !danmuValidHost(host) {
			return nil, fmt.Errorf("线路 %s 的 host 不是裸域名：%s", lineID, pyReprStr(host))
		}
		out = append(out, &danmuLine{id: lineID, name: name, note: note, host: host, enabled: enabled})
	}
	return out, nil
}

// pyReprStr 在 admingov.go 已定义（同包共用）。

func (s *Server) danmuGetLines(ctx context.Context) []*danmuLine {
	raw := s.cfg.GetString(ctx, "danmu_api_lines", "")
	if strings.TrimSpace(raw) != "" {
		if v, err := ParsePyJSON([]byte(raw)); err == nil {
			if lines, verr := validateDanmuLines(v); verr == nil {
				return lines
			}
		}
		s.log.Warn("danmu_api_lines 配置不合法，回落默认线路表")
	}
	return danmuDefaultLines()
}

func (s *Server) danmuExternalEnabled(ctx context.Context) bool {
	return s.cfg.GetString(ctx, "danmu_api_external_enabled", "false") == "true"
}

func validateExternalURL(raw string) (string, error) {
	u := strings.TrimRight(strings.TrimSpace(raw), "/")
	if u == "" {
		return "", nil
	}
	parsed, err := parseURLBiz(u)
	if err != nil || (parsed.scheme != "http" && parsed.scheme != "https") || parsed.host == "" {
		return "", errors.New("外部弹幕源地址必须是 http(s) 绝对地址")
	}
	if parsed.hasUserinfo {
		return "", errors.New("外部弹幕源地址不许带账号密码")
	}
	return u, nil
}

type parsedURL struct {
	scheme      string
	host        string
	hasUserinfo bool
}

func parseURLBiz(raw string) (parsedURL, error) {
	u, err := neturl.Parse(raw)
	if err != nil {
		return parsedURL{}, err
	}
	return parsedURL{scheme: u.Scheme, host: u.Host,
		hasUserinfo: u.User != nil}, nil
}

// effectiveUserIDByID 对齐 sub_accounts.effective_user_id 的
// 按 id 版（子账号 → 主账号 id；无父或查不到 → 本人）。
func (s *Server) effectiveUserIDByID(ctx context.Context, userID int64) int64 {
	var parent *int64
	err := s.pool.QueryRow(ctx,
		`SELECT parent_user_id FROM web_users WHERE id = $1`, userID).Scan(&parent)
	if err != nil || parent == nil {
		return userID
	}
	return *parent
}

func (s *Server) danmuExternalURL(ctx context.Context) string {
	raw := strings.TrimSpace(s.cfg.GetString(ctx, "danmu_api_external_url", ""))
	if raw == "" {
		return ""
	}
	u, err := validateExternalURL(raw)
	if err != nil {
		s.log.Warn("danmu_api_external_url 配置不合法，忽略")
		return ""
	}
	return u
}

func (s *Server) danmuExternalTimeout(ctx context.Context) float64 {
	raw := s.cfg.GetString(ctx, "danmu_api_external_timeout_seconds", "")
	f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		f = 15.0
	}
	if f < 3.0 {
		f = 3.0
	}
	if f > 60.0 {
		f = 60.0
	}
	return f
}

// ---- danmu token ----

type danmuTokenRow struct {
	id        int64
	userID    int64
	value     string
	createdAt *time.Time
	expiresAt time.Time
}

func (s *Server) danmuValidTokenRow(ctx context.Context, userID int64) *danmuTokenRow {
	row := &danmuTokenRow{}
	err := s.pool.QueryRow(ctx,
		`SELECT id, user_id, token, created_at, expires_at
		 FROM danmu_api_tokens WHERE user_id = $1`, userID).Scan(
		&row.id, &row.userID, &row.value, &row.createdAt, &row.expiresAt)
	if err != nil {
		return nil
	}
	if !row.expiresAt.After(webauth.NowWall()) {
		return nil
	}
	return row
}

func danmuTokenStatus(row *danmuTokenRow) *PyObj {
	out := newPyObj()
	if row == nil {
		out.Set("exists", false)
		out.Set("expires_at", nil)
		return out
	}
	out.Set("exists", true)
	out.Set("expires_at", isoOrNull(&row.expiresAt))
	return out
}

func (s *Server) danmuGenerateToken(ctx context.Context, userID int64) *danmuTokenRow {
	if row := s.danmuValidTokenRow(ctx, userID); row != nil {
		return row
	}
	now := webauth.NowWall()
	expires := now.Add(365 * 24 * time.Hour)
	for attempt := 0; attempt < 10; attempt++ {
		raw := make([]byte, 16)
		_, _ = rand.Read(raw)
		value := hex.EncodeToString(raw)
		var existingID int64
		err := s.pool.QueryRow(ctx,
			`SELECT id FROM danmu_api_tokens WHERE user_id = $1`, userID).Scan(&existingID)
		if err == nil {
			if _, uerr := s.pool.Exec(ctx,
				`UPDATE danmu_api_tokens SET token = $1, created_at = $2, expires_at = $3
				 WHERE id = $4`, value, now, expires, existingID); uerr != nil {
				continue
			}
			return &danmuTokenRow{id: existingID, userID: userID, value: value,
				createdAt: &now, expiresAt: expires}
		}
		var newID int64
		err = s.pool.QueryRow(ctx,
			`INSERT INTO danmu_api_tokens (user_id, token, created_at, expires_at)
			 VALUES ($1, $2, $3, $4) RETURNING id`,
			userID, value, now, expires).Scan(&newID)
		if err == nil {
			return &danmuTokenRow{id: newID, userID: userID, value: value,
				createdAt: &now, expiresAt: expires}
		}
	}
	return s.danmuValidTokenRow(ctx, userID)
}

func (s *Server) danmuFindTokenRow(ctx context.Context, value string) *danmuTokenRow {
	if !danmuTokenRe.MatchString(value) {
		return nil
	}
	row := &danmuTokenRow{}
	err := s.pool.QueryRow(ctx,
		`SELECT id, user_id, token, created_at, expires_at
		 FROM danmu_api_tokens WHERE token = $1`, value).Scan(
		&row.id, &row.userID, &row.value, &row.createdAt, &row.expiresAt)
	if err != nil {
		return nil
	}
	if !row.expiresAt.After(webauth.NowWall()) {
		return nil
	}
	return row
}

func (s *Server) danmuBuildAddress(ctx context.Context, userID int64, lineID string) (string, *danmuLine, string) {
	var line *danmuLine
	for _, l := range s.danmuGetLines(ctx) {
		if l.id == lineID {
			line = l
			break
		}
	}
	if line == nil {
		return "", nil, "missing"
	}
	if !line.enabled {
		return "", line, "disabled"
	}
	row := s.danmuValidTokenRow(ctx, userID)
	if row == nil {
		return "", line, "no_token"
	}
	return fmt.Sprintf("https://%s/api/v1/danmu/%s/", line.host, row.value), line, ""
}

// ---- 流量耗尽判定（danmu_api.check_access 的 usage_summary 口径） ----

func periodBoundsBiz(anchorDay int, ref time.Time) (time.Time, time.Time) {
	anchorInMonth := func(year int, month time.Month) time.Time {
		last := time.Date(year, month+1, 0, 0, 0, 0, 0, ref.Location()).Day()
		day := anchorDay
		if day > last {
			day = last
		}
		if day < 1 {
			day = 1
		}
		return time.Date(year, month, day, 0, 0, 0, 0, ref.Location())
	}
	cur := anchorInMonth(ref.Year(), ref.Month())
	if cur.After(ref) {
		year, month := ref.Year(), ref.Month()-1
		if month < time.January {
			year--
			month = time.December
		}
		cur = anchorInMonth(year, month)
	}
	year, month := cur.Year(), cur.Month()+1
	if month > time.December {
		year++
		month = time.January
	}
	return cur, anchorInMonth(year, month)
}

// trafficExhausted 对齐 traffic_quota.usage_summary 的 exhausted
// 位（团队路优先、个人路其次）。
func (s *Server) trafficExhausted(ctx context.Context, userID int64) bool {
	now := webauth.NowWall()
	if teamID, err := s.playEligibleTeam(ctx, nil, userID); err == nil && teamID != 0 {
		var ownerID int64
		var planTraffic *int64
		var anchorDay *int64
		var planStarted *time.Time
		err := s.pool.QueryRow(ctx,
			`SELECT owner_id, plan_traffic_bytes, plan_period_anchor_day, plan_started_at
			 FROM teams WHERE id = $1`, teamID).Scan(
			&ownerID, &planTraffic, &anchorDay, &planStarted)
		if err == nil {
			if planTraffic == nil {
				return false
			}
			anchor := int64(1)
			if anchorDay != nil && *anchorDay != 0 {
				anchor = *anchorDay
			} else if planStarted != nil {
				anchor = int64(planStarted.Day())
			}
			start, end := periodBoundsBiz(int(anchor), now)
			pool := []int64{ownerID}
			seen := map[int64]bool{ownerID: true}
			mrows, merr := s.pool.Query(ctx,
				`SELECT user_id FROM team_members WHERE team_id = $1`, teamID)
			if merr == nil {
				for mrows.Next() {
					var mid int64
					if err := mrows.Scan(&mid); err == nil && !seen[mid] {
						seen[mid] = true
						pool = append(pool, mid)
					}
				}
				mrows.Close()
			}
			var used int64
			if err := s.pool.QueryRow(ctx, `
				SELECT COALESCE(SUM(relay_bytes + local_bytes), 0)
				FROM user_traffic_usage_daily
				WHERE user_id = ANY($1) AND day >= $2 AND day < $3`,
				pool, start.Format("2006-01-02"), end.Format("2006-01-02")).Scan(&used); err != nil {
				s.log.Error("traffic usage read failed, treating as exhausted", "error", err)
				return true
			}
			return used >= *planTraffic
		}
	}
	effectiveID := s.effectiveUserIDByID(ctx, userID)
	quota, err := s.userEntitlement(ctx, nil, effectiveID, "monthly_traffic_bytes")
	if err != nil {
		return false
	}
	var quotaVal *int64
	if quota != nil {
		quotaVal = quota
	} else {
		raw := s.configValueDirect2(ctx, "traffic_default_monthly_bytes")
		if raw != nil {
			if n, perr := strconv.ParseInt(strings.TrimSpace(*raw), 10, 64); perr == nil {
				quotaVal = &n
			}
		}
	}
	if quotaVal == nil {
		return false
	}
	anchor := 1
	if sub, serr := s.activeSubscription(ctx, nil, effectiveID, 0); serr == nil && sub != nil && sub.StartDate != nil {
		anchor = sub.StartDate.Day()
	}
	start, end := periodBoundsBiz(anchor, now)
	var relay, local int64
	if err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(SUM(relay_bytes), 0), COALESCE(SUM(local_bytes), 0)
		FROM user_traffic_usage_daily
		WHERE user_id = $1 AND day >= $2 AND day < $3`,
		effectiveID, start.Format("2006-01-02"), end.Format("2006-01-02")).Scan(&relay, &local); err != nil {
		s.log.Error("traffic usage read failed, treating as exhausted", "error", err)
		return true
	}
	gross := relay + local
	var credit int64
	if err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(SUM(bytes_credited), 0)
		FROM user_traffic_exchange_logs
		WHERE user_id = $1 AND period_start = $2`,
		effectiveID, start.Format("2006-01-02")).Scan(&credit); err != nil {
		s.log.Error("traffic credit read failed, treating as exhausted", "error", err)
		return true
	}
	used := gross
	if credit < gross {
		used = gross - credit
	} else {
		used = 0
	}
	return used >= *quotaVal
}

func (s *Server) configValueDirect2(ctx context.Context, key string) *string {
	v, err := s.configValueDirect(ctx, s.pool, key)
	if err != nil {
		return nil
	}
	return v
}

// danmuCheckAccess 对齐 danmu_api.check_access。
func (s *Server) danmuCheckAccess(ctx context.Context, ownerID int64) (bool, string) {
	effectiveID := s.effectiveUserIDByID(ctx, ownerID)
	realmID := s.scopedRealmID(ctx, nil)
	hasPlan, err := s.hasActiveSubscription(ctx, nil, effectiveID, realmID)
	if err != nil {
		return false, "gate_error"
	}
	if !hasPlan {
		teamID, terr := s.playEligibleTeam(ctx, nil, ownerID)
		if terr != nil {
			return false, "gate_error"
		}
		if teamID == 0 {
			return false, "no_active_plan"
		}
	}
	if s.trafficExhausted(ctx, ownerID) {
		return false, "traffic_exhausted"
	}
	return true, ""
}

// ---- 外部弹幕源（LogVar 弹幕 API 聚合） ----

type externalComment struct {
	position float64
	text     string
	mode     int64
	color    int64
}

type externalCacheEntry struct {
	at       time.Time
	ttl      time.Duration
	comments []externalComment
}

var (
	danmuExternalCacheMu sync.Mutex
	danmuExternalCache   = map[int64]externalCacheEntry{}
)

func (s *Server) danmuUpstreamJSON(ctx context.Context, method, target string, body *PyObj) *PyObj {
	timeout := s.danmuExternalTimeout(ctx)
	connect := timeout
	if connect > 3.0 {
		connect = 3.0
	}
	_ = connect
	client := &http.Client{Timeout: time.Duration(timeout * float64(time.Second))}
	var reader *strings.Reader
	if body != nil {
		reader = strings.NewReader(dumpPyJSON(body))
	} else {
		reader = strings.NewReader("")
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		s.log.Warn("danmu upstream request failed", "error", fmt.Sprintf("%T", err))
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil
	}
	raw := make([]byte, 0, 4096)
	buf := make([]byte, 8192)
	for {
		n, rerr := resp.Body.Read(buf)
		raw = append(raw, buf[:n]...)
		if rerr != nil {
			break
		}
		if len(raw) > 32<<20 {
			break
		}
	}
	v, perr := ParsePyJSON(raw)
	if perr != nil {
		return nil
	}
	obj, isObj := v.(*PyObj)
	if !isObj {
		return nil
	}
	return obj
}

type danmuItemInfo struct {
	id            int64
	itemType      string
	name          string
	year          *int64
	filePath      *string
	size          *int64
	durationTicks *int64
	seriesID      *int64
	season        *int64
	episode       *int64
}

func (s *Server) danmuItemByGUIDOrID(ctx context.Context, ref string) *danmuItemInfo {
	row := &danmuItemInfo{}
	scan := func(r pgx.Row) bool {
		return r.Scan(&row.id, &row.itemType, &row.name, &row.year,
			&row.filePath, &row.size, &row.durationTicks, &row.seriesID,
			&row.season, &row.episode) == nil
	}
	cols := `id, item_type, name, production_year, file_path, size,
		duration_ticks, series_id, season_number, episode_number`
	if scan(s.pool.QueryRow(ctx,
		`SELECT `+cols+` FROM emby_items WHERE guid = $1`, ref)) {
		return row
	}
	if n, err := strconv.ParseInt(ref, 10, 64); err == nil {
		row = &danmuItemInfo{}
		if scan(s.pool.QueryRow(ctx,
			`SELECT `+cols+` FROM emby_items WHERE id = $1`, n)) {
			return row
		}
	}
	return nil
}

func (s *Server) danmuCandidateFilenames(ctx context.Context, item *danmuItemInfo) []string {
	out := []string{}
	seen := map[string]bool{}
	add := func(name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	if item.filePath != nil && *item.filePath != "" {
		p := strings.ReplaceAll(*item.filePath, "\\", "/")
		parts := strings.Split(p, "/")
		add(parts[len(parts)-1])
	}
	switch item.itemType {
	case "episode":
		title := item.name
		if item.seriesID != nil {
			if sn := s.usernameOfItem(ctx, *item.seriesID); sn != "" {
				title = sn
			}
		}
		if item.season != nil && item.episode != nil {
			add(fmt.Sprintf("%s S%02dE%02d.mp4", title, *item.season, *item.episode))
		} else if title != "" {
			add(title + ".mp4")
		}
	case "movie":
		if item.name != "" && item.year != nil {
			add(fmt.Sprintf("%s %d.mp4", item.name, *item.year))
		} else if item.name != "" {
			add(item.name + ".mp4")
		}
	}
	return out
}

func (s *Server) usernameOfItem(ctx context.Context, itemID int64) string {
	var name *string
	if err := s.pool.QueryRow(ctx,
		`SELECT name FROM emby_items WHERE id = $1`, itemID).Scan(&name); err != nil {
		s.log.Warn("item name read failed", "item_id", itemID, "error", err)
	}
	return strPtrVal(name)
}

func (s *Server) danmuMatchEpisode(ctx context.Context, base string, item *danmuItemInfo, fileName string) (*int64, float64, bool) {
	body := newPyObj()
	body.Set("fileName", fileName)
	body.Set("fileHash", "")
	body.Set("fileSize", int64PtrVal(item.size))
	durationSec := int64(0)
	if item.durationTicks != nil {
		durationSec = *item.durationTicks / 10_000_000
	}
	body.Set("videoDuration", durationSec)
	body.Set("matchMode", "fileNameOnly")
	data := s.danmuUpstreamJSON(ctx, http.MethodPost, base+"/api/v2/match", body)
	if data == nil {
		return nil, 0, true
	}
	success, _ := data.Get("success")
	isMatched, _ := data.Get("isMatched")
	succBool, _ := success.(bool)
	matchBool, _ := isMatched.(bool)
	matchesVal, _ := data.Get("matches")
	matches, isArr := matchesVal.([]any)
	if !succBool || !matchBool || !isArr || len(matches) == 0 {
		return nil, 0, false
	}
	first, isObj := matches[0].(*PyObj)
	if !isObj {
		return nil, 0, false
	}
	epVal, has := first.Get("episodeId")
	if !has {
		return nil, 0, false
	}
	epID, okConv := pyIntOfOK(epVal)
	if !okConv {
		return nil, 0, false
	}
	shift := 0.0
	if sv, has := first.Get("shift"); has && sv != nil {
		if f, ferr := pyFloatOfAny(sv); ferr == nil {
			shift = f
		}
	}
	return &epID, shift, false
}

func (s *Server) danmuFetchComments(ctx context.Context, base string, episodeID int64, shift float64) []externalComment {
	data := s.danmuUpstreamJSON(ctx, http.MethodGet,
		fmt.Sprintf("%s/api/v2/comment/%d", base, episodeID), nil)
	if data == nil {
		return nil
	}
	commentsVal, _ := data.Get("comments")
	arr, isArr := commentsVal.([]any)
	if !isArr {
		return nil
	}
	out := []externalComment{}
	for _, entry := range arr {
		obj, isObj := entry.(*PyObj)
		if !isObj {
			continue
		}
		text := ""
		if mv, has := obj.Get("m"); has {
			text = strings.TrimSpace(pyStrOfAny(mv))
		}
		if text == "" {
			continue
		}
		var position float64
		posOK := false
		if pv, has := obj.Get("p"); has {
			if ps, isStr := pv.(string); isStr {
				first := strings.Split(ps, ",")[0]
				if f, ferr := strconv.ParseFloat(strings.TrimSpace(first), 64); ferr == nil {
					position, posOK = f, true
				}
			}
		}
		if !posOK {
			if tv, has := obj.Get("t"); has {
				if f, ferr := pyFloatOfAny(tv); ferr == nil {
					position, posOK = f, true
				}
			}
		}
		if !posOK {
			continue
		}
		mode := int64(1)
		color := int64(16777215)
		if pv, has := obj.Get("p"); has {
			if ps, isStr := pv.(string); isStr {
				parts := strings.Split(ps, ",")
				if len(parts) >= 3 {
					if n, perr := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64); perr == nil {
						mode = n
					}
					if n, perr := strconv.ParseInt(strings.TrimSpace(parts[2]), 10, 64); perr == nil {
						color = n
					}
				}
			}
		}
		if color < 0 || color > 16777215 {
			color = 16777215
		}
		pos := position + shift
		if pos < 0 {
			pos = 0
		}
		out = append(out, externalComment{position: pos, text: text, mode: mode, color: color})
		if len(out) >= 30000 {
			break
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].position < out[j].position })
	return out
}

func (s *Server) fetchExternalDanmaku(ctx context.Context, item *danmuItemInfo) []externalComment {
	if !s.danmuExternalEnabled(ctx) {
		return nil
	}
	base := s.danmuExternalURL(ctx)
	if base == "" {
		return nil
	}
	if item.itemType != "movie" && item.itemType != "episode" {
		return nil
	}
	danmuExternalCacheMu.Lock()
	if entry, hit := danmuExternalCache[item.id]; hit &&
		time.Since(entry.at) < entry.ttl {
		comments := entry.comments
		danmuExternalCacheMu.Unlock()
		return comments
	}
	danmuExternalCacheMu.Unlock()
	putCache := func(comments []externalComment, ttl time.Duration) {
		danmuExternalCacheMu.Lock()
		if len(danmuExternalCache) >= 512 {
			danmuExternalCache = map[int64]externalCacheEntry{}
		}
		danmuExternalCache[item.id] = externalCacheEntry{
			at: time.Now(), ttl: ttl, comments: comments}
		danmuExternalCacheMu.Unlock()
	}
	for _, fileName := range s.danmuCandidateFilenames(ctx, item) {
		epID, shift, failed := s.danmuMatchEpisode(ctx, base, item, fileName)
		if epID == nil {
			if failed {
				putCache(nil, 60*time.Second)
			} else {
				putCache(nil, 300*time.Second)
			}
			return nil
		}
		comments := s.danmuFetchComments(ctx, base, *epID, shift)
		if comments == nil {
			putCache(nil, 60*time.Second)
			return nil
		}
		putCache(comments, 600*time.Second)
		return comments
	}
	putCache(nil, 300*time.Second)
	return nil
}

const danmuEmptyXML = `<?xml version="1.0" encoding="utf-8"?><i></i>`

func formatDanmuPosition(pos float64) string {
	text := strconv.FormatFloat(pos, 'f', 3, 64)
	text = strings.TrimRight(text, "0")
	text = strings.TrimRight(text, ".")
	if text == "" || text == "-0" {
		return "0"
	}
	return text
}

func xmlEscapeText(text string) string {
	r := strings.NewReplacer(
		"&", "&amp;", "<", "&lt;", ">", "&gt;")
	return r.Replace(text)
}

func (s *Server) renderItemDanmakuXML(ctx context.Context, item *danmuItemInfo, ownerID int64) string {
	type entry struct {
		position float64
		text     string
		mode     int64
		color    int64
	}
	entries := []entry{}
	rows, err := s.pool.Query(ctx, `
		SELECT position_seconds, text FROM danmaku_comments
		WHERE item_id = $1 AND position_seconds >= 0
		  AND position_seconds <= 604800
		ORDER BY position_seconds ASC, id ASC LIMIT 5000`, item.id)
	if err == nil {
		for rows.Next() {
			var pos float64
			var text string
			if err := rows.Scan(&pos, &text); err == nil {
				entries = append(entries, entry{position: pos, text: text, mode: 1, color: 16777215})
			}
		}
		rows.Close()
	}
	for _, c := range s.fetchExternalDanmaku(ctx, item) {
		entries = append(entries, entry{position: c.position, text: c.text, mode: c.mode, color: c.color})
	}
	if len(entries) == 0 {
		return danmuEmptyXML
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].position < entries[j].position })
	var sb strings.Builder
	sb.WriteString(`<?xml version="1.0" encoding="utf-8"?><i>`)
	for i, e := range entries {
		fmt.Fprintf(&sb, `<d p="%s,%d,25,%d,0,0,danmu,%d">%s</d>`,
			formatDanmuPosition(e.position), e.mode, e.color, i,
			xmlEscapeText(e.text))
	}
	sb.WriteString("</i>")
	return sb.String()
}

// ---- danmu 用户侧端点 ----

func (s *Server) danmuRequireViewGrant(ctx context.Context, user *webUser) bool {
	grant, err := s.viewGrant(ctx, nil, user.ID, 0)
	return err == nil && grant
}

func (s *Server) hUserDanmuTokenGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	ctx := r.Context()
	if !s.danmuRequireViewGrant(ctx, user) {
		writeDetail(w, http.StatusForbidden, "开通订阅后即可查看弹幕线路与连接地址")
		return
	}
	writeJSON(w, http.StatusOK, danmuTokenStatus(s.danmuValidTokenRow(ctx, user.ID)))
}

func (s *Server) hUserDanmuTokenPost(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	ctx := r.Context()
	if !s.danmuRequireViewGrant(ctx, user) {
		writeDetail(w, http.StatusForbidden, "开通订阅后即可查看弹幕线路与连接地址")
		return
	}
	before := s.danmuValidTokenRow(ctx, user.ID)
	s.danmuGenerateToken(ctx, user.ID)
	after := danmuTokenStatus(s.danmuValidTokenRow(ctx, user.ID))
	after.Set("created", before == nil)
	writeJSON(w, http.StatusOK, after)
}

func (s *Server) hUserDanmuTokenDelete(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	ctx := r.Context()
	_, _ = s.pool.Exec(ctx,
		`DELETE FROM danmu_api_tokens WHERE user_id = $1`, user.ID)
	out := newPyObj()
	out.Set("exists", false)
	out.Set("expires_at", nil)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hUserDanmuLines(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	ctx := r.Context()
	if !s.danmuRequireViewGrant(ctx, user) {
		writeDetail(w, http.StatusForbidden, "开通订阅后即可查看弹幕线路与连接地址")
		return
	}
	lines := []any{}
	for _, l := range s.danmuGetLines(ctx) {
		lines = append(lines, l.toPyObj())
	}
	out := newPyObj()
	out.Set("lines", lines)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hUserDanmuAddress(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	lineID := r.URL.Query().Get("line")
	if lineID == "" {
		validationError(w, "missing", []any{"query", "line"},
			"Field required", nil, "")
		return
	}
	ctx := r.Context()
	if !s.danmuRequireViewGrant(ctx, user) {
		writeDetail(w, http.StatusForbidden, "开通订阅后即可查看弹幕线路与连接地址")
		return
	}
	address, line, state := s.danmuBuildAddress(ctx, user.ID, lineID)
	switch state {
	case "missing":
		writeDetail(w, http.StatusNotFound, "线路不存在")
		return
	case "disabled":
		writeDetail(w, http.StatusConflict, "该线路已暂停服务")
		return
	case "no_token":
		writeDetail(w, http.StatusConflict, "尚未生成弹幕 Token")
		return
	}
	out := newPyObj()
	out.Set("line", line.toPyObj())
	out.Set("address", address)
	writeJSON(w, http.StatusOK, out)
}

// ---- danmu 公开下发面 ----

func (s *Server) hDanmuPublicServe(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	tokenValue := params["token"]
	itemRef := params["item_ref"]
	if itemRef == "" {
		itemRef = r.URL.Query().Get("id")
	}
	row := s.danmuFindTokenRow(ctx, tokenValue)
	if row == nil {
		writeDetail(w, http.StatusNotFound, "弹幕 Token 不存在或已失效")
		return
	}
	allowed, _ := s.danmuCheckAccess(ctx, row.userID)
	writeXML := func(body string) {
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	}
	if !allowed || itemRef == "" {
		writeXML(danmuEmptyXML)
		return
	}
	item := s.danmuItemByGUIDOrID(ctx, itemRef)
	if item == nil {
		writeXML(danmuEmptyXML)
		return
	}
	writeXML(s.renderItemDanmakuXML(ctx, item, row.userID))
}

// ---- danmu 管理面 ----

func (s *Server) danmuConfigPayload(ctx context.Context) *PyObj {
	lines := []any{}
	for _, l := range s.danmuGetLines(ctx) {
		lines = append(lines, l.toPyObj())
	}
	externalURL := s.danmuExternalURL(ctx)
	out := newPyObj()
	out.Set("lines", lines)
	out.Set("external_enabled", s.danmuExternalEnabled(ctx))
	if externalURL != "" {
		out.Set("external_url", "******")
	} else {
		out.Set("external_url", "")
	}
	out.Set("external_url_set", externalURL != "")
	return out
}

func (s *Server) hAdminDanmuConfigGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	writeJSON(w, http.StatusOK, s.danmuConfigPayload(r.Context()))
}

func (s *Server) hAdminDanmuConfigPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	linesRaw, hasLines := body.Get("lines")
	if !hasLines || linesRaw == nil {
		// pydantic missing 的 input 是整个 body 对象。
		validationError(w, "missing", []any{"body", "lines"},
			"Field required", body, "")
		return
	}
	linesArr, isArr := linesRaw.([]any)
	if !isArr {
		validationError(w, "list_type", []any{"body", "lines"},
			"Input should be a valid list", linesRaw, "")
		return
	}
	// 逐条按 DanmuLineIn 模型校验必填字符串字段。
	lineObjs := []any{}
	for i, entry := range linesArr {
		obj, isObj := entry.(*PyObj)
		if !isObj {
			validationError(w, "dict_type", []any{"body", "lines", int64(i)},
				"Input should be a valid dictionary", entry, "")
			return
		}
		norm := newPyObj()
		for _, key := range []string{"id", "name", "host"} {
			v, has := obj.Get(key)
			if !has || v == nil {
				validationError(w, "missing", []any{"body", "lines", int64(i), key},
					"Field required", nil, "")
				return
			}
			sv, isStr := v.(string)
			if !isStr {
				validationError(w, "string_type", []any{"body", "lines", int64(i), key},
					"Input should be a valid string", v, "")
				return
			}
			norm.Set(key, sv)
		}
		if v, has := obj.Get("note"); has && v != nil {
			if sv, isStr := v.(string); isStr {
				norm.Set("note", sv)
			} else {
				norm.Set("note", "")
			}
		} else {
			norm.Set("note", "")
		}
		if v, has := obj.Get("enabled"); has && v != nil {
			if bv, isBool := v.(bool); isBool {
				norm.Set("enabled", bv)
			} else {
				norm.Set("enabled", true)
			}
		} else {
			norm.Set("enabled", true)
		}
		lineObjs = append(lineObjs, norm)
	}
	validated, verr := validateDanmuLines(lineObjs)
	if verr != nil {
		writeDetail(w, http.StatusBadRequest, verr.Error())
		return
	}
	var externalEnabled *bool
	if v, has := body.Get("external_enabled"); has && v != nil {
		if bv, isBool := v.(bool); isBool {
			externalEnabled = &bv
		}
	}
	var externalURL *string
	if v, has := body.Get("external_url"); has && v != nil {
		if sv, isStr := v.(string); isStr {
			externalURL = &sv
		}
	}
	if externalURL != nil && *externalURL != "******" {
		cleaned, uerr := validateExternalURL(*externalURL)
		if uerr != nil {
			writeDetail(w, http.StatusBadRequest, uerr.Error())
			return
		}
		externalURL = &cleaned
	}
	linesJSONArr := []any{}
	for _, l := range validated {
		linesJSONArr = append(linesJSONArr, l.toPyObj())
	}
	values := []bizcfg.KeyValue{
		{Key: "danmu_api_lines", Value: dumpPyJSON(linesJSONArr)},
	}
	if externalEnabled != nil {
		values = append(values, bizcfg.KeyValue{
			Key: "danmu_api_external_enabled", Value: *externalEnabled})
	}
	if externalURL != nil && *externalURL != "******" {
		values = append(values, bizcfg.KeyValue{
			Key: "danmu_api_external_url", Value: *externalURL})
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_danmu_config_put_tx_begin_failed", "保存失败")
		return
	}
	defer tx.Rollback(ctx)
	_, serr := s.cfg.SaveConfig(ctx, tx, "danmu_api", values, map[string]string{
		"danmu_api_lines":            "弹幕 API 线路表（JSON 数组）",
		"danmu_api_external_enabled": "弹幕 API 外部弹幕源开关",
		"danmu_api_external_url":     "弹幕 API 外部弹幕源地址（LogVar 弹幕 API base）",
	})
	if serr != nil {
		var ve *bizcfg.ValueError
		if errors.As(serr, &ve) {
			writeDetail(w, http.StatusBadRequest, ve.Msg)
			return
		}
		writeCodedError(w, http.StatusInternalServerError, "admin_danmu_config_put_save_config_failed", "保存失败")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_danmu_config_put_tx_commit_failed", "保存失败")
		return
	}
	s.cfg.Invalidate()
	payload := s.danmuConfigPayload(ctx)
	details := newPyObj()
	lineFacts := []any{}
	for _, l := range validated {
		fact := newPyObj()
		fact.Set("id", l.id)
		fact.Set("host", l.host)
		lineFacts = append(lineFacts, fact)
	}
	details.Set("lines", lineFacts)
	if externalEnabled != nil {
		ev, _ := payload.Get("external_enabled")
		details.Set("external_enabled", ev)
	}
	if externalURL != nil {
		host := "(未配置）"
		if *externalURL != "" {
			if u, perr := neturl.Parse(*externalURL); perr == nil && u.Host != "" {
				host = u.Host
			}
		}
		details.Set("external_url_host", host)
	}
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "danmu_api_update_lines",
		strPtr("system"), nil, details, strPtr(clientIP(r)))
	writeJSON(w, http.StatusOK, payload)
}

// ---- 安装应用页（api/install_app.py） ----

const installAppServerAddress = "https://cdn.aetrix.love"

type installPlatform struct {
	key       string
	label     string
	devices   string
	store     string
	configKey string
}

var installPlatforms = []installPlatform{
	{"ios", "iOS", "iPhone / iPad", "App Store", "install_app_ios_url"},
	{"android", "Android", "手机 / 平板", "Google Play", "install_app_android_url"},
	{"android_tv", "Android TV", "电视 / 电视盒子", "Google Play", "install_app_android_tv_url"},
	{"apple_tv", "Apple TV", "Apple TV 盒子", "App Store", "install_app_apple_tv_url"},
	{"windows", "Windows", "Windows 电脑", "Emby 官网", "install_app_windows_url"},
	{"macos", "macOS", "Mac 电脑", "Emby 官网", "install_app_macos_url"},
}

func (s *Server) installAppURLs(ctx context.Context) map[string]string {
	keys := []string{}
	for _, p := range installPlatforms {
		keys = append(keys, p.configKey)
	}
	defaults := map[string]string{}
	for _, k := range keys {
		defaults[k] = ""
	}
	return s.cfg.ReadValues(ctx, nil, keys, defaults)
}

func (s *Server) hUserInstallApp(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	ctx := r.Context()
	urls := s.installAppURLs(ctx)
	out := newPyObj()
	if grant, err := s.viewGrant(ctx, nil, user.ID, 0); err == nil && grant {
		out.Set("server_address", installAppServerAddress)
	}
	platforms := []any{}
	for _, p := range installPlatforms {
		u := urls[p.configKey]
		if u == "" {
			continue
		}
		item := newPyObj()
		item.Set("key", p.key)
		item.Set("label", p.label)
		item.Set("devices", p.devices)
		item.Set("store", p.store)
		item.Set("url", u)
		platforms = append(platforms, item)
	}
	out.Set("platforms", platforms)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) installAppAdminPayload(ctx context.Context) *PyObj {
	urls := s.installAppURLs(ctx)
	configured := map[string]bool{}
	rows, err := s.pool.Query(ctx,
		`SELECT key FROM system_configs WHERE key = ANY($1)`,
		[]string{"install_app_ios_url", "install_app_android_url",
			"install_app_android_tv_url", "install_app_apple_tv_url",
			"install_app_windows_url", "install_app_macos_url"})
	if err == nil {
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err == nil {
				configured[k] = true
			}
		}
		rows.Close()
	}
	platforms := []any{}
	for _, p := range installPlatforms {
		item := newPyObj()
		item.Set("key", p.key)
		item.Set("label", p.label)
		item.Set("devices", p.devices)
		item.Set("url", urls[p.configKey])
		item.Set("configured", configured[p.configKey])
		platforms = append(platforms, item)
	}
	out := newPyObj()
	out.Set("platforms", platforms)
	return out
}

func (s *Server) hAdminInstallAppGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, herr := s.currentAdmin(r.Context(), r); herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	writeJSON(w, http.StatusOK, s.installAppAdminPayload(r.Context()))
}

func validateInstallURL(key, value string) (string, error) {
	u := strings.TrimSpace(value)
	if u == "" {
		return "", nil
	}
	parsed, err := neturl.Parse(u)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", fmt.Errorf("%s 的下载链接必须是 http(s) 链接", key)
	}
	return u, nil
}

func (s *Server) hAdminInstallAppPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, herr := s.currentAdmin(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.status, herr.detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	urlsObj := newPyObj()
	if v, has := body.Get("urls"); has && v != nil {
		if o, isObj := v.(*PyObj); isObj {
			urlsObj = o
		} else {
			validationError(w, "dict_type", []any{"body", "urls"},
				"Input should be a valid dictionary", v, "")
			return
		}
	}
	byKey := map[string]installPlatform{}
	for _, p := range installPlatforms {
		byKey[p.key] = p
	}
	values := []bizcfg.KeyValue{}
	descriptions := map[string]string{}
	for _, key := range urlsObj.Keys {
		platform, known := byKey[key]
		if !known {
			writeDetail(w, http.StatusBadRequest, "未知平台："+key)
			return
		}
		rawVal, _ := urlsObj.Get(key)
		raw := ""
		if rawVal != nil {
			if sv, isStr := rawVal.(string); isStr {
				raw = sv
			}
		}
		cleaned, verr := validateInstallURL(key, raw)
		if verr != nil {
			writeDetail(w, http.StatusBadRequest, verr.Error())
			return
		}
		values = append(values, bizcfg.KeyValue{Key: platform.configKey, Value: cleaned})
		descriptions[platform.configKey] = fmt.Sprintf("安装应用页 · %s 客户端下载链接", platform.label)
	}
	saved := []string{}
	if len(values) > 0 {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			writeCodedError(w, http.StatusInternalServerError, "admin_install_app_put_tx_begin_failed", "保存失败")
			return
		}
		defer tx.Rollback(ctx)
		savedList, serr := s.cfg.SaveConfig(ctx, tx, "install_app", values, descriptions)
		if serr != nil {
			var ve *bizcfg.ValueError
			if errors.As(serr, &ve) {
				writeDetail(w, http.StatusBadRequest, ve.Msg)
				return
			}
			writeCodedError(w, http.StatusInternalServerError, "admin_install_app_put_save_config_failed", "保存失败")
			return
		}
		saved = savedList
		if err := tx.Commit(ctx); err != nil {
			writeCodedError(w, http.StatusInternalServerError, "admin_install_app_put_tx_commit_failed", "保存失败")
			return
		}
		s.cfg.Invalidate()
	}
	payload := s.installAppAdminPayload(ctx)
	details := newPyObj()
	savedArr := []any{}
	for _, k := range saved {
		savedArr = append(savedArr, k)
	}
	details.Set("keys", savedArr)
	s.core.Audit.Write(ctx, s.pool, &admin.ID, "install_app_update_config",
		strPtr("system"), nil, details, strPtr(clientIP(r)))
	writeJSON(w, http.StatusOK, payload)
}

// ---- 首次运行向导（api/setup.py） ----

func (s *Server) setupCompleted(ctx context.Context) bool {
	v := s.cfg.GetString(ctx, "setup_completed", "")
	if strings.ToLower(strings.TrimSpace(v)) == "true" {
		return true
	}
	var exists bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM web_users WHERE is_staff IS TRUE)`).Scan(&exists)
	if err != nil || !exists {
		return false
	}
	// 自愈写旗。
	_, _ = s.cfg.WriteValuesDesc(ctx, nil,
		map[string]string{"setup_completed": "true"},
		map[string]string{"setup_completed": "首次运行向导是否已完成（True 后初始化入口永久关闭）"})
	return true
}

func setupBootstrapMode() string {
	if strings.TrimSpace(os.Getenv("SETUP_BOOTSTRAP_TOKEN")) != "" {
		return "token"
	}
	return "code"
}

func setupCodeFilePath() string {
	if v := os.Getenv("AETRIX_SETUP_CODE_FILE"); v != "" {
		return v
	}
	return "/data/setup_code.txt"
}

var (
	setupCodeMu    sync.Mutex
	setupCodeValue string
)

func getOrCreateSetupCode() string {
	setupCodeMu.Lock()
	defer setupCodeMu.Unlock()
	if setupCodeValue != "" {
		return setupCodeValue
	}
	path := setupCodeFilePath()
	if raw, err := os.ReadFile(path); err == nil {
		if v := strings.TrimSpace(string(raw)); v != "" {
			setupCodeValue = v
			return v
		}
	}
	raw := make([]byte, 18)
	_, _ = rand.Read(raw)
	code := base64URLEncode(raw)
	if f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err == nil {
		_, _ = f.WriteString(code)
		_ = f.Close()
	} else if raw2, rerr := os.ReadFile(path); rerr == nil {
		if v := strings.TrimSpace(string(raw2)); v != "" {
			setupCodeValue = v
			return v
		}
	}
	setupCodeValue = code
	return code
}

func base64URLEncode(raw []byte) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	var sb strings.Builder
	for i := 0; i < len(raw); i += 3 {
		var n uint32
		remain := len(raw) - i
		n = uint32(raw[i]) << 16
		if remain > 1 {
			n |= uint32(raw[i+1]) << 8
		}
		if remain > 2 {
			n |= uint32(raw[i+2])
		}
		sb.WriteByte(alphabet[(n>>18)&63])
		sb.WriteByte(alphabet[(n>>12)&63])
		if remain > 1 {
			sb.WriteByte(alphabet[(n>>6)&63])
		}
		if remain > 2 {
			sb.WriteByte(alphabet[n&63])
		}
	}
	return sb.String()
}

func discardSetupCode() {
	setupCodeMu.Lock()
	setupCodeValue = ""
	setupCodeMu.Unlock()
	_ = os.Remove(setupCodeFilePath())
}

func (s *Server) hAdminSetupStatus(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	completed := s.setupCompleted(ctx)
	mode := setupBootstrapMode()
	if !completed && mode == "code" {
		getOrCreateSetupCode()
	}
	out := newPyObj()
	out.Set("setup_completed", completed)
	out.Set("bootstrap_mode", mode)
	writeJSON(w, http.StatusOK, out)
}

var usernameReBiz = regexp.MustCompile(`^[a-zA-Z0-9_]{3,32}$`)

func validateUsernameBiz(username string) error {
	u := strings.TrimSpace(username)
	if !usernameReBiz.MatchString(u) {
		return fmt.Errorf("用户名不合法：%s（只允许字母 / 数字 / 下划线，长度 3-32，与门户注册一致）",
			pyReprStr(u))
	}
	return nil
}

// checkPasswordStrengthBiz 初始管理员设置密码强度：8–64
// UTF-8 字节，与门户注册/改密/找回确认同一口径（集中校验
// checkPasswordBytes）。原「至少 6 位（与门户注册一致）」
// 已过期：门户注册现为 8–64 字节，文案同步改掉。
func checkPasswordStrengthBiz(pw string) error {
	return checkPasswordBytes(pw)
}

func (s *Server) hAdminSetupPost(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	ip := clientIP(r)
	usernameRaw := ""
	// 先解析 body 拿 username（限流与事件记录都要用 strip 后名）。
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok2 := validateFields(w, body, []fieldSpec{
		strField("username", 1, 32),
		strField("password", 1, 128),
		defStrField("bootstrap_token", "", 0, -1),
	})
	if !ok2 {
		return
	}
	usernameRaw = strFieldVal(fields, "username")
	pw := strFieldVal(fields, "password")
	provided := strFieldVal(fields, "bootstrap_token")
	username := strings.TrimSpace(usernameRaw)
	recordFail := func(detail string) {
		s.recordEvent(ctx, loginEvent{
			Username: username, IP: ip, Success: false,
			Reason: "admin_setup_failed", Detail: detail,
		})
	}
	if allowed, retry := s.limiter.Check("admin_setup:"+ip, 8, 60); !allowed {
		recordFail(fmt.Sprintf("尝试过于频繁，已限流（%ds）", retry))
		writeDetail(w, http.StatusTooManyRequests, "尝试过于频繁，请稍后再试")
		return
	}
	mode := setupBootstrapMode()
	if mode == "token" {
		expected := os.Getenv("SETUP_BOOTSTRAP_TOKEN")
		if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(provided)), []byte(expected)) != 1 {
			recordFail("bootstrap token 缺失或错误")
			writeDetail(w, http.StatusForbidden, "初始化需要部署者凭据（bootstrap token）")
			return
		}
	} else {
		expected := getOrCreateSetupCode()
		if subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) != 1 {
			recordFail("初始化码缺失或错误")
			writeDetail(w, http.StatusForbidden, "初始化需要初始化码（见服务器日志或 /data/setup_code.txt）")
			return
		}
	}
	// PG 会话级咨询锁内做完成判定与建号。
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_setup_post_pool_acquire_failed", "初始化失败")
		return
	}
	defer conn.Release()
	lockKey := setupAdvisoryKey()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, lockKey); err != nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_setup_post_advisory_lock_failed", "初始化失败")
		return
	}
	defer conn.Exec(ctx, `SELECT pg_advisory_unlock($1)`, lockKey)
	if s.setupCompleted(ctx) {
		recordFail("初始化已完成，入口已关闭")
		writeDetail(w, http.StatusForbidden, "初始化已完成：向导入口已永久关闭")
		return
	}
	if err := validateUsernameBiz(username); err != nil {
		writeDetail(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := checkPasswordStrengthBiz(pw); err != nil {
		writeDetail(w, http.StatusBadRequest, err.Error())
		return
	}
	user, created, aerr := s.upsertAdminAccount(ctx, username, pw)
	if aerr != nil {
		writeDetail(w, http.StatusBadRequest, aerr.Error())
		return
	}
	_, _ = s.cfg.WriteValuesDesc(ctx, nil,
		map[string]string{"setup_completed": "true"},
		map[string]string{"setup_completed": "首次运行向导是否已完成（True 后初始化入口永久关闭）"})
	discardSetupCode()
	detail := "首次运行向导（账号已存在，已升级为管理员）"
	if created {
		detail = "首次运行向导创建第一个管理员"
	}
	s.recordEvent(ctx, loginEvent{
		UserID: &user.ID, Username: username, IP: ip, Success: true,
		Reason: "admin_setup", Detail: detail,
	})
	out := newPyObj()
	out.Set("ok", true)
	out.Set("username", username)
	out.Set("setup_completed", true)
	writeJSON(w, http.StatusOK, out)
}

func setupAdvisoryKey() int64 {
	sum := sha256.Sum256([]byte("aetrix-setup-first-admin"))
	var v int64
	for i := 0; i < 8; i++ {
		v = v<<8 | int64(sum[i])
	}
	return v
}

// upsertAdminAccount 对齐 admin_accounts.upsert_admin（setup 形态：
// password 必给）。返回 (user, created, err)。
func (s *Server) upsertAdminAccount(ctx context.Context, username, pw string) (*webUser, bool, error) {
	if err := checkPasswordStrengthBiz(pw); err != nil {
		return nil, false, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback(ctx)
	existing, ferr := s.fullUserByUsername(ctx, username)
	if ferr != nil {
		// L-082：fullUserByUsername 经 scanFullUser 把 pgx.ErrNoRows
		// 原样返回；“用户不存在”不是错误，应落入下面的建号分支。
		// 此前这里直接返回错误，全新用户名建首个管理员恒 400
		// "no rows in result set"，建号分支是死代码。
		if !errors.Is(ferr, pgx.ErrNoRows) {
			return nil, false, ferr
		}
		existing = nil
	}
	now := webauth.NowWall()
	if existing == nil {
		conflictID, cerr := s.usernameConflict(ctx, tx, username, nil)
		if cerr != nil {
			return nil, false, cerr
		}
		if conflictID != 0 {
			return nil, false, errors.New("用户名已被占用：与已有账号仅大小写不同，或与已有接线用户名冲突")
		}
		hash, herr := webauth.HashPassword(pw)
		if herr != nil {
			return nil, false, herr
		}
		publicID, perr := s.newPublicID(ctx, tx)
		if perr != nil {
			return nil, false, perr
		}
		var newID int64
		err := tx.QueryRow(ctx, `
			INSERT INTO web_users
			  (username, password_hash, is_staff, is_active, public_id,
			   admin_role, register_channel, token_version, created_at)
			VALUES ($1, $2, true, true, $3, 'super', 'admin', 0, $4)
			RETURNING id`,
			username, hash, publicID, now).Scan(&newID)
		if err != nil {
			return nil, false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, false, err
		}
		return &webUser{ID: newID, Username: username}, true, nil
	}
	hash, herr := webauth.HashPassword(pw)
	if herr != nil {
		return nil, false, herr
	}
	if _, err := tx.Exec(ctx, `
		UPDATE web_users SET is_staff = true, is_active = true,
		  admin_role = 'super', password_hash = $1,
		  token_version = token_version + 1
		WHERE id = $2`, hash, existing.ID); err != nil {
		return nil, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, false, err
	}
	return &webUser{ID: existing.ID, Username: existing.Username}, false, nil
}
