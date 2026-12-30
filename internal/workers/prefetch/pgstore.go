package prefetch

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// PgStore 是 Store 的 PG 实现。候选口径（三档信号）：
//   - 追剧：emby_series_follows status='active' 的剧，每（用户，剧）
//     取按季/集序最早的未播集（窗口函数 rn=1），新入库优先；
//   - 继续观看：emby_user_media_data 未看完（played=false 且有进度）
//     的挂载条目，最近播放优先，窗由规划层按进度算；
//   - 热门新片：近 14 天入库的电影/剧集，按 community_rating 降序
//     （现成热度数据）、同分按入库新→旧。
//
// 三档都只收挂载腿（file_path 以 mount:// 开头且 drive_file_id
// 非空）——预存只走 relay 挂载取流链。
type PgStore struct {
	pool *pgxpool.Pool
	sys  *workers.SysConfig
}

// NewPgStore 建 PG 存储。
func NewPgStore(pool *pgxpool.Pool, sys *workers.SysConfig) *PgStore {
	return &PgStore{pool: pool, sys: sys}
}

// RecentPlayStarts 数近 minutes 分钟的真实起播事件（闲置闸判据；
// 读失败按 0 不拦活，与既有工人同口径）。
func (s *PgStore) RecentPlayStarts(ctx context.Context, minutes int) (int, error) {
	cutoff := time.Now().Add(-time.Duration(minutes) * time.Minute)
	var n int
	err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM emby_play_start_events
		WHERE created_at >= $1`, cutoff).Scan(&n)
	if err != nil {
		return 0, nil
	}
	return n, nil
}

// FollowNext 是追剧档候选：在追剧集的下一未播集 id 列表。
func (s *PgStore) FollowNext(ctx context.Context, limit int) ([]int64, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT item_id FROM (
			SELECT e.id AS item_id,
				ROW_NUMBER() OVER (
					PARTITION BY f.user_id, f.series_item_id
					ORDER BY e.season_number NULLS LAST,
					         e.episode_number NULLS LAST, e.id) AS rn,
				e.date_added AS added
			FROM emby_series_follows f
			JOIN emby_items e
			  ON e.series_id = f.series_item_id
			 AND e.item_type = 'episode'
			 AND e.deleted_at IS NULL AND e.merged_into_id IS NULL
			 AND e.file_path LIKE 'mount://%'
			 AND COALESCE(e.drive_file_id, '') <> ''
			WHERE f.status = 'active'
			  AND NOT EXISTS (
				SELECT 1 FROM emby_user_media_data d
				WHERE d.user_id = f.user_id AND d.item_id = e.id
				  AND d.played)
		) nxt
		WHERE rn = 1
		ORDER BY added DESC NULLS LAST
		LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ResumeRows 是继续观看档的原始行（窗由规划层算）。since 非零时
// 只收 last_played_at >= since 的近期活跃条目：线上 294 条未看完
// 记录里 24h 内真播过仅 10 条，旧口径按 last_played_at 降序取前 37
// 条会把 8 天前弃看的僵尸条目每 15 分钟反复预热（0 命中）。
func (s *PgStore) ResumeRows(ctx context.Context, limit int, since time.Time) ([]resumeRow, error) {
	var sinceArg any
	if !since.IsZero() {
		sinceArg = since
	}
	rows, err := s.pool.Query(ctx, `
		SELECT d.item_id, d.playback_position_ticks,
			COALESCE(i.duration_ticks, 0),
			COALESCE(d.max_position_ticks, 0),
			COALESCE(i.size, 0)
		FROM emby_user_media_data d
		JOIN emby_items i
		  ON i.id = d.item_id
		 AND i.deleted_at IS NULL AND i.merged_into_id IS NULL
		 AND i.file_path LIKE 'mount://%'
		 AND COALESCE(i.drive_file_id, '') <> ''
		WHERE d.played = false AND d.playback_position_ticks > 0
		  AND ($2::timestamp IS NULL OR d.last_played_at >= $2::timestamp)
		ORDER BY d.last_played_at DESC NULLS LAST
		LIMIT $1`, limit, sinceArg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []resumeRow
	for rows.Next() {
		var r resumeRow
		if err := rows.Scan(&r.ItemID, &r.PositionTicks, &r.DurationTicks,
			&r.MaxPositionTicks, &r.SizeBytes); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// HotItems 是热门新片档候选：近 14 天入库、评分降序。
func (s *PgStore) HotItems(ctx context.Context, limit int) ([]int64, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id FROM emby_items
		WHERE deleted_at IS NULL AND merged_into_id IS NULL
		  AND item_type IN ('movie', 'episode')
		  AND date_added >= now() - interval '14 days'
		  AND file_path LIKE 'mount://%'
		  AND COALESCE(drive_file_id, '') <> ''
		ORDER BY community_rating DESC NULLS LAST, date_added DESC
		LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// SysGet 读 system_configs（读失败回默认）。
func (s *PgStore) SysGet(ctx context.Context, key, def string) string {
	if s.sys == nil {
		return def
	}
	v, err := s.sys.Get(ctx, key, def)
	if err != nil {
		return def
	}
	return v
}

// SysSet 写 system_configs。
func (s *PgStore) SysSet(ctx context.Context, key, value, description string) error {
	if s.sys == nil {
		return nil
	}
	return s.sys.Set(ctx, key, value, description)
}
