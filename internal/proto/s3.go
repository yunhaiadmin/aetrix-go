// Package proto（本文件）：第 5 步 S3（用户数据小写面，规格 §4/§6.2）。
//
// 端点：A7 用户数据写（收藏/已看/评分/隐藏/偏好）、A3 Policy 写
// （POST /Users/{user_id}/Policy，消除 DV-6）、A6 写面（片段创
// 建/删除/禁用、剧集组选择、库刷新、转码空壳）。
//
// 写面 SQL 走本包自己的 pool：readapi 的 store 按设计只读，不另
// 立第二套鉴权/配置/日志——令牌校验、可见性、SystemConfig 热读、
// clientBaseURL 口径一律经 readapi 导出桥复用。
//
// 逐字复刻的 Python 语义（证据：2026-11-30 晚对运行中 Python
// harness 的实测探针，见规格 §14）：
//   - mark_played / rating 的 Played=true 每次调用 play_count +1
//     （不幂等）；置位类（收藏/取消收藏/取消已看/隐藏/禁用/剧集组
//     选择/片段创建）连发两次终态与单次一致；
//   - 并发同行写：Go 用 INSERT ... ON CONFLICT 原子 upsert（最
//     后写者胜、无 500）；Python 的 ORM 先查后写在并发下可能丢更
//     新或报唯一冲突 500——顺序行为全等，并发行为是刻意改进，
//     见规格 §14 的 DV-13；
//   - 级联查子行走软删钩子（deleted_at IS NULL，MEDIA_SOFT_DELETE
//     开时）；unplayed 级联季+集、hide 级联仅集（探针 F6）。
package proto

import (
	"context"
	"errors"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

// ---- 角色口径（对齐 backend/admin_roles.py，原样抄表） ----

var roleLabels = map[string]string{
	"super":    "超级管理员",
	"operator": "运营",
	"viewer":   "只读审计",
}

var superOnlyPrefixes = []string{
	"/api/admin/admins",
	"/api/admin/economy/settings",
	"/api/admin/economy/wallet/settings",
	"/api/admin/teams/config",
	"/api/admin/playback/policy",
	"/api/admin/capabilities",
	"/api/admin/share-guard",
	"/api/admin/access-guard",
	"/api/admin/api-keys",
	"/api/admin/auth/magic-link",
	"/api/admin/emby/mounts/rclone/conf",
	"/api/admin/settings/registration",
	"/api/admin/hotlink-config",
	"/api/admin/login-logs/purge",
	"/api/admin/items-dedup-cache-config",
	"/api/admin/transfer-config",
	"/api/admin/emby/scrape/tmdb-keys",
	"/api/admin/emby/scrape/meta-sources/",
}

var superOnlySuffixes = []string{
	"/rclone-conf",
}

var superOnlyAllPrefixes = []string{
	"/api/admin/system/backup",
	"/api/admin/license",
}

// normalizeRole 对齐 admin_roles.normalize_role：去空白小写，
// 空值/未知值一律 viewer（fail closed）。
func normalizeRole(raw *string) string {
	v := ""
	if raw != nil {
		v = strings.TrimSpace(strings.ToLower(*raw))
	}
	switch v {
	case "super", "operator", "viewer":
		return v
	default:
		return "viewer"
	}
}

// roleOf 对齐 admin_roles.role_of。
func roleOf(u *readapi.User) string { return normalizeRole(u.AdminRole) }

// canWriteRole 对齐 admin_roles.can_write。
func canWriteRole(u *readapi.User) bool { return roleOf(u) != "viewer" }

// blockedReason 对齐 admin_roles.blocked_reason（"" = 放行）。
// S3 的 Emby 路径一条都不命中 SUPER_ONLY 三表，实际只会走到
// viewer 的只读拦；三表仍原样抄全，免得日后路径扩进来时漏判。
func blockedReason(r *http.Request, u *readapi.User) string {
	path := r.URL.Path
	method := strings.ToUpper(r.Method)
	role := roleOf(u)
	safe := method == "GET" || method == "HEAD" || method == "OPTIONS"
	if role == "viewer" && !safe {
		return "当前账号是「只读审计」角色：可以查看，不能修改；需要写权限请让超级管理员调整角色"
	}
	if role != "super" {
		for _, p := range superOnlyAllPrefixes {
			if strings.HasPrefix(path, p) {
				return "这一项需要「超级管理员」角色（当前：" + roleLabels[role] + "）"
			}
		}
		for _, s := range superOnlySuffixes {
			if strings.HasSuffix(path, s) {
				return "这一项需要「超级管理员」角色（当前：" + roleLabels[role] + "）"
			}
		}
		if !safe {
			for _, p := range superOnlyPrefixes {
				if strings.HasPrefix(path, p) {
					return "这一项需要「超级管理员」角色（当前：" + roleLabels[role] + "）"
				}
			}
		}
	}
	return ""
}

// writerReason 对齐 media_routes._require_writer：非 staff →
// "需要管理员权限"，再过角色拦。
func writerReason(r *http.Request, u *readapi.User) string {
	if !u.IsStaff {
		return "需要管理员权限"
	}
	return blockedReason(r, u)
}

// isSegmentAdmin 对齐 api._require_segment_admin：is_staff 且
// 角色可写，否则 403 "需要管理员写权限"。
func isSegmentAdmin(u *readapi.User) bool {
	return u.IsStaff && canWriteRole(u)
}

// ---- UserData DTO（字段序按 api._user_data_dto 的 dict 插入序） ----

type userDataDTO struct {
	PlaybackPositionTicks int64   `json:"PlaybackPositionTicks"`
	PlayCount             int64   `json:"PlayCount"`
	Played                bool    `json:"Played"`
	IsFavorite            bool    `json:"IsFavorite"`
	PlayedPercentage      pyFloat `json:"PlayedPercentage"`
	LastPlayedDate        string  `json:"LastPlayedDate,omitempty"`
	ItemID                string  `json:"ItemId"`
	Key                   string  `json:"Key"`
}

// runTimeTicks 对齐 api._run_time_ticks（episode 回退 series 的
// metadata_runtime_ticks，经 RelationByID 取关系行）。
func (s *Server) runTimeTicks(ctx context.Context, it *readapi.Item) int64 {
	if it.DurationTicks != nil && *it.DurationTicks != 0 {
		return *it.DurationTicks
	}
	if it.MetadataRuntimeTicks != nil && *it.MetadataRuntimeTicks != 0 {
		return *it.MetadataRuntimeTicks
	}
	if it.ItemType == "episode" && it.SeriesID != nil {
		if series, err := s.shared.RelationByID(ctx, *it.SeriesID); err == nil && series != nil {
			if series.MetadataRuntimeTicks != nil && *series.MetadataRuntimeTicks != 0 {
				return *series.MetadataRuntimeTicks
			}
		}
	}
	return 0
}

// buildUserDataDTO 组装 _user_data_dto：umd 为 nil 时全默认
// （无 LastPlayedDate）；PlayedPercentage 是 0.0 浮点形态。
func (s *Server) buildUserDataDTO(ctx context.Context, it *readapi.Item, umd *umdRow) userDataDTO {
	dto := userDataDTO{
		PlaybackPositionTicks: 0,
		PlayCount:             0,
		Played:                false,
		IsFavorite:            false,
		PlayedPercentage:      0,
		ItemID:                it.GUID,
		Key:                   it.GUID,
	}
	if umd == nil {
		return dto
	}
	dto.PlaybackPositionTicks = umd.PlaybackPositionTicks
	dto.PlayCount = umd.PlayCount
	dto.Played = umd.Played
	dto.IsFavorite = umd.IsFavorite
	if runtime := s.runTimeTicks(ctx, it); umd.PlaybackPositionTicks > 0 && runtime > 0 {
		pct := float64(umd.PlaybackPositionTicks) / float64(runtime) * 100
		if pct > 100 {
			pct = 100
		}
		if pct < 0 {
			pct = 0
		}
		dto.PlayedPercentage = pyFloat(pct)
	}
	if umd.LastPlayedAt != nil {
		dto.LastPlayedDate = readapi.IsoZ(umd.LastPlayedAt)
	}
	return dto
}

// ---- UMD 行读写（emby_user_media_data） ----

// umdRow 是一行 emby_user_media_data（写后 RETURNING 用列）。
type umdRow struct {
	PlaybackPositionTicks int64
	MaxPositionTicks      *int64
	PlayCount             int64
	Played                bool
	IsFavorite            bool
	HideFromResume        bool
	LastPlayedAt          *time.Time
	UpdatedAt             *time.Time
}

const umdReturning = `RETURNING playback_position_ticks, max_position_ticks,
	play_count, played, is_favorite, hide_from_resume, last_played_at, updated_at`

func scanUMDRow(row interface {
	Scan(...any) error
}) (*umdRow, error) {
	var u umdRow
	// played/is_favorite/hide_from_resume 可空（审计 R3）：指针
	// 中转扫，NULL 按 Python falsy 落 false。
	var played, isFavorite, hideFromResume *bool
	if err := row.Scan(&u.PlaybackPositionTicks, &u.MaxPositionTicks, &u.PlayCount,
		&played, &isFavorite, &hideFromResume, &u.LastPlayedAt, &u.UpdatedAt); err != nil {
		return nil, err
	}
	if played != nil {
		u.Played = *played
	}
	if isFavorite != nil {
		u.IsFavorite = *isFavorite
	}
	if hideFromResume != nil {
		u.HideFromResume = *hideFromResume
	}
	return &u, nil
}

// loadUMD 按 (user, item) 取行；无行 → (nil, nil)。
func (s *Server) loadUMD(ctx context.Context, userID, itemID int64) (*umdRow, error) {
	row := s.pool.QueryRow(ctx,
		`SELECT playback_position_ticks, max_position_ticks, play_count,
			played, is_favorite, hide_from_resume, last_played_at, updated_at
		 FROM emby_user_media_data WHERE user_id = $1 AND item_id = $2`,
		userID, itemID)
	u, err := scanUMDRow(row)
	if err != nil {
		// pgx.ErrNoRows：无行是正常态（mark_unplayed 等）。
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return u, nil
}

// upsertFavorite 对齐 _set_favorite：建行（若缺）+ 置 is_favorite。
func (s *Server) upsertFavorite(ctx context.Context, userID, itemID int64, value bool, now time.Time) (*umdRow, error) {
	row := s.pool.QueryRow(ctx,
		`INSERT INTO emby_user_media_data
			(user_id, item_id, playback_position_ticks, max_position_ticks,
			 play_count, played, is_favorite, hide_from_resume, last_played_at, updated_at)
		 VALUES ($1, $2, 0, NULL, 0, false, $3, false, NULL, $4)
		 ON CONFLICT (user_id, item_id) DO UPDATE
		 SET is_favorite = EXCLUDED.is_favorite, updated_at = EXCLUDED.updated_at `+umdReturning,
		userID, itemID, value, now)
	return scanUMDRow(row)
}

// upsertPlayed 对齐 mark_played：建行（若缺）+ played=true、
// play_count+1、last_played_at=now、两 ticks 清 0。
func (s *Server) upsertPlayed(ctx context.Context, userID, itemID int64, now time.Time) (*umdRow, error) {
	row := s.pool.QueryRow(ctx,
		`INSERT INTO emby_user_media_data
			(user_id, item_id, playback_position_ticks, max_position_ticks,
			 play_count, played, is_favorite, hide_from_resume, last_played_at, updated_at)
		 VALUES ($1, $2, 0, 0, 1, true, false, false, $3, $3)
		 ON CONFLICT (user_id, item_id) DO UPDATE
		 SET played = true,
		     play_count = COALESCE(emby_user_media_data.play_count, 0) + 1,
		     last_played_at = EXCLUDED.last_played_at,
		     playback_position_ticks = 0, max_position_ticks = 0,
		     updated_at = EXCLUDED.updated_at `+umdReturning,
		userID, itemID, now)
	return scanUMDRow(row)
}

// upsertRating 对齐 rate_item：只应用体里出现的键（IsFavorite /
// Played）；Played=true 时 play_count+1、last_played_at=now；
// 无键也建行（只推 updated_at）。
func (s *Server) upsertRating(ctx context.Context, userID, itemID int64, hasFav, fav, hasPlayed, played bool, now time.Time) (*umdRow, error) {
	insPlayed := false
	insCount := int64(0)
	var insLast *time.Time
	if hasPlayed && played {
		insPlayed = true
		insCount = 1
		insLast = &now
	}
	insFav := hasFav && fav
	sets := []string{"updated_at = EXCLUDED.updated_at"}
	if hasFav {
		sets = append(sets, "is_favorite = EXCLUDED.is_favorite")
	}
	if hasPlayed {
		sets = append(sets, "played = EXCLUDED.played")
		if played {
			sets = append(sets,
				"play_count = COALESCE(emby_user_media_data.play_count, 0) + 1",
				"last_played_at = EXCLUDED.last_played_at")
		}
	}
	q := `INSERT INTO emby_user_media_data
		(user_id, item_id, playback_position_ticks, max_position_ticks,
		 play_count, played, is_favorite, hide_from_resume, last_played_at, updated_at)
	 VALUES ($1, $2, 0, NULL, $3, $4, $5, false, $6, $7)
	 ON CONFLICT (user_id, item_id) DO UPDATE SET ` + strings.Join(sets, ", ") + " " + umdReturning
	row := s.pool.QueryRow(ctx, q, userID, itemID, insCount, insPlayed, insFav, insLast, now)
	return scanUMDRow(row)
}

// childItemIDs 对齐级联查子行：series_id + item_type 集，软删钩子
// 开时滤 deleted_at（探针 F6：软删集 205 两路级联都不动）。
func (s *Server) childItemIDs(ctx context.Context, seriesID int64, types []string) ([]int64, error) {
	q := `SELECT id FROM emby_items WHERE series_id = $1 AND item_type = ANY($2)`
	if s.shared.SoftDeleteOn() {
		q += ` AND deleted_at IS NULL`
	}
	rows, err := s.pool.Query(ctx, q, seriesID, types)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// unplayedTx 对齐 mark_unplayed：目标行清零（无行不建行）+
// 剧集时级联全部季/集子行（只动本人已有的行）；同一事务提交。
// 返回目标行（无行时 nil，DTO 走全默认）。
func (s *Server) unplayedTx(ctx context.Context, userID int64, item *readapi.Item, now time.Time) (*umdRow, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx,
		`UPDATE emby_user_media_data
		 SET played = false, play_count = 0, playback_position_ticks = 0,
		     max_position_ticks = 0, updated_at = $3
		 WHERE user_id = $1 AND item_id = $2`,
		userID, item.ID, now); err != nil {
		return nil, err
	}
	if item.ItemType == "series" {
		childIDs, err := s.childItemIDs(ctx, item.ID, []string{"season", "episode"})
		if err != nil {
			return nil, err
		}
		if len(childIDs) > 0 {
			if _, err := tx.Exec(ctx,
				`UPDATE emby_user_media_data
				 SET played = false, play_count = 0, playback_position_ticks = 0,
				     max_position_ticks = 0, updated_at = $3
				 WHERE user_id = $1 AND item_id = ANY($2)`,
				userID, childIDs, now); err != nil {
				return nil, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.loadUMD(ctx, userID, item.ID)
}

// hideTx 对齐 _set_hide_from_resume：目标行建行+置 hide（若缺）；
// 剧集时级联全部单集行（仅 episode、不含季）；同一事务提交。
func (s *Server) hideTx(ctx context.Context, userID int64, item *readapi.Item, now time.Time) (*umdRow, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var target *umdRow
	row := tx.QueryRow(ctx,
		`INSERT INTO emby_user_media_data
			(user_id, item_id, playback_position_ticks, max_position_ticks,
			 play_count, played, is_favorite, hide_from_resume, last_played_at, updated_at)
		 VALUES ($1, $2, 0, NULL, 0, false, false, true, NULL, $3)
		 ON CONFLICT (user_id, item_id) DO UPDATE
		 SET hide_from_resume = true, updated_at = EXCLUDED.updated_at `+umdReturning,
		userID, item.ID, now)
	target, err = scanUMDRow(row)
	if err != nil {
		return nil, err
	}
	if item.ItemType == "series" {
		childIDs, err := s.childItemIDs(ctx, item.ID, []string{"episode"})
		if err != nil {
			return nil, err
		}
		if len(childIDs) > 0 {
			if _, err := tx.Exec(ctx,
				`UPDATE emby_user_media_data
				 SET hide_from_resume = true, updated_at = $3
				 WHERE user_id = $1 AND item_id = ANY($2)`,
				userID, childIDs, now); err != nil {
				return nil, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return target, nil
}

// ---- A7 handlers ----

func (s *Server) handleFavorite(w http.ResponseWriter, r *http.Request, params map[string]string, value bool) {
	item := s.requireItem(w, r, params["item_id"])
	if item == nil {
		return
	}
	u := authUser(r)
	row, err := s.upsertFavorite(r.Context(), u.ID, item.ID, value, readapi.NowWall())
	if err != nil {
		s.log.Error("s3 favorite upsert", "error", err, "user_id", u.ID, "item_id", item.ID)
		fail500(w)
		return
	}
	writeJSON(w, http.StatusOK, s.buildUserDataDTO(r.Context(), item, row))
}

func (s *Server) handleAddFavorite(w http.ResponseWriter, r *http.Request, params map[string]string) {
	s.handleFavorite(w, r, params, true)
}

func (s *Server) handleRemoveFavorite(w http.ResponseWriter, r *http.Request, params map[string]string) {
	s.handleFavorite(w, r, params, false)
}

// handleFavoriteItems 按方法分发 POST（收藏）与 DELETE（取消收藏）。
func (s *Server) handleFavoriteItems(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if r.Method == http.MethodDelete {
		s.handleRemoveFavorite(w, r, params)
		return
	}
	s.handleAddFavorite(w, r, params)
}

// handlePlayedItems 按方法分发 POST（标记已看）与 DELETE（取消已看）。
func (s *Server) handlePlayedItems(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if r.Method == http.MethodDelete {
		s.handleMarkUnplayed(w, r, params)
		return
	}
	s.handleMarkPlayed(w, r, params)
}

func (s *Server) handleMarkPlayed(w http.ResponseWriter, r *http.Request, params map[string]string) {
	item := s.requireItem(w, r, params["item_id"])
	if item == nil {
		return
	}
	u := authUser(r)
	row, err := s.upsertPlayed(r.Context(), u.ID, item.ID, readapi.NowWall())
	if err != nil {
		s.log.Error("s3 mark played", "error", err, "user_id", u.ID, "item_id", item.ID)
		fail500(w)
		return
	}
	writeJSON(w, http.StatusOK, s.buildUserDataDTO(r.Context(), item, row))
}

func (s *Server) handleMarkUnplayed(w http.ResponseWriter, r *http.Request, params map[string]string) {
	item := s.requireItem(w, r, params["item_id"])
	if item == nil {
		return
	}
	u := authUser(r)
	row, err := s.unplayedTx(r.Context(), u.ID, item, readapi.NowWall())
	if err != nil {
		s.log.Error("s3 mark unplayed", "error", err, "user_id", u.ID, "item_id", item.ID)
		fail500(w)
		return
	}
	writeJSON(w, http.StatusOK, s.buildUserDataDTO(r.Context(), item, row))
}

// ratingKeys 对齐 rate_item 的键检查：对象 → 键存在即应用
// （值走 pyBool）；数组 → 元素等值命中即 TypeError（下标取不到，
// 500）；字符串 → 子串命中即 TypeError（500）。typeErr=true 时
// 500 纯文本（探针 G1–G4/G10）。
func ratingKeys(v any) (hasFav, fav, hasPlayed, played, typeErr bool) {
	switch t := v.(type) {
	case map[string]any:
		if fv, ok := t["IsFavorite"]; ok {
			hasFav = true
			fav = pyBool(fv)
		}
		if pv, ok := t["Played"]; ok {
			hasPlayed = true
			played = pyBool(pv)
		}
		return hasFav, fav, hasPlayed, played, false
	case []any:
		for _, e := range t {
			if str, ok := e.(string); ok && (str == "IsFavorite" || str == "Played") {
				return false, false, false, false, true
			}
		}
		return false, false, false, false, false
	case string:
		if strings.Contains(t, "IsFavorite") || strings.Contains(t, "Played") {
			return false, false, false, false, true
		}
		return false, false, false, false, false
	default:
		return false, false, false, false, false
	}
}

func (s *Server) handleRating(w http.ResponseWriter, r *http.Request, params map[string]string) {
	// request.json() 在可见性之前，但只有空体/语法错才立即 500；
	// 数字/布尔/null 解出值后先过可见性（404/403），再 500。
	v, failNow, isScalar := readRatingBody(r)
	if failNow {
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	item := s.requireItem(w, r, params["item_id"])
	if item == nil {
		return
	}
	if isScalar {
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	hasFav, fav, hasPlayed, played, typeErr := ratingKeys(v)
	if typeErr {
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	u := authUser(r)
	row, err := s.upsertRating(r.Context(), u.ID, item.ID, hasFav, fav, hasPlayed, played, readapi.NowWall())
	if err != nil {
		s.log.Error("s3 rating upsert", "error", err, "user_id", u.ID, "item_id", item.ID)
		fail500(w)
		return
	}
	writeJSON(w, http.StatusOK, s.buildUserDataDTO(r.Context(), item, row))
}

func (s *Server) handleHideFromResume(w http.ResponseWriter, r *http.Request, params map[string]string) {
	item := s.requireItem(w, r, params["item_id"])
	if item == nil {
		return
	}
	u := authUser(r)
	row, err := s.hideTx(r.Context(), u.ID, item, readapi.NowWall())
	if err != nil {
		s.log.Error("s3 hide from resume", "error", err, "user_id", u.ID, "item_id", item.ID)
		fail500(w)
		return
	}
	writeJSON(w, http.StatusOK, s.buildUserDataDTO(r.Context(), item, row))
}

// ---- DisplayPreferences（不持久化，见 compat_routes.py） ----

type displayPrefsDTO struct {
	ID          string            `json:"Id"`
	CustomPrefs map[string]string `json:"CustomPrefs"`
}

type successDTO struct {
	Success bool `json:"success"`
}

func (s *Server) handleDisplayPrefsUsers(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if r.Method == http.MethodPost {
		writeJSON(w, http.StatusOK, successDTO{Success: true})
		return
	}
	writeJSON(w, http.StatusOK, displayPrefsDTO{ID: "users", CustomPrefs: map[string]string{}})
}

func (s *Server) handleDisplayPrefsByID(w http.ResponseWriter, r *http.Request, params map[string]string) {
	writeJSON(w, http.StatusOK, displayPrefsDTO{ID: params["pref_id"], CustomPrefs: map[string]string{}})
}

// ---- A3 Policy 写（消除 DV-6） ----

// handleSetUserPolicy 对齐 compat.set_user_policy：忽略客户端
// 写入（不读体），回调用者当前真实策略。
func (s *Server) handleSetUserPolicy(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	row, err := s.callerRow(r.Context(), r)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	writeJSON(w, http.StatusOK, newPolicyDTO(row.IsStaff, row.IsActive))
}

// handleUserPolicy 按方法分发 GET（S1）与 POST（S3）。
func (s *Server) handleUserPolicy(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if r.Method == http.MethodPost {
		s.handleSetUserPolicy(w, r, params)
		return
	}
	s.handleGetUserPolicy(w, r, params)
}

// ---- A6 片段写面 ----

// segmentDTO 对齐 media_segments.segment_row_dto（字段序钉死）。
type segmentDTO struct {
	ID           int64   `json:"Id"`
	ItemID       string  `json:"ItemId"`
	SegmentType  string  `json:"SegmentType"`
	Type         string  `json:"Type"`
	StartTicks   int64   `json:"StartTicks"`
	EndTicks     *int64  `json:"EndTicks"`
	Source       *string `json:"Source"`
	SourceDetail string  `json:"SourceDetail"`
	IsSuppressed bool    `json:"IsSuppressed"`
}

const segmentReturning = `RETURNING id, segment_type, start_ticks, end_ticks,
	source, source_detail, is_suppressed`

func segmentDTOFromRow(id int64, guid string, segmentType string, startTicks int64, endTicks *int64, source *string, sourceDetail string, suppressed bool) segmentDTO {
	out := segmentTypeOut[segmentType]
	if out == "" {
		out = segmentType
	}
	return segmentDTO{
		ID:           id,
		ItemID:       guid,
		SegmentType:  segmentType,
		Type:         out,
		StartTicks:   startTicks,
		EndTicks:     endTicks,
		Source:       source,
		SourceDetail: sourceDetail,
		IsSuppressed: suppressed,
	}
}

func scanSegmentRow(row interface {
	Scan(...any) error
}) (id int64, segmentType string, startTicks int64, endTicks *int64, source *string, sourceDetail string, suppressed bool, err error) {
	var st, sd *int64
	var src *string
	var sdet *string
	var sup *bool
	if err = row.Scan(&id, &segmentType, &st, &sd, &src, &sdet, &sup); err != nil {
		return 0, "", 0, nil, nil, "", false, err
	}
	if st != nil {
		startTicks = *st
	}
	if sdet != nil {
		sourceDetail = *sdet
	}
	if sup != nil {
		suppressed = *sup
	}
	return id, segmentType, startTicks, sd, src, sourceDetail, suppressed, nil
}

func validateSegment(payload map[string]any) (start int64, end *int64, detail string, overflow bool) {
	stype := pyStrOrEmpty(payload["segment_type"])
	ok := false
	for _, t := range segmentTypes {
		if t == stype {
			ok = true
			break
		}
	}
	if !ok {
		return 0, nil, "segment_type 不合法", false
	}
	// ticks 比较在 Python 大整数域做：超大整数也先比大小
	// （end<=start → 400），比较通过才转 int64 写盘，超限 → 500。
	sBig, isOverflow, err := pyIntBig(payload["start_ticks"])
	if isOverflow {
		return 0, nil, "", true
	}
	if err != nil {
		return 0, nil, "start_ticks 不合法", false
	}
	if sBig.Sign() < 0 {
		return 0, nil, "start_ticks 不能为负", false
	}
	var eBig *big.Int
	if ev, present := payload["end_ticks"]; present && ev != nil {
		eBig, isOverflow, err = pyIntBig(ev)
		if isOverflow {
			return 0, nil, "", true
		}
		if err != nil {
			return 0, nil, "end_ticks 不合法", false
		}
		if eBig.Cmp(sBig) <= 0 {
			return 0, nil, "end_ticks 必须大于 start_ticks", false
		}
	}
	if !sBig.IsInt64() {
		return 0, nil, "", true
	}
	start = sBig.Int64()
	if eBig != nil {
		if !eBig.IsInt64() {
			return 0, nil, "", true
		}
		e := eBig.Int64()
		end = &e
	}
	return start, end, "", false
}

// createManualSegment 对齐 create_manual_segment：按
// (item, type, source="manual") upsert，置 source_detail、
// is_suppressed=false、updated_at=now（created_at 只在新建时写）。
func (s *Server) createManualSegment(ctx context.Context, itemID int64, segmentType string, start int64, end *int64, now time.Time) (segmentDTO, error) {
	row := s.pool.QueryRow(ctx,
		`INSERT INTO emby_media_segments
			(item_id, segment_type, start_ticks, end_ticks, source,
			 source_detail, is_suppressed, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, 'manual', '管理员手动标记', false, $5, $5)
		 ON CONFLICT (item_id, segment_type, source) DO UPDATE
		 SET start_ticks = EXCLUDED.start_ticks, end_ticks = EXCLUDED.end_ticks,
		     source_detail = EXCLUDED.source_detail, is_suppressed = false,
		     updated_at = EXCLUDED.updated_at `+segmentReturning,
		itemID, segmentType, start, end, now)
	id, st, stTicks, enTicks, src, sdet, sup, err := scanSegmentRow(row)
	if err != nil {
		return segmentDTO{}, err
	}
	return segmentDTOFromRow(id, "", st, stTicks, enTicks, src, sdet, sup), nil
}

// loadSegmentRow 按 (id, item_id) 取片段行；无行 → (nil, nil)。
func (s *Server) loadSegmentRow(ctx context.Context, segmentID, itemID int64, guid string) (*segmentDTO, error) {
	row := s.pool.QueryRow(ctx,
		`SELECT id, segment_type, start_ticks, end_ticks, source,
			source_detail, is_suppressed
		 FROM emby_media_segments WHERE id = $1 AND item_id = $2`,
		segmentID, itemID)
	id, st, stTicks, enTicks, src, sdet, sup, err := scanSegmentRow(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	dto := segmentDTOFromRow(id, guid, st, stTicks, enTicks, src, sdet, sup)
	return &dto, nil
}

func (s *Server) handleIntroMarkerCreate(w http.ResponseWriter, r *http.Request, params map[string]string) {
	bp := bodyFromContext(r)
	payload, verr := bp.bodyAsDict()
	if verr != nil {
		writeValidation422(w, []validationError{*verr})
		return
	}
	u := authUser(r)
	if !isSegmentAdmin(u) {
		writeDetail(w, http.StatusForbidden, "需要管理员写权限")
		return
	}
	item := s.requireItem(w, r, params["item_id"])
	if item == nil {
		return
	}
	start, end, detail, overflow := validateSegment(payload)
	if overflow {
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	if detail != "" {
		writeDetail(w, http.StatusBadRequest, detail)
		return
	}
	dto, err := s.createManualSegment(r.Context(), item.ID, pyStrOrEmpty(payload["segment_type"]), start, end, readapi.NowWall())
	if err != nil {
		s.log.Error("s3 create segment", "error", err, "item_id", item.ID)
		fail500(w)
		return
	}
	dto.ItemID = item.GUID
	writeJSON(w, http.StatusOK, dto)
}

func (s *Server) handleIntroMarkerDelete(w http.ResponseWriter, r *http.Request, params map[string]string) {
	segID, overflow, perr := parsePathSegmentID(params["segment_id"])
	if perr != nil {
		writeValidation422(w, []validationError{*perr})
		return
	}
	u := authUser(r)
	if !isSegmentAdmin(u) {
		writeDetail(w, http.StatusForbidden, "需要管理员写权限")
		return
	}
	item := s.requireItem(w, r, params["item_id"])
	if item == nil {
		return
	}
	if overflow {
		// Python int 无界：超限 id 查不到行 → 404 片段不存在。
		writeDetail(w, http.StatusNotFound, "片段不存在")
		return
	}
	existing, err := s.loadSegmentRow(r.Context(), segID, item.ID, item.GUID)
	if err != nil {
		fail500(w)
		return
	}
	if existing == nil {
		writeDetail(w, http.StatusNotFound, "片段不存在")
		return
	}
	if existing.Source == nil || *existing.Source != "manual" {
		writeDetail(w, http.StatusBadRequest, "自动片段请用禁用（suppress），不直接删除")
		return
	}
	if _, err := s.pool.Exec(r.Context(),
		`DELETE FROM emby_media_segments WHERE id = $1 AND item_id = $2`, segID, item.ID); err != nil {
		fail500(w)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		OK bool `json:"ok"`
	}{OK: true})
}

func (s *Server) handleIntroMarkerSuppress(w http.ResponseWriter, r *http.Request, params map[string]string) {
	var errs []validationError
	segID, overflow, perr := parsePathSegmentID(params["segment_id"])
	if perr != nil {
		errs = append(errs, *perr)
	}
	bp := bodyFromContext(r)
	payload, verr := bp.bodyAsDict()
	if verr != nil {
		errs = append(errs, *verr)
	}
	if len(errs) > 0 {
		writeValidation422(w, errs)
		return
	}
	u := authUser(r)
	if !isSegmentAdmin(u) {
		writeDetail(w, http.StatusForbidden, "需要管理员写权限")
		return
	}
	item := s.requireItem(w, r, params["item_id"])
	if item == nil {
		return
	}
	if overflow {
		writeDetail(w, http.StatusNotFound, "片段不存在")
		return
	}
	existing, err := s.loadSegmentRow(r.Context(), segID, item.ID, item.GUID)
	if err != nil {
		fail500(w)
		return
	}
	if existing == nil {
		writeDetail(w, http.StatusNotFound, "片段不存在")
		return
	}
	suppressed := true
	if v, ok := payload["is_suppressed"]; ok {
		suppressed = pyBool(v)
	}
	now := readapi.NowWall()
	row := s.pool.QueryRow(r.Context(),
		`UPDATE emby_media_segments
		 SET is_suppressed = $1, updated_at = $2
		 WHERE id = $3 AND item_id = $4 `+segmentReturning,
		suppressed, now, segID, item.ID)
	id, st, stTicks, enTicks, src, sdet, sup, err := scanSegmentRow(row)
	if err != nil {
		s.log.Error("s3 suppress segment", "error", err, "segment_id", segID)
		fail500(w)
		return
	}
	dto := segmentDTOFromRow(id, item.GUID, st, stTicks, enTicks, src, sdet, sup)
	writeJSON(w, http.StatusOK, dto)
}

// handleIntroMarkers 按方法分发 GET（S2 读口）与 POST（S3 写口）。
func (s *Server) handleIntroMarkers(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if r.Method == http.MethodPost {
		s.handleIntroMarkerCreate(w, r, params)
		return
	}
	s.handleIntroMarkersRead(w, r, params)
}

// ---- A6 剧集组选择 / 库刷新 / 转码空壳 ----

// handleEpisodeGroupSelection 对齐 media_routes PUT
// EpisodeGroupSelection：Body("", embed=True) 的 group_id；
// _require_writer → 可见条目 → tmdb_id 校验 → SystemConfig
// upsert（新行 description NULL、两路都推 updated_at）→
// 失效热读缓存 → {"success":true,"selected":...}。
func (s *Server) handleEpisodeGroupSelection(w http.ResponseWriter, r *http.Request, params map[string]string) {
	bp := bodyFromContext(r)
	groupID, verr := bp.bodyEmbedString("group_id")
	if verr != nil {
		writeValidation422(w, []validationError{*verr})
		return
	}
	u := authUser(r)
	if reason := writerReason(r, u); reason != "" {
		writeDetail(w, http.StatusForbidden, reason)
		return
	}
	item := s.requireItem(w, r, params["item_id"])
	if item == nil {
		return
	}
	if item.TmdbID == nil || *item.TmdbID == "" {
		writeDetail(w, http.StatusBadRequest, "Item has no tmdb_id")
		return
	}
	key := "tmdb_episode_group_" + *item.TmdbID
	now := readapi.NowWall()
	if _, err := s.pool.Exec(r.Context(),
		`INSERT INTO system_configs (key, value, description, updated_at)
		 VALUES ($1, $2, NULL, $3)
		 ON CONFLICT (key) DO UPDATE
		 SET value = EXCLUDED.value, updated_at = EXCLUDED.updated_at`,
		key, groupID, now); err != nil {
		s.log.Error("s3 episode group selection", "error", err, "key", key)
		fail500(w)
		return
	}
	s.shared.InvalidateConfig(key)
	writeJSON(w, http.StatusOK, struct {
		Success  bool   `json:"success"`
		Selected string `json:"selected"`
	}{Success: true, Selected: groupID})
}

// handleLibraryRefresh 对齐 compat.library_refresh：staff 检查
// + ensure_admin_allowed → 遍历启用库（无 ORDER BY，与 Python
// 的堆序一致）→ 经扫描桥入队 → {"success","libraries","already"}。
// 桥不可用（Redis 未配/连不上）时 Python 侧 push_scan_request
// 抛 RuntimeError → 500 纯文本，这里同口径。
func (s *Server) handleLibraryRefresh(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	u := authUser(r)
	if !u.IsStaff {
		writeDetail(w, http.StatusForbidden, "需要管理员权限")
		return
	}
	if reason := blockedReason(r, u); reason != "" {
		writeDetail(w, http.StatusForbidden, reason)
		return
	}
	rows, err := s.pool.Query(r.Context(),
		`SELECT id FROM emby_libraries WHERE is_enabled = true`)
	if err != nil {
		fail500(w)
		return
	}
	var libIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			fail500(w)
			return
		}
		libIDs = append(libIDs, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		fail500(w)
		return
	}
	rows.Close()
	queued := []int64{}
	already := []int64{}
	for _, id := range libIDs {
		created, err := s.scanBridge.PushScanRequestWhole(r.Context(), id, "client", false)
		if err != nil {
			s.log.Error("s3 library refresh bridge", "error", err, "library_id", id)
			writeText(w, http.StatusInternalServerError, "Internal Server Error")
			return
		}
		if created {
			queued = append(queued, id)
		} else {
			already = append(already, id)
		}
	}
	s.log.Info("s3 library refresh", "user_id", u.ID, "queued", queued, "already", already)
	writeJSON(w, http.StatusOK, struct {
		Success   bool    `json:"success"`
		Libraries []int64 `json:"libraries"`
		Already   []int64 `json:"already"`
	}{Success: true, Libraries: queued, Already: already})
}

// handleDeleteActiveEncodings 对齐 compat.delete_active_encodings：
// 转码已删除，保留 204 空壳（客户端停播时调用）。
func (s *Server) handleDeleteActiveEncodings(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	s.log.Info("s3 release transcode session (no-op shell)", "user_id", authUser(r).ID)
	w.WriteHeader(http.StatusNoContent)
}
