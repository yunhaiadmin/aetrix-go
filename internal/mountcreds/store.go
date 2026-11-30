package mountcreds

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PgStore 是 SourceCredentialStore 的 pgx 实现：查 mount_credentials
// 中 scope='source' 且 mount_id 命中的首行（与 Python 的
// .filter(...).first() 同口径，无显式排序）。
type PgStore struct {
	pool *pgxpool.Pool
}

// NewPgStore 建 PG 存储。
func NewPgStore(pool *pgxpool.Pool) *PgStore {
	return &PgStore{pool: pool}
}

// SourceCredentialRow 实现 SourceCredentialStore。
func (s *PgStore) SourceCredentialRow(ctx context.Context, mountID int64) (*CredentialRow, error) {
	var row CredentialRow
	var sealed, keyID, status *string
	err := s.pool.QueryRow(ctx,
		`SELECT sealed_credential, key_id, status FROM mount_credentials
		  WHERE mount_id = $1 AND scope = 'source' LIMIT 1`, mountID,
	).Scan(&sealed, &keyID, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if sealed != nil {
		row.SealedCredential = *sealed
	}
	if keyID != nil {
		row.KeyID = *keyID
	}
	if status != nil {
		row.Status = *status
	}
	return &row, nil
}
