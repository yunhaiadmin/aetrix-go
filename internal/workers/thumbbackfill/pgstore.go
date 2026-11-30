package thumbbackfill

import (
	"context"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// pgStore 是 Store 的 pgx 实现：每工人一个独立小连接池（框架纪律，
// 不与主链路共池）。表结构与现行完全一致，不做任何 DDL。
type pgStore struct {
	pool *pgxpool.Pool
	sys  *workers.SysConfig
}

// NewPgStore 用给定池建 Store。
func NewPgStore(pool *pgxpool.Pool) Store {
	return &pgStore{pool: pool, sys: workers.NewSysConfig(pool)}
}

func (s *pgStore) Watermark(ctx context.Context) (int64, error) {
	v, err := s.sys.Get(ctx, WatermarkKey, "0")
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return 0, nil // 非法值按 0（Python int() 失败回 0）
	}
	return n, nil
}

func (s *pgStore) FetchBatch(ctx context.Context, after int64, limit int) ([]ItemRow, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, poster_path, backdrop_path
		FROM emby_items
		WHERE id > $1
		ORDER BY id
		LIMIT $2`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ItemRow
	for rows.Next() {
		var (
			id               int64
			poster, backdrop *string
		)
		if err := rows.Scan(&id, &poster, &backdrop); err != nil {
			return nil, err
		}
		row := ItemRow{ID: id}
		if poster != nil {
			row.Poster = *poster
		}
		if backdrop != nil {
			row.Backdrop = *backdrop
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s *pgStore) AnyScanning(ctx context.Context) (bool, error) {
	var scanning bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM emby_libraries WHERE is_scanning)`).Scan(&scanning)
	return scanning, err
}

func (s *pgStore) SaveWatermark(ctx context.Context, watermark int64) error {
	return s.sys.Set(ctx, WatermarkKey, strconv.FormatInt(watermark, 10), WatermarkDesc)
}
