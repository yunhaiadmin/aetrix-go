package mergeversions

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// emby_items 行（B1 用到的列集）。可见性口径与 cedar ORM 的软删
// 过滤一致：默认查询带 deleted_at IS NULL；include_deleted 的
// 少数路径（子行改指、存活根追踪）显式不带。
type item struct {
	ID                int64
	GUID              string
	LibraryID         int64
	ItemType          string
	Name              *string
	ProductionYear    *int
	TMDBID            *string
	IMDBID            *string
	ExternalIDs       *string
	FilePath          *string
	Size              *int64
	Height            *int
	PosterPath        *string
	PrimaryImageURL   *string
	Overview          *string
	EnrichStatus      string
	EnrichAttempts    int
	EnrichNextRetryAt *time.Time
	MergedIntoID      *int64
	DeletedAt         *time.Time
	SeriesID          *int64
	ParentID          *int64
	SeasonNumber      *int
	EpisodeNumber     *int
	ManualUnbound     *bool
	MetadataLocked    bool
	LastScrapedAt     *time.Time
	MetadataSource    *string
	TMDBLooseRepairAt *time.Time
	UpstreamSourceID  *int64
}

const itemCols = `id, COALESCE(guid,''), library_id, item_type, name,
	production_year, tmdb_id, imdb_id, external_ids, file_path, size,
	height, poster_path, primary_image_url, overview,
	COALESCE(enrich_status,''), COALESCE(enrich_attempts,0),
	enrich_next_retry_at, merged_into_id, deleted_at, series_id,
	parent_id, season_number, episode_number, manual_unbound,
	COALESCE(metadata_locked,false), last_scraped_at, metadata_source,
	tmdb_loose_repair_at, upstream_source_id`

func scanItem(row pgx.Row) (*item, error) {
	var it item
	err := row.Scan(&it.ID, &it.GUID, &it.LibraryID, &it.ItemType, &it.Name,
		&it.ProductionYear, &it.TMDBID, &it.IMDBID, &it.ExternalIDs,
		&it.FilePath, &it.Size, &it.Height, &it.PosterPath,
		&it.PrimaryImageURL, &it.Overview, &it.EnrichStatus,
		&it.EnrichAttempts, &it.EnrichNextRetryAt, &it.MergedIntoID,
		&it.DeletedAt, &it.SeriesID, &it.ParentID, &it.SeasonNumber,
		&it.EpisodeNumber, &it.ManualUnbound, &it.MetadataLocked,
		&it.LastScrapedAt, &it.MetadataSource, &it.TMDBLooseRepairAt,
		&it.UpstreamSourceID)
	if err != nil {
		return nil, err
	}
	return &it, nil
}

type dbtx interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func queryItems(ctx context.Context, q dbtx, sql string, args ...any) ([]*item, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*item
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func loadItemByID(ctx context.Context, q dbtx, id int64) (*item, error) {
	it, err := scanItem(q.QueryRow(ctx,
		`SELECT `+itemCols+` FROM emby_items WHERE id = $1`, id))
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return it, nil
}

func strVal(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func strStrip(p *string) string { return strings.TrimSpace(strVal(p)) }

// settleMergedRow 对应 merge_enrich_sync.settle_merged_row：
// pending/enriching → done，其余状态不动。
func settleMergedRow(ctx context.Context, q dbtx, it *item) error {
	if it.EnrichStatus != "pending" && it.EnrichStatus != "enriching" {
		return nil
	}
	if _, err := q.Exec(ctx,
		`UPDATE emby_items SET enrich_status = 'done' WHERE id = $1`, it.ID); err != nil {
		return err
	}
	it.EnrichStatus = "done"
	return nil
}

// setMergedSettle 置 merged_into_id 并 settle 状态。
func setMergedSettle(ctx context.Context, q dbtx, it *item, target int64) error {
	if _, err := q.Exec(ctx,
		`UPDATE emby_items SET merged_into_id = $1 WHERE id = $2`,
		target, it.ID); err != nil {
		return err
	}
	it.MergedIntoID = &target
	return settleMergedRow(ctx, q, it)
}

// setMergedDone 对应 merge_group / season_fold 的直置：
// merged_into_id + enrich_status 直接写 done。
func setMergedDone(ctx context.Context, q dbtx, it *item, target int64) error {
	if _, err := q.Exec(ctx, `
		UPDATE emby_items SET merged_into_id = $1, enrich_status = 'done'
		 WHERE id = $2`, target, it.ID); err != nil {
		return err
	}
	it.MergedIntoID = &target
	it.EnrichStatus = "done"
	return nil
}

// hasOwnMetadata 对应 merge_enrich_sync.has_own_metadata。
func hasOwnMetadata(it *item) bool {
	if it.LastScrapedAt != nil {
		return true
	}
	if strVal(it.PosterPath) != "" || strVal(it.PrimaryImageURL) != "" {
		return true
	}
	if strVal(it.Overview) != "" {
		return true
	}
	src := strVal(it.MetadataSource)
	return src != "" && src != "none"
}

// restoreUnmergedRow 的判定（merge_enrich_sync.restore_unmerged_row）。
func restoreApplies(it *item) bool {
	if it.EnrichStatus != "done" {
		return false
	}
	if it.MetadataLocked {
		return false
	}
	if it.ManualUnbound != nil && *it.ManualUnbound {
		return false
	}
	return !hasOwnMetadata(it)
}

// clearMergedRestore 清 merged_into_id 并按 restore 口径复位补齐状态
// （episode_versions 的 promoted / unmerged_orphans 路径）。
func clearMergedRestore(ctx context.Context, q dbtx, it *item) error {
	if restoreApplies(it) {
		if _, err := q.Exec(ctx, `
			UPDATE emby_items
			   SET merged_into_id = NULL, enrich_status = 'pending',
			       enrich_attempts = 0, enrich_next_retry_at = NULL
			 WHERE id = $1`, it.ID); err != nil {
			return err
		}
		it.EnrichStatus = "pending"
		it.EnrichAttempts = 0
		it.EnrichNextRetryAt = nil
	} else {
		if _, err := q.Exec(ctx,
			`UPDATE emby_items SET merged_into_id = NULL WHERE id = $1`,
			it.ID); err != nil {
			return err
		}
	}
	it.MergedIntoID = nil
	return nil
}
