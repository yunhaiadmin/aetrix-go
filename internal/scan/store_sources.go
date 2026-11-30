package scan

// store_sources.go —— storage_mounts / library_sources 两张表的读取
// （mount_sources.py 的数据面）。

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// StorageMount 对应 models.StorageMount（只取扫描要用的列）。
type StorageMount struct {
	ID        int64
	Name      string
	MountType string
	Path      string
	Config    string
	IsEnabled bool
}

// LibrarySourceRow 对应 models.LibrarySource（library_sources 表一行）。
type LibrarySourceRow struct {
	ID                   int64
	LibraryID            int64
	MountID              *int64
	SubPath              string
	IncludePaths         string
	ExcludePaths         string
	ScanPriority         int
	EnableDetailPrefetch bool
	IsEnabled            bool
	DisplayName          *string
}

// LoadMountsByIDs 按 id 批量取挂载。
func (s *Store) LoadMountsByIDs(ctx context.Context, q pgxQuerier, ids []int64) (map[int64]*StorageMount, error) {
	out := map[int64]*StorageMount{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT id, COALESCE(name,''), COALESCE(mount_type,''), COALESCE(path,''),
		COALESCE(config,''), COALESCE(is_enabled,true) FROM storage_mounts WHERE id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		m := &StorageMount{}
		if err := rows.Scan(&m.ID, &m.Name, &m.MountType, &m.Path, &m.Config, &m.IsEnabled); err != nil {
			return nil, err
		}
		out[m.ID] = m
	}
	return out, rows.Err()
}

// LoadAllMounts 取全部挂载（清理阶段 media_exists 的提供者表用）。
func (s *Store) LoadAllMounts(ctx context.Context, q pgxQuerier) (map[int64]*StorageMount, error) {
	rows, err := q.Query(ctx, `SELECT id, COALESCE(name,''), COALESCE(mount_type,''), COALESCE(path,''),
		COALESCE(config,''), COALESCE(is_enabled,true) FROM storage_mounts`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]*StorageMount{}
	for rows.Next() {
		m := &StorageMount{}
		if err := rows.Scan(&m.ID, &m.Name, &m.MountType, &m.Path, &m.Config, &m.IsEnabled); err != nil {
			return nil, err
		}
		out[m.ID] = m
	}
	return out, rows.Err()
}

// LoadLibrarySourceRows 取某库在 library_sources 表里的行（id 序）。
// 表不存在/查询失败时返回错误，调用方回落旧派生（read_library_sources 口径）。
func (s *Store) LoadLibrarySourceRows(ctx context.Context, q pgxQuerier, libID int64) ([]LibrarySourceRow, error) {
	rows, err := q.Query(ctx, `SELECT id, library_id, mount_id, COALESCE(sub_path,''),
		COALESCE(include_paths,''), COALESCE(exclude_paths,''), COALESCE(scan_priority,0),
		COALESCE(enable_detail_prefetch,false), COALESCE(is_enabled,true), display_name
		FROM library_sources WHERE library_id=$1 ORDER BY id`, libID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LibrarySourceRow
	for rows.Next() {
		var r LibrarySourceRow
		if err := rows.Scan(&r.ID, &r.LibraryID, &r.MountID, &r.SubPath, &r.IncludePaths,
			&r.ExcludePaths, &r.ScanPriority, &r.EnableDetailPrefetch, &r.IsEnabled,
			&r.DisplayName); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// LoadItemFilePathsByIDs 取条目的 file_path（resync/守卫辅助）。
func (s *Store) LoadItemFilePathsByIDs(ctx context.Context, q pgxQuerier, ids []int64) (map[int64]*string, error) {
	out := map[int64]*string{}
	for _, chunk := range chunks64(ids, 200) {
		rows, err := q.Query(ctx, `SELECT id, file_path FROM emby_items WHERE id = ANY($1)`, chunk)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			var fp *string
			if err := rows.Scan(&id, &fp); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = fp
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

var _ = pgx.ErrNoRows
