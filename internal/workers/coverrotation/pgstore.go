package coverrotation

import (
	"context"
	"errors"
	"os"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// PgStore 是 Store 的 PG 实现。
type PgStore struct {
	pool *pgxpool.Pool
	sys  *workers.SysConfig
}

// NewPgStore 建 PG 存储。
func NewPgStore(pool *pgxpool.Pool) *PgStore {
	return &PgStore{pool: pool, sys: workers.NewSysConfig(pool)}
}

// LastRunDate 读上次运行日期（行不存在/空值 → ""）。
func (s *PgStore) LastRunDate(ctx context.Context) (string, error) {
	v, err := s.sys.Get(ctx, LastRunKey, "")
	if err != nil {
		return "", err
	}
	return v, nil
}

// SetLastRunDate 写上次运行日期。
func (s *PgStore) SetLastRunDate(ctx context.Context, day string) error {
	return s.sys.Set(ctx, LastRunKey, day, "")
}

const libraryCols = `id, guid, name, collection_type, kind,
	cover_path, cover_template, cover_title, cover_subtitle,
	cover_source, cover_refresh_mode, COALESCE(cover_auto_regen,false)`

func scanLibrary(row pgx.Row) (*Library, error) {
	var lib Library
	err := row.Scan(&lib.ID, &lib.GUID, &lib.Name, &lib.CollectionType,
		&lib.Kind, &lib.CoverPath, &lib.CoverTemplate, &lib.CoverTitle,
		&lib.CoverSubtitle, &lib.CoverSource, &lib.CoverRefreshMode,
		&lib.CoverAutoRegen)
	if err != nil {
		return nil, err
	}
	return &lib, nil
}

// ListLibraries 按 id 升序读全部库（与 Python run_daily_rotation 的
// order_by(Library.id).all() 一致）。
func (s *PgStore) ListLibraries(ctx context.Context) ([]Library, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+libraryCols+` FROM emby_libraries ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Library
	for rows.Next() {
		lib, err := scanLibrary(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *lib)
	}
	return out, rows.Err()
}

// GetLibrary 按 id 读一个库；不存在返回 (nil, nil)。
func (s *PgStore) GetLibrary(ctx context.Context, id int64) (*Library, error) {
	lib, err := scanLibrary(s.pool.QueryRow(ctx,
		`SELECT `+libraryCols+` FROM emby_libraries WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return lib, nil
}

// usableSource 复刻 library_cover_render._usable_source：http(s) →
// 远程（留给出图阶段下载）；本地路径文件在才可用。
func usableSource(v *string) (string, bool) {
	if v == nil || *v == "" {
		return "", false
	}
	text := *v
	if len(text) >= 7 && (text[:7] == "http://" || (len(text) >= 8 && text[:8] == "https://")) {
		return text, true
	}
	if fi, err := os.Stat(text); err == nil && fi.Mode().IsRegular() {
		return text, true
	}
	return "", false
}

// pickFromRows 是选图的共用筛法：逐行按候选列顺序取第一个可用来源，
// 凑满 limit 即停（与 Python pick_* 的逐行 break 口径一致）。
func pickFromRows(rows pgx.Rows, limit int) []string {
	defer rows.Close()
	var picked []string
	for rows.Next() {
		var first, second *string
		if err := rows.Scan(&first, &second); err != nil {
			continue
		}
		for _, cand := range []*string{first, second} {
			if src, ok := usableSource(cand); ok {
				picked = append(picked, src)
				break
			}
		}
		if len(picked) >= limit {
			break
		}
	}
	return picked
}

// PickPosters 取海报来源：动态库（kind='dynamic'）走成员快照
// （当前代＋rank 序），静态库按 last_scraped_at 倒序取最新入库。
// limit 是目标张数；查询多取 max(limit*4, 20) 行再筛（Python 同口径）。
func (s *PgStore) PickPosters(ctx context.Context, lib Library, limit int) ([]string, error) {
	fetch := limit * 4
	if fetch < 20 {
		fetch = 20
	}
	if strVal(lib.Kind) == "dynamic" {
		gen, ok, err := s.currentDynamicGeneration(ctx, lib.ID)
		if err != nil || !ok {
			return nil, err
		}
		rows, err := s.pool.Query(ctx, `
			SELECT i.poster_path, i.primary_image_url
			FROM emby_dynamic_library_items d
			JOIN emby_items i ON i.id = d.item_id
			WHERE d.library_id = $1 AND d.generation = $2
			ORDER BY d.rank ASC LIMIT $3`, lib.ID, gen, fetch)
		if err != nil {
			return nil, err
		}
		return pickFromRows(rows, limit), nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT poster_path, primary_image_url
		FROM emby_items
		WHERE library_id = $1 AND last_scraped_at IS NOT NULL
		  AND (poster_path IS NOT NULL OR primary_image_url IS NOT NULL)
		ORDER BY last_scraped_at DESC LIMIT $2`, lib.ID, fetch)
	if err != nil {
		return nil, err
	}
	return pickFromRows(rows, limit), nil
}

// PickBackdrop 取横图来源（poster/backdrop 两列口径与 Python
// pick_recent_backdrop / pick_dynamic_library_backdrop 一致）：取
// 20 行内第一个可用者；无 → ""。
func (s *PgStore) PickBackdrop(ctx context.Context, lib Library) (string, error) {
	var rows pgx.Rows
	var err error
	if strVal(lib.Kind) == "dynamic" {
		gen, ok, gerr := s.currentDynamicGeneration(ctx, lib.ID)
		if gerr != nil || !ok {
			return "", gerr
		}
		rows, err = s.pool.Query(ctx, `
			SELECT i.backdrop_path, i.backdrop_image_url
			FROM emby_dynamic_library_items d
			JOIN emby_items i ON i.id = d.item_id
			WHERE d.library_id = $1 AND d.generation = $2
			ORDER BY d.rank ASC LIMIT 20`, lib.ID, gen)
	} else {
		rows, err = s.pool.Query(ctx, `
			SELECT backdrop_path, backdrop_image_url
			FROM emby_items
			WHERE library_id = $1 AND last_scraped_at IS NOT NULL
			  AND (backdrop_path IS NOT NULL OR backdrop_image_url IS NOT NULL)
			ORDER BY last_scraped_at DESC LIMIT 20`, lib.ID)
	}
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var first, second *string
		if err := rows.Scan(&first, &second); err != nil {
			return "", err
		}
		for _, cand := range []*string{first, second} {
			if src, ok := usableSource(cand); ok {
				return src, nil
			}
		}
	}
	return "", rows.Err()
}

// currentDynamicGeneration 复刻 _current_dynamic_generation：当前
// 成员代号（max(generation)）；无成员 → ok=false。
func (s *PgStore) currentDynamicGeneration(ctx context.Context, libraryID int64) (int64, bool, error) {
	var gen *int64
	err := s.pool.QueryRow(ctx,
		`SELECT max(generation) FROM emby_dynamic_library_items WHERE library_id = $1`,
		libraryID).Scan(&gen)
	if err != nil {
		return 0, false, err
	}
	if gen == nil || *gen == 0 {
		return 0, false, nil
	}
	return *gen, true, nil
}

// SaveCover 写回封面：同一事务里先读旧 cover_path 再更新
// cover_path + cover_source='generated'（与 Python
// _write_generated_cover 的字段写回一致；提交成功后旧文件清理由
// 调用方做）。
func (s *PgStore) SaveCover(ctx context.Context, id int64, relPath string) (string, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	var old *string
	err = tx.QueryRow(ctx,
		`SELECT cover_path FROM emby_libraries WHERE id = $1 FOR UPDATE`, id).Scan(&old)
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE emby_libraries SET cover_path = $1, cover_source = 'generated' WHERE id = $2`,
		relPath, id); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return strVal(old), nil
}
