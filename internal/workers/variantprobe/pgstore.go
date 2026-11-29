package variantprobe

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PgStore 是 Store 的 pgx 实现。
type PgStore struct {
	pool      *pgxpool.Pool
	threshold int
}

// NewPgStore 建 PG 存储（threshold 为连续失败判死阈值）。
func NewPgStore(pool *pgxpool.Pool, threshold int) *PgStore {
	if threshold < 1 {
		threshold = 3
	}
	return &PgStore{pool: pool, threshold: threshold}
}

// BuildTargets 对应 build_probe_targets：最近 window 内 result='ok'
// 的播放事件按时间倒序取 500 条，跳过 local_file，按 (variant,
// mount_id) 去重取每组最新，条目须存在且有 file_path 或
// drive_file_id，达 limit 停。
func (s *PgStore) BuildTargets(ctx context.Context, windowHours, limit int) ([]Target, error) {
	cutoff := time.Now().Add(-time.Duration(windowHours) * time.Hour)
	rows, err := s.pool.Query(ctx, `
		SELECT e.variant, e.mount_id, e.item_id, COALESCE(i.file_path,''), COALESCE(i.drive_file_id,'')
		FROM emby_play_start_events e
		JOIN emby_items i ON i.id = e.item_id
		WHERE e.result = 'ok' AND e.created_at >= $1
		  AND COALESCE(e.variant, '') <> ''
		ORDER BY e.created_at DESC
		LIMIT 500`, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[string]bool{}
	var out []Target
	for rows.Next() {
		var t Target
		var variant *string
		if err := rows.Scan(&variant, &t.MountID, &t.ItemID, &t.FilePath, &t.DriveFileID); err != nil {
			return nil, err
		}
		if variant == nil || *variant == "" {
			continue
		}
		t.Variant = *variant
		if t.Variant == "local_file" {
			continue
		}
		t.Key = VariantKey(t.Variant, t.MountID)
		if seen[t.Key] {
			continue
		}
		seen[t.Key] = true
		if t.FilePath == "" && t.DriveFileID == "" {
			continue
		}
		out = append(out, t)
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

// ApplyResults 对应 apply_probe_result 的逐个应用＋整轮一事务：
//   - unknown：无行不建行；有行只推 last_checked_at；
//   - ok：（无行建行）available、failures=0、清 error/成功时刻更新、
//     unavailable_since 清空；
//   - 失败两类：（无行建行）failures+1、记 kind、达阈值且未
//     unavailable 时翻转并记 unavailable_since（首次翻转后不再刷新）。
func (s *PgStore) ApplyResults(ctx context.Context, results []TargetOutcome) error {
	if len(results) == 0 {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	now := time.Now()
	for _, res := range results {
		var status string
		var failures int
		err := tx.QueryRow(ctx, `
			SELECT availability_status, consecutive_failures
			FROM variant_availability WHERE variant_key = $1 FOR UPDATE`, res.Key).
			Scan(&status, &failures)
		exists := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		switch {
		case res.Outcome == OutcomeUnknown:
			if exists {
				if _, err := tx.Exec(ctx, `
					UPDATE variant_availability SET last_checked_at = $2
					WHERE variant_key = $1`, res.Key, now); err != nil {
					return err
				}
			}
		case res.Outcome == OutcomeOK:
			if !exists {
				if _, err := tx.Exec(ctx, `
					INSERT INTO variant_availability
						(variant_key, availability_status, consecutive_failures,
						 last_error_kind, last_success_at, unavailable_since, last_checked_at)
					VALUES ($1, 'available', 0, NULL, $2, NULL, $2)`, res.Key, now); err != nil {
					return err
				}
			} else {
				if _, err := tx.Exec(ctx, `
					UPDATE variant_availability
					SET availability_status = 'available', consecutive_failures = 0,
						last_error_kind = NULL, last_success_at = $2,
						unavailable_since = NULL, last_checked_at = $2
					WHERE variant_key = $1`, res.Key, now); err != nil {
					return err
				}
			}
		case res.Outcome.IsFailure():
			kind := string(res.Outcome)
			if !exists {
				failures = 1
				newStatus := "available"
				var unavailSince *time.Time
				if failures >= s.threshold {
					newStatus = "unavailable"
					unavailSince = &now
				}
				if _, err := tx.Exec(ctx, `
					INSERT INTO variant_availability
						(variant_key, availability_status, consecutive_failures,
						 last_error_kind, last_success_at, unavailable_since, last_checked_at)
					VALUES ($1, $2, $3, $4, NULL, $5, $6)`,
					res.Key, newStatus, failures, kind, unavailSince, now); err != nil {
					return err
				}
			} else {
				failures++
				if failures >= s.threshold && status != "unavailable" {
					if _, err := tx.Exec(ctx, `
						UPDATE variant_availability
						SET consecutive_failures = $2, last_error_kind = $3,
							last_checked_at = $4, availability_status = 'unavailable',
							unavailable_since = $4
						WHERE variant_key = $1`, res.Key, failures, kind, now); err != nil {
						return err
					}
				} else {
					if _, err := tx.Exec(ctx, `
						UPDATE variant_availability
						SET consecutive_failures = $2, last_error_kind = $3,
							last_checked_at = $4
						WHERE variant_key = $1`, res.Key, failures, kind, now); err != nil {
						return err
					}
				}
			}
		}
	}
	return tx.Commit(ctx)
}
