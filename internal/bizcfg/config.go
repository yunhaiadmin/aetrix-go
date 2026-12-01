// Package bizcfg 是 business-spec R-18 地基的最小形态：system_configs 的
// 单一读取点。业务面（第 6 步 biz 框架与插件）读配置只许走这里，不许
// 各包直查 system_configs 表。
//
// 两条口径与 Python 现行实现对齐：
//   - GetValue：对齐 integrations/store.py 的 get_value——短 TTL 进程内
//     缓存（60 秒，与 readapi store 同口径），写后 Invalidate 立即失效；
//     行存在即 found（哪怕值是空串）。
//   - ReadValue：对齐 integrations/store.py 的 read_value——直查库、不走
//     缓存（rankpush 开关、site_url 等「改完立即生效」读点走这条）。
package bizcfg

import (
	"context"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Querier 抽象 pgxpool 与事务（与仓内既有口径一致）。
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

const cacheTTL = 60 * time.Second

type cacheEntry struct {
	value string
	found bool
	exp   time.Time
}

// Reader 是 system_configs 的单一带缓存读取点。
type Reader struct {
	pool  *pgxpool.Pool
	mu    sync.Mutex
	cache map[string]cacheEntry
}

// New 构造 Reader。
func New(pool *pgxpool.Pool) *Reader {
	return &Reader{pool: pool, cache: make(map[string]cacheEntry)}
}

// GetValue 带缓存读：行存在用行值（哪怕空串），无行 found=false。
func (r *Reader) GetValue(ctx context.Context, key string) (string, bool, error) {
	r.mu.Lock()
	if e, ok := r.cache[key]; ok && time.Now().Before(e.exp) {
		r.mu.Unlock()
		return e.value, e.found, nil
	}
	r.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var v *string
	err := r.pool.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = $1`, key).Scan(&v)
	if err == pgx.ErrNoRows {
		r.store(key, "", false)
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	val := ""
	if v != nil {
		val = *v
	}
	r.store(key, val, true)
	return val, true, nil
}

func (r *Reader) store(key, val string, found bool) {
	r.mu.Lock()
	r.cache[key] = cacheEntry{value: val, found: found, exp: time.Now().Add(cacheTTL)}
	r.mu.Unlock()
}

// GetString 是 GetValue 的便捷形态：无行/出错回缺省（对齐 store.get_value
// 的 (db, key, default) 调用习惯）。
func (r *Reader) GetString(ctx context.Context, key, def string) string {
	v, found, err := r.GetValue(ctx, key)
	if err != nil || !found {
		return def
	}
	return v
}

// ReadValue 直查读（不走缓存）：无行回缺省。
func (r *Reader) ReadValue(ctx context.Context, q Querier, key, def string) (string, error) {
	if q == nil {
		q = r.pool
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var v *string
	err := q.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = $1`, key).Scan(&v)
	if err == pgx.ErrNoRows {
		return def, nil
	}
	if err != nil {
		return def, err
	}
	if v == nil {
		return "", nil
	}
	return *v, nil
}

// Invalidate 写后失效（保存配置的路径调用）。
func (r *Reader) Invalidate(keys ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(keys) == 0 {
		r.cache = make(map[string]cacheEntry)
		return
	}
	for _, k := range keys {
		delete(r.cache, k)
	}
}
