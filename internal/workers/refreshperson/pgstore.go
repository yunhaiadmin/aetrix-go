package refreshperson

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// PgStore 是 Store 的 PG 实现。
type PgStore struct {
	pool *pgxpool.Pool
}

// NewPgStore 建 PG 存储。
func NewPgStore(pool *pgxpool.Pool) *PgStore { return &PgStore{pool: pool} }

// Deduplicate 复刻 deduplicate_persons：单条窗口函数 DELETE。
func (s *PgStore) Deduplicate(ctx context.Context) (int, error) {
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM emby_people
		WHERE id IN (
			SELECT id FROM (
				SELECT id,
				       ROW_NUMBER() OVER (
				           PARTITION BY item_id, person_tmdb_id
				           ORDER BY (image IS NULL OR image = ''), id ASC
				       ) AS rn
				FROM emby_people
				WHERE person_tmdb_id IS NOT NULL AND person_tmdb_id != ''
				  AND person_tmdb_id != 'none'
			) ranked
			WHERE rn > 1
		)`)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

func scanPersons(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
	Close()
}) ([]Person, error) {
	var out []Person
	for rows.Next() {
		var p Person
		if err := rows.Scan(&p.ID, &p.ItemID, &p.Name, &p.Role, &p.Image, &p.PersonTmdbID); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

const personCols = `id, item_id, name, role, image, person_tmdb_id`

func (s *PgStore) PersonsMissingImage(ctx context.Context, limit int) ([]Person, error) {
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT %s FROM emby_people
		WHERE person_tmdb_id IS NOT NULL AND person_tmdb_id != ''
		  AND person_tmdb_id != $2
		  AND (image IS NULL OR image = '')
		ORDER BY id DESC
		LIMIT $1`, personCols), limit*4, NoTmdbMark)
	if err != nil {
		return nil, err
	}
	return scanPersons(rows)
}

func (s *PgStore) PersonsWithoutTmdbID(ctx context.Context, limit int) ([]Person, error) {
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT %s FROM emby_people
		WHERE (person_tmdb_id IS NULL OR person_tmdb_id = '')
		  AND (image IS NULL OR image = '')
		ORDER BY id DESC
		LIMIT $1`, personCols), limit*4)
	if err != nil {
		return nil, err
	}
	return scanPersons(rows)
}

func (s *PgStore) UpdatePerson(ctx context.Context, id int64, upd PersonUpdate) error {
	var sets []string
	var args []any
	args = append(args, id)
	i := 1
	if upd.Image != nil {
		i++
		sets = append(sets, fmt.Sprintf("image = $%d", i))
		args = append(args, *upd.Image)
	}
	if upd.PersonTmdbID != nil {
		i++
		sets = append(sets, fmt.Sprintf("person_tmdb_id = $%d", i))
		args = append(args, *upd.PersonTmdbID)
	}
	if upd.Role != nil {
		i++
		sets = append(sets, fmt.Sprintf("role = $%d", i))
		args = append(args, *upd.Role)
	}
	if len(sets) == 0 {
		return nil
	}
	_, err := s.pool.Exec(ctx, fmt.Sprintf(
		`UPDATE emby_people SET %s WHERE id = $1`, strings.Join(sets, ", ")), args...)
	return err
}

func (s *PgStore) ItemsNeedingDouban(ctx context.Context, limit int) ([]DoubanItem, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT item_id FROM emby_people
		WHERE (image IS NULL OR image = '')
		   OR role IS NULL OR role = ''
		GROUP BY item_id
		ORDER BY MAX(id) DESC
		LIMIT $1`, limit*10)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	irows, err := s.pool.Query(ctx, `
		SELECT id, name, production_year, item_type FROM emby_items
		WHERE id = ANY($1) AND item_type IN ('series','movie')`, ids)
	if err != nil {
		return nil, err
	}
	defer irows.Close()
	byID := map[int64]DoubanItem{}
	for irows.Next() {
		var it DoubanItem
		if err := irows.Scan(&it.ID, &it.Name, &it.ProductionYear, &it.ItemType); err != nil {
			return nil, err
		}
		byID[it.ID] = it
	}
	if err := irows.Err(); err != nil {
		return nil, err
	}
	// 按缺头像演员最大 id 倒序（即 ids 的顺序）返回。
	var out []DoubanItem
	for _, id := range ids {
		if it, ok := byID[id]; ok {
			out = append(out, it)
		}
	}
	return out, nil
}

func (s *PgStore) PersonsForItem(ctx context.Context, itemID int64) ([]Person, error) {
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT %s FROM emby_people
		WHERE item_id = $1
		ORDER BY id ASC`, personCols), itemID)
	if err != nil {
		return nil, err
	}
	return scanPersons(rows)
}
