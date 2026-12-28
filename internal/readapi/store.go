package readapi

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// store 是只读数据访问层：同一 PostgreSQL 的只读查询 + SystemConfig
// 60 秒热读缓存（对齐 backend/integrations/store.py 的 TTL 口径）。
// 本包不执行任何写 SQL。
type store struct {
	pool *pgxpool.Pool

	// softDelete 是 MEDIA_SOFT_DELETE 开关（由 Server.New 注入；原
	// 包级全局 softDeleteEnabled，见审计 7a）。
	softDelete bool

	mu       sync.Mutex
	cfgCache map[string]cfgEntry

	// libs 是 emby_libraries 全表快照（短 TTL，规格 §20.2）：库表
	// 变更只经管理端编辑与动态库每日刷新，属「贵且稳」。快照里的
	// *Library 只读共享，调用方不许改字段。
	libs *ttlValue[[]*Library]

	// facetMeta 是 facetsReady / syntheticMap 的短 TTL 缓存，挂在
	// store 实例上随实例回收（原全局 sync.Map 注册表永不清理，
	// 每个 store 实例泄漏一份）。懒初始化兼容测试裸构造 &store{}。
	facetMetaOnce sync.Once
	facetMeta     *facetMetaCache
}

type cfgEntry struct {
	value string
	found bool
	// err 是本次读缓存时的 DB 错误（nil = 读成功；行不存在时也是
	// nil）。GetValueCtx 把失败坍缩成 found=false，Err 变体把它透出。
	err error
	at  time.Time
}

const cfgTTL = 60 * time.Second

func newStore(pool *pgxpool.Pool, softDelete bool) *store {
	return &store{
		pool:       pool,
		softDelete: softDelete,
		cfgCache:   map[string]cfgEntry{},
		libs:       newTTLValue[[]*Library](libsSnapshotTTL),
	}
}

// GetValue 对齐 playsign.StringStore 与 store.get_value：行存在用行值
// （哪怕空串），行不存在 found=false。读失败回落 found=false 并记日志点
// （调用方按各自缺省口径处理，与 Python 读失败回默认值的点位一致）。
// GetValue 是 playsign.StringStore 接口的实现（无 ctx 的便捷版，
// 内部同样 5 秒上限）；请求路径一律用 GetValueCtx 透传请求 ctx。
func (s *store) GetValue(key string) (string, bool) {
	return s.GetValueCtx(context.Background(), key)
}

// GetValueCtx 的 ctx 由调用方（请求处理链）透传，查询另加 5 秒上限
// （与 relay PgStore.GetValue 同口径，审计 2a）。
func (s *store) GetValueCtx(ctx context.Context, key string) (string, bool) {
	v, found, _ := s.GetValueCtxErr(ctx, key)
	return v, found
}

// GetValueCtxErr 与 GetValueCtx 同口径（60 秒热读缓存、行不存在
// found=false），但把 DB 读失败以 error 透出：行不存在回
// ("", false, nil)，DB 读失败回 ("", false, err)。
// 失败也进缓存（60 秒 TTL）：TTL 内的后续读直接拿到缓存的错误，
// 不再打 DB；TTL 过后自动重试。缓存的错误只对本变体可见，
// GetValueCtx 仍按旧口径回 ("", false)，其余调用方行为不变。
// 门禁类调用方必须用本变体：冷缓存＋DB 抖动时 found=false 与“行不
// 存在”无法区分，吞掉错误就是 fail-open（批 10 #239 第 8 项：
// traffic_default_monthly_bytes 读不到 → 配额 nil → “无限额”放行）。
func (s *store) GetValueCtxErr(ctx context.Context, key string) (string, bool, error) {
	s.mu.Lock()
	if e, ok := s.cfgCache[key]; ok && time.Since(e.at) < cfgTTL {
		s.mu.Unlock()
		return e.value, e.found, e.err
	}
	s.mu.Unlock()

	var v *string
	qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err := s.pool.QueryRow(qctx,
		`SELECT value FROM system_configs WHERE key = $1`, key).Scan(&v)
	if err != nil && err != pgx.ErrNoRows {
		s.mu.Lock()
		s.cfgCache[key] = cfgEntry{err: err, at: time.Now()}
		s.mu.Unlock()
		return "", false, err
	}
	found := err == nil
	val := ""
	if found && v != nil {
		val = *v
	}
	s.mu.Lock()
	s.cfgCache[key] = cfgEntry{value: val, found: found, at: time.Now()}
	s.mu.Unlock()
	return val, found, nil
}

// invalidateConfig 删掉 cfgCache 里指定键（S3 写配置后调用，
// 见 bridge.go 的 InvalidateConfig）。
func (s *store) invalidateConfig(key string) {
	s.mu.Lock()
	delete(s.cfgCache, key)
	s.mu.Unlock()
}

// GetValueDirect 直查 system_configs（不走 60 秒热读缓存）：供管理端
// 可热切换、要求「保存后出流节点立即生效」的播放策略开关使用（与
// bizcfg.ReadValue 口径一致）。行不存在或读失败回 ("", false)。
func (s *store) GetValueDirect(ctx context.Context, key string) (string, bool) {
	var v *string
	qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err := s.pool.QueryRow(qctx,
		`SELECT value FROM system_configs WHERE key = $1`, key).Scan(&v)
	if err != nil {
		return "", false
	}
	if v == nil {
		return "", true
	}
	return *v, true
}

// configString 是 store.get_value(db, key, default) 的等价物。
func (s *store) configString(ctx context.Context, key, def string) string {
	if v, found := s.GetValueCtx(ctx, key); found {
		return v
	}
	return def
}

// nowWall 返回当前本地墙钟（naive 时间戳比对口径）：库内 timestamp 列是
// 无时区墙钟，Python 用 datetime.now()（进程本地时间）比对。pgx 把
// timestamp 解码为 UTC 位置的 time.Time（墙钟数字不变），故这里把本地
// 墙钟数字重组为 UTC 位置再比，保证与 Python 同口径（部署须同 TZ）。
func nowWall() time.Time {
	n := time.Now()
	return time.Date(n.Year(), n.Month(), n.Day(), n.Hour(), n.Minute(),
		n.Second(), n.Nanosecond(), time.UTC)
}

// ---- 通用查询小工具 ----

func collectItems(ctx context.Context, rows pgx.Rows, err error) ([]*Item, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Item
	for rows.Next() {
		it, err := pgx.RowToStructByName[Item](rows)
		if err != nil {
			return nil, err
		}
		cp := it
		out = append(out, &cp)
	}
	return out, rows.Err()
}

func (s *store) queryItems(ctx context.Context, sql string, args ...any) ([]*Item, error) {
	rows, err := s.pool.Query(ctx, sql, args...)
	return collectItems(ctx, rows, err)
}

// queryCandRows 执行一期候选查询（窄行，见 candRow）。
func (s *store) queryCandRows(ctx context.Context, sql string, args ...any) ([]*candRow, error) {
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*candRow
	for rows.Next() {
		r, err := pgx.RowToStructByName[candRow](rows)
		if err != nil {
			return nil, err
		}
		cp := r
		out = append(out, &cp)
	}
	return out, rows.Err()
}

// queryEpCands 执行 Episodes 窄列候选查询（见 epCandRow）。
func (s *store) queryEpCands(ctx context.Context, sql string, args ...any) ([]epCandRow, error) {
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []epCandRow
	for rows.Next() {
		r, err := pgx.RowToStructByName[epCandRow](rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *store) queryItem(ctx context.Context, sql string, args ...any) (*Item, error) {
	items, err := s.queryItems(ctx, sql, args...)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	return items[0], nil
}

// itemByGUID 按 guid 取条目（带软删口径由调用方决定：ORM 钩子口径的
// 查询走 deletedCond=true）。
func (s *store) itemByGUID(ctx context.Context, guid string, deletedCond bool) (*Item, error) {
	sql := `SELECT ` + itemCols + ` FROM emby_items WHERE guid = $1`
	if deletedCond && s.softDelete {
		sql += ` AND deleted_at IS NULL`
	}
	return s.queryItem(ctx, sql, guid)
}

func (s *store) itemByID(ctx context.Context, id int64) (*Item, error) {
	return s.queryItem(ctx, `SELECT `+itemCols+` FROM emby_items WHERE id = $1`, id)
}

// itemsByIDs 批量取条目（不过滤软删，调用方按口径处理）。
func (s *store) itemsByIDs(ctx context.Context, ids []int64) (map[int64]*Item, error) {
	out := map[int64]*Item{}
	if len(ids) == 0 {
		return out, nil
	}
	items, err := s.queryItems(ctx, `SELECT `+itemCols+` FROM emby_items WHERE id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	for _, it := range items {
		out[it.ID] = it
	}
	return out, nil
}

// librariesSnapshot 返回 emby_libraries 全表快照（TTL 内零查库）。
// 快照加载失败时错误原样返回，与无缓存时查库失败口径一致。
func (s *store) librariesSnapshot(ctx context.Context) ([]*Library, error) {
	return s.libs.get(func() ([]*Library, error) {
		return s.loadAllLibraries(ctx)
	})
}

func (s *store) loadAllLibraries(ctx context.Context) ([]*Library, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+libraryCols+` FROM emby_libraries`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Library
	for rows.Next() {
		lib, err := pgx.RowToStructByName[Library](rows)
		if err != nil {
			return nil, err
		}
		cp := lib
		out = append(out, &cp)
	}
	return out, rows.Err()
}

func (s *store) libraryByGUID(ctx context.Context, guid string) (*Library, error) {
	libs, err := s.librariesSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	for _, lib := range libs {
		if lib.GUID == guid {
			return lib, nil
		}
	}
	return nil, nil
}

func (s *store) libraryByID(ctx context.Context, id int64) (*Library, error) {
	libs, err := s.librariesSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	for _, lib := range libs {
		if lib.ID == id {
			return lib, nil
		}
	}
	return nil, nil
}

func (s *store) allLibraries(ctx context.Context) ([]*Library, error) {
	return s.librariesSnapshot(ctx)
}

// count 执行 COUNT 类查询。
func (s *store) count(ctx context.Context, sql string, args ...any) (int64, error) {
	var n int64
	err := s.pool.QueryRow(ctx, sql, args...).Scan(&n)
	return n, err
}

// truthy 对齐 Python 常见的配置真值解析（store 侧 _env_bool / scope 的
// _truthy）：去空白小写后 ∈ {1,true,yes,on}。
func truthy(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// itemColsAliased 生成带表别名前缀的条目列清单（顺序同 itemCols）。
func itemColsAliased(alias string) string {
	parts := strings.Split(itemCols, ",")
	for i, p := range parts {
		parts[i] = alias + "." + strings.TrimSpace(p)
	}
	return strings.Join(parts, ", ")
}

// artworkOverride 取人工覆盖 URL（无行回空串）。
func (s *store) artworkOverride(ctx context.Context, itemID int64, kind string) string {
	var url string
	err := s.pool.QueryRow(ctx,
		`SELECT image_url FROM emby_item_artwork_overrides WHERE item_id = $1 AND kind = $2`,
		itemID, kind).Scan(&url)
	if err != nil {
		return ""
	}
	return url
}

// personImageByName 对齐 _serve_person_image 的演员图查询。
func (s *store) personImageByName(ctx context.Context, name string) (string, error) {
	var image *string
	err := s.pool.QueryRow(ctx,
		`SELECT image FROM emby_people WHERE name = $1 AND image IS NOT NULL AND image <> '' ORDER BY id LIMIT 1`,
		name).Scan(&image)
	if err != nil {
		return "", err
	}
	return strVal(image), nil
}
