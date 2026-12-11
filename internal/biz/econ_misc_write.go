package biz

import (
	"context"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
)

// 本文件是第 6 步 S7 的杂项写面：追剧订阅（series_follow 的
// subscribe / unsubscribe / follow_status 与管理端 cancel）。
// 转存判定（provider / ready 副本 / 绑定）按 transfer_variant
// 的 Python 口径在 biz 侧自备小实现（proto 包不可跨用）。

func seriesFollowEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("SERIES_FOLLOW_ENABLED")))
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

type followRow struct {
	ID           int64
	UserID       int64
	SeriesItemID int64
	Status       string
	CreatedAt    *time.Time
}

const followCols = `id, user_id, series_item_id, status, created_at`

func scanFollow(row interface{ Scan(...any) error }) (*followRow, error) {
	f := &followRow{}
	var status *string
	err := row.Scan(&f.ID, &f.UserID, &f.SeriesItemID, &status, &f.CreatedAt)
	if status != nil {
		f.Status = *status
	}
	return f, err
}

func (s *Server) followByUserSeries(ctx context.Context, q bizcfg.Querier,
	userID, seriesID int64) (*followRow, error) {
	f, err := scanFollow(q.QueryRow(ctx,
		`SELECT `+followCols+` FROM emby_series_follows
		 WHERE user_id = $1 AND series_item_id = $2`, userID, seriesID))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return f, nil
}

// followSubscribe 对齐 series_follow.subscribe（自提交口径，
// 这里由调用方在单语句下直接落库）。
func (s *Server) followSubscribe(ctx context.Context, userID, seriesID int64) (bool, string, *int64, error) {
	var itemType *string
	var mergedInto *int64
	err := s.pool.QueryRow(ctx,
		`SELECT item_type, merged_into_id FROM emby_items WHERE id = $1`,
		seriesID).Scan(&itemType, &mergedInto)
	if err == pgx.ErrNoRows {
		return false, "series_not_found", nil, nil
	}
	if err != nil {
		return false, "", nil, err
	}
	if itemType == nil || *itemType != "series" {
		return false, "not_a_series", nil, nil
	}
	if mergedInto != nil {
		return false, "series_merged", nil, nil
	}
	existing, err := s.followByUserSeries(ctx, s.pool, userID, seriesID)
	if err != nil {
		return false, "", nil, err
	}
	now := shanghaiNowNaive()
	if existing != nil {
		if existing.Status == "active" {
			return true, "already_active", &existing.ID, nil
		}
		if _, err := s.pool.Exec(ctx,
			`UPDATE emby_series_follows SET status = 'active',
			 updated_at = $3 WHERE id = $1 AND user_id = $2`,
			existing.ID, userID, now); err != nil {
			return false, "", nil, err
		}
		return true, "resubscribed", &existing.ID, nil
	}
	var id int64
	err = s.pool.QueryRow(ctx,
		`INSERT INTO emby_series_follows
		 (user_id, series_item_id, status, created_at, updated_at)
		 VALUES ($1, $2, 'active', $3, $3) RETURNING id`,
		userID, seriesID, now).Scan(&id)
	if err != nil {
		return false, "", nil, err
	}
	return true, "subscribed", &id, nil
}

// followUnsubscribe 对齐 series_follow.unsubscribe。
func (s *Server) followUnsubscribe(ctx context.Context, userID, seriesID int64) (bool, string, *int64, error) {
	existing, err := s.followByUserSeries(ctx, s.pool, userID, seriesID)
	if err != nil {
		return false, "", nil, err
	}
	if existing == nil {
		return false, "not_subscribed", nil, nil
	}
	if existing.Status != "active" {
		return false, "already_cancelled", &existing.ID, nil
	}
	now := shanghaiNowNaive()
	if _, err := s.pool.Exec(ctx,
		`UPDATE emby_series_follows SET status = 'cancelled',
		 updated_at = $3 WHERE id = $1 AND user_id = $2`,
		existing.ID, userID, now); err != nil {
		return false, "", nil, err
	}
	return false, "cancelled", &existing.ID, nil
}

// ---------- 转存判定小实现（transfer_variant 口径） ----------

func destIsRemovedBiz(variantDriveID *string) bool {
	if variantDriveID == nil {
		return false
	}
	return strings.HasPrefix(*variantDriveID, "quark:") ||
		strings.HasPrefix(*variantDriveID, "pan115:")
}

// newestReadyVariant 对齐 transfer_variant._newest_ready（user scope）。
func (s *Server) newestReadyVariant(ctx context.Context, itemID, userID int64) (bool, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT variant_drive_id FROM emby_transfer_variants
		 WHERE item_id = $1 AND owner_scope = 'user' AND owner_ref = $2
		  AND status = 'ready' ORDER BY id DESC LIMIT 20`,
		itemID, strconv.FormatInt(userID, 10))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var driveID *string
		if err := rows.Scan(&driveID); err != nil {
			return false, err
		}
		if destIsRemovedBiz(driveID) {
			continue
		}
		return true, nil
	}
	return false, rows.Err()
}

type latestJob struct {
	ID          int64
	Status      string
	ErrorKind   *string
	ErrorDetail *string
}

func (s *Server) latestUserJob(ctx context.Context, itemID, userID int64) (*latestJob, error) {
	j := &latestJob{}
	var status *string
	err := s.pool.QueryRow(ctx,
		`SELECT id, status, error_kind, error_detail FROM emby_transfer_jobs
		 WHERE item_id = $1 AND owner_scope = 'user' AND owner_ref = $2
		 ORDER BY id DESC LIMIT 1`,
		itemID, strconv.FormatInt(userID, 10)).Scan(&j.ID, &status,
		&j.ErrorKind, &j.ErrorDetail)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if status != nil {
		j.Status = *status
	}
	return j, nil
}

// itemProviderBiz 对齐 transfer_variant._item_provider。
func (s *Server) itemProviderBiz(ctx context.Context, filePath string) (string, error) {
	path := strings.TrimSpace(filePath)
	if strings.HasPrefix(path, "115:/") {
		return "pan115", nil
	}
	if !strings.HasPrefix(path, "mount://") {
		return "", nil
	}
	rest := strings.TrimPrefix(path, "mount://")
	slash := strings.Index(rest, "/")
	if slash < 0 {
		return "", nil
	}
	mountID, err := strconv.ParseInt(rest[:slash], 10, 64)
	if err != nil {
		return "", nil
	}
	var mountType *string
	err = s.pool.QueryRow(ctx,
		`SELECT mount_type FROM storage_mounts WHERE id = $1`,
		mountID).Scan(&mountType)
	if err == pgx.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if mountType == nil {
		return "", nil
	}
	switch *mountType {
	case "115":
		return "pan115", nil
	case "drive":
		return "drive", nil
	}
	return "", nil
}

func (s *Server) hasActiveDriveBinding(ctx context.Context, userID int64) (bool, error) {
	var exists bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM user_storage_bindings
		 WHERE user_id = $1 AND provider = 'drive' AND status = 'active')`,
		userID).Scan(&exists)
	return exists, err
}

// followStatus 对齐 series_follow.follow_status。
func (s *Server) followStatus(ctx context.Context, userID int64) (*PyObj, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+followCols+` FROM emby_series_follows
		 WHERE user_id = $1 ORDER BY id ASC`, userID)
	if err != nil {
		return nil, err
	}
	follows := []*followRow{}
	for rows.Next() {
		f, err := scanFollow(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		follows = append(follows, f)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := newPyObj()
	followItems := []any{}
	for _, follow := range follows {
		var seriesName *string
		if err := s.pool.QueryRow(ctx,
			`SELECT name FROM emby_items WHERE id = $1`,
			follow.SeriesItemID).Scan(&seriesName); err != nil {
			s.log.Warn("follow series name read failed", "error", err)
		}
		epRows, err := s.pool.Query(ctx,
			`SELECT id, season_number, episode_number, name, date_added,
			  file_path FROM emby_items
			 WHERE item_type = 'episode' AND series_id = $1
			  AND merged_into_id IS NULL AND is_announced IS NOT TRUE
			 ORDER BY season_number ASC NULLS LAST,
			  episode_number ASC NULLS LAST, id ASC`, follow.SeriesItemID)
		if err != nil {
			return nil, err
		}
		type episode struct {
			id        int64
			season    *int64
			number    *int64
			name      *string
			dateAdded *time.Time
			filePath  string
		}
		episodes := []episode{}
		for epRows.Next() {
			var ep episode
			var fp *string
			if err := epRows.Scan(&ep.id, &ep.season, &ep.number, &ep.name,
				&ep.dateAdded, &fp); err != nil {
				epRows.Close()
				return nil, err
			}
			if fp != nil {
				ep.filePath = *fp
			}
			episodes = append(episodes, ep)
		}
		epRows.Close()
		if err := epRows.Err(); err != nil {
			return nil, err
		}
		epItems := []any{}
		for _, ep := range episodes {
			if ep.dateAdded == nil {
				continue
			}
			if follow.CreatedAt != nil && ep.dateAdded.Before(*follow.CreatedAt) {
				continue
			}
			ready, err := s.newestReadyVariant(ctx, ep.id, userID)
			if err != nil {
				return nil, err
			}
			job, err := s.latestUserJob(ctx, ep.id, userID)
			if err != nil {
				return nil, err
			}
			var state string
			var kind, detail, queueReason any
			if ready {
				state = "ready"
			} else if job != nil {
				state = job.Status
				if job.ErrorKind != nil {
					kind = *job.ErrorKind
				}
				d := ""
				if job.ErrorDetail != nil {
					d = *job.ErrorDetail
				}
				detail = truncateRunes(d, 200)
			} else {
				provider, err := s.itemProviderBiz(ctx, ep.filePath)
				if err != nil {
					return nil, err
				}
				switch provider {
				case "pan115":
					queueReason = "unsupported_provider_115"
				case "":
					queueReason = "unknown_provider"
				default:
					bound, err := s.hasActiveDriveBinding(ctx, userID)
					if err != nil {
						return nil, err
					}
					if !bound {
						queueReason = "no_binding"
					} else {
						queueReason = "waiting_next_sweep"
					}
				}
				state = "not_queued"
			}
			eo := newPyObj()
			eo.Set("episode_id", ep.id)
			eo.Set("season_number", intPtrOrNil(ep.season))
			eo.Set("episode_number", intPtrOrNil(ep.number))
			eo.Set("name", strPtrOrNil(ep.name))
			eo.Set("state", state)
			eo.Set("error_kind", kind)
			eo.Set("error_detail", detail)
			eo.Set("queue_reason", queueReason)
			var jobID any
			if job != nil {
				jobID = job.ID
			}
			eo.Set("job_id", jobID)
			epItems = append(epItems, eo)
		}
		fo := newPyObj()
		fo.Set("follow_id", follow.ID)
		fo.Set("series_item_id", follow.SeriesItemID)
		fo.Set("series_name", strPtrOrNil(seriesName))
		fo.Set("status", follow.Status)
		fo.Set("episodes", epItems)
		followItems = append(followItems, fo)
	}
	out.Set("follows", followItems)
	return out, nil
}

// ---------- 用户端点 ----------

func (s *Server) requireSeriesFollowEnabled(w http.ResponseWriter) bool {
	if !seriesFollowEnabled() {
		writeDetail(w, http.StatusNotFound, "追剧订阅未启用")
		return false
	}
	return true
}

// hSeriesFollowsList GET /api/user/series-follows
func (s *Server) hSeriesFollowsList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	if !s.requireSeriesFollowEnabled(w) {
		return
	}
	out, err := s.followStatus(ctx, u.ID)
	if err != nil {
		writeInternalError(w, "series_follows_list_follow_status_failed")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// hSeriesFollowsSubscribe POST /api/user/series-follows
func (s *Server) hSeriesFollowsSubscribe(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	if !s.requireSeriesFollowEnabled(w) {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		{name: "series_item_id", kind: kindInt},
	})
	if !ok {
		return
	}
	seriesID, _ := fields["series_item_id"].(int64)
	if seriesID <= 0 {
		writeFieldErrors(w, []fieldError{{loc: []any{"body", "series_item_id"},
			msg: "Input should be greater than 0", typ: "greater_than"}})
		return
	}
	subscribed, reason, followID, err := s.followSubscribe(ctx, u.ID, seriesID)
	if err != nil {
		writeInternalError(w, "series_follows_subscribe_follow_subscribe_failed")
		return
	}
	if !subscribed {
		if reason == "series_not_found" {
			writeDetail(w, http.StatusNotFound, "剧集不存在")
			return
		}
		writeDetail(w, http.StatusBadRequest, reason)
		return
	}
	out := newPyObj()
	out.Set("subscribed", true)
	out.Set("reason", reason)
	out.Set("follow_id", intPtrOrNil(followID))
	writeJSON(w, http.StatusOK, out)
}

// hSeriesFollowsUnsubscribe DELETE /api/user/series-follows/{series_item_id}
func (s *Server) hSeriesFollowsUnsubscribe(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	if !s.requireSeriesFollowEnabled(w) {
		return
	}
	seriesID, err := strconv.ParseInt(params["series_item_id"], 10, 64)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "追剧订阅未启用")
		return
	}
	subscribed, reason, followID, err := s.followUnsubscribe(ctx, u.ID, seriesID)
	if err != nil {
		writeInternalError(w, "series_follows_unsubscribe_follow_unsubscribe_failed")
		return
	}
	out := newPyObj()
	out.Set("subscribed", subscribed)
	out.Set("reason", reason)
	out.Set("follow_id", intPtrOrNil(followID))
	writeJSON(w, http.StatusOK, out)
}

// hAdminSeriesFollowCancel POST /api/admin/series-follows/{follow_id}/cancel
func (s *Server) hAdminSeriesFollowCancel(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	followID, err := strconv.ParseInt(params["follow_id"], 10, 64)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "订阅记录不存在")
		return
	}
	follow, err := scanFollow(s.pool.QueryRow(ctx,
		`SELECT `+followCols+` FROM emby_series_follows WHERE id = $1`, followID))
	if err != nil || follow == nil {
		writeDetail(w, http.StatusNotFound, "订阅记录不存在")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	if follow.Status != "active" {
		out.Set("reason", "already_cancelled")
		out.Set("follow_id", follow.ID)
		out.Set("status", follow.Status)
		writeJSON(w, http.StatusOK, out)
		return
	}
	_, reason, _, err := s.followUnsubscribe(ctx, follow.UserID, follow.SeriesItemID)
	if err != nil {
		writeInternalError(w, "admin_series_follow_cancel_follow_unsubscribe_failed")
		return
	}
	var seriesName *string
	if err := s.pool.QueryRow(ctx,
		`SELECT name FROM emby_items WHERE id = $1`,
		follow.SeriesItemID).Scan(&seriesName); err != nil {
		s.log.Warn("follow cancel series name read failed", "error", err)
	}
	s.auditSync(ctx, admin.ID, "series_follow_admin_cancel",
		"series_follow", &follow.ID,
		map[string]any{"user_id": follow.UserID,
			"series_item_id": follow.SeriesItemID,
			"series_name":    strPtrVal(seriesName)}, clientIP(r))
	out.Set("reason", reason)
	out.Set("follow_id", follow.ID)
	out.Set("status", "cancelled")
	writeJSON(w, http.StatusOK, out)
}

var _ = pgx.ErrNoRows
