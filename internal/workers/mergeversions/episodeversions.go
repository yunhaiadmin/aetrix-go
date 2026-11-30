package mergeversions

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/filenamemeta"
)

// episode_versions.py 的单集多版本合并（在调用方事务内执行，
// 本函数不提交——与 Python 的 merge_episode_versions 同口径）。

type episodeStats struct {
	Groups           int
	Merged           int
	Promoted         int
	UnmergedOrphans  int
	RepointedOrphans int
	SkippedNoTMDB    int
}

func resolutionHeight(it *item) int {
	if it.Height != nil && *it.Height != 0 {
		return *it.Height
	}
	res := filenamemeta.ParseFilename(strVal(it.FilePath)).Resolution
	if res != "" {
		_, h := filenamemeta.ResolutionToWH(res)
		return h
	}
	return 0
}

// choosePrimary 对应 episode_versions 的主行选举：
// max by (高度, size, -id)。
func choosePrimaryEpisode(items []*item) *item {
	best := items[0]
	bestKey := [3]int64{int64(resolutionHeight(best)), sizeOr0(best), -best.ID}
	for _, it := range items[1:] {
		k := [3]int64{int64(resolutionHeight(it)), sizeOr0(it), -it.ID}
		if k[0] > bestKey[0] || (k[0] == bestKey[0] &&
			(k[1] > bestKey[1] || (k[1] == bestKey[1] && k[2] > bestKey[2]))) {
			best, bestKey = it, k
		}
	}
	return best
}

func sizeOr0(it *item) int64 {
	if it.Size == nil {
		return 0
	}
	return *it.Size
}

// mergeEpisodeVersions 对应 merge_episode_versions(db, library_id)。
func (r *Runner) mergeEpisodeVersions(ctx context.Context, q dbtx, libraryID int64) (*episodeStats, error) {
	stats := &episodeStats{}
	if !r.episodeVersionsEnabled() {
		return stats, nil
	}
	libFilter := ""
	args := []any{}
	if libraryID != 0 {
		libFilter = " AND library_id = $1"
		args = append(args, libraryID)
	}
	rows, err := q.Query(ctx, `
		SELECT library_id, series_id, season_number, episode_number
		  FROM emby_items
		 WHERE item_type = 'episode' AND deleted_at IS NULL
		   AND series_id IS NOT NULL AND season_number IS NOT NULL
		   AND episode_number IS NOT NULL`+libFilter+`
		 GROUP BY library_id, series_id, season_number, episode_number
		HAVING COUNT(*) FILTER (WHERE merged_into_id IS NULL) > 1
		 ORDER BY library_id, series_id, season_number, episode_number`, args...)
	if err != nil {
		return stats, err
	}
	type gkey struct {
		lib, series   int64
		season, ep    int
	}
	var groupKeys []gkey
	for rows.Next() {
		var g gkey
		if err := rows.Scan(&g.lib, &g.series, &g.season, &g.ep); err != nil {
			rows.Close()
			return stats, err
		}
		groupKeys = append(groupKeys, g)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return stats, err
	}
	for _, g := range groupKeys {
		// N4-1 门：series 行存在且 tmdb 为空 → 整组跳过。
		var seriesTMDB *string
		err := q.QueryRow(ctx,
			`SELECT tmdb_id FROM emby_items WHERE id = $1`, g.series).
			Scan(&seriesTMDB)
		if err == nil {
			if strStrip(seriesTMDB) == "" {
				stats.SkippedNoTMDB++
				continue
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return stats, err
		}
		items, err := queryItems(ctx, q, `
			SELECT `+itemCols+` FROM emby_items
			 WHERE item_type = 'episode' AND deleted_at IS NULL
			   AND library_id = $1 AND series_id = $2
			   AND season_number = $3 AND episode_number = $4
			 ORDER BY id`, g.lib, g.series, g.season, g.ep)
		if err != nil {
			return stats, err
		}
		if len(items) < 2 {
			continue
		}
		stats.Groups++
		primary := choosePrimaryEpisode(items)
		for _, it := range items {
			if it.ID == primary.ID {
				if it.MergedIntoID != nil {
					if err := clearMergedRestore(ctx, q, it); err != nil {
						return stats, err
					}
					stats.Promoted++
				}
			} else if it.MergedIntoID == nil || *it.MergedIntoID != primary.ID {
				if err := setMergedSettle(ctx, q, it, primary.ID); err != nil {
					return stats, err
				}
				stats.Merged++
			}
		}
	}
	// 孤儿回收：merged 目标已死/已合的集改指存活根或解合。
	orphans, err := queryItems(ctx, q, `
		SELECT `+itemCols+` FROM emby_items
		 WHERE item_type = 'episode' AND deleted_at IS NULL
		   AND merged_into_id IS NOT NULL`+libFilter+`
		 ORDER BY id`, args...)
	if err != nil {
		return stats, err
	}
	alive := map[int64]bool{}
	{
		ids := make([]int64, 0, len(orphans))
		seen := map[int64]bool{}
		for _, o := range orphans {
			if o.MergedIntoID != nil && !seen[*o.MergedIntoID] {
				seen[*o.MergedIntoID] = true
				ids = append(ids, *o.MergedIntoID)
			}
		}
		if len(ids) > 0 {
			trows, err := q.Query(ctx, `
				SELECT id FROM emby_items
				 WHERE id = ANY($1) AND deleted_at IS NULL
				   AND merged_into_id IS NULL`, ids)
			if err != nil {
				return stats, err
			}
			defer trows.Close()
			for trows.Next() {
				var id int64
				if err := trows.Scan(&id); err != nil {
					return stats, err
				}
				alive[id] = true
			}
			if err := trows.Err(); err != nil {
				return stats, err
			}
			trows.Close()
		}
	}
	for _, o := range orphans {
		if o.MergedIntoID != nil && alive[*o.MergedIntoID] {
			continue
		}
		root, err := r.liveMergeRootID(ctx, q, o)
		if err != nil {
			return stats, err
		}
		if root != nil {
			if err := setMergedSettle(ctx, q, o, *root); err != nil {
				return stats, err
			}
			stats.RepointedOrphans++
		} else {
			if err := clearMergedRestore(ctx, q, o); err != nil {
				return stats, err
			}
			stats.UnmergedOrphans++
		}
	}
	return stats, nil
}

// liveMergeRootID 对应 _live_merge_root_id（含已删行逐行追链，
// 环与 64 步上限同口径）。
func (r *Runner) liveMergeRootID(ctx context.Context, q dbtx, it *item) (*int64, error) {
	cur := it.MergedIntoID
	seen := map[int64]bool{}
	for cur != nil && len(seen) <= 64 {
		if seen[*cur] {
			return nil, nil
		}
		seen[*cur] = true
		var deletedAt *time.Time
		var next *int64
		err := q.QueryRow(ctx, `
			SELECT deleted_at, merged_into_id FROM emby_items
			 WHERE id = $1`, *cur).Scan(&deletedAt, &next)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, nil
			}
			return nil, err
		}
		if deletedAt == nil && next == nil {
			return cur, nil
		}
		cur = next
	}
	return nil, nil
}
