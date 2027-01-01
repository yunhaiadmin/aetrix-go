// items.go 是 emby_items（MediaItem）在 tg_bot 消费面的行形态与
// 基础查询（digest / inline / queries / posters 共用）。
package tgbot

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// Item 是 MediaItem 的 tg_bot 消费列形态。
type Item struct {
	ID               int64
	Name             string
	ItemType         string
	GUID             string
	SeriesID         *int64
	ParentID         *int64
	SeasonNumber     *int
	EpisodeNumber    *int
	DateAdded        *time.Time
	ProductionYear   *int
	PosterPath       *string
	PrimaryImageURL  *string
	BackdropPath     *string
	BackdropImageURL *string
	SortName         *string
	OriginalTitle    *string
	Aliases          *string
	Tags             *string
	PinyinFull       *string
	PinyinInitials   *string
	PinyinInitialsVariants *string
	Genres           *string
	Studios          *string
	IsHidden         bool
	DeletedAt        *time.Time
	MergedIntoID     *int64
	HasIdentity      bool
	FilePath         *string
	DurationTicks    *int64
	LibraryID        *int64
}

const itemCols = `id, coalesce(name, ''), coalesce(item_type, ''), coalesce(guid, ''),
	series_id, parent_id, season_number, episode_number, date_added,
	production_year, poster_path, primary_image_url, backdrop_path,
	backdrop_image_url, sort_name, original_title, aliases, tags,
	pinyin_full, pinyin_initials, pinyin_initials_variants, genres, studios, coalesce(is_hidden, false),
	deleted_at, merged_into_id, coalesce(has_identity, false), file_path,
	duration_ticks, library_id`

func scanItem(row pgx.Row) (*Item, error) {
	it := &Item{}
	err := row.Scan(&it.ID, &it.Name, &it.ItemType, &it.GUID,
		&it.SeriesID, &it.ParentID, &it.SeasonNumber, &it.EpisodeNumber,
		&it.DateAdded, &it.ProductionYear, &it.PosterPath,
		&it.PrimaryImageURL, &it.BackdropPath, &it.BackdropImageURL,
		&it.SortName, &it.OriginalTitle, &it.Aliases, &it.Tags,
		&it.PinyinFull, &it.PinyinInitials, &it.PinyinInitialsVariants, &it.Genres, &it.Studios,
		&it.IsHidden, &it.DeletedAt, &it.MergedIntoID, &it.HasIdentity,
		&it.FilePath, &it.DurationTicks, &it.LibraryID)
	if err != nil {
		return nil, err
	}
	return it, nil
}

func scanItems(rows pgx.Rows) ([]*Item, error) {
	defer rows.Close()
	var out []*Item
	for rows.Next() {
		it, err := scanItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// ItemByID 按 id 取一条（不存在回 nil）。
func (b *Bot) ItemByID(ctx context.Context, id int64) *Item {
	it, err := scanItem(b.Pool.QueryRow(ctx,
		`SELECT `+itemCols+` FROM emby_items WHERE id = $1`, id))
	if err != nil {
		return nil
	}
	return it
}

// ItemsByIDs 批量取条（id → 行）。
func (b *Bot) ItemsByIDs(ctx context.Context, ids []int64) map[int64]*Item {
	out := map[int64]*Item{}
	if len(ids) == 0 {
		return out
	}
	rows, err := b.Pool.Query(ctx,
		`SELECT `+itemCols+` FROM emby_items WHERE id = ANY($1)`, ids)
	if err != nil {
		return out
	}
	items, err := scanItems(rows)
	if err != nil {
		return out
	}
	for _, it := range items {
		out[it.ID] = it
	}
	return out
}

// ImageURL 对齐 emby_server.api._image_url（kind=Primary 用
// primary_image_url 或 poster_path；Backdrop 用 backdrop 系）。
func ImageURL(base string, item *Item, kind string) string {
	var src *string
	if kind == "Primary" {
		src = item.PrimaryImageURL
		if src == nil || *src == "" {
			src = item.PosterPath
		}
	} else {
		src = item.BackdropImageURL
		if src == nil || *src == "" {
			src = item.BackdropPath
		}
	}
	if src == nil || *src == "" {
		return ""
	}
	if strings_HasHTTPPrefix(*src) {
		return *src
	}
	return base + "/emby/Items/" + item.GUID + "/Images/" + kind
}

func strings_HasHTTPPrefix(s string) bool {
	return len(s) >= 4 && s[:4] == "http"
}
