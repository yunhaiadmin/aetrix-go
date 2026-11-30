package itemproj

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// PgStore 是 Store 的 PG 实现：增量重建一事务。
type PgStore struct {
	pool *pgxpool.Pool
}

// NewPgStore 建 PG 存储。
func NewPgStore(pool *pgxpool.Pool) *PgStore { return &PgStore{pool: pool} }

func (s *PgStore) Rebuild(ctx context.Context) (Stats, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Stats{}, err
	}
	defer tx.Rollback(ctx)

	rows, err := tx.Query(ctx, `
		SELECT id FROM emby_libraries
		WHERE is_enabled = TRUE AND COALESCE(is_virtual, FALSE) = FALSE
		ORDER BY id ASC`)
	if err != nil {
		return Stats{}, err
	}
	var libIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return Stats{}, err
		}
		libIDs = append(libIDs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Stats{}, err
	}
	targetIDs := map[int64]bool{}
	for _, id := range libIDs {
		targetIDs[id] = true
	}

	erows, err := tx.Query(ctx, `
		SELECT item_id, library_id, title_key, year_key
		FROM emby_item_sort_projection`)
	if err != nil {
		return Stats{}, err
	}
	existing := map[int64]ExistingRow{}
	for erows.Next() {
		var r ExistingRow
		if err := erows.Scan(&r.ItemID, &r.LibraryID, &r.TitleKey, &r.YearKey); err != nil {
			erows.Close()
			return Stats{}, err
		}
		existing[r.ItemID] = r
	}
	erows.Close()
	if err := erows.Err(); err != nil {
		return Stats{}, err
	}

	now := time.Now()
	updated := 0
	liveIDs := map[int64]map[int64]bool{}
	for _, libID := range libIDs {
		liveIDs[libID] = map[int64]bool{}
		irows, err := tx.Query(ctx, `
			SELECT id, name, production_year FROM emby_items
			WHERE library_id = $1 AND item_type IN ('movie','series')
			  AND merged_into_id IS NULL AND is_hidden = FALSE
			  AND deleted_at IS NULL
			ORDER BY id ASC`, libID)
		if err != nil {
			return Stats{}, err
		}
		var items []LiveItem
		for irows.Next() {
			var it LiveItem
			var name *string
			if err := irows.Scan(&it.ID, &name, &it.ProductionYear); err != nil {
				irows.Close()
				return Stats{}, err
			}
			if name != nil {
				it.Name = *name
			}
			it.LibraryID = libID
			items = append(items, it)
		}
		irows.Close()
		if err := irows.Err(); err != nil {
			return Stats{}, err
		}
		for _, item := range items {
			liveIDs[libID][item.ID] = true
			titleKey, yearKey := ComputeKeys(item)
			row, ok := existing[item.ID]
			if !ok {
				if _, err := tx.Exec(ctx, `
					INSERT INTO emby_item_sort_projection
					  (item_id, library_id, title_key, year_key, computed_at)
					VALUES ($1,$2,$3,$4,$5)`,
					item.ID, libID, titleKey, yearKey, now); err != nil {
					return Stats{}, err
				}
				existing[item.ID] = ExistingRow{
					ItemID: item.ID, LibraryID: libID,
					TitleKey: titleKey, YearKey: yearKey,
				}
				updated++
				continue
			}
			// 脏检查只认键比较（MediaItem 无 updated_at）。
			if row.LibraryID != libID || row.TitleKey != titleKey ||
				!intPtrEqual(row.YearKey, yearKey) {
				if _, err := tx.Exec(ctx, `
					UPDATE emby_item_sort_projection
					SET library_id = $2, title_key = $3, year_key = $4, computed_at = $5
					WHERE item_id = $1`,
					item.ID, libID, titleKey, yearKey, now); err != nil {
					return Stats{}, err
				}
				existing[item.ID] = ExistingRow{
					ItemID: item.ID, LibraryID: libID,
					TitleKey: titleKey, YearKey: yearKey,
				}
				updated++
			}
		}
	}

	deleted := 0
	for itemID, row := range existing {
		if !targetIDs[row.LibraryID] || !liveIDs[row.LibraryID][itemID] {
			if _, err := tx.Exec(ctx, `
				DELETE FROM emby_item_sort_projection WHERE item_id = $1`, itemID); err != nil {
				return Stats{}, err
			}
			deleted++
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return Stats{}, err
	}
	return Stats{Libraries: len(libIDs), Updated: updated, Deleted: deleted}, nil
}

func intPtrEqual(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
