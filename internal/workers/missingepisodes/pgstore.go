package missingepisodes

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// 内置插件 id 清单（backend/plugins/builtin/__init__.py 的
// BUILTIN_MANIFESTS；无行时仅内置清单 id 按启用，见 registry.is_enabled）。
var builtinPluginIDs = map[string]bool{
	"aetrix.proactive-notify": true,
	"aetrix.tg-rankpush":      true,
	"aetrix.tg-updatedigest":  true,
	"aetrix.meta-bangumi":     true,
	"aetrix.tickets":          true,
}

// ProactivePluginID 是到货通知的插件 id（tg_bot.proactive.PLUGIN_ID）。
const ProactivePluginID = "aetrix.proactive-notify"

// StoreArrivalKey 是到货通知开关的 system_configs 键。
const StoreArrivalKey = "tg_notify_store_arrival_enabled"

// PgStore 是 Store 的 PG 实现。
type PgStore struct {
	pool *pgxpool.Pool
	sys  *workers.SysConfig
}

// NewPgStore 建 PG 存储；sys 为空时到货通知开关按默认开。
func NewPgStore(pool *pgxpool.Pool, sys *workers.SysConfig) *PgStore {
	return &PgStore{pool: pool, sys: sys}
}

func (s *PgStore) RecentPlayStarts(ctx context.Context, minutes int) (int, error) {
	cutoff := time.Now().Add(-time.Duration(minutes) * time.Minute)
	var n int
	err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM emby_play_start_events
		WHERE created_at >= $1`, cutoff).Scan(&n)
	if err != nil {
		// 判据读不到不拦核算（与 Python 同口径：按 0）。
		return 0, nil
	}
	return n, nil
}

func (s *PgStore) VisibleSeries(ctx context.Context) ([]Series, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, name, tmdb_id, library_id FROM emby_items
		WHERE item_type = 'series'
		  AND deleted_at IS NULL AND merged_into_id IS NULL
		ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Series
	for rows.Next() {
		var sr Series
		var name *string
		var tmdbID *string
		if err := rows.Scan(&sr.ID, &name, &tmdbID, &sr.LibraryID); err != nil {
			return nil, err
		}
		if name != nil {
			sr.Name = *name
		}
		if tmdbID != nil {
			sr.TmdbID = *tmdbID
		}
		out = append(out, sr)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PgStore) Records(ctx context.Context) (map[int64]*Record, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT series_item_id, tmdb_id, series_name, library_id,
		       missing_detail, missing_count, status,
		       first_detected_at, last_checked_at, resolved_at
		FROM emby_missing_episode_records`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]*Record{}
	for rows.Next() {
		var r Record
		var detail *string
		if err := rows.Scan(&r.SeriesItemID, &r.TmdbID, &r.SeriesName,
			&r.LibraryID, &detail, &r.MissingCount, &r.Status,
			&r.FirstDetectedAt, &r.LastCheckedAt, &r.ResolvedAt); err != nil {
			return nil, err
		}
		if detail != nil {
			r.MissingDetail = *detail
		}
		out[r.SeriesItemID] = &r
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PgStore) ActualEpisodes(ctx context.Context, seriesID int64) (map[int]map[int]bool, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT season_number, episode_number FROM emby_items
		WHERE item_type = 'episode' AND series_id = $1
		  AND deleted_at IS NULL AND merged_into_id IS NULL
		  AND season_number IS NOT NULL AND episode_number IS NOT NULL`, seriesID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int]map[int]bool{}
	for rows.Next() {
		var sn, en int
		if err := rows.Scan(&sn, &en); err != nil {
			return nil, err
		}
		if out[sn] == nil {
			out[sn] = map[int]bool{}
		}
		out[sn][en] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// requestRow 是一行补缺集求片。
type requestRow struct {
	ID            int64
	UserID        int64
	MovieName     string
	RequestDetail *string
}

func (s *PgStore) activeMissingRequests(ctx context.Context, tx pgx.Tx, series Series) ([]requestRow, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, user_id, movie_name, request_detail FROM movie_requests
		WHERE request_kind = 'missing_episodes'
		  AND tmdb_id = $1
		  AND status IN ('pending','approved')`, strings.TrimSpace(series.TmdbID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []requestRow
	for rows.Next() {
		var r requestRow
		if err := rows.Scan(&r.ID, &r.UserID, &r.MovieName, &r.RequestDetail); err != nil {
			return nil, err
		}
		// 按快照里的 series_item_id 核对；老快照没带 id 时按 tmdb 认。
		if r.RequestDetail != nil {
			if snapID, ok := SnapshotSeriesID(*r.RequestDetail); ok && snapID != series.ID {
				continue
			}
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// pluginEnabled 复刻 registry.is_enabled：有行看 status；无行仅内置
// 清单 id 按启用；判定失败放行（不许误关存量功能）。
func (s *PgStore) pluginEnabled(ctx context.Context, tx pgx.Tx, pluginID string) bool {
	var status string
	err := tx.QueryRow(ctx,
		`SELECT status FROM plugin_registry WHERE id = $1`, pluginID).Scan(&status)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return builtinPluginIDs[pluginID]
		}
		return true
	}
	return status == "enabled"
}

// storeArrivalEnabled 复刻 proactive.store_arrival_enabled：
// tg_notify_store_arrival_enabled 键，缺行默认开；读失败按默认开。
func (s *PgStore) storeArrivalEnabled(ctx context.Context) bool {
	if s.sys == nil {
		return true
	}
	v, err := s.sys.Get(ctx, StoreArrivalKey, "1")
	if err != nil {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// noteArrival 复刻 proactive.note_store_request_completed：给求片人
// 与附议人各入队一次（tg_proactive_notices，唯一约束挡重复）。
func (s *PgStore) noteArrival(ctx context.Context, tx pgx.Tx, req requestRow, now time.Time) (int, error) {
	if !s.pluginEnabled(ctx, tx, ProactivePluginID) {
		return 0, nil
	}
	if !s.storeArrivalEnabled(ctx) {
		return 0, nil
	}
	userIDs := map[int64]bool{req.UserID: true}
	vrows, err := tx.Query(ctx,
		`SELECT user_id FROM movie_request_votes WHERE request_id = $1`, req.ID)
	if err != nil {
		return 0, err
	}
	for vrows.Next() {
		var uid int64
		if err := vrows.Scan(&uid); err != nil {
			vrows.Close()
			return 0, err
		}
		userIDs[uid] = true
	}
	vrows.Close()
	if err := vrows.Err(); err != nil {
		return 0, err
	}
	if len(userIDs) == 0 {
		return 0, nil
	}
	ids := make([]int64, 0, len(userIDs))
	for id := range userIDs {
		ids = append(ids, id)
	}
	brows, err := tx.Query(ctx, `
		SELECT id FROM web_users
		WHERE id = ANY($1) AND telegram_id IS NOT NULL AND telegram_id != 0`, ids)
	if err != nil {
		return 0, err
	}
	var bound []int64
	for brows.Next() {
		var id int64
		if err := brows.Scan(&id); err != nil {
			brows.Close()
			return 0, err
		}
		bound = append(bound, id)
	}
	brows.Close()
	if err := brows.Err(); err != nil {
		return 0, err
	}
	title := strings.TrimSpace(req.MovieName)
	if title == "" {
		title = "这部片"
	}
	title = truncRunes(title, 255)
	claimed := 0
	for _, uid := range bound {
		// 入队插入失败只记账不抛（与 Python _claim 的保存点口径一致：
		// 撞唯一约束或其它插入异常都只算没入队，不回滚补齐结论）。
		// 查询类错误在上面已返回，不到这里。
		tag, err := tx.Exec(ctx, `
			INSERT INTO tg_proactive_notices
			  (kind, subject_id, user_id, title, detail, status, attempts,
			   created_at, updated_at)
			VALUES ('store_arrival', $1, $2, $3, '', 'pending', 0, $4, $4)
			ON CONFLICT (kind, subject_id, user_id) DO NOTHING`,
			req.ID, uid, title, now)
		if err != nil {
			continue
		}
		claimed += int(tag.RowsAffected())
	}
	return claimed, nil
}

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// ApplyResult 复刻 _apply_result：一部剧的核算结论落台账 + 求片闭环（一事务）。
func (s *PgStore) ApplyResult(ctx context.Context, series Series, missing map[int][]int, now time.Time) (ApplyOutcome, error) {
	var outcome ApplyOutcome
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return outcome, err
	}
	defer tx.Rollback(ctx)

	var rec *Record
	var detail *string
	var firstDetected, lastChecked, resolvedAt *time.Time
	var recTmdbID, recName, recStatus string
	var recLib *int64
	var recCount int
	err = tx.QueryRow(ctx, `
		SELECT tmdb_id, series_name, library_id, missing_detail,
		       missing_count, status, first_detected_at, last_checked_at,
		       resolved_at
		FROM emby_missing_episode_records
		WHERE series_item_id = $1`, series.ID).Scan(
		&recTmdbID, &recName, &recLib, &detail, &recCount, &recStatus,
		&firstDetected, &lastChecked, &resolvedAt)
	switch {
	case err == nil:
		d := ""
		if detail != nil {
			d = *detail
		}
		rec = &Record{
			SeriesItemID: series.ID, TmdbID: recTmdbID, SeriesName: recName,
			LibraryID: recLib, MissingDetail: d, MissingCount: recCount,
			Status: recStatus, FirstDetectedAt: firstDetected,
			LastCheckedAt: lastChecked, ResolvedAt: resolvedAt,
		}
	case errors.Is(err, pgx.ErrNoRows):
		rec = nil
	default:
		return outcome, err
	}

	count := MissingCount(missing)
	newFirstDetected := firstDetected
	newResolvedAt := resolvedAt
	newStatus := ""
	newDetail := ""
	if count > 0 {
		wasOpen := rec != nil && rec.Status == "open" && rec.MissingCount > 0
		if !wasOpen {
			newFirstDetected = &now
			newResolvedAt = nil
			outcome.Opened = 1
		} else {
			outcome.KeptOpen = 1
		}
		newStatus = "open"
		newDetail = MissingDetailToJSON(missing)
		reqs, err := s.activeMissingRequests(ctx, tx, series)
		if err != nil {
			return outcome, err
		}
		for _, req := range reqs {
			snap := BuildRequestDetail(series.ID, missing, now)
			if _, err := tx.Exec(ctx, `
				UPDATE movie_requests
				SET request_detail = $2, updated_at = $3
				WHERE id = $1`, req.ID, snap, now); err != nil {
				return outcome, err
			}
		}
	} else {
		wasOpen := rec != nil && rec.Status == "open" && rec.MissingCount > 0
		newStatus = "resolved"
		newDetail = "{}"
		if wasOpen {
			newResolvedAt = &now
			outcome.Resolved = 1
			reqs, err := s.activeMissingRequests(ctx, tx, series)
			if err != nil {
				return outcome, err
			}
			for _, req := range reqs {
				if _, err := tx.Exec(ctx, `
					UPDATE movie_requests
					SET status = 'completed', updated_at = $2
					WHERE id = $1`, req.ID, now); err != nil {
					return outcome, err
				}
				// 通知入队：插入失败内部已吞掉（不回滚补齐结论）；
				// 查询类错误会冒泡、整部回滚（与 Python 同口径）。
				if _, err := s.noteArrival(ctx, tx, req, now); err != nil {
					return outcome, err
				}
			}
			// requests_closed 统计关闭的求片行数（Python 的
			// _close_requests 返回值），不是通知入队数。
			outcome.RequestsClosed = len(reqs)
		} else {
			outcome.Clean = 1
		}
	}

	// created_at / updated_at 与 Python 模型 default/onupdate 对齐
	// （MB-11）：插入盖 now、冲突更新 bump updated_at（复用 $9=now）。
	if _, err := tx.Exec(ctx, `
		INSERT INTO emby_missing_episode_records
		  (series_item_id, tmdb_id, series_name, library_id,
		   missing_detail, missing_count, status,
		   first_detected_at, last_checked_at, resolved_at,
		   created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$9,$9)
		ON CONFLICT (series_item_id) DO UPDATE SET
		  tmdb_id = EXCLUDED.tmdb_id,
		  series_name = EXCLUDED.series_name,
		  library_id = EXCLUDED.library_id,
		  missing_detail = EXCLUDED.missing_detail,
		  missing_count = EXCLUDED.missing_count,
		  status = EXCLUDED.status,
		  first_detected_at = EXCLUDED.first_detected_at,
		  last_checked_at = EXCLUDED.last_checked_at,
		  resolved_at = EXCLUDED.resolved_at,
		  updated_at = EXCLUDED.updated_at`,
		series.ID, strings.TrimSpace(series.TmdbID), series.Name, series.LibraryID,
		newDetail, count, newStatus, newFirstDetected, now, newResolvedAt); err != nil {
		return outcome, err
	}
	if err := tx.Commit(ctx); err != nil {
		return outcome, err
	}
	return outcome, nil
}

func (s *PgStore) InvalidateGone(ctx context.Context, visibleIDs map[int64]bool, now time.Time) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `
		SELECT series_item_id FROM emby_missing_episode_records
		WHERE status = 'open'`)
	if err != nil {
		return 0, err
	}
	var gone []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		if !visibleIDs[id] {
			gone = append(gone, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, id := range gone {
		if _, err := tx.Exec(ctx, `
			UPDATE emby_missing_episode_records
			SET status = 'resolved', resolved_at = $2
			WHERE series_item_id = $1`, id, now); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return len(gone), nil
}
