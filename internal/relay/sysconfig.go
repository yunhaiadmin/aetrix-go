package relay

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// 本文件是 SystemConfig 字符串读口的两个实现：生产用 PgStore
// （system_configs 表 key/value 两列，与 backend.integrations.store
// 的读口径一致：行存在用行值、读失败 fail-open 回未找到）；测试与
// 无库场景用 MapStore。60 秒热读缓存与 Python store 的 TTL 口径对齐
// （max_bytes 自带一层 60 秒缓存，这里再兜一层不改变语义）。

// MapStore 是内存读口（测试/对拍用）。
type MapStore map[string]string

// GetValue 返回键值与是否存在。
func (m MapStore) GetValue(key string) (string, bool) {
	v, ok := m[key]
	return v, ok
}

type pgCacheEntry struct {
	value string
	found bool
	at    time.Time
}

// PgStore 是 system_configs 表的只读热读实现。
type PgStore struct {
	pool  *pgxpool.Pool
	mu    sync.Mutex
	cache map[string]pgCacheEntry
}

// NewPgStore 用 pgx 连接池建读口。databaseURL 接受标准 postgres://
// DSN，也接受 SQLAlchemy 风格的 postgresql+psycopg2:// 前缀（自动
// 剥掉驱动后缀，与生产 .env 的 DATABASE_URL 兼容）。
func NewPgStore(ctx context.Context, databaseURL string) (*PgStore, error) {
	pool, err := pgxpool.New(ctx, normalizePgURL(databaseURL))
	if err != nil {
		return nil, err
	}
	return &PgStore{pool: pool, cache: make(map[string]pgCacheEntry)}, nil
}

func normalizePgURL(u string) string {
	if strings.HasPrefix(u, "postgresql+") {
		if i := strings.Index(u, "://"); i > 0 {
			return "postgresql" + u[i:]
		}
	}
	return u
}

// GetValue 热读单键：60 秒内走缓存；查不到/出错一律 found=false
// （调用方回代码默认，与 Python 读失败回默认的口径一致）。
func (s *PgStore) GetValue(key string) (string, bool) {
	s.mu.Lock()
	if e, ok := s.cache[key]; ok && time.Since(e.at) < 60*time.Second {
		s.mu.Unlock()
		return e.value, e.found
	}
	s.mu.Unlock()

	var value *string
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err := s.pool.QueryRow(ctx,
		"SELECT value FROM system_configs WHERE key = $1", key).Scan(&value)
	cancel()
	found := err == nil && value != nil
	v := ""
	if found {
		v = *value
	}
	s.mu.Lock()
	s.cache[key] = pgCacheEntry{value: v, found: found, at: time.Now()}
	s.mu.Unlock()
	return v, found
}

// Close 关连接池。
func (s *PgStore) Close() { s.pool.Close() }
