package listprojection

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// PgStore 是 Store 的 PG 实现：整库重建一事务。
type PgStore struct {
	pool     *pgxpool.Pool
	imageDir string
}

// NewPgStore 建 PG 存储。
func NewPgStore(pool *pgxpool.Pool, imageDir string) *PgStore {
	return &PgStore{pool: pool, imageDir: imageDir}
}

type targetLib struct {
	ID        int64
	ItemCount *int64
	CoverPath *string
}

// coverTag 复刻 _cover_tag：无封面 → "1"；有封面 → 文件 mtime，读不到 → "1"。
func (s *PgStore) coverTag(coverPath *string) string {
	if coverPath == nil || *coverPath == "" {
		return "1"
	}
	abs := *coverPath
	if !filepath.IsAbs(abs) {
		abs, _ = filepath.Abs(filepath.Join(s.imageDir, abs))
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return "1"
	}
	return fmt.Sprintf("%d", fi.ModTime().Unix())
}

func (s *PgStore) Rebuild(ctx context.Context) (Stats, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Stats{}, err
	}
	defer tx.Rollback(ctx)

	rows, err := tx.Query(ctx, `
		SELECT id, item_count, cover_path FROM emby_libraries
		WHERE is_enabled = TRUE AND COALESCE(is_virtual, FALSE) = FALSE
		ORDER BY id ASC`)
	if err != nil {
		return Stats{}, err
	}
	var libs []targetLib
	for rows.Next() {
		var l targetLib
		if err := rows.Scan(&l.ID, &l.ItemCount, &l.CoverPath); err != nil {
			rows.Close()
			return Stats{}, err
		}
		libs = append(libs, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Stats{}, err
	}

	// build_staging：先清空 staging 再写。
	if _, err := tx.Exec(ctx, `DELETE FROM emby_library_list_projection_staging`); err != nil {
		return Stats{}, err
	}
	now := time.Now()
	type stagedRow struct {
		libraryID     int64
		childCount    int64
		earliestAdded *time.Time
		coverTag      string
	}
	var staged []stagedRow
	for _, lib := range libs {
		var childCount int64
		if lib.ItemCount != nil {
			childCount = *lib.ItemCount
		} else {
			err := tx.QueryRow(ctx, `
				SELECT COUNT(*) FROM emby_items
				WHERE library_id = $1 AND item_type IN ('movie','series')
				  AND merged_into_id IS NULL AND deleted_at IS NULL`, lib.ID).Scan(&childCount)
			if err != nil {
				return Stats{}, err
			}
		}
		var earliest *time.Time
		err := tx.QueryRow(ctx, `
			SELECT MIN(date_added) FROM emby_items
			WHERE library_id = $1 AND item_type IN ('movie','series')
			  AND deleted_at IS NULL`, lib.ID).Scan(&earliest)
		if err != nil {
			return Stats{}, err
		}
		staged = append(staged, stagedRow{
			libraryID:     lib.ID,
			childCount:    childCount,
			earliestAdded: earliest,
			coverTag:      s.coverTag(lib.CoverPath),
		})
	}
	for _, r := range staged {
		if _, err := tx.Exec(ctx, `
			INSERT INTO emby_library_list_projection_staging
			  (library_id, child_count, earliest_added, cover_tag, computed_at)
			VALUES ($1,$2,$3,$4,$5)`,
			r.libraryID, r.childCount, r.earliestAdded, r.coverTag, now); err != nil {
			return Stats{}, err
		}
	}

	// switch_to_staging：校验 staging 覆盖全部目标库。
	targetIDs := map[int64]bool{}
	for _, lib := range libs {
		targetIDs[lib.ID] = true
	}
	srows, err := tx.Query(ctx, `SELECT library_id FROM emby_library_list_projection_staging`)
	if err != nil {
		return Stats{}, err
	}
	stagedIDs := map[int64]bool{}
	for srows.Next() {
		var id int64
		if err := srows.Scan(&id); err != nil {
			srows.Close()
			return Stats{}, err
		}
		stagedIDs[id] = true
	}
	srows.Close()
	if err := srows.Err(); err != nil {
		return Stats{}, err
	}
	var missing []int64
	for id := range targetIDs {
		if !stagedIDs[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		sort.Slice(missing, func(i, j int) bool { return missing[i] < missing[j] })
		return Stats{}, fmt.Errorf("列表投影 staging 覆盖不全，缺库：%v", missing)
	}
	var liveIDs []int64
	lrows, err := tx.Query(ctx, `SELECT library_id FROM emby_library_list_projection`)
	if err != nil {
		return Stats{}, err
	}
	for lrows.Next() {
		var id int64
		if err := lrows.Scan(&id); err != nil {
			lrows.Close()
			return Stats{}, err
		}
		liveIDs = append(liveIDs, id)
	}
	lrows.Close()
	if err := lrows.Err(); err != nil {
		return Stats{}, err
	}
	deleted := 0
	for _, id := range liveIDs {
		if !targetIDs[id] {
			deleted++
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM emby_library_list_projection`); err != nil {
		return Stats{}, err
	}
	switched := 0
	sortedTargets := make([]int64, 0, len(targetIDs))
	for id := range targetIDs {
		sortedTargets = append(sortedTargets, id)
	}
	sort.Slice(sortedTargets, func(i, j int) bool { return sortedTargets[i] < sortedTargets[j] })
	stagedByID := map[int64]stagedRow{}
	for _, r := range staged {
		stagedByID[r.libraryID] = r
	}
	for _, id := range sortedTargets {
		r := stagedByID[id]
		if _, err := tx.Exec(ctx, `
			INSERT INTO emby_library_list_projection
			  (library_id, child_count, earliest_added, cover_tag, computed_at)
			VALUES ($1,$2,$3,$4,$5)`,
			r.libraryID, r.childCount, r.earliestAdded, r.coverTag, now); err != nil {
			return Stats{}, err
		}
		switched++
	}
	if err := tx.Commit(ctx); err != nil {
		return Stats{}, err
	}
	return Stats{Libraries: len(libs), Updated: switched, Deleted: deleted}, nil
}
