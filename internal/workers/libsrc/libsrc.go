// Package libsrc 是第 4 步 S3 五件共用的媒体库来源解析零件，逐字
// 对齐 cedar-stack mounts.py / mount_sources.py / nodes.py 的口径：
// 全仓只许一套 id 清单解析、一套 paths 拆分、一套新表来源行读取。
package libsrc

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// MaxIDValue 对应 mounts.MAX_ID_VALUE（2^63-1）。
const MaxIDValue = int64(9223372036854775807)

// ParseIDList 对应 mounts.parse_id_list：全角逗号当半角、去空白、
// 非数字丢弃、重复丢弃、超过 64 位上限丢弃、0 与负数丢弃。
func ParseIDList(raw string) []int64 {
	out := []int64{}
	seen := map[int64]bool{}
	for _, part := range strings.Split(strings.ReplaceAll(raw, "，", ","), ",") {
		part = strings.TrimSpace(part)
		if part == "" || !isDigitStr(part) {
			continue
		}
		value, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			continue
		}
		if value > 0 && value <= MaxIDValue && !seen[value] {
			seen[value] = true
			out = append(out, value)
		}
	}
	return out
}

// isDigitStr 对应 Python str.isdigit（Unicode 数字字符）。
// ParseInt 只吃 ASCII 数字，Unicode 数字在此判真后会在 ParseInt
// 处被丢弃——与 Python int() 对 Nd 类数字可解析的差异只影响
// 全角/阿拉伯数字 id 串，属脏配置边角，生产清单均为 ASCII。
func isDigitStr(s string) bool {
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return len(s) > 0
}

// SplitLibraryPaths 对应 mounts.split_library_paths：逗号/中文逗号
// 分隔，去重去空，保序。
func SplitLibraryPaths(raw string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, part := range strings.Split(strings.ReplaceAll(raw, "，", ","), ",") {
		item := strings.TrimSpace(part)
		if item != "" && !seen[item] {
			seen[item] = true
			out = append(out, item)
		}
	}
	return out
}

// MountPathPrefix 对应 mounts.MOUNT_PATH_PREFIX。
const MountPathPrefix = "mount://"

// ParseMountPath 对应 mounts.parse_mount_path：
// "mount://3/Movies/a.mkv" → (3, "/Movies/a.mkv", true)。
func ParseMountPath(path string) (int64, string, bool) {
	if !strings.HasPrefix(path, MountPathPrefix) {
		return 0, "", false
	}
	rest := path[len(MountPathPrefix):]
	mountIDStr, rel, _ := strings.Cut(rest, "/")
	if !isDigitStr(mountIDStr) {
		return 0, "", false
	}
	id, err := strconv.ParseInt(mountIDStr, 10, 64)
	if err != nil {
		return 0, "", false
	}
	if rel != "" {
		return id, "/" + rel, true
	}
	return id, "/", true
}

// Library 是 emby_libraries 的 S3 共用列子集。
type Library struct {
	ID       int64
	Name     string
	Paths    string
	MountIDs string
	IsEnabled bool
	FsWatch  *bool // NULL = 未设置（Python getattr 缺省 True，只有显式 False 才关）
	Kind     string
	NodeID   *int64
}

// EnabledLibraries 查全部启用库（按 id 序；Python 多数调用点未显式
// 排序，PG 实际返回近似 id 序，对拍按集合对账）。
func EnabledLibraries(ctx context.Context, pool *pgxpool.Pool) ([]Library, error) {
	rows, err := pool.Query(ctx,
		`SELECT id, COALESCE(name,''), COALESCE(paths,''), COALESCE(mount_ids,''),
		        is_enabled, fs_watch, COALESCE(kind,''), node_id
		   FROM emby_libraries WHERE is_enabled ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Library
	for rows.Next() {
		var lib Library
		if err := rows.Scan(&lib.ID, &lib.Name, &lib.Paths, &lib.MountIDs,
			&lib.IsEnabled, &lib.FsWatch, &lib.Kind, &lib.NodeID); err != nil {
			return nil, err
		}
		out = append(out, lib)
	}
	return out, rows.Err()
}

// LoadLibrary 按 id 查一个库（不存在返回 nil）。
func LoadLibrary(ctx context.Context, pool *pgxpool.Pool, id int64) (*Library, error) {
	var lib Library
	err := pool.QueryRow(ctx,
		`SELECT id, COALESCE(name,''), COALESCE(paths,''), COALESCE(mount_ids,''),
		        is_enabled, fs_watch, COALESCE(kind,''), node_id
		   FROM emby_libraries WHERE id = $1`, id).
		Scan(&lib.ID, &lib.Name, &lib.Paths, &lib.MountIDs,
			&lib.IsEnabled, &lib.FsWatch, &lib.Kind, &lib.NodeID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return &lib, nil
}

// SourceRow 是 library_sources 一行（mount_sources.new_table_rows 口径）。
type SourceRow struct {
	MountID   *int64
	SubPath   string
	IsEnabled bool
}

// NewTableRows 对应 mount_sources.new_table_rows：新表有行返回
// (rows, true)；无行 / 读表失败返回 (nil, false)（调用方回落旧列）。
func NewTableRows(ctx context.Context, pool *pgxpool.Pool, libraryID int64) ([]SourceRow, bool) {
	rows, err := pool.Query(ctx,
		`SELECT mount_id, COALESCE(sub_path,''), is_enabled
		   FROM library_sources WHERE library_id = $1 ORDER BY id`, libraryID)
	if err != nil {
		return nil, false
	}
	defer rows.Close()
	var out []SourceRow
	for rows.Next() {
		var r SourceRow
		var enabled *bool
		if err := rows.Scan(&r.MountID, &r.SubPath, &enabled); err != nil {
			return nil, false
		}
		r.IsEnabled = enabled == nil || *enabled
		out = append(out, r)
	}
	if rows.Err() != nil || len(out) == 0 {
		return nil, false
	}
	return out, true
}

// Mount 是 storage_mounts 的 S3 共用列子集。
type Mount struct {
	ID        int64
	Name      string
	MountType string
	Path      string
	Config    string
	IsEnabled bool
	ServerID  *int64
}

// ParseConfig 对应 mounts.parse_config：坏 JSON 退化成空配置。
func (m *Mount) ParseConfig() map[string]any {
	out := map[string]any{}
	raw := strings.TrimSpace(m.Config)
	if raw == "" {
		return out
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(raw), &data); err != nil || data == nil {
		return out
	}
	return data
}

// ConfigStr 取 config 里的字符串键（非字符串/缺失返回 ""）。
func ConfigStr(cfg map[string]any, key string) string {
	if v, ok := cfg[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

func scanMount(row interface {
	Scan(dest ...any) error
}) (*Mount, error) {
	var m Mount
	var enabled *bool
	if err := row.Scan(&m.ID, &m.Name, &m.MountType, &m.Path, &m.Config, &enabled, &m.ServerID); err != nil {
		return nil, err
	}
	m.IsEnabled = enabled != nil && *enabled
	return &m, nil
}

const mountCols = `id, COALESCE(name,''), COALESCE(mount_type,''), COALESCE(path,''),
	COALESCE(config,''), is_enabled, server_id`

// LoadMountsByIDs 直查一批挂载（change_watcher._library_local_paths
// 新表分支口径：不走快照缓存）。
func LoadMountsByIDs(ctx context.Context, pool *pgxpool.Pool, ids []int64) (map[int64]*Mount, error) {
	out := map[int64]*Mount{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := pool.Query(ctx,
		`SELECT `+mountCols+` FROM storage_mounts WHERE id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		m, err := scanMount(rows)
		if err != nil {
			return nil, err
		}
		out[m.ID] = m
	}
	return out, rows.Err()
}

// ---- load_mount 的 60 秒快照缓存（mounts.load_mount 口径） ----

type mountSnap struct {
	at    time.Time
	mount *Mount // nil = 负缓存（不存在）
}

var mountCache = struct {
	sync.Mutex
	m map[int64]mountSnap
}{m: map[int64]mountSnap{}}

const mountCacheTTL = 60 * time.Second

// LoadMount 对应 mounts.load_mount：进程内 60s TTL 快照（含负缓存）。
func LoadMount(ctx context.Context, pool *pgxpool.Pool, mountID int64) (*Mount, error) {
	mountCache.Lock()
	if hit, ok := mountCache.m[mountID]; ok && time.Since(hit.at) < mountCacheTTL {
		m := hit.mount
		mountCache.Unlock()
		return m, nil
	}
	mountCache.Unlock()

	m, err := scanMount(pool.QueryRow(ctx,
		`SELECT `+mountCols+` FROM storage_mounts WHERE id = $1`, mountID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			m = nil
		} else {
			return nil, err
		}
	}
	mountCache.Lock()
	mountCache.m[mountID] = mountSnap{at: time.Now(), mount: m}
	mountCache.Unlock()
	return m, nil
}

// SelfNodeID 对应 nodes.self_node_id：NODE_KEY / EMBY_NODE_KEY 环境
// 变量命中的 remote_servers 行 id；没配/查不到返回 0（=不过滤节点）。
// Python 按进程缓存解析结果，这里每次查（调用频率为日级/分钟级，
// 差异只在节点改名后的收敛速度，不影响判定结果）。
func SelfNodeID(ctx context.Context, pool *pgxpool.Pool, getenv func(string) string) (int64, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	key := ""
	for _, name := range []string{"NODE_KEY", "EMBY_NODE_KEY"} {
		if v := strings.TrimSpace(getenv(name)); v != "" {
			key = v
			break
		}
	}
	if key == "" {
		return 0, nil
	}
	var id *int64
	err := pool.QueryRow(ctx,
		`SELECT id FROM remote_servers WHERE node_key = $1`, key).Scan(&id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		}
		return 0, err
	}
	if id == nil {
		return 0, nil
	}
	return *id, nil
}

// EnabledLibraryIDs 对应 change_watcher._enabled_library_ids。
func EnabledLibraryIDs(ctx context.Context, pool *pgxpool.Pool) ([]int64, error) {
	rows, err := pool.Query(ctx,
		`SELECT id FROM emby_libraries WHERE is_enabled ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ResolveExcluded 对应 change_watcher.resolve_excluded：追新排除
// 清单（含旧包含清单的一次性迁移）。get/set/exists 由调用方注入
// （走 system_configs）。
func ResolveExcluded(ctx context.Context,
	get func(key, def string) (string, error),
	set func(key, value string) error,
	exists func(key string) (bool, error),
	enabledIDs func() ([]int64, error),
) ([]int64, error) {
	const (
		keyExcluded  = "chase_new_excluded"
		keyLibraries = "chase_new_libraries"
	)
	has, err := exists(keyExcluded)
	if err != nil {
		return nil, err
	}
	if has {
		stored, err := get(keyExcluded, "")
		if err != nil {
			return nil, err
		}
		return ParseIDList(stored), nil
	}
	legacy, err := get(keyLibraries, "")
	if err != nil {
		return nil, err
	}
	includedList := ParseIDList(legacy)
	if len(includedList) == 0 {
		return []int64{}, nil
	}
	included := map[int64]bool{}
	for _, id := range includedList {
		included[id] = true
	}
	ids, err := enabledIDs()
	if err != nil {
		return nil, err
	}
	migrated := []int64{}
	for _, id := range ids {
		if !included[id] {
			migrated = append(migrated, id)
		}
	}
	sort.Slice(migrated, func(i, j int) bool { return migrated[i] < migrated[j] })
	joined := joinIDs(migrated)
	if err := set(keyExcluded, joined); err != nil {
		return nil, err
	}
	if err := set(keyLibraries, ""); err != nil {
		return nil, err
	}
	return migrated, nil
}

func joinIDs(ids []int64) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.FormatInt(id, 10)
	}
	return strings.Join(parts, ",")
}
