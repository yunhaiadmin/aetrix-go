package seeksvc

// emby_items 的行面与 media_seek 的库内匹配/海报口径。

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
)

// ItemRow 是 emby_items 在求片簇里用到的列面。
type ItemRow struct {
	ID              int64
	GUID            string
	Name            string
	ItemType        string
	ProductionYear  *int64
	TMDBID          string
	PosterPath      string
	PrimaryImageURL string
	ParentID        *int64
	SeriesID        *int64
	LibraryID       *int64
	MergedIntoID    *int64
	IsHidden        bool
	DeletedAt       *time.Time
	DateAdded       *time.Time
}

const itemCols = `id, guid, name, item_type, production_year, tmdb_id,
	poster_path, primary_image_url, parent_id, series_id, library_id,
	merged_into_id, is_hidden, deleted_at, date_added`

func scanItem(row interface{ Scan(dest ...any) error }) (*ItemRow, error) {
	it := &ItemRow{}
	var guid, name, itemType, tmdb, poster, primary *string
	var hidden *bool
	err := row.Scan(&it.ID, &guid, &name, &itemType, &it.ProductionYear,
		&tmdb, &poster, &primary, &it.ParentID, &it.SeriesID, &it.LibraryID,
		&it.MergedIntoID, &hidden, &it.DeletedAt, &it.DateAdded)
	if err != nil {
		return nil, err
	}
	it.GUID = strOr(guid, "")
	it.Name = strOr(name, "")
	it.ItemType = strOr(itemType, "")
	it.TMDBID = strOr(tmdb, "")
	it.PosterPath = strOr(poster, "")
	it.PrimaryImageURL = strOr(primary, "")
	it.IsHidden = hidden != nil && *hidden
	return it, nil
}

func strOr(p *string, def string) string {
	if p == nil {
		return def
	}
	return *p
}

// typeMatch 对齐 media_seek._TYPE_MATCH。
func typeMatch(mediaType string) []string {
	switch mediaType {
	case "movie":
		return []string{"movie"}
	case "series", "anime":
		return []string{"series"}
	}
	return nil
}

// libraryHit 对齐 media_seek.library_hit：先 tmdb 精确、再片名 ILIKE。
func (s *Service) libraryHit(ctx context.Context, q Querier, tmdbID *string, name string, mediaType *string, year *string) (*ItemRow, error) {
	tmdbText := ""
	if tmdbID != nil {
		tmdbText = strings.TrimSpace(*tmdbID)
	}
	types := []string(nil)
	if mediaType != nil {
		types = typeMatch(*mediaType)
	}
	if tmdbText != "" {
		sql := `SELECT ` + itemCols + ` FROM emby_items
			WHERE tmdb_id = $1 AND deleted_at IS NULL AND is_hidden = false`
		args := []any{tmdbText}
		if types != nil {
			sql += ` AND item_type = ANY($2)`
			args = append(args, types)
		}
		sql += ` ORDER BY date_added DESC LIMIT 1`
		it, err := scanItem(q.QueryRow(ctx, sql, args...))
		if err == nil {
			return it, nil
		}
		if err != pgx.ErrNoRows {
			return nil, err
		}
	}
	keyword := strings.TrimSpace(name)
	if keyword == "" {
		return nil, nil
	}
	if len(keyword) < 2 && isASCII(keyword) {
		return nil, nil
	}
	sql := `SELECT ` + itemCols + ` FROM emby_items
		WHERE name ILIKE $1 ESCAPE '\' AND deleted_at IS NULL AND is_hidden = false`
	args := []any{"%" + dbx.EscapeLike(keyword) + "%"}
	n := 2
	if types != nil {
		sql += ` AND item_type = ANY($` + strconv.Itoa(n) + `)`
		args = append(args, types)
		n++
	}
	if year != nil {
		if y, err := strconv.ParseInt(strings.TrimSpace(*year), 10, 64); err == nil {
			sql += ` AND (production_year IS NULL OR production_year = $` + strconv.Itoa(n) + `)`
			args = append(args, y)
		}
	}
	sql += ` ORDER BY date_added DESC LIMIT 1`
	it, err := scanItem(q.QueryRow(ctx, sql, args...))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return it, err
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// findLibraryMatch 对齐 media_seek.find_library_match（library_hit
// 的三元组入参形态）。
func (s *Service) findLibraryMatch(ctx context.Context, q Querier, req *RequestRow) (*ItemRow, error) {
	return s.libraryHit(ctx, q, req.TMDBID, req.MovieName, req.Type, req.Year)
}

// findLibraryItem 对齐 store 面的 find_library_item：命中回
// (true, 行)；优先 item_type in (movie, series)，其次任意可见行。
func (s *Service) findLibraryItem(ctx context.Context, q Querier, tmdbID string) (bool, *ItemRow, error) {
	tmdbText := strings.TrimSpace(tmdbID)
	if tmdbText == "" {
		return false, nil, nil
	}
	it, err := scanItem(q.QueryRow(ctx,
		`SELECT `+itemCols+` FROM emby_items
		 WHERE tmdb_id = $1 AND deleted_at IS NULL AND is_hidden = false
		   AND item_type IN ('movie', 'series')
		 ORDER BY (merged_into_id IS NOT NULL), id LIMIT 1`, tmdbText))
	if err == nil {
		return true, it, nil
	}
	if err != pgx.ErrNoRows {
		return false, nil, err
	}
	it, err = scanItem(q.QueryRow(ctx,
		`SELECT `+itemCols+` FROM emby_items
		 WHERE tmdb_id = $1 AND deleted_at IS NULL AND is_hidden = false
		 ORDER BY id LIMIT 1`, tmdbText))
	if err == pgx.ErrNoRows {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	return true, it, nil
}

// imageDir 对齐 readapi/covers.go 的图目录口径（_plaza_poster_url
// 的 is_cached_path 判定基底，与 readapi 同源同实现）。
func (s *Service) imageDir() string {
	if v := s.envGet("EMBY_IMAGE_DIR", ""); v != "" {
		return v
	}
	cacheDir := s.envGet("EMBY_CACHE_DIR", "/tmp/aetrix_cache")
	return filepath.Join(cacheDir, "images")
}

// isCachedPath 对齐 image_store.is_cached_path。
func (s *Service) isCachedPath(path string) bool {
	path = strings.TrimSpace(path)
	if path == "" || strings.HasPrefix(path, "http") {
		return false
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	absDir, err := filepath.Abs(s.imageDir())
	if err != nil {
		return false
	}
	return strings.HasPrefix(absPath, absDir+string(filepath.Separator))
}

// plazaPosterURL 对齐 media_seek._plaza_poster_url。
func (s *Service) plazaPosterURL(item *ItemRow) any {
	if item == nil {
		return nil
	}
	poster := strings.TrimSpace(item.PosterPath)
	if poster != "" && s.isCachedPath(poster) {
		if info, err := os.Stat(poster); err == nil && !info.IsDir() {
			return "/emby/Items/" + item.GUID + "/Images/Primary"
		}
	}
	primary := strings.TrimSpace(item.PrimaryImageURL)
	if primary != "" {
		return primary
	}
	return nil
}

// artworkOverrideURL 对齐 item_artwork.override_url（开关 env
// ITEM_ARTWORK_OVERRIDE_ENABLED>0 时读 emby_item_artwork_overrides）。
func (s *Service) artworkOverrideURL(ctx context.Context, q Querier, itemID int64, kind string) any {
	raw := strings.TrimSpace(s.envGet("ITEM_ARTWORK_OVERRIDE_ENABLED", "0"))
	enabled, _ := strconv.Atoi(raw)
	if enabled <= 0 {
		return nil
	}
	if kind != "Primary" && kind != "Backdrop" {
		return nil
	}
	var url *string
	err := q.QueryRow(ctx,
		`SELECT image_url FROM emby_item_artwork_overrides
		 WHERE item_id = $1 AND kind = $2`, itemID, kind).Scan(&url)
	if err != nil || url == nil {
		return nil
	}
	return *url
}

// seasonPosterURL 对齐 emby_server/api.season_poster_url。
func (s *Service) seasonPosterURL(ctx context.Context, q Querier, item *ItemRow) any {
	if ov := s.artworkOverrideURL(ctx, q, item.ID, "Primary"); ov != nil {
		return "/emby/Items/" + item.GUID + "/Images/Primary"
	}
	if strings.TrimSpace(item.PosterPath) != "" || strings.TrimSpace(item.PrimaryImageURL) != "" {
		return "/emby/Items/" + item.GUID + "/Images/Primary"
	}
	if item.ItemType != "season" {
		return nil
	}
	var parent *ItemRow
	var err error
	if item.ParentID != nil {
		parent, err = s.itemByID(ctx, q, *item.ParentID)
		if err != nil {
			return nil
		}
	}
	if parent == nil && item.SeriesID != nil {
		parent, err = s.itemByID(ctx, q, *item.SeriesID)
		if err != nil {
			return nil
		}
	}
	if parent == nil || parent.DeletedAt != nil {
		return nil
	}
	if strings.TrimSpace(parent.PosterPath) != "" || strings.TrimSpace(parent.PrimaryImageURL) != "" {
		return "/emby/Items/" + parent.GUID + "/Images/Primary"
	}
	return nil
}

// itemByID 按主键取条目（不存在回 nil）。
func (s *Service) itemByID(ctx context.Context, q Querier, id int64) (*ItemRow, error) {
	it, err := scanItem(q.QueryRow(ctx,
		`SELECT `+itemCols+` FROM emby_items WHERE id = $1`, id))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return it, err
}
