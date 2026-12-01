package plugins

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// 本文件移植 cedar backend/plugins/registry.py：插件注册表（启停状态
// 的唯一事实来源）+ 插件自有 KV 存储区。
//
// 热读口径与 Python 一致：状态走进程内 TTL 10 秒快照（_status_map——
// 注意 Python 的 plugin_status 无论是否传入 db 都走这份快照），写时
// 失效；兼容口径：无行的 id 仅当在内置清单内按启用处理，其余未启用；
// 判定异常一律放行（不许把存量功能误关）。

const (
	StatusEnabled     = "enabled"
	StatusDisabled    = "disabled"
	StatusError       = "error"
	StatusUninstalled = "uninstalled"
)

const (
	SourceBuiltin = "builtin"
	SourceUpload  = "upload"
	SourceStore   = "store"
)

const (
	SignBuiltin  = "builtin"
	SignOfficial = "official"
	SignUnsigned = "unsigned"
)

// SeekCenterPluginID 求片插件 id（核心侧消费面状态感知用）。
const SeekCenterPluginID = "aetrix.seek-center"

const statusTTL = 10 * time.Second

// Querier 抽象 pgxpool.Pool 与 pgx.Tx。
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// PluginStateError 状态变更被拒（文案直接回给管理端）。
type PluginStateError struct{ Msg string }

func (e *PluginStateError) Error() string { return e.Msg }

// Row 是 plugin_registry 一行。
type Row struct {
	ID              string
	Name            string
	Version         string
	Status          string
	Runtime         string
	SignatureStatus string
	Source          string
	ManifestJSON    string
	ConfigJSON      string
	InstallPath     *string
	ErrorCount      int
	LastError       *string
	InstalledAt     time.Time
	UpdatedAt       time.Time
}

// BuiltinEntry 是内置插件清单一条（组合根注入）。
type BuiltinEntry struct {
	Manifest     *Manifest
	ManifestJSON string // json.dumps(manifest, ensure_ascii=False) 形态
}

// Registry 是注册表门面（进程内单例由组合根持有）。
type Registry struct {
	pool        *pgxpool.Pool
	builtins    func() []BuiltinEntry
	pendingHook func(ctx context.Context, q Querier, pluginID string) (map[string]int64, bool)

	mu       sync.Mutex
	cacheAt  time.Time
	cacheMap map[string]string
}

// NewRegistry 构造注册表。builtins 提供内置清单（懒取，避免初始化
// 环依赖）；pendingHook 提供内置插件的 pending_counts。
func NewRegistry(pool *pgxpool.Pool, builtins func() []BuiltinEntry) *Registry {
	return &Registry{pool: pool, builtins: builtins, cacheMap: map[string]string{}}
}

// SetPendingHook 注入 pending_counts 钩子。
func (r *Registry) SetPendingHook(h func(ctx context.Context, q Querier, pluginID string) (map[string]int64, bool)) {
	r.pendingHook = h
}

// BuiltinIDs 内置清单 id 集（清单读不到按空集——与 Python 同口径）。
func (r *Registry) BuiltinIDs() map[string]bool {
	out := map[string]bool{}
	if r.builtins == nil {
		return out
	}
	for _, e := range r.builtins() {
		if e.Manifest != nil {
			out[e.Manifest.ID] = true
		}
	}
	return out
}

// BuiltinEntries 全部内置清单。
func (r *Registry) BuiltinEntries() []BuiltinEntry {
	if r.builtins == nil {
		return nil
	}
	return r.builtins()
}

// BuiltinEntry 查内置清单一条。
func (r *Registry) BuiltinEntry(id string) (BuiltinEntry, bool) {
	if r.builtins == nil {
		return BuiltinEntry{}, false
	}
	for _, e := range r.builtins() {
		if e.Manifest != nil && e.Manifest.ID == id {
			return e, true
		}
	}
	return BuiltinEntry{}, false
}

// InvalidateStatusCache 写时失效（对齐 invalidate_status_cache）。
func (r *Registry) InvalidateStatusCache() {
	r.mu.Lock()
	r.cacheAt = time.Time{}
	r.cacheMap = map[string]string{}
	r.mu.Unlock()
}

// statusMap 对齐 _status_map：新鲜快照直接用（空 map 按 Python 的
// falsy 口径不算命中），否则查库刷新。
func (r *Registry) statusMap(ctx context.Context, q Querier) (map[string]string, error) {
	r.mu.Lock()
	if len(r.cacheMap) > 0 && time.Since(r.cacheAt) < statusTTL {
		m := r.cacheMap
		r.mu.Unlock()
		return m, nil
	}
	r.mu.Unlock()
	if q == nil {
		q = r.pool
	}
	rows, err := q.Query(ctx, `SELECT id, status FROM plugin_registry`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string]string{}
	for rows.Next() {
		var id, status string
		if err := rows.Scan(&id, &status); err != nil {
			return nil, err
		}
		m[id] = status
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.cacheAt = time.Now()
	r.cacheMap = m
	r.mu.Unlock()
	return m, nil
}

// PluginStatus 插件状态；无行回 (nil, nil)。走 TTL 快照（与 Python
// 一致：plugin_status 恒走 _status_map）。
func (r *Registry) PluginStatus(ctx context.Context, q Querier, pluginID string) (*string, error) {
	m, err := r.statusMap(ctx, q)
	if err != nil {
		return nil, err
	}
	if s, ok := m[pluginID]; ok {
		return &s, nil
	}
	return nil, nil
}

// IsEnabled 热路径启停判定（异常放行；无行仅内置清单 id 按启用）。
func (r *Registry) IsEnabled(ctx context.Context, q Querier, pluginID string) bool {
	status, err := r.PluginStatus(ctx, q, pluginID)
	if err != nil {
		return true
	}
	if status != nil {
		return *status == StatusEnabled
	}
	return r.BuiltinIDs()[pluginID]
}

// PluginFaceEnabled 核心侧消费面口径：无行一律开，其余同 IsEnabled。
func (r *Registry) PluginFaceEnabled(ctx context.Context, q Querier, pluginID string) bool {
	status, err := r.PluginStatus(ctx, q, pluginID)
	if err != nil {
		return true
	}
	if status == nil {
		return true
	}
	return *status == StatusEnabled
}

const rowCols = `id, name, version, status, runtime, signature_status, source, manifest_json, config_json, install_path, error_count, last_error, installed_at, updated_at`

func scanRow(rows pgx.Rows) (*Row, error) {
	row := &Row{}
	err := rows.Scan(&row.ID, &row.Name, &row.Version, &row.Status,
		&row.Runtime, &row.SignatureStatus, &row.Source, &row.ManifestJSON,
		&row.ConfigJSON, &row.InstallPath, &row.ErrorCount, &row.LastError,
		&row.InstalledAt, &row.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return row, nil
}

// GetRow 取一行；无行回 (nil, nil)。
func (r *Registry) GetRow(ctx context.Context, q Querier, pluginID string) (*Row, error) {
	if q == nil {
		q = r.pool
	}
	rows, err := q.Query(ctx, `SELECT `+rowCols+` FROM plugin_registry WHERE id = $1`, pluginID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	return scanRow(rows)
}

// ListRows 全部行（id 序）。
func (r *Registry) ListRows(ctx context.Context, q Querier) ([]*Row, error) {
	if q == nil {
		q = r.pool
	}
	rows, err := q.Query(ctx, `SELECT `+rowCols+` FROM plugin_registry ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Row
	for rows.Next() {
		row, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// ManifestOf 解析行内 manifest_json（失败回空 map，与 Python 同口径）。
func ManifestOf(row *Row) map[string]any {
	if row == nil {
		return map[string]any{}
	}
	m := ParseJSONMap(row.ManifestJSON)
	if m == nil {
		return map[string]any{}
	}
	return m
}

// SyncBuiltin 把内置清单同步进注册表：新行按 default_enabled 落
// 状态，存量行只更新展示信息与清单。返回新建数。
// 事务口径与 Python 一致：仅 created>0 时 commit（存量行更新随
// 会话——bootstrap 的会话不另行 commit，未新建时更新不落库，
// 这是 Python 现行行为，原样保留）。
func (r *Registry) SyncBuiltin(ctx context.Context) (int, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	created := 0
	for _, entry := range r.builtins() {
		m := entry.Manifest
		row, err := r.GetRow(ctx, tx, m.ID)
		if err != nil {
			return 0, err
		}
		if row == nil {
			status := StatusDisabled
			if m.DefaultEnabled {
				status = StatusEnabled
			}
			now := NowWall()
			_, err = tx.Exec(ctx,
				`INSERT INTO plugin_registry (id, name, version, status, runtime, signature_status, source, manifest_json, config_json, error_count, installed_at, updated_at)
				 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,'{}',0,$9,$9)`,
				m.ID, m.Name, m.Version, status, m.Runtime, SignBuiltin,
				SourceBuiltin, entry.ManifestJSON, now)
			if err != nil {
				return 0, err
			}
			created++
		} else {
			_, err = tx.Exec(ctx,
				`UPDATE plugin_registry SET name=$2, version=$3, runtime=$4, manifest_json=$5, updated_at=$6 WHERE id=$1`,
				m.ID, m.Name, m.Version, m.Runtime, entry.ManifestJSON, NowWall())
			if err != nil {
				return 0, err
			}
		}
	}
	if created > 0 {
		if err := tx.Commit(ctx); err != nil {
			return 0, err
		}
		r.InvalidateStatusCache()
	}
	return created, nil
}

// SetEnabled 启停落库（自带事务并 commit，对齐 Python 函数内
// commit）。启用非内置插件前先复验已装包签名，失败置 error 并抛。
func (r *Registry) SetEnabled(ctx context.Context, pluginID string, enabled bool) (*Row, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	row, err := r.GetRow(ctx, tx, pluginID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, &PluginStateError{Msg: fmt.Sprintf("插件未登记：%s", pluginID)}
	}
	if row.Status == StatusUninstalled {
		return nil, &PluginStateError{Msg: fmt.Sprintf("插件已卸载，请先重新安装：%s", pluginID)}
	}
	if enabled {
		if row.Source != SourceBuiltin {
			ok, reason := VerifyInstalled(row)
			if !ok {
				msg := truncate500(fmt.Sprintf("启用验签失败：%s", reason))
				_, _ = tx.Exec(ctx,
					`UPDATE plugin_registry SET status=$2, last_error=$3, updated_at=$4 WHERE id=$1`,
					pluginID, StatusError, msg, NowWall())
				if err := tx.Commit(ctx); err != nil {
					return nil, err
				}
				r.InvalidateStatusCache()
				return nil, &PluginStateError{Msg: fmt.Sprintf("启用验签失败：%s", reason)}
			}
		}
		_, err = tx.Exec(ctx,
			`UPDATE plugin_registry SET status=$2, last_error=NULL, updated_at=$3 WHERE id=$1`,
			pluginID, StatusEnabled, NowWall())
		if err != nil {
			return nil, err
		}
		row.Status = StatusEnabled
		row.LastError = nil
	} else {
		_, err = tx.Exec(ctx,
			`UPDATE plugin_registry SET status=$2, updated_at=$3 WHERE id=$1`,
			pluginID, StatusDisabled, NowWall())
		if err != nil {
			return nil, err
		}
		row.Status = StatusDisabled
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	r.InvalidateStatusCache()
	return row, nil
}

// RecordError 插件运行错误计数。失败静默，不许反噬核心。
func (r *Registry) RecordError(ctx context.Context, pluginID, message string) {
	func() {
		defer func() { _ = recover() }()
		tx, err := r.pool.Begin(ctx)
		if err != nil {
			return
		}
		defer tx.Rollback(ctx)
		row, err := r.GetRow(ctx, tx, pluginID)
		if err != nil || row == nil {
			return
		}
		_, err = tx.Exec(ctx,
			`UPDATE plugin_registry SET error_count=$2, last_error=$3, updated_at=$4 WHERE id=$1`,
			pluginID, row.ErrorCount+1, truncate500(message), NowWall())
		if err != nil {
			return
		}
		_ = tx.Commit(ctx)
	}()
}

func truncate500(s string) string {
	runes := []rune(s)
	if len(runes) > 500 {
		return string(runes[:500])
	}
	return s
}

// GetConfig 生效配置 = config_spec 默认值 ← config_json 覆盖。
func (r *Registry) GetConfig(ctx context.Context, q Querier, pluginID string) (map[string]any, error) {
	row, err := r.GetRow(ctx, q, pluginID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return map[string]any{}, nil
	}
	return configOfRow(row), nil
}

func configOfRow(row *Row) map[string]any {
	manifest := ManifestOf(row)
	out := map[string]any{}
	if spec, ok := manifest["config_spec"].([]any); ok {
		for _, item := range spec {
			f, ok := item.(map[string]any)
			if !ok {
				continue
			}
			key, _ := f["key"].(string)
			if key == "" {
				continue
			}
			if dv, exists := f["default"]; exists && dv != nil {
				out[key] = dv
			}
		}
	}
	saved := ParseJSONMap(row.ConfigJSON)
	for k, v := range saved {
		out[k] = v
	}
	return out
}

// KVPair 是保序的键值对（save_config 的载荷迭代序与 Python 一致）。
type KVPair struct {
	Key   string
	Value any
}

// SaveConfig 按 config_spec 校验并保存配置；secret 传 ****** 表示
// 不改。自带事务并 commit（对齐 Python）。返回生效配置。
func (r *Registry) SaveConfig(ctx context.Context, pluginID string, values []KVPair) (map[string]any, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	row, err := r.GetRow(ctx, tx, pluginID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, &PluginStateError{Msg: fmt.Sprintf("插件未登记：%s", pluginID)}
	}
	manifest := ManifestOf(row)
	spec := map[string]map[string]any{}
	if arr, ok := manifest["config_spec"].([]any); ok {
		for _, item := range arr {
			if f, ok := item.(map[string]any); ok {
				if key, _ := f["key"].(string); key != "" {
					spec[key] = f
				}
			}
		}
	}
	current := ParseJSONMap(row.ConfigJSON)
	if current == nil {
		current = map[string]any{}
	}
	for _, pair := range values {
		key, value := pair.Key, pair.Value
		f, ok := spec[key]
		if !ok {
			return nil, &PluginStateError{Msg: fmt.Sprintf("未知配置项：%s", key)}
		}
		ftype, _ := f["type"].(string)
		if ftype == "" {
			ftype = "str"
		}
		if ftype == "secret" {
			if s, isStr := value.(string); isStr && s == "******" {
				continue
			}
		}
		switch ftype {
		case "bool":
			b, isBool := value.(bool)
			if !isBool {
				return nil, &PluginStateError{Msg: fmt.Sprintf("配置项 %s 须为布尔", key)}
			}
			current[key] = b
		case "int":
			n, ok := PyInt(value)
			if !ok {
				return nil, &PluginStateError{Msg: fmt.Sprintf("配置项 %s 须为整数", key)}
			}
			current[key] = n
		case "select":
			opts, _ := f["options"].([]any)
			sv := PyStr(value)
			found := false
			for _, o := range opts {
				if PyStr(o) == sv {
					found = true
					break
				}
			}
			if !found {
				return nil, &PluginStateError{Msg: fmt.Sprintf("配置项 %s 取值不在候选内", key)}
			}
			current[key] = sv
		default: // str / secret
			if value == nil {
				current[key] = ""
			} else {
				current[key] = PyStr(value)
			}
		}
	}
	text := DumpJSON(current)
	_, err = tx.Exec(ctx,
		`UPDATE plugin_registry SET config_json=$2, updated_at=$3 WHERE id=$1`,
		pluginID, text, NowWall())
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	row.ConfigJSON = text
	return configOfRow(row), nil
}

// ---------------- 插件 KV 存储区 ----------------

// KVGet 读插件 KV（值是 JSON 文本，解析失败回缺省）。
func (r *Registry) KVGet(ctx context.Context, q Querier, pluginID, key string, def any) (any, error) {
	if q == nil {
		q = r.pool
	}
	var text *string
	err := q.QueryRow(ctx,
		`SELECT value FROM plugin_kv WHERE plugin_id=$1 AND key=$2`,
		pluginID, key).Scan(&text)
	if errors.Is(err, pgx.ErrNoRows) {
		return def, nil
	}
	if err != nil {
		return nil, err
	}
	if text == nil {
		return def, nil
	}
	v := ParseJSONValue(*text)
	if v == nil && strings.TrimSpace(*text) != "null" {
		return def, nil
	}
	return v, nil
}

// KVSet 写插件 KV（单语句 upsert，效果与 Python 的查改+commit 等价）。
func (r *Registry) KVSet(ctx context.Context, q Querier, pluginID, key string, value any) error {
	if q == nil {
		q = r.pool
	}
	now := NowWall()
	_, err := q.Exec(ctx,
		`INSERT INTO plugin_kv (plugin_id, key, value, updated_at)
		 VALUES ($1,$2,$3,$4)
		 ON CONFLICT (plugin_id, key) DO UPDATE SET value=EXCLUDED.value, updated_at=EXCLUDED.updated_at`,
		pluginID, key, DumpJSON(value), now)
	return err
}

// KVPurge 清一个插件的全部 KV，返回删除数。
func (r *Registry) KVPurge(ctx context.Context, q Querier, pluginID string) (int64, error) {
	if q == nil {
		q = r.pool
	}
	tag, err := q.Exec(ctx, `DELETE FROM plugin_kv WHERE plugin_id=$1`, pluginID)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// ---------------- 生命周期：墓碑 / 重装 / 数据清理 ----------------

// MarkUninstalled 内置插件卸载：置墓碑、清配置与 KV；业务数据不动。
func (r *Registry) MarkUninstalled(ctx context.Context, pluginID string) (*Row, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	row, err := r.GetRow(ctx, tx, pluginID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, &PluginStateError{Msg: fmt.Sprintf("插件未登记：%s", pluginID)}
	}
	if row.Source != SourceBuiltin {
		return nil, &PluginStateError{Msg: "仅内置插件走墓碑卸载，包插件请走删行卸载"}
	}
	_, err = tx.Exec(ctx,
		`UPDATE plugin_registry SET status=$2, config_json='{}', error_count=0, last_error=NULL, updated_at=$3 WHERE id=$1`,
		pluginID, StatusUninstalled, NowWall())
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	r.InvalidateStatusCache()
	_, _ = r.KVPurge(ctx, nil, pluginID)
	row.Status = StatusUninstalled
	row.ConfigJSON = "{}"
	row.ErrorCount = 0
	row.LastError = nil
	return row, nil
}

// Reinstall 内置插件重装：墓碑行按当前内置清单转正。
func (r *Registry) Reinstall(ctx context.Context, pluginID string) (*Row, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	row, err := r.GetRow(ctx, tx, pluginID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, &PluginStateError{Msg: fmt.Sprintf("插件未登记：%s", pluginID)}
	}
	if row.Source != SourceBuiltin {
		return nil, &PluginStateError{Msg: "签名包插件请重新上传安装包重装"}
	}
	if row.Status != StatusUninstalled {
		return nil, &PluginStateError{Msg: fmt.Sprintf("插件未处于已卸载状态：%s", pluginID)}
	}
	entry, ok := r.BuiltinEntry(pluginID)
	if !ok {
		return nil, &PluginStateError{Msg: fmt.Sprintf("内置清单里已无此插件，无法重装：%s", pluginID)}
	}
	m := entry.Manifest
	status := StatusDisabled
	if m.DefaultEnabled {
		status = StatusEnabled
	}
	_, err = tx.Exec(ctx,
		`UPDATE plugin_registry SET name=$2, version=$3, runtime=$4, signature_status=$5, manifest_json=$6, status=$7, config_json='{}', error_count=0, last_error=NULL, install_path=NULL, updated_at=$8 WHERE id=$1`,
		pluginID, m.Name, m.Version, m.Runtime, SignBuiltin, entry.ManifestJSON,
		status, NowWall())
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	r.InvalidateStatusCache()
	row.Name = m.Name
	row.Version = m.Version
	row.Runtime = m.Runtime
	row.SignatureStatus = SignBuiltin
	row.ManifestJSON = entry.ManifestJSON
	row.Status = status
	row.ConfigJSON = "{}"
	row.ErrorCount = 0
	row.LastError = nil
	row.InstallPath = nil
	return row, nil
}

// DataScopeOf 行声明的业务数据表归属。
func DataScopeOf(row *Row) []string {
	manifest := ManifestOf(row)
	arr, _ := manifest["data_scope"].([]any)
	out := []string{}
	for _, t := range arr {
		if s, ok := t.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

// tableExists 查表是否存在（对齐 Python 的 Base.metadata 查表）。
func (r *Registry) tableExists(ctx context.Context, q Querier, name string) (bool, error) {
	var exists bool
	err := q.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM information_schema.tables WHERE table_schema='public' AND table_name=$1)`,
		name).Scan(&exists)
	return exists, err
}

// PurgePreview data_scope 内各表当前行数。
func (r *Registry) PurgePreview(ctx context.Context, q Querier, pluginID string) (map[string]int64, error) {
	row, err := r.GetRow(ctx, q, pluginID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, &PluginStateError{Msg: fmt.Sprintf("插件未登记：%s", pluginID)}
	}
	out := map[string]int64{}
	for _, name := range DataScopeOf(row) {
		exists, err := r.tableExists(ctx, q, name)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, &PluginStateError{Msg: fmt.Sprintf("业务数据表不存在：%s", name)}
		}
		var n int64
		err = q.QueryRow(ctx, `SELECT count(*) FROM "`+name+`"`).Scan(&n)
		if err != nil {
			return nil, err
		}
		out[name] = n
	}
	return out, nil
}

// PurgeData 受控清理业务数据（在调用方事务内执行删除，不 commit）。
func (r *Registry) PurgeData(ctx context.Context, q Querier, pluginID, confirmID string) (map[string]int64, error) {
	row, err := r.GetRow(ctx, q, pluginID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, &PluginStateError{Msg: fmt.Sprintf("插件未登记：%s", pluginID)}
	}
	scope := DataScopeOf(row)
	if len(scope) == 0 {
		return nil, &PluginStateError{Msg: "该插件未声明业务数据范围（data_scope）"}
	}
	if row.Status == StatusEnabled {
		return nil, &PluginStateError{Msg: "插件启用中，先禁用或卸载再清理业务数据"}
	}
	if confirmID != pluginID {
		return nil, &PluginStateError{Msg: "复核 id 不一致，已取消清理"}
	}
	for _, name := range scope {
		exists, err := r.tableExists(ctx, q, name)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, &PluginStateError{Msg: fmt.Sprintf("业务数据表不存在：%s", name)}
		}
	}
	children, err := r.purgeFKChildren(ctx, q, scope)
	if err != nil {
		return nil, err
	}
	deleted := map[string]int64{}
	for _, name := range purgeDeleteOrder(scope, children) {
		tag, err := q.Exec(ctx, `DELETE FROM "`+name+`"`)
		if err != nil {
			return nil, err
		}
		deleted[name] = tag.RowsAffected()
	}
	return deleted, nil
}

// purgeFKChildren 查 scope 内表之间的 FK 依赖，返回父表 → 子表集合
// （子表＝持有外键的表，自引用边不计）。
func (r *Registry) purgeFKChildren(ctx context.Context, q Querier,
	scope []string) (map[string]map[string]bool, error) {
	rows, err := q.Query(ctx, `
		SELECT tc.table_name, ccu.table_name
		FROM information_schema.table_constraints AS tc
		JOIN information_schema.constraint_column_usage AS ccu
		  ON ccu.constraint_name = tc.constraint_name
		 AND ccu.constraint_schema = tc.constraint_schema
		WHERE tc.constraint_type = 'FOREIGN KEY'
		  AND tc.table_schema = 'public'
		  AND tc.table_name = ANY($1)
		  AND ccu.table_name = ANY($1)`, scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	children := map[string]map[string]bool{}
	for rows.Next() {
		var child, parent string
		if err := rows.Scan(&child, &parent); err != nil {
			return nil, err
		}
		if child == parent {
			continue
		}
		if children[parent] == nil {
			children[parent] = map[string]bool{}
		}
		children[parent][child] = true
	}
	return children, rows.Err()
}

// purgeDeleteOrder 按 FK 依赖推导删除序（DV-45，与 Python
// registry._purge_delete_order 同规则）：持有外键的子表先于其
// 引用的父表删除；无依赖关系的表保持声明序；FK 成环时环内
// 不存在安全序，退回声明序。children 为父表 → 子表集合。
func purgeDeleteOrder(scope []string,
	children map[string]map[string]bool) []string {
	order := make([]string, 0, len(scope))
	pending := append([]string(nil), scope...)
	for len(pending) > 0 {
		pendingSet := make(map[string]bool, len(pending))
		for _, n := range pending {
			pendingSet[n] = true
		}
		advanced := false
		for i, name := range pending {
			blocked := false
			for child := range children[name] {
				if pendingSet[child] {
					blocked = true
					break
				}
			}
			if !blocked {
				order = append(order, name)
				pending = append(pending[:i], pending[i+1:]...)
				advanced = true
				break
			}
		}
		if !advanced {
			order = append(order, pending...)
			break
		}
	}
	return order
}

// PendingCounts 内置插件的待办计数（钩子未提供/无此插件回空）。
func (r *Registry) PendingCounts(ctx context.Context, q Querier, pluginID string) map[string]int64 {
	if r.pendingHook == nil {
		return map[string]int64{}
	}
	counts, ok := r.pendingHook(ctx, q, pluginID)
	if !ok || counts == nil {
		return map[string]int64{}
	}
	return counts
}
