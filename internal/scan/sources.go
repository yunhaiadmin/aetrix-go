package scan

// sources.go —— 来源解析（mount_sources.py 的 read_library_sources /
// build_library_sources / derive_source_rows 移植）。
//
// 口径：
//   - library_sources 新表有行 → 按行建来源（停用行记 failed）；无行/读
//     失败 → 回落旧派生（paths + mount_ids 现算）；
//   - 子目录胜出：paths 里写了 mount://<id>/<子目录> 时，同挂载的根行
//     （mount_ids 派生）被过滤（2026-09-26 演唱会事故口径）；
//   - 能力门控 enforce_can_list=True：can_list=False 的挂载记 failed；
//   - 健康过滤（library_source_health）默认关，Go 侧不实现过滤本体
//     （与生产默认一致，见规格回填偏差说明）。

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// FailedSource 是一条不可用来源（进 failed_roots 与 report）。
type FailedSource struct {
	Label  string
	Reason string
}

// SplitLibraryPaths 按半角/全角逗号拆 paths 并去重保序
// （mounts.split_library_paths）。
func SplitLibraryPaths(paths string) []string {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.FieldsFunc(paths, func(r rune) bool { return r == ',' || r == '，' }) {
		p := strings.TrimSpace(part)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// ParseIDList 解析 id 列表（mounts.parse_id_list）：全角逗号转半角、
// 只收纯数字、0<v、去重保序。
func ParseIDList(s string) []int64 {
	var out []int64
	seen := map[int64]bool{}
	s = strings.ReplaceAll(s, "，", ",")
	for _, part := range strings.Split(s, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		ok := true
		for _, r := range p {
			if r < '0' || r > '9' {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		v, err := strconv.ParseInt(p, 10, 64)
		if err != nil || v <= 0 || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// mountTypeLabels 挂载类型展示名（mount_label 用）。
var mountTypeLabels = map[string]string{
	"local":  "本机目录",
	"rclone": "rclone",
	"drive":  "Google Drive",
	"115":    "115 网盘",
	"yun139": "139 云盘",
}

// mountLabel 整挂载来源的标签：<name>（<类型展示名>）。
func mountLabel(m *StorageMount) string {
	label := mountTypeLabels[m.MountType]
	if label == "" {
		label = m.MountType
	}
	return fmt.Sprintf("%s（%s）", m.Name, label)
}

// canListByType CAPABILITY_BY_MOUNT_TYPE 的 can_list 位。
func canListByType(t string) (bool, bool) {
	switch t {
	case "local", "rclone", "drive", "115", "yun139":
		return true, true
	}
	return false, false
}

// mountLocalRoot 挂载的本机可读根：config.local_root 或 path 本身就是
// 现存目录时返回。
func mountLocalRoot(m *StorageMount) string {
	var raw map[string]any
	if strings.TrimSpace(m.Config) != "" {
		_ = json.Unmarshal([]byte(m.Config), &raw)
	}
	if raw != nil {
		if v, ok := raw["local_root"].(string); ok && strings.TrimSpace(v) != "" {
			if st, err := os.Stat(v); err == nil && st.IsDir() {
				return v
			}
		}
	}
	if m.Path != "" && !strings.HasPrefix(m.Path, "rclone:") {
		if st, err := os.Stat(m.Path); err == nil && st.IsDir() {
			return m.Path
		}
	}
	return ""
}

// buildProvider 按挂载构造提供者（build_provider 的扫描面）。
func buildProvider(m *StorageMount) (Provider, error) {
	switch m.MountType {
	case "local":
		return &LocalProvider{Root: m.Path}, nil
	case "rclone":
		if root := mountLocalRoot(m); root != "" {
			return &LocalProvider{Root: root}, nil
		}
		return NewRcloneProvider(m), nil
	case "drive", "115", "yun139":
		// drive 走 S0 凭据池在 drivechanges/probe 已接线；扫描面的 drive
		// 挂载生产不存在（两挂载均 rclone）。115/yun139 已判不搬（E4）。
		// 这里回落 rclone 形态保底，未知形态在 _mount_source 处记 failed。
		if m.MountType == "drive" {
			return nil, fmt.Errorf("drive 挂载的扫描提供者未接线")
		}
		return nil, fmt.Errorf("挂载类型 %s 已下线", m.MountType)
	}
	return nil, fmt.Errorf("不支持的挂载类型: %s", m.MountType)
}

// explainLocalPathFailure 本机路径不可用的原因文案（主要分支）。
func explainLocalPathFailure(p string) string {
	if strings.ContainsAny(p, "[]{}") || strings.Contains(p, "：") {
		return fmt.Sprintf("本机路径写法有误（像是混入了 JSON 符号或全角标点）: %s", p)
	}
	if _, err := os.Stat(p); err != nil {
		return fmt.Sprintf("本机路径不存在或不可读: %s", p)
	}
	return fmt.Sprintf("本机路径不是目录: %s", p)
}

// mountSource 构造一条挂载来源（_mount_source）：校验存在/启用/能力/
// 子目录可读，失败回 (nil, *FailedSource)。
func mountSource(ctx context.Context, mounts map[int64]*StorageMount, mountID int64, subpath string, enforceCanList bool) (*Source, *FailedSource) {
	label := fmt.Sprintf("挂载 #%d", mountID)
	m := mounts[mountID]
	if m == nil {
		return nil, &FailedSource{Label: label, Reason: "挂载不存在（可能已被删除）"}
	}
	isSub := subpath != "" && subpath != "/"
	if isSub {
		label = MountPathStr(mountID, subpath)
	} else {
		label = mountLabel(m)
	}
	fail := func(reason string) (*Source, *FailedSource) {
		if isSub {
			reason = "子目录不可读: " + reason
		}
		return nil, &FailedSource{Label: label, Reason: reason}
	}
	if !m.IsEnabled {
		return fail(fmt.Sprintf("挂载「%s」已停用", m.Name))
	}
	prov, err := buildProvider(m)
	if err != nil {
		return fail(err.Error())
	}
	if enforceCanList {
		canList, known := canListByType(m.MountType)
		if known && !canList {
			return fail(fmt.Sprintf("挂载「%s」声明 can_list=False，能力门控跳过扫描", m.Name))
		}
	}
	if isSub {
		rel := strings.Trim(subpath, "/")
		// rclone 提供者走 /operations/stat 轻量校验（不枚举目录内容）：
		// 旧实现对子目录来源预检调 ListDir，大目录（「影库」9,389 条）
		// 整表列举超时即判来源不可用。无此能力的提供者保持原 ListDir 口径。
		if chk, ok := prov.(interface {
			DirReadable(ctx context.Context, rel string) error
		}); ok {
			if err := chk.DirReadable(ctx, rel); err != nil {
				return fail(err.Error())
			}
		} else if _, err := prov.ListDir(ctx, rel); err != nil {
			return fail(err.Error())
		}
	}
	sub := subpath
	if sub == "" {
		sub = "/"
	}
	return &Source{Kind: "mount", MountID: mountID, SubPath: sub, Provider: prov}, nil
}

// buildLibrarySources build_library_sources 的移植。
func buildLibrarySources(ctx context.Context, localPaths []string, mountSubpaths map[int64][]string, mountIDs []int64,
	mounts map[int64]*StorageMount, enforceCanList bool) ([]Source, []FailedSource) {
	var sources []Source
	var failed []FailedSource
	for _, p := range localPaths {
		if st, err := os.Stat(p); err != nil || !st.IsDir() {
			failed = append(failed, FailedSource{Label: p, Reason: explainLocalPathFailure(p)})
			continue
		}
		sources = append(sources, Source{Kind: "local", LocalPath: p, SubPath: "/", Provider: &LocalProvider{Root: p}})
	}
	// 子目录胜出：mount_ids 里与子目录同挂载的根行过滤。
	subMounts := map[int64]bool{}
	for mid := range mountSubpaths {
		subMounts[mid] = true
	}
	for _, mid := range mountIDs {
		if subMounts[mid] {
			continue
		}
		src, f := mountSource(ctx, mounts, mid, "/", enforceCanList)
		if f != nil {
			failed = append(failed, *f)
			continue
		}
		sources = append(sources, *src)
	}
	// 子目录来源（按 mountSubpaths 的出现顺序——map 无序，这里按 mount id
	// 与子路径排序保证确定性；Python 侧按 paths 出现序，见
	// buildFromRows/buildLegacy 的调用方排序）。
	var subIDs []int64
	for mid := range mountSubpaths {
		subIDs = append(subIDs, mid)
	}
	sortInt64s(subIDs)
	for _, mid := range subIDs {
		for _, sub := range mountSubpaths[mid] {
			src, f := mountSource(ctx, mounts, mid, sub, enforceCanList)
			if f != nil {
				failed = append(failed, *f)
				continue
			}
			sources = append(sources, *src)
		}
	}
	return sources, failed
}

func sortInt64s(v []int64) {
	for i := 1; i < len(v); i++ {
		for j := i; j > 0 && v[j] < v[j-1]; j-- {
			v[j], v[j-1] = v[j-1], v[j]
		}
	}
}

// DeriveSourceRows derive_source_rows：把库的 paths/mount_ids 派生成
// (mount_id, sub_path) 行集（写路与快照解析共用口径）。
type DerivedRow struct {
	MountID *int64 // nil = 本机行
	SubPath string
}

// DeriveSourceRows 派生行：子目录行（paths 序）→ 根行 → 本机行。
func DeriveSourceRows(lib *Library) []DerivedRow {
	var subs []DerivedRow
	var locals []DerivedRow
	seenSub := map[string]bool{}
	subMounts := map[int64]bool{}
	for _, p := range SplitLibraryPaths(lib.Paths) {
		if mid, rel, ok := ParseMountPath(p); ok {
			key := fmt.Sprintf("%d|%s", mid, rel)
			if seenSub[key] {
				continue
			}
			seenSub[key] = true
			midCopy := mid
			subs = append(subs, DerivedRow{MountID: &midCopy, SubPath: rel})
			subMounts[mid] = true
			continue
		}
		locals = append(locals, DerivedRow{MountID: nil, SubPath: p})
	}
	var roots []DerivedRow
	for _, mid := range ParseIDList(lib.MountIDs) {
		if subMounts[mid] {
			continue
		}
		midCopy := mid
		roots = append(roots, DerivedRow{MountID: &midCopy, SubPath: "/"})
	}
	out := append(subs, roots...)
	out = append(out, locals...)
	return out
}

// ReadLibrarySources read_library_sources 的移植：新表优先、无行回落
// 旧派生。返回 (sources, failed)。
func ReadLibrarySources(ctx context.Context, st *Store, q pgxQuerier, lib *Library) ([]Source, []FailedSource) {
	rows, err := st.LoadLibrarySourceRows(ctx, q, lib.ID)
	if err == nil && len(rows) > 0 {
		return buildFromRows(ctx, st, q, lib, rows)
	}
	return buildLegacy(ctx, st, q, lib)
}

func buildFromRows(ctx context.Context, st *Store, q pgxQuerier, lib *Library, rows []LibrarySourceRow) ([]Source, []FailedSource) {
	var localPaths []string
	var mountIDs []int64
	mountSubpaths := map[int64][]string{}
	var subOrder []int64
	var failed []FailedSource
	rowIDs := map[string]int64{} // 键: local|<path> / mount|<id>|<sub>
	for _, r := range rows {
		if !r.IsEnabled {
			label := r.SubPath
			if r.MountID != nil {
				label = MountPathStr(*r.MountID, r.SubPath)
			}
			failed = append(failed, FailedSource{Label: label, Reason: "来源已在新表停用（is_enabled=False），本轮跳过"})
			continue
		}
		if r.MountID == nil {
			localPaths = append(localPaths, r.SubPath)
			rowIDs["local|"+r.SubPath] = r.ID
			continue
		}
		sub := r.SubPath
		if sub == "" {
			sub = "/"
		}
		if sub == "/" {
			mountIDs = append(mountIDs, *r.MountID)
		} else {
			if _, ok := mountSubpaths[*r.MountID]; !ok {
				subOrder = append(subOrder, *r.MountID)
			}
			mountSubpaths[*r.MountID] = append(mountSubpaths[*r.MountID], sub)
		}
		rowIDs[fmt.Sprintf("mount|%d|%s", *r.MountID, sub)] = r.ID
	}
	need := map[int64]bool{}
	for _, id := range mountIDs {
		need[id] = true
	}
	for id := range mountSubpaths {
		need[id] = true
	}
	var needIDs []int64
	for id := range need {
		needIDs = append(needIDs, id)
	}
	mounts, _ := st.LoadMountsByIDs(ctx, q, needIDs)
	sources, f2 := buildLibrarySources(ctx, localPaths, mountSubpaths, mountIDs, mounts, true)
	failed = append(failed, f2...)
	// 挂 source_row_id（先到先得，与 Python setdefault 同口径）。
	for i := range sources {
		s := &sources[i]
		var key string
		if s.Kind == "local" {
			key = "local|" + s.LocalPath
		} else {
			key = fmt.Sprintf("mount|%d|%s", s.MountID, s.SubPath)
		}
		if id, ok := rowIDs[key]; ok {
			idCopy := id
			s.RowID = &idCopy
		}
		if s.Kind == "mount" {
			if m := mounts[s.MountID]; m != nil {
				_ = m
			}
		}
	}
	_ = subOrder
	return sources, failed
}

func buildLegacy(ctx context.Context, st *Store, q pgxQuerier, lib *Library) ([]Source, []FailedSource) {
	var localPaths []string
	mountSubpaths := map[int64][]string{}
	// 旧派生：paths 按半角逗号拆（library_sources() 口径）。
	for _, part := range strings.Split(lib.Paths, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		if mid, rel, ok := ParseMountPath(p); ok {
			mountSubpaths[mid] = append(mountSubpaths[mid], rel)
			continue
		}
		localPaths = append(localPaths, p)
	}
	mountIDs := ParseIDList(lib.MountIDs)
	need := map[int64]bool{}
	for _, id := range mountIDs {
		need[id] = true
	}
	for id := range mountSubpaths {
		need[id] = true
	}
	var needIDs []int64
	for id := range need {
		needIDs = append(needIDs, id)
	}
	mounts, _ := st.LoadMountsByIDs(ctx, q, needIDs)
	return buildLibrarySources(ctx, localPaths, mountSubpaths, mountIDs, mounts, false)
}

// SourceLabel 来源标签（_source_entry 的 label 口径）：
// 本机 = 路径；整挂载 = mount_label；子目录 = mount://<id><sub>。
func SourceLabel(s Source, mounts map[int64]*StorageMount) string {
	if s.Kind == "local" {
		return s.LocalPath
	}
	if s.SubPath == "" || s.SubPath == "/" {
		if m := mounts[s.MountID]; m != nil {
			return mountLabel(m)
		}
		return fmt.Sprintf("挂载 #%d", s.MountID)
	}
	return MountPathStr(s.MountID, s.SubPath)
}

// SourcePathPrefix 来源在存储路径空间的前缀（_source_path_prefix）。
func SourcePathPrefix(s Source) string {
	if s.Kind == "local" {
		return strings.TrimSuffix(s.LocalPath, "/") + "/"
	}
	if s.Provider != nil {
		if root := s.Provider.LocalRoot(); root != "" {
			joined := root
			if s.SubPath != "" && s.SubPath != "/" {
				joined = strings.TrimSuffix(root, "/") + "/" + strings.TrimPrefix(s.SubPath, "/")
			}
			return strings.TrimSuffix(joined, "/") + "/"
		}
	}
	sub := s.SubPath
	if sub == "" {
		sub = "/"
	}
	return fmt.Sprintf("mount://%d%s", s.MountID, ensureLeadingSlash(sub))
}

func ensureLeadingSlash(s string) string {
	if strings.HasPrefix(s, "/") {
		return s
	}
	return "/" + s
}
