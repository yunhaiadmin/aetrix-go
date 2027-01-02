package drivechanges

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yunhaiadmin/aetrix-go/internal/driveauth"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/dedupcache"
)

// DrivePrefix 是一条 (库, 盘, Drive 内子目录前缀) 映射，对应
// _library_drive_prefixes 的返回元组。
type DrivePrefix struct {
	LibraryID int64
	DriveID   string
	Sub       string
}

// LibSub 是 fs 前缀映射的键 (library_id, drive子目录)。
type LibSub struct {
	LibraryID int64
	Sub       string
}

// VisibleItem 是可见条目的最小行（软删/删除映射用）。
type VisibleItem struct {
	ID          int64
	LibraryID   int64
	ItemType    string
	FilePath    string
	DriveFileID string
}

// ChaseRunRow 是一行 chase_run 历史（record_chase_run 的入参）。
type ChaseRunRow struct {
	StartedAt      time.Time
	FinishedAt     time.Time
	Source         string
	LibsChecked    int
	FilesListed    int
	NewFound       int
	ScansTriggered int
	Status         string
	Error          *string
}

// Store 是本工人对 PG 的全部需求。LibraryDrivePrefixes /
// LibraryFSPrefixes 内部吞异常回部分结果（与 Python 同名函数的
// 函数内 try/except 口径一致），其余方法回 error 由调用方按
// poll_once 的分支计数处理。
type Store interface {
	GetPageToken(ctx context.Context, driveID string) (string, error)
	SavePageToken(ctx context.Context, driveID, token string) error
	WriteHeartbeat(ctx context.Context, payload string) error
	LibraryDrivePrefixes(ctx context.Context, drives []driveauth.DriveRemote) []DrivePrefix
	LibraryFSPrefixes(ctx context.Context) map[LibSub]string
	VisibleItems(ctx context.Context, fileIDs []string, libIDs []int64) ([]VisibleItem, error)
	MarkItemsDeleted(ctx context.Context, ids []int64, now time.Time) (int, error)
	LibraryExists(ctx context.Context, libID int64) (bool, error)
	InsertChaseRun(ctx context.Context, row ChaseRunRow) error
}

// PgStore 是 Store 的 pgxpool 实现。
type PgStore struct {
	pool   *pgxpool.Pool
	syscfg *workers.SysConfig
	log    *slog.Logger
}

// NewPgStore 建 PG 存储。
func NewPgStore(pool *pgxpool.Pool, log *slog.Logger) *PgStore {
	if log == nil {
		log = slog.Default()
	}
	return &PgStore{pool: pool, syscfg: workers.NewSysConfig(pool), log: log}
}

// GetPageToken 读 page token（无行/空值回 ""）。
func (s *PgStore) GetPageToken(ctx context.Context, driveID string) (string, error) {
	return s.syscfg.Get(ctx, PageTokenKeyPrefix+driveID, "")
}

// SavePageToken 写 page token（说明文案只在新建行时落）。
func (s *PgStore) SavePageToken(ctx context.Context, driveID, token string) error {
	return s.syscfg.Set(ctx, PageTokenKeyPrefix+driveID, token, PageTokenDescription)
}

// WriteHeartbeat 写共享心跳（管理后台跨进程读）。
func (s *PgStore) WriteHeartbeat(ctx context.Context, payload string) error {
	return s.syscfg.Set(ctx, HeartbeatKey, payload, HeartbeatDescription)
}

// InsertChaseRun 写一行运行历史（对应 record_chase_run 的落行部分；
// Python 写前先 rollback 清会话状态，pgx 无会话状态可清，等价省略）。
func (s *PgStore) InsertChaseRun(ctx context.Context, row ChaseRunRow) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO chase_run (started_at, finished_at, source, libs_checked,
			files_listed, new_found, scans_triggered, status, error)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		row.StartedAt, row.FinishedAt, row.Source, row.LibsChecked,
		row.FilesListed, row.NewFound, row.ScansTriggered, row.Status, row.Error)
	return err
}

// LibraryExists 查库行是否存在（_trigger_scan 的库存在性判断）。
func (s *PgStore) LibraryExists(ctx context.Context, libID int64) (bool, error) {
	var exists bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM emby_libraries WHERE id = $1)`, libID).Scan(&exists)
	return exists, err
}

// VisibleItems 复刻 _visible_items_by_drive_file_id：drive_file_id
// 命中、限候选库、deleted_at IS NULL 且 merged_into_id IS NULL。
func (s *PgStore) VisibleItems(ctx context.Context, fileIDs []string, libIDs []int64) ([]VisibleItem, error) {
	if len(fileIDs) == 0 || len(libIDs) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, library_id, COALESCE(item_type, ''), COALESCE(file_path, ''),
		        COALESCE(drive_file_id, '')
		 FROM emby_items
		 WHERE drive_file_id = ANY($1) AND library_id = ANY($2)
		   AND deleted_at IS NULL AND merged_into_id IS NULL`, fileIDs, libIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []VisibleItem
	for rows.Next() {
		var it VisibleItem
		if err := rows.Scan(&it.ID, &it.LibraryID, &it.ItemType, &it.FilePath, &it.DriveFileID); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// MarkItemsDeleted 把给定条目标 deleted_at（单条 UPDATE 与 Python
// 逐行赋值 + 一次 commit 的终态等价；返回实际标记行数）。
// 同事务 bump 受影响库的列表去重缓存版本：软删条目立即从
// 缓存列表失效，不等 TTL+SWR（后续定向扫描 finish 也会 bump，
// 但扫描入队/执行有延迟，软删当下就该失效）。
func (s *PgStore) MarkItemsDeleted(ctx context.Context, ids []int64, now time.Time) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx,
		`UPDATE emby_items SET deleted_at = $1 WHERE id = ANY($2)
		 RETURNING COALESCE(library_id, 0)`, now, ids)
	if err != nil {
		return 0, err
	}
	var libs []int64
	marked := 0
	for rows.Next() {
		var libID int64
		if err := rows.Scan(&libID); err != nil {
			rows.Close()
			return 0, err
		}
		marked++
		libs = append(libs, libID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if marked > 0 {
		if _, err := dedupcache.BumpTx(ctx, tx, libs, now); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return marked, nil
}

// ---- 库来源行解析（mount_sources.read_source_rows 的口径） ----

type libraryRow struct {
	id        int64
	paths     string
	mountIDs  string
	isVirtual bool
}

func (s *PgStore) listLibraries(ctx context.Context) ([]libraryRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, COALESCE(paths, ''), COALESCE(mount_ids, ''), is_virtual
		 FROM emby_libraries WHERE is_enabled IS TRUE ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []libraryRow
	for rows.Next() {
		var lib libraryRow
		var isVirtual *bool
		if err := rows.Scan(&lib.id, &lib.paths, &lib.mountIDs, &isVirtual); err != nil {
			return nil, err
		}
		lib.isVirtual = isVirtual != nil && *isVirtual
		out = append(out, lib)
	}
	return out, rows.Err()
}

type sourceRow struct {
	mountID *int64
	subPath string
}

// librarySourceStrings 复刻 _library_drive_prefixes 里的来源枚举：
// 新表 library_sources 有行 → 用行（停用行跳过）；无行 → 旧 paths/
// mount_ids 派生。行统一转回旧形态字符串（mount://<id><sub> 或本机
// 路径），后续分支与 Python 一字不动。
func (s *PgStore) librarySourceStrings(ctx context.Context, lib libraryRow) []string {
	rows, err := s.pool.Query(ctx,
		`SELECT mount_id, sub_path, is_enabled FROM library_sources
		 WHERE library_id = $1 ORDER BY id`, lib.id)
	if err == nil {
		defer rows.Close()
		var tableRows []sourceRow
		var enabled []bool
		for rows.Next() {
			var sr sourceRow
			var sub *string
			var isEnabled *bool
			if err := rows.Scan(&sr.mountID, &sub, &isEnabled); err != nil {
				tableRows = nil
				break
			}
			if sub != nil {
				sr.subPath = *sub
			}
			tableRows = append(tableRows, sr)
			// Python: bool(getattr(row, "is_enabled", True))——NULL 为
			// False（停用），与新行默认 True 不冲突（列有默认值）。
			enabled = append(enabled, isEnabled != nil && *isEnabled)
		}
		if len(tableRows) > 0 {
			var out []string
			for i, sr := range tableRows {
				if !enabled[i] {
					continue
				}
				out = append(out, sourceRowString(sr))
			}
			return out
		}
	}
	derived := deriveSourceRows(lib.paths, lib.mountIDs)
	out := make([]string, 0, len(derived))
	for _, sr := range derived {
		out = append(out, sourceRowString(sr))
	}
	return out
}

func sourceRowString(sr sourceRow) string {
	if sr.mountID != nil {
		return fmt.Sprintf("mount://%d%s", *sr.mountID, sr.subPath)
	}
	return sr.subPath
}

// deriveSourceRows 复刻 mount_sources.derive_source_rows：paths 里的
// mount:// 子目录行优先；同挂载的 mount_ids 整挂载行被过滤（2026-
// 09-26 演唱会事故教训）；其余 mount_ids → 根行；其余 paths → 本机行。
func deriveSourceRows(paths, mountIDsRaw string) []sourceRow {
	var rows []sourceRow
	type key struct {
		has bool
		id  int64
		sub string
	}
	seen := map[key]bool{}
	add := func(mountID *int64, sub string) {
		k := key{sub: sub}
		if mountID != nil {
			k.has = true
			k.id = *mountID
		}
		if seen[k] {
			return
		}
		seen[k] = true
		rows = append(rows, sourceRow{mountID: mountID, subPath: sub})
	}
	subpathMountIDs := map[int64]bool{}
	var localPaths []string
	for _, raw := range strings.Split(paths, ",") {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		if mountID, sub, ok := parseMountPath(p); ok {
			subpathMountIDs[mountID] = true
			id := mountID
			add(&id, sub)
		} else {
			localPaths = append(localPaths, p)
		}
	}
	for _, mid := range parseIDList(mountIDsRaw) {
		if !subpathMountIDs[mid] {
			id := mid
			add(&id, "/")
		}
	}
	for _, p := range localPaths {
		add(nil, p)
	}
	return rows
}

// parseMountPath 复刻 mounts.parse_mount_path：mount://3/Movies →
// (3, "/Movies")；mount://3 → (3, "/")。
func parseMountPath(p string) (int64, string, bool) {
	const prefix = "mount://"
	if !strings.HasPrefix(p, prefix) {
		return 0, "", false
	}
	rest := p[len(prefix):]
	idPart, rel, _ := strings.Cut(rest, "/")
	if idPart == "" || !isAllDigits(idPart) {
		return 0, "", false
	}
	id, err := strconv.ParseInt(idPart, 10, 64)
	if err != nil {
		return 0, "", false
	}
	if rel != "" {
		return id, "/" + rel, true
	}
	return id, "/", true
}

func isAllDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}

// parseIDList 复刻 mounts.parse_id_list：全角逗号当半角、去空白、
// 非数字丢弃、去重、0 < v <= 2^63-1。
func parseIDList(raw string) []int64 {
	var out []int64
	seen := map[int64]bool{}
	for _, part := range strings.Split(strings.ReplaceAll(raw, "，", ","), ",") {
		part = strings.TrimSpace(part)
		if !isAllDigits(part) {
			continue
		}
		v, err := strconv.ParseInt(part, 10, 64)
		if err != nil || v <= 0 || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// ---- 挂载行 ----

type mountRow struct {
	path   string
	config map[string]any
}

// loadMount 复刻 mounts.load_mount（无 is_enabled 过滤）。
func (s *PgStore) loadMount(ctx context.Context, mountID int64) (*mountRow, error) {
	var path, cfgRaw *string
	err := s.pool.QueryRow(ctx,
		`SELECT path, config FROM storage_mounts WHERE id = $1`, mountID).Scan(&path, &cfgRaw)
	if err != nil {
		return nil, err
	}
	m := &mountRow{config: map[string]any{}}
	if path != nil {
		m.path = *path
	}
	if cfgRaw != nil {
		m.config = parseConfigJSON(*cfgRaw)
	}
	return m, nil
}

// parseConfigJSON 复刻 mounts.parse_config：坏 JSON / 非对象回 {}。
func parseConfigJSON(raw string) map[string]any {
	if strings.TrimSpace(raw) == "" {
		return map[string]any{}
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil || m == nil {
		return map[string]any{}
	}
	return m
}

// cfgString 取 config 里的字符串值（Python str(cfg.get(k) or "") 后
// 由调用方 strip；非字符串标量按 fmt 转换近似 str()）。
func cfgString(cfg map[string]any, key string) string {
	v, ok := cfg[key]
	if !ok || v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		if t {
			return "True"
		}
		return "False"
	default:
		return fmt.Sprint(t)
	}
}

// ---- FUSE 挂载点映射（_fuse_remote_map：派生优先、历史常量兜底） ----

type fuseEntry struct {
	point  string
	remote string // 带冒号，如 "MP:"
}

// legacyFuseMap 对应 _LEGACY_FUSE_REMOTE_MAP（只许这一份定义）。
var legacyFuseMap = []fuseEntry{
	{point: "/mnt/mp", remote: "MP:"},
	{point: "/mnt/paul", remote: "paul_emby:"},
}

// fuseRemoteMap 返回有序的挂载点 → remote 映射：派生值覆盖同名历史
// 常量（保原位置），新挂载点追加在后（与 Python dict 合并迭代序一
// 致）。派生过程出错时只用历史常量，不抛错。
func (s *PgStore) fuseRemoteMap(ctx context.Context) []fuseEntry {
	merged := append([]fuseEntry{}, legacyFuseMap...)
	index := map[string]int{}
	for i, e := range merged {
		index[e.point] = i
	}
	rows, err := s.pool.Query(ctx,
		`SELECT COALESCE(path, ''), COALESCE(config, '')
		 FROM storage_mounts WHERE is_enabled IS TRUE ORDER BY id`)
	if err != nil {
		return merged
	}
	defer rows.Close()
	for rows.Next() {
		var path, cfgRaw string
		if err := rows.Scan(&path, &cfgRaw); err != nil {
			continue
		}
		cfg := parseConfigJSON(cfgRaw)
		point := strings.TrimSpace(cfgString(cfg, "fuse_mount_point"))
		if point == "" {
			continue
		}
		remote := ""
		mpath := strings.TrimSpace(path)
		if strings.HasPrefix(mpath, "rclone:") {
			remote = strings.SplitN(mpath[len("rclone:"):], "/", 2)[0]
		}
		if remote == "" {
			remote = strings.TrimSpace(cfgString(cfg, "remote"))
		}
		remote = strings.TrimRight(strings.TrimSpace(remote), ":")
		if remote == "" {
			continue
		}
		p := strings.TrimRight(point, "/")
		if p == "" {
			p = "/"
		}
		if i, ok := index[p]; ok {
			merged[i].remote = remote + ":"
		} else {
			index[p] = len(merged)
			merged = append(merged, fuseEntry{point: p, remote: remote + ":"})
		}
	}
	return merged
}

// LibraryDrivePrefixes 复刻 _library_drive_prefixes：返回
// [(library_id, drive_id, Drive 内子目录前缀)]。库查询失败回空
// （Python 函数内 except 回 out）。
func (s *PgStore) LibraryDrivePrefixes(ctx context.Context, drives []driveauth.DriveRemote) []DrivePrefix {
	remoteDrive := map[string]string{}
	for _, d := range drives {
		for _, remote := range d.Remotes {
			remoteDrive[remote] = d.DriveID
		}
	}
	fuseMap := s.fuseRemoteMap(ctx)
	libs, err := s.listLibraries(ctx)
	if err != nil {
		return nil
	}
	var out []DrivePrefix
	for _, lib := range libs {
		if lib.isVirtual {
			continue
		}
		for _, raw := range s.librarySourceStrings(ctx, lib) {
			path := strings.TrimSpace(raw)
			if path == "" {
				continue
			}
			if strings.HasPrefix(path, "mount://") {
				mountID, subdir, ok := parseMountPath(path)
				if !ok {
					continue
				}
				m, err := s.loadMount(ctx, mountID)
				if err != nil || m == nil {
					continue
				}
				mpath := strings.TrimSpace(m.path)
				driveID := ""
				switch {
				case strings.HasPrefix(mpath, "rclone:"):
					remote := strings.SplitN(mpath[len("rclone:"):], "/", 2)[0]
					remote = strings.TrimRight(remote, ":")
					if remote != "" {
						driveID = remoteDrive[remote]
					}
				case strings.HasPrefix(mpath, "drive:"):
					// Drive 直挂：冒号后直接就是 drive_id（个人盘
					// drive:myDrive:<remote> 同理）；config.drive_id
					// 显式值优先覆盖。
					cfgDrive := strings.TrimSpace(cfgString(m.config, "drive_id"))
					driveID = cfgDrive
					if driveID == "" {
						driveID = strings.TrimSpace(mpath[len("drive:"):])
					}
				}
				if driveID != "" {
					out = append(out, DrivePrefix{
						LibraryID: lib.id, DriveID: driveID,
						Sub: "/" + strings.Trim(subdir, "/"),
					})
				}
			} else {
				matched := false
				for _, e := range fuseMap {
					if path == e.point || strings.HasPrefix(path, e.point+"/") {
						matched = true
						driveID := remoteDrive[strings.TrimRight(e.remote, ":")]
						if driveID != "" {
							sub := path[len(e.point):]
							if sub == "" {
								sub = "/"
							}
							out = append(out, DrivePrefix{
								LibraryID: lib.id, DriveID: driveID, Sub: sub,
							})
						}
						break
					}
				}
				if !matched && strings.HasPrefix(path, "/") {
					s.log.Warn("Drive Changes: 库来源路径不在任何已知 FUSE 挂载点下，无法映射到 Drive remote，该来源的增量变化将不会触发扫描",
						"library_id", lib.id, "path", path)
				}
			}
		}
	}
	return out
}

// LibraryFSPrefixes 复刻 _library_fs_prefixes：{(lib_id, drive子目录):
// 文件系统路径前缀}。mount:// 来源的 fs 前缀就是原文回拼的
// mount://<id>/<sub> 串（Python 现行形态，扫描器按 mount:// 解析）。
func (s *PgStore) LibraryFSPrefixes(ctx context.Context) map[LibSub]string {
	out := map[LibSub]string{}
	fuseMap := s.fuseRemoteMap(ctx)
	libs, err := s.listLibraries(ctx)
	if err != nil {
		return out
	}
	for _, lib := range libs {
		if lib.isVirtual {
			continue
		}
		for _, raw := range s.librarySourceStrings(ctx, lib) {
			path := strings.TrimSpace(raw)
			if path == "" {
				continue
			}
			if strings.HasPrefix(path, "mount://") {
				mountID, subdir, ok := parseMountPath(path)
				if !ok {
					continue
				}
				if _, err := s.loadMount(ctx, mountID); err != nil {
					continue
				}
				out[LibSub{LibraryID: lib.id, Sub: "/" + strings.Trim(subdir, "/")}] =
					fmt.Sprintf("mount://%d/%s", mountID, strings.Trim(subdir, "/"))
			} else {
				matched := false
				for _, e := range fuseMap {
					if path == e.point || strings.HasPrefix(path, e.point+"/") {
						matched = true
						sub := path[len(e.point):]
						if sub == "" {
							sub = "/"
						}
						out[LibSub{LibraryID: lib.id, Sub: sub}] = path
						break
					}
				}
				if !matched && strings.HasPrefix(path, "/") {
					s.log.Warn("Drive Changes: 库来源路径不在任何已知 FUSE 挂载点下，无法生成文件系统前缀，该来源的增量变化将不会触发扫描",
						"library_id", lib.id, "path", path)
				}
			}
		}
	}
	return out
}
