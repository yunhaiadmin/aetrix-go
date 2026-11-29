package episodestill

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PgStore 是 Store 的 pgx 实现。
type PgStore struct {
	pool *pgxpool.Pool
}

// NewPgStore 建 PG 存储。
func NewPgStore(pool *pgxpool.Pool) *PgStore { return &PgStore{pool: pool} }

// FindCandidates 取本轮待补的单集 id（Python find_candidates 的 SQL
// 口径逐字翻译：四图字段全空、非 iso、未锁定、尝试门）。
func (s *PgStore) FindCandidates(ctx context.Context, limit int, dayStart time.Time) ([]int64, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT i.id
		FROM emby_items i
		LEFT OUTER JOIN emby_episode_still_attempts a ON a.item_id = i.id
		WHERE i.item_type = 'episode'
		  AND i.deleted_at IS NULL
		  AND i.merged_into_id IS NULL
		  AND (i.metadata_locked IS FALSE OR i.metadata_locked IS NULL)
		  AND i.file_path IS NOT NULL AND i.file_path <> ''
		  AND (i.poster_path IS NULL OR i.poster_path = '')
		  AND (i.primary_image_url IS NULL OR i.primary_image_url = '')
		  AND (i.backdrop_path IS NULL OR i.backdrop_path = '')
		  AND (i.backdrop_image_url IS NULL OR i.backdrop_image_url = '')
		  AND (i.container IS NULL OR lower(i.container) <> 'iso')
		  AND (a.item_id IS NULL OR
		       (a.status = 'failed' AND a.attempts < 2 AND a.last_attempt_at < $1))
		ORDER BY i.id ASC
		LIMIT $2`, dayStart, limit)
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

// LoadItem 读一条条目（不存在返回 (nil, nil)）。
func (s *PgStore) LoadItem(ctx context.Context, id int64) (*Item, error) {
	var it Item
	var guid, filePath, container *string
	var size, durationTicks, metadataRuntimeTicks *int64
	var poster, primaryURL, backdrop, backdropURL *string
	var locked *bool
	err := s.pool.QueryRow(ctx, `
		SELECT id, item_type, guid, file_path, container, size,
		       duration_ticks, metadata_runtime_ticks,
		       poster_path, primary_image_url, backdrop_path, backdrop_image_url,
		       metadata_locked, deleted_at, merged_into_id
		FROM emby_items WHERE id = $1`, id).Scan(
		&it.ID, &it.ItemType, &guid, &filePath, &container, &size,
		&durationTicks, &metadataRuntimeTicks,
		&poster, &primaryURL, &backdrop, &backdropURL,
		&locked, &it.DeletedAt, &it.MergedIntoID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	it.GUID = derefStr(guid)
	it.FilePath = derefStr(filePath)
	it.Container = derefStr(container)
	it.Size = derefInt(size)
	it.DurationTicks = derefInt(durationTicks)
	it.MetadataRuntimeTicks = derefInt(metadataRuntimeTicks)
	it.PosterPath = derefStr(poster)
	it.PrimaryImageURL = derefStr(primaryURL)
	it.BackdropPath = derefStr(backdrop)
	it.BackdropImageURL = derefStr(backdropURL)
	it.MetadataLocked = locked != nil && *locked
	return &it, nil
}

// LoadAttempt 读一条尝试台账（不存在返回 (nil, nil)）。
func (s *PgStore) LoadAttempt(ctx context.Context, itemID int64) (*Attempt, error) {
	var att Attempt
	var lastErr *string
	err := s.pool.QueryRow(ctx, `
		SELECT item_id, attempts, status, last_attempt_at, last_error
		FROM emby_episode_still_attempts WHERE item_id = $1`, itemID).Scan(
		&att.ItemID, &att.Attempts, &att.Status, &att.LastAttemptAt, &lastErr)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	att.LastError = derefStr(lastErr)
	return &att, nil
}

// NightlyUsed 读今日已尝试条数（Python nightly_used 等价物）。
func (s *PgStore) NightlyUsed(ctx context.Context, dayStart time.Time) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM emby_episode_still_attempts
		WHERE last_attempt_at >= $1`, dayStart).Scan(&n)
	return n, err
}

// RecordAttempt 记一次尝试（Python _record_attempt 等价物）。一个
// 事务内先读后写：次数+1、last_attempt_at=now；ok → done、
// last_error=NULL；失败 → 满 2 次记 given_up 否则 failed、
// last_error 截断 255 字符。created_at/updated_at 显式写（ORM 的
// Python 侧 default 不落库，裸 SQL 必须自带）。
func (s *PgStore) RecordAttempt(ctx context.Context, itemID int64, ok bool, errMsg string, now time.Time) error {
	if !ok && errMsg == "" {
		errMsg = "截帧失败"
	}
	errMsg = truncateRunes(errMsg, 255)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var attempts int
	err = tx.QueryRow(ctx, `
		SELECT attempts FROM emby_episode_still_attempts
		WHERE item_id = $1 FOR UPDATE`, itemID).Scan(&attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		status := "failed"
		if ok {
			status = "done"
		}
		var lastErr *string
		if !ok {
			lastErr = &errMsg
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO emby_episode_still_attempts
				(item_id, attempts, status, last_attempt_at, last_error, created_at, updated_at)
			VALUES ($1, 1, $2, $3, $4, $5, $5)`,
			itemID, status, now, lastErr, now)
		if err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	if err != nil {
		return err
	}
	attempts++
	status := "failed"
	if ok {
		status = "done"
	} else if attempts >= maxAttempts {
		status = "given_up"
	}
	var lastErr *string
	if !ok {
		lastErr = &errMsg
	}
	_, err = tx.Exec(ctx, `
		UPDATE emby_episode_still_attempts
		SET attempts = $2, status = $3, last_attempt_at = $4,
		    last_error = $5, updated_at = $4
		WHERE item_id = $1`,
		itemID, attempts, status, now, lastErr)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// LandItem 回写落图结果（poster_path＋来源标记＋blurhash）。
func (s *PgStore) LandItem(ctx context.Context, itemID int64, posterPath string, blurHash *string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE emby_items
		SET poster_path = $2, primary_image_source = 'screenshot',
		    poster_blur_hash = $3
		WHERE id = $1`, itemID, posterPath, blurHash)
	return err
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func derefInt(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// truncateRunes 按字符（rune）截断（Python str[:255] 同口径）。
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
