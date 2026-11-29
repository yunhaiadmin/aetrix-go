package workers

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SysConfig 是 system_configs 表的读写通道（键值口径与 Python 的
// backend.integrations.store 对齐：key 唯一、value 文本、description
// 只在插入时写）。第 2 步 relay/readapi 各有一份只读实现，本包是工人
// 侧的读写实现——工人要推进水位，必须能写；后续步骤收敛为一套时以
// 本包的读写形态为准（规格 §3.9）。
type SysConfig struct {
	pool *pgxpool.Pool
}

func NewSysConfig(pool *pgxpool.Pool) *SysConfig { return &SysConfig{pool: pool} }

// Get 读一个键；行不存在返回 def（不算错误）。
func (s *SysConfig) Get(ctx context.Context, key, def string) (string, error) {
	var v *string
	err := s.pool.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = $1`, key).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return def, nil
	}
	if err != nil {
		return "", err
	}
	if v == nil {
		return def, nil
	}
	return *v, nil
}

// SetTx 在给定事务内 upsert 一个键：已有行只改 value（description
// 保留原值，与 Python write_values 的行为一致）；新行带 description。
// 提交时机由调用方事务决定（与 Python「只写不提交」口径一致）。
func (s *SysConfig) SetTx(ctx context.Context, tx pgx.Tx, key, value, description string) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO system_configs (key, value, description)
		VALUES ($1, $2, $3)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`,
		key, value, description)
	return err
}

// Set 是 SetTx 的单键自带事务便捷版。
func (s *SysConfig) Set(ctx context.Context, key, value, description string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := s.SetTx(ctx, tx, key, value, description); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
