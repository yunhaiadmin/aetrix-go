// census_libs.go 是全量路由对账普查（2026-12-03）补迁的 A1 组：
// portal.py admin_emby_router 残部中与媒体库本体相关的端点——
// overview / 库增删改 / 封面直传读写删 / 扫描流水与触发 / 动态库 /
// 虚拟库 / 修复队列 / fs-watch 状态 / 缩略图与 WebP 回填 / 条目列表
// 与删除 / 会话列表与删除 / reachability。
//
// 口径注记（与 Python 的已知差异，均为子系统边界、非响应语义自创）：
//   - 扫描触发走生产桥接形态（scan_queue_redis.push_scan_request）：
//     biz 无进程内扫描队列，任务字典按桥接口径组装（state=queued、
//     position 查 Redis 列表）；非桥接/Redis 不可用时 Python 桥接
//     会抛 RuntimeError → 500，本实现同样回 500。
//   - fs-watch/status：Python 回面板进程内 watcher 的实时状态；
//     Go 侧 watcher 在 worker 进程——fswatcher 把 Status() 快照
//     发布到 Redis（workers.FSWatchStatusKey，45 秒心跳），本端点
//     读键组装真状态；键缺失/过期才回未运行的空状态。
//   - thumbs/webp status 的 pil/vips/engine：Python 影像栈事实
//     （Pillow/libvips）；Go 侧 pil/vips 仍按能力等价映射
//     （pil=true、vips=false），engine 已改为 Go 真实管线描述
//     （标准库 image＋x/image＋gen2brain/webp），不再回假值。
//   - 条目删除的两处进程内缓存失效（drive exists / resolve cache）
//     在 proto 进程内、biz 够不着，跳过；Python 本身亦为尽力而为
//     （try/except 吞错＋TTL 兜底），不构成响应差异。
//   - 删库的 is_scan_active（进程内 _ACTIVE_SCANS）按 biz 既有
//     口径用 emby_libraries.is_scanning 列＋Redis 队列 dedup 判定。

package biz

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/scan"
	seeksvc "github.com/yunhaiadmin/aetrix-go/internal/seeksvc"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/dynamiclibrary"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/thumbbackfill"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/webpbackfill"
)

// ---------- 通用小件 ----------

// loadLibFull 按 id 载 libRowFull（q 可为 pool 或 tx）；不存在回 nil。
func (s *Server) loadLibFull(ctx context.Context, q webauth.Querier, id int64) (*libRowFull, error) {
	rows, err := q.Query(ctx, `SELECT `+libColsFull+` FROM emby_libraries WHERE id = $1`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	return scanLibRowFull(rows)
}

// detailErr 是端点内的业务错误（状态码＋detail 原文），handler 统一转写。
type censusDetailErr struct {
	status int
	msg    string
}

func (e *censusDetailErr) Error() string { return e.msg }

func bad400(msg string) *censusDetailErr { return &censusDetailErr{status: 400, msg: msg} }

func (s *Server) writeCensusErr(w http.ResponseWriter, err error) {
	var de *censusDetailErr
	if errors.As(err, &de) {
		writeDetail(w, de.status, de.msg)
		return
	}
	s.acctSecDetail(w, err)
}

// validatePresent 校验 obj 中「出现过」的字段（pydantic fields_set
// 口径）：返回归一化值表与出现集合；任一字段非法 → 写 422 回 false。
func validatePresent(w http.ResponseWriter, obj *PyObj, specs []fieldSpec) (map[string]any, map[string]bool, bool) {
	present := map[string]bool{}
	sub := newPyObj()
	for _, sp := range specs {
		if v, ok := obj.Vals[sp.Name]; ok {
			present[sp.Name] = true
			sub.Set(sp.Name, v)
		}
	}
	// 只校验出现过的字段：给未出现字段补 hasDef 占位避免 missing。
	full := make([]fieldSpec, 0, len(specs))
	for _, sp := range specs {
		if !present[sp.Name] {
			sp.HasDef = true
			sp.Def = nil
			sp.Optional = true
		}
		full = append(full, sp)
	}
	vals, ok := validateFields(w, sub, full)
	if !ok {
		return nil, nil, false
	}
	return vals, present, true
}

// strListField 从 PyObj 取 list[str] 字段（pydantic 口径）：
// 缺省回 def；显式 null 且 nullable 时回 nil；类型不符写 422。
func strListField(w http.ResponseWriter, obj *PyObj, name string, def []string, nullable bool) ([]string, bool, bool) {
	raw, present := obj.Vals[name]
	if !present {
		return def, false, true
	}
	if raw == nil {
		if nullable {
			return nil, true, true
		}
		writeFieldErrors(w, []fieldError{{typ: "list_type", loc: []any{"body", name}, msg: "Input should be a valid list", input: nil}})
		return nil, true, false
	}
	arr, ok := raw.([]any)
	if !ok {
		writeFieldErrors(w, []fieldError{{typ: "list_type", loc: []any{"body", name}, msg: "Input should be a valid list", input: raw}})
		return nil, true, false
	}
	out := make([]string, 0, len(arr))
	for i, el := range arr {
		sv, ok := el.(string)
		if !ok {
			writeFieldErrors(w, []fieldError{{typ: "string_type", loc: []any{"body", name, i}, msg: "Input should be a valid string", input: el}})
			return nil, true, false
		}
		out = append(out, sv)
	}
	return out, true, true
}

// intListField 同 strListField 的 list[int] 版（元素走 laxInt 口径）。
func intListField(w http.ResponseWriter, obj *PyObj, name string, def []int64, nullable bool) ([]int64, bool, bool) {
	raw, present := obj.Vals[name]
	if !present {
		return def, false, true
	}
	if raw == nil {
		if nullable {
			return nil, true, true
		}
		writeFieldErrors(w, []fieldError{{typ: "list_type", loc: []any{"body", name}, msg: "Input should be a valid list", input: nil}})
		return nil, true, false
	}
	arr, ok := raw.([]any)
	if !ok {
		writeFieldErrors(w, []fieldError{{typ: "list_type", loc: []any{"body", name}, msg: "Input should be a valid list", input: raw}})
		return nil, true, false
	}
	out := make([]int64, 0, len(arr))
	for i, el := range arr {
		if isFractionalNumber(el) {
			writeFieldErrors(w, []fieldError{{typ: "int_from_float", loc: []any{"body", name, i}, msg: "Input should be a valid integer, got a number with a fractional part", input: el}})
			return nil, true, false
		}
		n, ok := laxInt(el)
		if !ok {
			typ := "int_type"
			msg := "Input should be a valid integer"
			if _, isStr := el.(string); isStr {
				typ = "int_parsing"
				msg = "Input should be a valid integer, unable to parse string as an integer"
			}
			writeFieldErrors(w, []fieldError{{typ: typ, loc: []any{"body", name, i}, msg: msg, input: el}})
			return nil, true, false
		}
		out = append(out, n)
	}
	return out, true, true
}

// ---------- 库来源校验与路径拼装（portal._validate_library_sources 等） ----------

type mountRowCensus struct {
	ID               int64
	Name             string
	MountType        string
	IsEnabled        bool
	Path             *string
	Config           *string
	Remark           *string
	RealmID          *int64
	ServerID         *int64
	LastCheckedAt    *time.Time
	LastCheckOK      *bool
	LastCheckMessage *string
}

const mountColsCensus = `id, COALESCE(name,''), COALESCE(mount_type,''), COALESCE(is_enabled,true),
	path, config, remark, realm_id, server_id, last_checked_at, last_check_ok, last_check_message`

func scanMountRowCensus(rows pgx.Rows) (*mountRowCensus, error) {
	m := &mountRowCensus{}
	err := rows.Scan(&m.ID, &m.Name, &m.MountType, &m.IsEnabled, &m.Path,
		&m.Config, &m.Remark, &m.RealmID, &m.ServerID, &m.LastCheckedAt,
		&m.LastCheckOK, &m.LastCheckMessage)
	return m, err
}

func (s *Server) loadMountCensus(ctx context.Context, q webauth.Querier, id int64) (*mountRowCensus, error) {
	rows, err := q.Query(ctx, `SELECT `+mountColsCensus+` FROM storage_mounts WHERE id = $1`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	return scanMountRowCensus(rows)
}

// validateLibraryLanguages 对齐 _validate_library_languages。
func validateLibraryLanguages(metadataLanguage, posterLanguage *string) error {
	if metadataLanguage != nil && *metadataLanguage != "" {
		if !strIn(tmdbLanguageOptions, *metadataLanguage) {
			return bad400(fmt.Sprintf("元数据语言不合法: %s（可选 %s，或留空跟随全站）",
				*metadataLanguage, strings.Join(tmdbLanguageOptions, "/")))
		}
	}
	if posterLanguage != nil && *posterLanguage != "" {
		if !strIn(tmdbPosterLanguageOptions, *posterLanguage) {
			return bad400(fmt.Sprintf("海报语言不合法: %s（可选 %s，或留空跟随全站）",
				*posterLanguage, strings.Join(tmdbPosterLanguageOptions, "/")))
		}
	}
	return nil
}

func strIn(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// resolveCoverRefresh 对齐 _resolve_cover_refresh。
func resolveCoverRefresh(mode *string, autoRegen bool) (string, bool, error) {
	if mode != nil {
		m := strings.TrimSpace(*mode)
		if m != "off" && m != "on_new" && m != "daily" {
			return "", false, bad400("封面刷新档位必须是 off / on_new / daily 之一")
		}
		return m, m == "on_new", nil
	}
	if autoRegen {
		return "on_new", true, nil
	}
	return "off", false, nil
}

// validateLibrarySources 对齐 _validate_library_sources。
func (s *Server) validateLibrarySources(ctx context.Context, q webauth.Querier, paths []string, mountIDs []int64) error {
	for _, path := range paths {
		if strings.TrimSpace(path) == "" {
			continue
		}
		if detected := detectMountType(path); detected != "" && detected != "local" {
			continue
		}
		if mid, rel, ok := parseMountPath(path); ok {
			if err := s.checkMountSubpath(ctx, q, mid, rel); err != nil {
				return bad400(fmt.Sprintf("挂载子目录不可用 %s: %s", path, err.Error()))
			}
			continue
		}
		if st, err := os.Stat(path); err != nil || !st.IsDir() {
			return bad400(fmt.Sprintf("%s（%s）", explainLocalPathFailure(path), path))
		}
	}
	for _, mid := range mountIDs {
		m, err := s.loadMountCensus(ctx, q, mid)
		if err != nil {
			return err
		}
		if m == nil {
			return bad400(fmt.Sprintf("挂载不存在: #%d", mid))
		}
		if !m.IsEnabled {
			return bad400(fmt.Sprintf("挂载「%s」已停用", m.Name))
		}
	}
	return nil
}

// checkMountSubpath 对齐 mounts.check_mount_subpath。
func (s *Server) checkMountSubpath(ctx context.Context, q webauth.Querier, mountID int64, rel string) error {
	m, err := s.loadMountCensus(ctx, q, mountID)
	if err != nil {
		return err
	}
	if m == nil {
		return &mountError{Msg: fmt.Sprintf("挂载 #%d 不存在（可能已被删除）", mountID)}
	}
	if !m.IsEnabled {
		return &mountError{Msg: fmt.Sprintf("挂载「%s」已停用", m.Name)}
	}
	provider, err := s.buildProvider(ctx, q, m, nil)
	if err != nil {
		return err
	}
	if strings.Trim(rel, "/") != "" {
		_, err := provider.listDir(ctx, rel)
		return err
	}
	return nil
}

// mountIDsField 对齐 _mount_ids_field（去重保序逗号拼）。
func mountIDsField(ids []int64) string {
	seen := map[int64]bool{}
	parts := []string{}
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			parts = append(parts, strconv.FormatInt(id, 10))
		}
	}
	return strings.Join(parts, ",")
}

// pathEntry 是 LibraryPathEntry 的解析形态。
type pathEntry struct {
	Path        string
	Backend     string
	MountID     *int64
	DisplayName string
}

// parsePathEntries 解析 path_entries（list[LibraryPathEntry]）。
func parsePathEntries(w http.ResponseWriter, obj *PyObj) ([]pathEntry, bool, bool) {
	raw, present := obj.Vals["path_entries"]
	if !present {
		return nil, false, true
	}
	if raw == nil {
		return nil, false, true
	}
	arr, ok := raw.([]any)
	if !ok {
		writeFieldErrors(w, []fieldError{{typ: "list_type", loc: []any{"body", "path_entries"}, msg: "Input should be a valid list", input: raw}})
		return nil, true, false
	}
	out := make([]pathEntry, 0, len(arr))
	for i, el := range arr {
		eo, ok := el.(*PyObj)
		if !ok {
			writeFieldErrors(w, []fieldError{{typ: "dict_type", loc: []any{"body", "path_entries", i}, msg: "Input should be a valid dictionary", input: el}})
			return nil, true, false
		}
		vals, vok := validateFields(w, eo, []fieldSpec{
			reqStrField("path"),
			defStrField("backend", "local", -1, -1),
			{Name: "mount_id", Kind: KindInt, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
			defStrField("mount_name", "", -1, -1),
			defStrField("backend_label", "", -1, -1),
			defStrField("display_name", "", -1, -1),
		})
		if !vok {
			return nil, true, false
		}
		e := pathEntry{Path: vals["path"].(string), Backend: vals["backend"].(string),
			DisplayName: vals["display_name"].(string)}
		if mv := vals["mount_id"]; mv != nil {
			n := mv.(int64)
			e.MountID = &n
		}
		out = append(out, e)
	}
	return out, true, true
}

// resolveEntryMounts 对齐 _resolve_entry_mounts：回 [{raw, backend}]。
func (s *Server) resolveEntryMounts(ctx context.Context, q webauth.Querier, entries []pathEntry) ([][2]string, error) {
	out := make([][2]string, 0, len(entries))
	for _, e := range entries {
		path := strings.TrimSpace(e.Path)
		if path == "" {
			return nil, bad400("媒体路径不能为空")
		}
		backend := normalizeStorageBackend(e.Backend)
		if backend == "" {
			backend = "local"
		}
		if e.MountID != nil {
			m, err := s.loadMountCensus(ctx, q, *e.MountID)
			if err != nil {
				return nil, err
			}
			if m == nil {
				return nil, bad400(fmt.Sprintf("存储挂载不存在: #%d", *e.MountID))
			}
			if !m.IsEnabled {
				return nil, bad400(fmt.Sprintf("挂载「%s」已停用", m.Name))
			}
			if !backendMatchesMount(backend, m.MountType) {
				return nil, bad400(fmt.Sprintf("「%s」选的是%s，但挂载「%s」是%s",
					path, storageBackendLabel(backend), m.Name, storageBackendLabel(m.MountType)))
			}
		}
		raw, err := assembleLibraryPath(path, backend, e.MountID)
		if err != nil {
			return nil, bad400(err.Error())
		}
		out = append(out, [2]string{raw, backend})
	}
	return out, nil
}

// libraryPathPayload 对齐 _library_path_payload。
func (s *Server) libraryPathPayload(ctx context.Context, q webauth.Querier, entries []pathEntry) (string, string, error) {
	resolved, err := s.resolveEntryMounts(ctx, q, entries)
	if err != nil {
		return "", "", err
	}
	raws := []string{}
	backendByRaw := map[string]string{}
	for _, it := range resolved {
		if _, dup := backendByRaw[it[0]]; !dup {
			raws = append(raws, it[0])
		}
		if _, ok := backendByRaw[it[0]]; !ok {
			backendByRaw[it[0]] = it[1]
		}
	}
	backends := make([]string, 0, len(raws))
	for _, raw := range raws {
		backends = append(backends, backendByRaw[raw])
	}
	return strings.Join(raws, ","), dumpStorageBackends(backends), nil
}

// entryDisplayNames 对齐 _entry_display_names：键 (mount_id, sub_path)。
type sourceKey struct {
	MountID *int64
	SubPath string
}

func (s *Server) entryDisplayNames(ctx context.Context, q webauth.Querier, entries []pathEntry) (map[sourceKey]string, error) {
	resolved, err := s.resolveEntryMounts(ctx, q, entries)
	if err != nil {
		return nil, err
	}
	names := map[sourceKey]string{}
	for i, e := range entries {
		raw := resolved[i][0]
		name := truncateRunes(strings.TrimSpace(e.DisplayName), 100)
		if mid, rel, ok := parseMountPath(raw); ok {
			if rel == "" {
				rel = "/"
			}
			id := mid
			names[sourceKey{MountID: &id, SubPath: rel}] = name
		} else {
			names[sourceKey{MountID: nil, SubPath: raw}] = name
		}
	}
	return names, nil
}

// backendMatchesMount 对齐 mounts.backend_matches_mount。
func backendMatchesMount(backend, mountType string) bool {
	b := normalizeStorageBackend(backend)
	m := normalizeStorageBackend(mountType)
	return b != "" && m != "" && b == m
}

// assembleLibraryPath 对齐 mounts.assemble_library_path。
func assembleLibraryPath(path, backend string, mountID *int64) (string, error) {
	if mountID != nil {
		return mountPathOf(*mountID, path), nil
	}
	if backend == "local" {
		return path, nil
	}
	label := storageBackendLabel(backend)
	if path == "" {
		return "", &mountError{Msg: fmt.Sprintf("「%s」来源需要填写目录路径", label)}
	}
	if detectMountType(path) == backend {
		return path, nil
	}
	return "", &mountError{Msg: fmt.Sprintf("「%s」来源请先选择对应的存储挂载（挂载在「服务器」页配置），或在高级模式里直接手写 %s: 前缀路径", label, backend)}
}

// mountPathOf 对齐 mounts.mount_path。
func mountPathOf(id int64, rel string) string {
	return "mount://" + strconv.FormatInt(id, 10) + "/" + strings.TrimLeft(rel, "/")
}

// dumpStorageBackends 对齐 mounts.dump_storage_backends。
func dumpStorageBackends(backends []string) string {
	parts := make([]string, 0, len(backends))
	for _, b := range backends {
		parts = append(parts, normalizeStorageBackend(b))
	}
	return strings.Join(parts, ",")
}

// explainLocalPathFailure 对齐 mounts.explain_local_path_failure。
func explainLocalPathFailure(path string) string {
	inner := unwrapPathWrapper(path)
	if inner != path {
		msg := "看起来是从 JSON 或列表里连括号/引号一起复制的："
		if inner != "" {
			msg += fmt.Sprintf("去掉外层括号/引号后是 %s。", inner)
		}
		return msg + "每条来源单独写一行，不要带括号或引号"
	}
	if hint := mountPrefixTypo(path); hint != "" {
		return hint
	}
	return "目录不存在或不可读"
}

func unwrapPathWrapper(path string) string {
	s := strings.TrimSpace(path)
	for i := 0; i < 3; i++ {
		changed := false
		if len(s) >= 2 {
			if (s[0] == '[' && s[len(s)-1] == ']') || (s[0] == '"' && s[len(s)-1] == '"') ||
				(s[0] == '\'' && s[len(s)-1] == '\'') {
				s = strings.TrimSpace(s[1 : len(s)-1])
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	return s
}

func mountPrefixTypo(path string) string {
	trimmed := strings.TrimSpace(path)
	if strings.HasPrefix(trimmed, "mount://") {
		rest := trimmed[len("mount://"):]
		idPart := strings.SplitN(rest, "/", 2)[0]
		if !isAllDigitsStr(idPart) {
			return "挂载来源里的「挂载 ID」必须是数字，要写成 mount://<挂载ID>/<子目录>"
		}
		return ""
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "mount://") {
		return "挂载来源要写成小写的 mount://<挂载ID>/<子目录>（前缀区分大小写）"
	}
	if strings.HasPrefix(lower, "mount") || strings.HasPrefix(trimmed, "挂载") {
		return "挂载来源要写成 mount://<挂载ID>/<子目录>（注意是英文冒号加两个斜杠）"
	}
	return ""
}

// ---------- library_sources 双写（mount_sources.write_library_sources） ----------

type sourceRow struct {
	MountID     *int64
	SubPath     string
	DisplayName string
}

// deriveSourceRows 对齐 mount_sources.derive_source_rows。
func deriveSourceRows(paths []string, mountIDs []int64) []sourceRow {
	rows := []sourceRow{}
	seen := map[string]bool{}
	add := func(mid *int64, sub string) {
		key := "\x00" + sub
		if mid != nil {
			key = strconv.FormatInt(*mid, 10) + "\x00" + sub
		}
		if seen[key] {
			return
		}
		seen[key] = true
		rows = append(rows, sourceRow{MountID: mid, SubPath: sub})
	}
	subpathMounts := map[int64]bool{}
	localPaths := []string{}
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if mid, rel, ok := parseMountPath(p); ok {
			if rel == "" {
				rel = "/"
			}
			id := mid
			add(&id, rel)
			subpathMounts[mid] = true
		} else {
			localPaths = append(localPaths, p)
		}
	}
	for _, mid := range mountIDs {
		if subpathMounts[mid] {
			continue
		}
		id := mid
		add(&id, "/")
	}
	for _, p := range localPaths {
		add(nil, p)
	}
	return rows
}

// writeLibrarySourcesTx 对齐 write_library_sources（同事务版）：
// 保全既有 display_name → 删旧行 → 按派生序重插 → 反向同步旧列。
func (s *Server) writeLibrarySourcesTx(ctx context.Context, tx pgx.Tx, libID int64, paths []string, mountIDs []int64, displayNames map[sourceKey]string) error {
	preserved := map[string]string{}
	rows, err := tx.Query(ctx, `
		SELECT mount_id, sub_path, display_name FROM library_sources
		 WHERE library_id = $1`, libID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var mid *int64
		var sub, dn *string
		if err := rows.Scan(&mid, &sub, &dn); err != nil {
			rows.Close()
			return err
		}
		if dn != nil && strings.TrimSpace(*dn) != "" {
			key := ""
			if mid != nil {
				key = strconv.FormatInt(*mid, 10)
			}
			preserved[key+"\x00"+strPtrVal(sub)] = *dn
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if displayNames != nil {
		for k, v := range displayNames {
			key := ""
			if k.MountID != nil {
				key = strconv.FormatInt(*k.MountID, 10)
			}
			preserved[key+"\x00"+k.SubPath] = v
		}
	}
	derived := deriveSourceRows(paths, mountIDs)
	if _, err := tx.Exec(ctx, `DELETE FROM library_sources WHERE library_id = $1`, libID); err != nil {
		return err
	}
	for _, r := range derived {
		key := ""
		if r.MountID != nil {
			key = strconv.FormatInt(*r.MountID, 10)
		}
		dn := truncateRunes(preserved[key+"\x00"+r.SubPath], 100)
		var dnArg any
		if dn != "" {
			dnArg = dn
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO library_sources (library_id, mount_id, sub_path, display_name, is_enabled)
			VALUES ($1, $2, $3, $4, true)`, libID, r.MountID, r.SubPath, dnArg); err != nil {
			return err
		}
	}
	// reverse_sync_legacy_columns：paths 原样 join；mount_ids 取根行。
	rootIDs := []int64{}
	for _, r := range derived {
		if r.MountID != nil && r.SubPath == "/" {
			rootIDs = append(rootIDs, *r.MountID)
		}
	}
	_, err = tx.Exec(ctx, `
		UPDATE emby_libraries SET paths = $1, mount_ids = $2 WHERE id = $3`,
		strings.Join(paths, ","), mountIDsField(rootIDs), libID)
	return err
}

// parseMountIDsList 对齐 mounts.parse_mount_ids（逗号分隔取数字）。
func parseMountIDsList(raw *string) []int64 {
	out := []int64{}
	if raw == nil {
		return out
	}
	for _, part := range strings.Split(*raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if n, err := strconv.ParseInt(part, 10, 64); err == nil {
			out = append(out, n)
		}
	}
	return out
}

// ---------- overview ----------

// hEmbyOverview 对齐 portal.admin_overview（GET /api/admin/emby/overview）。
func (s *Server) hEmbyOverview(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	var scopeID *int64
	if raw, present := r.URL.Query()["realm_id"]; present && len(raw) > 0 {
		v, ok := parseIntParam(w, raw[0], []any{"query", "realm_id"})
		if !ok {
			return
		}
		if v != 0 {
			scopeID = &v
		}
	} else {
		v := s.activeRealmIDBiz(ctx)
		scopeID = &v
	}
	scopeCond := ""
	var args []any
	if scopeID != nil {
		scopeCond = ` AND (realm_id IS NULL OR realm_id = $1)`
		args = append(args, *scopeID)
	}
	var totalLibraries int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_libraries WHERE 1=1`+scopeCond, args...).Scan(&totalLibraries); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	libIDs := []int64{}
	rows, err := s.pool.Query(ctx, `SELECT id FROM emby_libraries WHERE 1=1`+scopeCond, args...)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			s.acctSecDetail(w, err)
			return
		}
		libIDs = append(libIDs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	var totalItems int64
	if len(libIDs) > 0 {
		if err := s.pool.QueryRow(ctx, `
			SELECT count(*) FROM emby_items
			 WHERE library_id = ANY($1) AND deleted_at IS NULL
			   AND merged_into_id IS NULL`, libIDs).Scan(&totalItems); err != nil {
			s.acctSecDetail(w, err)
			return
		}
	}
	var activeSessions, totalUsers int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_playback_sessions WHERE ended_at IS NULL`).Scan(&activeSessions); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM web_users`).Scan(&totalUsers); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	realmName := "全部服"
	var scopeVal any
	if scopeID != nil {
		scopeVal = PyNum{Raw: itoa64(*scopeID)}
		if name, ok := s.realmNameByID(ctx, *scopeID); ok {
			realmName = name
		}
	}
	out := newPyObj()
	out.Set("total_items", PyNum{Raw: itoa64(totalItems)})
	out.Set("total_libraries", PyNum{Raw: itoa64(totalLibraries)})
	out.Set("active_sessions", PyNum{Raw: itoa64(activeSessions)})
	out.Set("total_users", PyNum{Raw: itoa64(totalUsers)})
	out.Set("server_id", serverIDBiz)
	out.Set("realm_id", scopeVal)
	out.Set("realm_name", realmName)
	writeJSON(w, http.StatusOK, out)
}

// realmNameByID 查 server_realms 名称（不存在回 ok=false）。
func (s *Server) realmNameByID(ctx context.Context, id int64) (string, bool) {
	var name string
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(name,'') FROM server_realms WHERE id = $1`, id).Scan(&name)
	if err != nil {
		return "", false
	}
	return name, true
}

// realmExists 对齐 realms.get_realm 的存在性口径。
func (s *Server) realmExists(ctx context.Context, q webauth.Querier, id int64) (bool, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT 1 FROM server_realms WHERE id = $1`, id).Scan(&n)
	if err == pgx.ErrNoRows {
		return false, nil
	}
	return err == nil, err
}

// newGUID32 对齐 uuid.uuid4().hex[:32]。
func newGUID32() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%x", b[:])
}

// ---------- 库增删改 ----------

type libraryWriteInput struct {
	name                string
	collectionType      string
	paths               []string
	pathsSet            bool
	pathEntries         []pathEntry
	pathEntriesSet      bool
	mountIDs            []int64
	mountIDsSet         bool
	isEnabled           *bool
	scrapePolicy        *string
	account115ID        *int64
	account115IDSet     bool
	realmID             *int64
	realmIDSet          bool
	nodeID              *int64
	nodeIDSet           bool
	coverTemplate       *string
	coverTemplateSet    bool
	coverTitle          *string
	coverTitleSet       bool
	coverSubtitle       *string
	coverSubtitleSet    bool
	coverAutoRegen      *bool
	coverAutoRegenSet   bool
	coverRefreshMode    *string
	coverRefreshModeSet bool
	incrementalScan     *bool
	fsWatch             *bool
	mergeSame           *bool
	enableMerge         *bool
	directPlay          *bool
	metadataLanguage    *string
	metadataLanguageSet bool
	posterLanguage      *string
	posterLanguageSet   bool
	posterTextlessFirst *bool
}

// parseLibraryWrite 解析 LibraryCreate/LibraryUpdate 共通字段。
// create=true 时套用 Create 的默认值（pydantic 缺省）。
func parseLibraryWrite(w http.ResponseWriter, obj *PyObj, create bool) (*libraryWriteInput, bool) {
	in := &libraryWriteInput{}
	// 标量字段用 validatePresent 逐个校验（fields_set 由 present 决定）。
	specs := []fieldSpec{
		{Name: "name", Kind: KindStr, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
		{Name: "collection_type", Kind: KindStr, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
		{Name: "is_enabled", Kind: KindBool, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
		{Name: "scrape_policy", Kind: KindStr, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
		{Name: "account_115_id", Kind: KindInt, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
		{Name: "realm_id", Kind: KindInt, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
		{Name: "node_id", Kind: KindInt, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
		{Name: "cover_template", Kind: KindStr, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
		{Name: "cover_title", Kind: KindStr, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
		{Name: "cover_subtitle", Kind: KindStr, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
		{Name: "cover_auto_regen", Kind: KindBool, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
		{Name: "cover_refresh_mode", Kind: KindStr, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
		{Name: "incremental_scan", Kind: KindBool, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
		{Name: "fs_watch", Kind: KindBool, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
		{Name: "merge_same", Kind: KindBool, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
		{Name: "enable_merge", Kind: KindBool, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
		{Name: "direct_play", Kind: KindBool, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
		{Name: "metadata_language", Kind: KindStr, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
		{Name: "poster_language", Kind: KindStr, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
		{Name: "poster_textless_first", Kind: KindBool, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
	}
	vals, present, ok := validatePresent(w, obj, specs)
	if !ok {
		return nil, false
	}
	if create {
		if !present["name"] {
			writeFieldErrors(w, []fieldError{{typ: "missing", loc: []any{"body", "name"}, msg: "Field required", input: obj}})
			return nil, false
		}
		if obj.Vals["name"] == nil {
			writeFieldErrors(w, []fieldError{{typ: "string_type", loc: []any{"body", "name"}, msg: "Input should be a valid string", input: nil}})
			return nil, false
		}
	}
	strPtr := func(name string) *string {
		if v := vals[name]; v != nil {
			sv := v.(string)
			return &sv
		}
		return nil
	}
	boolPtr := func(name string) *bool {
		if v := vals[name]; v != nil {
			bv := v.(bool)
			return &bv
		}
		return nil
	}
	intPtr := func(name string) *int64 {
		if v := vals[name]; v != nil {
			nv := v.(int64)
			return &nv
		}
		return nil
	}
	if present["name"] && vals["name"] != nil {
		in.name = vals["name"].(string)
	}
	if ct := strPtr("collection_type"); ct != nil {
		in.collectionType = *ct
	}
	in.isEnabled = boolPtr("is_enabled")
	in.scrapePolicy = strPtr("scrape_policy")
	in.account115ID = intPtr("account_115_id")
	in.account115IDSet = present["account_115_id"]
	in.realmID = intPtr("realm_id")
	in.realmIDSet = present["realm_id"]
	in.nodeID = intPtr("node_id")
	in.nodeIDSet = present["node_id"]
	in.coverTemplate = strPtr("cover_template")
	in.coverTemplateSet = present["cover_template"]
	// 封面版式一致化：旧三样式名写入时归一为 collage，防旧值回流；
	// 空保持空（= 不启用自动生成），未知值原样保留（历史无校验口径）。
	if in.coverTemplate != nil {
		if tpl, ok := normalizeCoverTemplate(*in.coverTemplate); ok {
			in.coverTemplate = &tpl
		}
	}
	in.coverTitle = strPtr("cover_title")
	in.coverTitleSet = present["cover_title"]
	in.coverSubtitle = strPtr("cover_subtitle")
	in.coverSubtitleSet = present["cover_subtitle"]
	in.coverAutoRegen = boolPtr("cover_auto_regen")
	in.coverAutoRegenSet = present["cover_auto_regen"]
	in.coverRefreshMode = strPtr("cover_refresh_mode")
	in.coverRefreshModeSet = present["cover_refresh_mode"]
	in.incrementalScan = boolPtr("incremental_scan")
	in.fsWatch = boolPtr("fs_watch")
	in.mergeSame = boolPtr("merge_same")
	in.enableMerge = boolPtr("enable_merge")
	in.directPlay = boolPtr("direct_play")
	in.metadataLanguage = strPtr("metadata_language")
	in.metadataLanguageSet = present["metadata_language"]
	in.posterLanguage = strPtr("poster_language")
	in.posterLanguageSet = present["poster_language"]
	in.posterTextlessFirst = boolPtr("poster_textless_first")

	paths, pathsPresent, ok := strListField(w, obj, "paths", nil, false)
	if !ok {
		return nil, false
	}
	in.paths, in.pathsSet = paths, pathsPresent
	mountIDs, mountPresent, ok := intListField(w, obj, "mount_ids", nil, false)
	if !ok {
		return nil, false
	}
	in.mountIDs, in.mountIDsSet = mountIDs, mountPresent
	entries, entriesSet, ok := parsePathEntries(w, obj)
	if !ok {
		return nil, false
	}
	in.pathEntries, in.pathEntriesSet = entries, entriesSet
	if create {
		if !in.pathsSet {
			in.paths = []string{}
		}
		if !in.mountIDsSet {
			in.mountIDs = []int64{}
		}
		if in.collectionType == "" && !present["collection_type"] {
			in.collectionType = "movies"
		}
	}
	return in, true
}

// hCreateLibrary 对齐 portal.create_library（POST /api/admin/emby/libraries）。
func (s *Server) hCreateLibrary(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	in, ok := parseLibraryWrite(w, body, true)
	if !ok {
		return
	}
	ctx := r.Context()
	backendsField := ""
	paths := in.paths
	if in.pathEntriesSet {
		pathsField, bf, err := s.libraryPathPayload(ctx, s.pool, in.pathEntries)
		if err != nil {
			s.writeCensusErr(w, err)
			return
		}
		backendsField = bf
		if pathsField == "" {
			paths = []string{}
		} else {
			paths = strings.Split(pathsField, ",")
		}
	}
	if err := validateLibraryLanguages(in.metadataLanguage, in.posterLanguage); err != nil {
		s.writeCensusErr(w, err)
		return
	}
	if len(paths) == 0 && len(in.mountIDs) == 0 {
		writeDetail(w, 400, "请至少配置一个路径或一个存储挂载")
		return
	}
	if err := s.validateLibrarySources(ctx, s.pool, paths, in.mountIDs); err != nil {
		s.writeCensusErr(w, err)
		return
	}
	realmID := s.activeRealmIDBiz(ctx)
	if in.realmID != nil {
		realmID = *in.realmID
	}
	if exists, err := s.realmExists(ctx, s.pool, realmID); err != nil {
		s.acctSecDetail(w, err)
		return
	} else if !exists {
		writeDetail(w, 400, fmt.Sprintf("服不存在: #%d", realmID))
		return
	}
	if in.nodeID != nil {
		node, err := s.loadRemoteServerLite(ctx, *in.nodeID)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		if node == nil || node.kind != "ea" {
			writeDetail(w, 400, "只能把媒体库分配给一台后端服（EA）")
			return
		}
		if node.realmID != nil && *node.realmID != realmID {
			writeDetail(w, 400, "这台节点属于另一个服，不能分配本服的媒体库")
			return
		}
	}
	var autoRegen bool
	if in.coverAutoRegen != nil {
		autoRegen = *in.coverAutoRegen
	}
	refreshMode, refreshAuto, err := resolveCoverRefresh(in.coverRefreshMode, autoRegen)
	if err != nil {
		s.writeCensusErr(w, err)
		return
	}
	scrapePolicy := "missing_only"
	if in.scrapePolicy != nil {
		scrapePolicy = *in.scrapePolicy
	}
	isEnabled := true
	if in.isEnabled != nil {
		isEnabled = *in.isEnabled
	}
	defBool := func(p *bool, def bool) bool {
		if p != nil {
			return *p
		}
		return def
	}
	guid := newGUID32()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	var libID int64
	err = tx.QueryRow(ctx, `
		INSERT INTO emby_libraries (
			guid, name, collection_type, paths, storage_backends, mount_ids,
			is_enabled, scrape_policy, account_115_id, realm_id, node_id,
			cover_template, cover_title, cover_subtitle,
			cover_auto_regen, cover_refresh_mode, incremental_scan, fs_watch,
			merge_same, enable_merge, direct_play, metadata_language,
			poster_language, poster_textless_first, is_scanning)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,false)
		RETURNING id`,
		guid, in.name, in.collectionType, strings.Join(paths, ","), backendsField,
		mountIDsField(in.mountIDs), isEnabled, normalizeScrapePolicyBiz(scrapePolicy),
		in.account115ID, realmID, in.nodeID,
		strOrNil(in.coverTemplate), strOrNil(in.coverTitle), strOrNil(in.coverSubtitle),
		refreshAuto, refreshMode, defBool(in.incrementalScan, true), defBool(in.fsWatch, true),
		defBool(in.mergeSame, true), defBool(in.enableMerge, false), defBool(in.directPlay, false),
		strOrNilEmpty(in.metadataLanguage), strOrNilEmpty(in.posterLanguage),
		defBool(in.posterTextlessFirst, false)).Scan(&libID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	var displayNames map[sourceKey]string
	if in.pathEntriesSet {
		displayNames, err = s.entryDisplayNames(ctx, tx, in.pathEntries)
		if err != nil {
			s.writeCensusErr(w, err)
			return
		}
	}
	if err := s.writeLibrarySourcesTx(ctx, tx, libID, paths, in.mountIDs, displayNames); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("id", PyNum{Raw: itoa64(libID)})
	out.Set("guid", guid)
	writeJSON(w, http.StatusOK, out)
}

// strOrNilEmpty 对齐 Python 的 (value or None)。
func strOrNilEmpty(p *string) any {
	if p == nil || *p == "" {
		return nil
	}
	return *p
}

// remoteServerLite 是 nodes 判定用的最小行。
type remoteServerLite struct {
	kind    string
	realmID *int64
	name    string
	url     string
}

func (s *Server) loadRemoteServerLite(ctx context.Context, id int64) (*remoteServerLite, error) {
	var n remoteServerLite
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(kind,''), realm_id, COALESCE(name,''), COALESCE(url,'')
		  FROM remote_servers WHERE id = $1`, id).Scan(&n.kind, &n.realmID, &n.name, &n.url)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &n, nil
}

// hUpdateLibrary 对齐 portal.update_library（PUT /api/admin/emby/libraries/{lib_id}）。
func (s *Server) hUpdateLibrary(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	libID, ok := parseIntParam(w, params["lib_id"], []any{"path", "lib_id"})
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	in, ok := parseLibraryWrite(w, body, false)
	if !ok {
		return
	}
	ctx := r.Context()
	lib, err := s.loadLibFull(ctx, s.pool, libID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if lib == nil {
		writeDetail(w, 404, "媒体库不存在")
		return
	}
	// 校验段（顺序与 Python 一致：path_entries/paths/mount_ids → 语言）。
	var newPathsField, newBackendsField *string
	if in.pathEntriesSet {
		pathsField, backendsField, err := s.libraryPathPayload(ctx, s.pool, in.pathEntries)
		if err != nil {
			s.writeCensusErr(w, err)
			return
		}
		split := []string{}
		if pathsField != "" {
			split = strings.Split(pathsField, ",")
		} else {
			split = []string{""}
		}
		if err := s.validateLibrarySources(ctx, s.pool, split, nil); err != nil {
			s.writeCensusErr(w, err)
			return
		}
		newPathsField, newBackendsField = &pathsField, &backendsField
	} else if in.pathsSet {
		if err := s.validateLibrarySources(ctx, s.pool, in.paths, nil); err != nil {
			s.writeCensusErr(w, err)
			return
		}
		joined := strings.Join(in.paths, ",")
		empty := ""
		newPathsField, newBackendsField = &joined, &empty
	}
	if in.mountIDsSet {
		if err := s.validateLibrarySources(ctx, s.pool, nil, in.mountIDs); err != nil {
			s.writeCensusErr(w, err)
			return
		}
	}
	var metaLang, posterLang *string
	if in.metadataLanguageSet {
		metaLang = in.metadataLanguage
	}
	if in.posterLanguageSet {
		posterLang = in.posterLanguage
	}
	if err := validateLibraryLanguages(metaLang, posterLang); err != nil {
		s.writeCensusErr(w, err)
		return
	}
	// realm / node 校验（realm 在 node 之前、且 node 校验看更新后的 realm）。
	newRealmID := lib.RealmID
	if in.realmIDSet {
		if in.realmID == nil {
			newRealmID = nil
		} else {
			exists, err := s.realmExists(ctx, s.pool, *in.realmID)
			if err != nil {
				s.acctSecDetail(w, err)
				return
			}
			if !exists {
				writeDetail(w, 400, fmt.Sprintf("服不存在: #%d", *in.realmID))
				return
			}
			newRealmID = in.realmID
		}
	}
	newNodeID := lib.NodeID
	nodeUnboundByRealm := false
	if in.realmIDSet && in.realmID != nil && lib.NodeID != nil {
		node, err := s.loadRemoteServerLite(ctx, *lib.NodeID)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		if node != nil && node.realmID != nil && *node.realmID != *in.realmID {
			nodeUnboundByRealm = true
			newNodeID = nil
		}
	}
	if in.nodeIDSet {
		if in.nodeID == nil {
			newNodeID = nil
		} else {
			node, err := s.loadRemoteServerLite(ctx, *in.nodeID)
			if err != nil {
				s.acctSecDetail(w, err)
				return
			}
			if node == nil || node.kind != "ea" {
				writeDetail(w, 400, "只能把媒体库分配给一台后端服（EA）")
				return
			}
			if node.realmID != nil && newRealmID != nil && *node.realmID != *newRealmID {
				writeDetail(w, 400, "这台节点属于另一个服，不能分配本服的媒体库")
				return
			}
			newNodeID = in.nodeID
		}
	}
	_ = nodeUnboundByRealm
	// 封面刷新档位（fields_set 任一出现才解析）。
	var refreshMode *string
	var refreshAuto *bool
	if in.coverRefreshModeSet || in.coverAutoRegenSet {
		var modeArg *string
		if in.coverRefreshModeSet {
			modeArg = in.coverRefreshMode
		}
		auto := false
		if in.coverAutoRegen != nil {
			auto = *in.coverAutoRegen
		}
		m, a, err := resolveCoverRefresh(modeArg, auto)
		if err != nil {
			s.writeCensusErr(w, err)
			return
		}
		refreshMode, refreshAuto = &m, &a
	}
	// 开关变化判定（bump 口径）。
	switchChanged := false
	if in.mergeSame != nil {
		old := lib.MergeSame == nil || *lib.MergeSame
		if *in.mergeSame != old {
			switchChanged = true
		}
	}
	if in.enableMerge != nil {
		old := lib.EnableMerge != nil && *lib.EnableMerge
		if *in.enableMerge != old {
			switchChanged = true
		}
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	sets := []string{}
	args := []any{}
	add := func(col string, v any) {
		args = append(args, v)
		sets = append(sets, fmt.Sprintf("%s = $%d", col, len(args)))
	}
	if _, namePresent := body.Vals["name"]; namePresent && body.Vals["name"] != nil {
		add("name", in.name)
	}
	if _, ctPresent := body.Vals["collection_type"]; ctPresent && body.Vals["collection_type"] != nil {
		add("collection_type", in.collectionType)
	}
	if newPathsField != nil {
		add("paths", *newPathsField)
		add("storage_backends", *newBackendsField)
	}
	newMountIDsField := strPtrVal(lib.MountIDs)
	if in.mountIDsSet {
		newMountIDsField = mountIDsField(in.mountIDs)
		add("mount_ids", newMountIDsField)
	}
	if in.isEnabled != nil {
		add("is_enabled", *in.isEnabled)
	}
	if in.scrapePolicy != nil {
		add("scrape_policy", normalizeScrapePolicyBiz(*in.scrapePolicy))
	}
	if in.coverTemplateSet {
		add("cover_template", strOrNilEmpty(in.coverTemplate))
	}
	if in.coverTitleSet {
		add("cover_title", strOrNilEmpty(in.coverTitle))
	}
	if in.coverSubtitleSet {
		add("cover_subtitle", strOrNilEmpty(in.coverSubtitle))
	}
	if refreshMode != nil {
		add("cover_refresh_mode", *refreshMode)
		add("cover_auto_regen", *refreshAuto)
	}
	if in.incrementalScan != nil {
		add("incremental_scan", *in.incrementalScan)
	}
	if in.fsWatch != nil {
		add("fs_watch", *in.fsWatch)
	}
	if in.mergeSame != nil {
		add("merge_same", *in.mergeSame)
	}
	if in.enableMerge != nil {
		add("enable_merge", *in.enableMerge)
	}
	if in.directPlay != nil {
		add("direct_play", *in.directPlay)
	}
	if in.metadataLanguageSet {
		add("metadata_language", strOrNilEmpty(in.metadataLanguage))
	}
	if in.posterLanguageSet {
		add("poster_language", strOrNilEmpty(in.posterLanguage))
	}
	if in.posterTextlessFirst != nil {
		add("poster_textless_first", *in.posterTextlessFirst)
	}
	if in.account115IDSet {
		add("account_115_id", in.account115ID)
	}
	if in.realmIDSet {
		add("realm_id", in.realmID)
	}
	if in.realmIDSet || in.nodeIDSet || nodeUnboundByRealm {
		add("node_id", newNodeID)
	}
	if len(sets) > 0 {
		args = append(args, libID)
		if _, err := tx.Exec(ctx, `UPDATE emby_libraries SET `+strings.Join(sets, ", ")+
			fmt.Sprintf(" WHERE id = $%d", len(args)), args...); err != nil {
			s.acctSecDetail(w, err)
			return
		}
	}
	// realm 变更时把绑定挂载一起带过去。
	if in.realmIDSet && in.realmID != nil {
		for _, mid := range parseMountIDsList(&newMountIDsField) {
			if _, err := tx.Exec(ctx, `
				UPDATE storage_mounts SET realm_id = $1
				 WHERE id = $2 AND (realm_id IS NULL OR realm_id <> $1)`,
				*in.realmID, mid); err != nil {
				s.acctSecDetail(w, err)
				return
			}
		}
	}
	// 来源双写（从合并后的旧列派生）。
	if in.pathEntriesSet || in.pathsSet || in.mountIDsSet {
		mergedPaths := strPtrVal(lib.Paths)
		if newPathsField != nil {
			mergedPaths = *newPathsField
		}
		mergedMountIDs := newMountIDsField
		var displayNames map[sourceKey]string
		if in.pathEntriesSet {
			displayNames, err = s.entryDisplayNames(ctx, tx, in.pathEntries)
			if err != nil {
				s.writeCensusErr(w, err)
				return
			}
		}
		if err := s.writeLibrarySourcesTx(ctx, tx, libID,
			splitLibraryPaths(&mergedPaths), parseMountIDsList(&mergedMountIDs),
			displayNames); err != nil {
			s.acctSecDetail(w, err)
			return
		}
	}
	if switchChanged {
		if err := s.bumpLibVersionTx(ctx, tx, libID); err != nil {
			s.acctSecDetail(w, err)
			return
		}
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	// tmdb.invalidate_library_language 是 Python 进程内缓存失效；
	// biz 的库语言解析走 seeksvc TMDB 客户端、无同名进程缓存，
	// 此处无对应动作（跨进程口径与 Python 的 TTL 兜底一致）。
	out := newPyObj()
	out.Set("success", true)
	out.Set("rescan_required", true)
	writeJSON(w, http.StatusOK, out)
}

// hDeleteLibrary 对齐 portal.delete_library（DELETE /api/admin/emby/libraries/{lib_id}）。
func (s *Server) hDeleteLibrary(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	libID, ok := parseIntParam(w, params["lib_id"], []any{"path", "lib_id"})
	if !ok {
		return
	}
	ctx := r.Context()
	lib, err := s.loadLibFull(ctx, s.pool, libID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if lib == nil {
		writeDetail(w, 404, "媒体库不存在")
		return
	}
	if lib.IsScanning {
		writeDetail(w, 409, "该媒体库正在扫描，请等扫描结束后再删除")
		return
	}
	if scanIsBusy(libID) {
		writeDetail(w, 409, "该媒体库在扫描队列中，请先取消排队再删除")
		return
	}
	if lib.Kind == "dynamic" {
		var membersRemoved int64
		err := s.pool.QueryRow(ctx, `
			WITH d AS (DELETE FROM emby_dynamic_library_items WHERE library_id = $1 RETURNING 1)
			SELECT count(*) FROM d`, libID).Scan(&membersRemoved)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		if _, err := s.pool.Exec(ctx, `DELETE FROM emby_libraries WHERE id = $1`, libID); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		out := newPyObj()
		out.Set("success", true)
		out.Set("items_removed", PyNum{Raw: "0"})
		out.Set("members_removed", PyNum{Raw: itoa64(membersRemoved)})
		writeJSON(w, http.StatusOK, out)
		return
	}
	store := &scan.Store{Pool: s.pool}
	if _, err := s.pool.Exec(ctx, `
		UPDATE emby_items SET parent_id = NULL, series_id = NULL
		 WHERE library_id = $1`, libID); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if _, err := s.pool.Exec(ctx, `
		UPDATE emby_items SET merged_into_id = NULL
		 WHERE merged_into_id IN (SELECT id FROM emby_items WHERE library_id = $1)`, libID); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	var removed int64
	for {
		rows, err := s.pool.Query(ctx, `
			SELECT id FROM emby_items WHERE library_id = $1 LIMIT 500`, libID)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		chunk := []int64{}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				s.acctSecDetail(w, err)
				return
			}
			chunk = append(chunk, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		if len(chunk) == 0 {
			break
		}
		if err := store.PurgeItems(ctx, s.pool, chunk); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		removed += int64(len(chunk))
	}
	oldCover := lib.CoverPath
	if _, err := s.pool.Exec(ctx, `DELETE FROM emby_libraries WHERE id = $1`, libID); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	removeLibraryCoverFile(oldCover)
	out := newPyObj()
	out.Set("success", true)
	out.Set("items_removed", PyNum{Raw: itoa64(removed)})
	writeJSON(w, http.StatusOK, out)
}

// libraryCoverFile 对齐 _library_cover_file：图片目录内的既存文件才回路径。
func libraryCoverFile(relativePath *string) string {
	if relativePath == nil || *relativePath == "" {
		return ""
	}
	root, err := filepath.Abs(imageDirBiz())
	if err != nil {
		return ""
	}
	path, err := filepath.Abs(filepath.Join(root, *relativePath))
	if err != nil {
		return ""
	}
	if !strings.HasPrefix(path, root+string(os.PathSeparator)) {
		return ""
	}
	if st, err := os.Stat(path); err != nil || st.IsDir() {
		return ""
	}
	return path
}

// removeLibraryCoverFile 对齐 _remove_library_cover（失败只记日志）。
func removeLibraryCoverFile(relativePath *string) {
	path := libraryCoverFile(relativePath)
	if path == "" {
		return
	}
	_ = os.Remove(path)
}

// ---------- 封面直传 ----------

var libraryCoverTypes = map[string][2]string{
	".jpg":  {"image/jpeg", "\xff\xd8\xff"},
	".jpeg": {"image/jpeg", "\xff\xd8\xff"},
	".png":  {"image/png", "\x89PNG\r\n\x1a\n"},
	".webp": {"image/webp", "RIFF"},
}

// validateLibraryCover 对齐 _validate_library_cover。
func validateLibraryCover(filename, contentType string, data []byte) (string, string, error) {
	if len(data) == 0 {
		return "", "", bad400("封面图片不能为空")
	}
	if len(data) > 8*1024*1024 {
		return "", "", &censusDetailErr{status: 413, msg: "封面图片不能超过 8 MB"}
	}
	ext := strings.ToLower(filepath.Ext(filename))
	expected, ok := libraryCoverTypes[ext]
	if !ok {
		return "", "", bad400("封面仅支持 JPG、PNG 或 WebP 图片")
	}
	mediaType, signature := expected[0], expected[1]
	ct := contentType
	if ct == "" {
		ct = mediaType
	}
	ct = strings.ToLower(strings.SplitN(ct, ";", 2)[0])
	if ct != mediaType {
		return "", "", bad400("图片文件类型与扩展名不一致")
	}
	valid := strings.HasPrefix(string(data), signature)
	if mediaType == "image/webp" {
		valid = valid && len(data) >= 12 && string(data[8:12]) == "WEBP"
	}
	if !valid {
		return "", "", bad400("图片内容不是有效的 JPG、PNG 或 WebP")
	}
	return ext, mediaType, nil
}

// hUploadLibraryCover 对齐 upload_library_cover（POST /libraries/{lib_id}/cover）。
func (s *Server) hUploadLibraryCover(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	libID, ok := parseIntParam(w, params["lib_id"], []any{"path", "lib_id"})
	if !ok {
		return
	}
	ctx := r.Context()
	lib, err := s.loadLibFull(ctx, s.pool, libID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if lib == nil {
		writeDetail(w, 404, "媒体库不存在")
		return
	}
	// multipart 解析：file 字段缺失按 FastAPI 口径 422 missing。
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeFieldErrors(w, []fieldError{{typ: "missing", loc: []any{"body", "file"}, msg: "Field required", input: nil}})
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeFieldErrors(w, []fieldError{{typ: "missing", loc: []any{"body", "file"}, msg: "Field required", input: nil}})
		return
	}
	defer file.Close()
	data := make([]byte, 0, 1024)
	buf := make([]byte, 64*1024)
	for len(data) <= 8*1024*1024 {
		n, rerr := file.Read(buf)
		data = append(data, buf[:n]...)
		if rerr != nil {
			break
		}
	}
	contentType := header.Header.Get("Content-Type")
	ext, mediaType, verr := validateLibraryCover(header.Filename, contentType, data)
	if verr != nil {
		s.writeCensusErr(w, verr)
		return
	}
	guid := strPtrVal(lib.GUID)
	relativePath := filepath.Join("library-covers", guid+ext)
	target := libraryCoverFile(&relativePath)
	if target == "" {
		root, _ := filepath.Abs(imageDirBiz())
		target, _ = filepath.Abs(filepath.Join(root, relativePath))
		_ = os.MkdirAll(filepath.Dir(target), 0o755)
	}
	temporary := fmt.Sprintf("%s.%d.uploading", target, os.Getpid())
	writeErr := func() error {
		fh, err := os.Create(temporary)
		if err != nil {
			return err
		}
		if _, err := fh.Write(data); err != nil {
			fh.Close()
			return err
		}
		if err := fh.Sync(); err != nil {
			fh.Close()
			return err
		}
		if err := fh.Close(); err != nil {
			return err
		}
		return os.Rename(temporary, target)
	}()
	if writeErr != nil {
		_ = os.Remove(temporary)
		s.acctSecDetail(w, writeErr)
		return
	}
	oldCover := lib.CoverPath
	if _, err := s.pool.Exec(ctx, `
		UPDATE emby_libraries SET cover_path = $1, cover_source = 'upload'
		 WHERE id = $2`, relativePath, libID); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if oldCover != nil && *oldCover != relativePath {
		removeLibraryCoverFile(oldCover)
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("cover_url", fmt.Sprintf("/api/admin/emby/libraries/%d/cover", libID))
	out.Set("content_type", mediaType)
	writeJSON(w, http.StatusOK, out)
}

// hGetLibraryCover 对齐 get_library_cover（GET /libraries/{lib_id}/cover）。
func (s *Server) hGetLibraryCover(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	libID, ok := parseIntParam(w, params["lib_id"], []any{"path", "lib_id"})
	if !ok {
		return
	}
	ctx := r.Context()
	lib, err := s.loadLibFull(ctx, s.pool, libID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if lib == nil {
		writeDetail(w, 404, "媒体库不存在")
		return
	}
	path := libraryCoverFile(lib.CoverPath)
	if path == "" {
		writeDetail(w, 404, "媒体库尚未设置封面")
		return
	}
	mediaType := "application/octet-stream"
	if mt, ok := libraryCoverTypes[strings.ToLower(filepath.Ext(path))]; ok {
		mediaType = mt[0]
	}
	data, err := os.ReadFile(path)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// hRemoveLibraryCover 对齐 remove_library_cover（DELETE /libraries/{lib_id}/cover）。
func (s *Server) hRemoveLibraryCover(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	libID, ok := parseIntParam(w, params["lib_id"], []any{"path", "lib_id"})
	if !ok {
		return
	}
	ctx := r.Context()
	lib, err := s.loadLibFull(ctx, s.pool, libID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if lib == nil {
		writeDetail(w, 404, "媒体库不存在")
		return
	}
	oldCover := lib.CoverPath
	if _, err := s.pool.Exec(ctx, `
		UPDATE emby_libraries SET cover_path = NULL, cover_source = NULL
		 WHERE id = $1`, libID); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	removeLibraryCoverFile(oldCover)
	out := newPyObj()
	out.Set("success", true)
	writeJSON(w, http.StatusOK, out)
}

// ---------- 扫描流水 ----------

// scanRunPayload 对齐 scanner._scan_run_payload。
func scanRunPayload(id int64, status, trigger *string, started, finished *time.Time, durationMs *int64, statsRaw, errRaw *string) *PyObj {
	stats := decodeStatsObj(statsRaw)
	var dur any
	if durationMs != nil {
		dur = PyNum{Raw: itoa64(*durationMs)}
	} else if stats != nil {
		if dv, ok := stats.Vals["duration_ms"]; ok && dv != nil {
			dur = dv
		}
	}
	o := newPyObj()
	o.Set("id", PyNum{Raw: itoa64(id)})
	o.Set("status", strOrNil(status))
	o.Set("trigger", strOrNil(trigger))
	o.Set("started_at", isoFullOrNil(started))
	o.Set("finished_at", isoFullOrNil(finished))
	o.Set("duration_ms", dur)
	getI := func(k string) int64 {
		if stats == nil {
			return 0
		}
		return pyIntOf(stats.Vals[k])
	}
	getB := func(k string) bool {
		if stats == nil {
			return false
		}
		b, _ := stats.Vals[k].(bool)
		return b
	}
	o.Set("added", PyNum{Raw: itoa64(getI("added"))})
	o.Set("updated", PyNum{Raw: itoa64(getI("updated"))})
	o.Set("removed", PyNum{Raw: itoa64(getI("removed"))})
	o.Set("probed", PyNum{Raw: itoa64(getI("probed"))})
	o.Set("scraped", PyNum{Raw: itoa64(getI("scraped"))})
	o.Set("repaired", PyNum{Raw: itoa64(getI("repaired"))})
	o.Set("unchanged", PyNum{Raw: itoa64(getI("unchanged"))})
	o.Set("resurrected", PyNum{Raw: itoa64(getI("resurrected"))})
	o.Set("removal_skipped", getB("removal_skipped"))
	failedRoots := []any{}
	if stats != nil {
		if arr, ok := stats.Vals["failed_roots"].([]any); ok {
			failedRoots = arr
		}
	}
	o.Set("failed_roots", failedRoots)
	o.Set("targeted_scan", getB("targeted_scan"))
	o.Set("walk_deferred", getB("walk_deferred"))
	guard := ""
	if stats != nil {
		if gv, ok := stats.Vals["removal_guard"].(string); ok {
			guard = gv
		}
	}
	o.Set("removal_guard", guard)
	sources := []any{}
	if stats != nil {
		if arr, ok := stats.Vals["sources"].([]any); ok {
			for _, sv := range arr {
				if _, isObj := sv.(*PyObj); isObj {
					sources = append(sources, sv)
				}
			}
		}
	}
	o.Set("sources", sources)
	o.Set("error", strOrNil(errRaw))
	return o
}

// hListLibraryScans 对齐 list_library_scans（GET /libraries/{lib_id}/scans）。
func (s *Server) hListLibraryScans(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	libID, ok := parseIntParam(w, params["lib_id"], []any{"path", "lib_id"})
	if !ok {
		return
	}
	limit := int64(20)
	if raw, present := r.URL.Query()["limit"]; present && len(raw) > 0 {
		v, ok := parseIntParam(w, raw[0], []any{"query", "limit"})
		if !ok {
			return
		}
		limit = v
	}
	ctx := r.Context()
	lib, err := s.loadLibFull(ctx, s.pool, libID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if lib == nil {
		writeDetail(w, 404, "媒体库不存在")
		return
	}
	hits := limit
	if hits < 0 {
		hits = 0
	}
	if hits > 200 {
		hits = 200
	}
	runs := []any{}
	if hits > 0 {
		rows, err := s.pool.Query(ctx, `
			SELECT id, status, trigger, started_at, finished_at, duration_ms, stats, error
			  FROM emby_scan_runs WHERE library_id = $1
			 ORDER BY id DESC LIMIT $2`, libID, hits)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var status, trigger, statsRaw, errRaw *string
			var started, finished *time.Time
			var duration *int64
			if err := rows.Scan(&id, &status, &trigger, &started, &finished, &duration, &statsRaw, &errRaw); err != nil {
				s.acctSecDetail(w, err)
				return
			}
			runs = append(runs, scanRunPayload(id, status, trigger, started, finished, duration, statsRaw, errRaw))
		}
		if err := rows.Err(); err != nil {
			s.acctSecDetail(w, err)
			return
		}
	}
	out := newPyObj()
	out.Set("library_id", PyNum{Raw: itoa64(libID)})
	out.Set("keep", PyNum{Raw: itoa(scanRunKeep())})
	out.Set("runs", runs)
	writeJSON(w, http.StatusOK, out)
}

// scanRunKeep 对齐 SCAN_RUN_KEEP（env EMBY_SCAN_HISTORY，缺省 20，钳 1..10000）。
func scanRunKeep() int {
	n := 20
	if v := strings.TrimSpace(os.Getenv("EMBY_SCAN_HISTORY")); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil {
			n = parsed
		}
	}
	if n < 1 {
		n = 1
	}
	if n > 10000 {
		n = 10000
	}
	return n
}

// ---------- 扫描触发 ----------

// pushScanRequestFull 是 scan_queue_redis.push_scan_request 的带
// force_full/position 变体：回 (created, task 字典, err)。
func pushScanRequestFull(libID int64, trigger string, forceFull bool) (bool, *PyObj, error) {
	rc := svcRedis()
	if rc == nil {
		return false, nil, fmt.Errorf("Redis 不可用，无法跨进程入队")
	}
	task := newPyObj()
	task.Set("library_id", PyNum{Raw: itoa64(libID)})
	task.Set("trigger", trigger)
	task.Set("state", "queued")
	added, err := rc.do("SADD", scanDedupKey, itoa64(libID))
	if err != nil {
		return false, nil, err
	}
	if redisInt(added) == 0 {
		pos := scanQueuePositionOf(rc, libID)
		var posVal any
		if pos > 0 {
			posVal = PyNum{Raw: itoa(pos)}
		}
		task.Set("position", posVal)
		task.Set("via", "redis")
		return false, task, nil
	}
	// library_id 必须是 JSON 整数（scanqueue worker 按 int64 反序列化）；
	// dumpPyJSON 只把 PyNum 渲染为数字，直接塞 int64 会变成字符串 "14"。
	payload := newPyObj()
	payload.Set("library_id", PyNum{Raw: itoa64(libID)})
	payload.Set("trigger", trigger)
	payload.Set("force_full", forceFull)
	payload.Set("enqueued_at", pyNumOfFloat(float64(time.Now().UnixNano())/1e9))
	if _, err := rc.do("RPUSH", scanQueueKey, dumpPyJSON(payload)); err != nil {
		// 入队失败时清掉刚打的 dedup 标记，避免该库被锁 1 小时。
		_, _ = rc.do("SREM", scanDedupKey, itoa64(libID))
		return false, nil, err
	}
	_, _ = rc.do("EXPIRE", scanDedupKey, "3600")
	llen, err := rc.do("LLEN", scanQueueKey)
	if err != nil {
		return false, nil, err
	}
	task.Set("position", PyNum{Raw: itoa64(redisInt(llen))})
	task.Set("via", "redis")
	return true, task, nil
}

// scanQueuePositionOf 对齐 scan_queue_redis._position_of（1 起、找不到 0）。
func scanQueuePositionOf(rc *redisClient, libID int64) int {
	v, err := rc.do("LRANGE", scanQueueKey, "0", "-1")
	if err != nil {
		return 0
	}
	items, ok := v.([]any)
	if !ok {
		return 0
	}
	for i, raw := range items {
		bs, ok := raw.([]byte)
		if !ok {
			if str, ok2 := raw.(string); ok2 {
				bs = []byte(str)
			} else {
				continue
			}
		}
		parsed, jerr := ParsePyJSON(bs)
		if jerr != nil {
			continue
		}
		if obj, ok := parsed.(*PyObj); ok {
			if pyIntOf(obj.Vals["library_id"]) == libID {
				return i + 1
			}
		}
	}
	return 0
}

// parseBoolQuery 按 pydantic bool 的 query 解析口径。
func parseBoolQuery(w http.ResponseWriter, raw, name string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1", "yes", "on", "y", "t":
		return true, true
	case "false", "0", "no", "off", "n", "f":
		return false, true
	}
	validationError(w, "bool_parsing", []any{"query", name},
		"Input should be a valid boolean, unable to interpret input", raw, "")
	return false, false
}

// hScanLibrary 对齐 scan_library_endpoint（POST /libraries/{lib_id}/scan）。
func (s *Server) hScanLibrary(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	libID, ok := parseIntParam(w, params["lib_id"], []any{"path", "lib_id"})
	if !ok {
		return
	}
	full := false
	if raw, present := r.URL.Query()["full"]; present && len(raw) > 0 {
		v, ok := parseBoolQuery(w, raw[0], "full")
		if !ok {
			return
		}
		full = v
	}
	ctx := r.Context()
	lib, err := s.loadLibFull(ctx, s.pool, libID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if lib == nil {
		writeDetail(w, 404, "媒体库不存在")
		return
	}
	if lib.NodeID != nil {
		owner, err := s.loadRemoteServerLite(ctx, *lib.NodeID)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		if owner != nil {
			selfID := s.selfNodeID(ctx)
			if selfID == nil || *selfID != *lib.NodeID {
				result := s.seekHandlers().S.PushScan(ctx, owner.url, libID, full)
				if !result.OK {
					writeDetail(w, 502, fmt.Sprintf(
						"这个库归「%s」扫描，但转发失败了：%s（请检查该节点的地址、两端 SECRET_KEY / NODE_SHARED_SECRET 是否一致，节点是否已升级）",
						owner.name, result.Error))
					return
				}
				out := newPyObj()
				out.Set("success", true)
				out.Set("message", fmt.Sprintf("已让节点「%s」开始扫描", owner.name))
				fwd := newPyObj()
				fwd.Set("id", PyNum{Raw: itoa64(*lib.NodeID)})
				fwd.Set("name", owner.name)
				fwd.Set("url", owner.url)
				fwd.Set("force_full", full)
				out.Set("forwarded_to", fwd)
				out.Set("library_id", PyNum{Raw: itoa64(libID)})
				writeJSON(w, http.StatusOK, out)
				return
			}
		}
	}
	created, task, err := pushScanRequestFull(libID, "manual", full)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	posText := "-"
	if pv := task.Vals["position"]; pv != nil {
		posText = strconv.FormatInt(pyIntOf(pv), 10)
	}
	out := newPyObj()
	out.Set("success", true)
	if !created {
		out.Set("queued", false)
		out.Set("already", true)
		out.Set("state", "queued")
		out.Set("message", fmt.Sprintf("该媒体库已在扫描队列中（第 %s 位）", posText))
		out.Set("task", task)
		writeJSON(w, http.StatusOK, out)
		return
	}
	out.Set("queued", true)
	out.Set("already", false)
	out.Set("started", false)
	out.Set("task", task)
	out.Set("message", fmt.Sprintf("已加入扫描队列（第 %s 位），前面还有扫描在跑", posText))
	writeJSON(w, http.StatusOK, out)
}

// hScanAll 对齐 scan_all_libraries_endpoint（POST /api/admin/emby/scan/all）。
func (s *Server) hScanAll(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	server := &seeksvc.ServerRow{}
	if selfID := s.selfNodeID(ctx); selfID != nil {
		var realmID *int64
		if err := s.pool.QueryRow(ctx, `SELECT realm_id FROM remote_servers WHERE id = $1`, *selfID).Scan(&realmID); err != nil {
			s.log.Warn("scan all realm id read failed", "error", err)
		}
		server.ID = *selfID
		server.RealmID = realmID
	}
	svc := s.seekHandlers().S
	queued, already, forwardCand, _, skipped, err := svc.ScanPlan(ctx, server, true)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	forwarded := []any{}
	failed := []any{}
	for _, entry := range forwardCand {
		py := seekObjToPy(entry)
		id := pyIntOf(py.Vals["id"])
		name, _ := py.Vals["name"].(string)
		nodeName, _ := py.Vals["node_name"].(string)
		url, _ := py.Vals["url"].(string)
		res := svc.PushScan(ctx, url, id, false)
		row := newPyObj()
		row.Set("id", PyNum{Raw: itoa64(id)})
		row.Set("name", name)
		row.Set("node_name", nodeName)
		if res.OK {
			forwarded = append(forwarded, row)
		} else {
			errText := res.Error
			if errText == "" {
				errText = "转发失败"
			}
			row.Set("error", truncateRunes(errText, 200))
			failed = append(failed, row)
		}
	}
	queuedAny := make([]any, 0, len(queued))
	for _, o := range queued {
		queuedAny = append(queuedAny, seekObjToPy(o))
	}
	alreadyAny := make([]any, 0, len(already))
	for _, o := range already {
		alreadyAny = append(alreadyAny, seekObjToPy(o))
	}
	skippedAny := make([]any, 0, len(skipped))
	for _, o := range skipped {
		skippedAny = append(skippedAny, seekObjToPy(o))
	}
	message := fmt.Sprintf("已加入 %d 个库的扫描队列", len(queued))
	if len(forwarded) > 0 {
		message += fmt.Sprintf("，%d 个已转发给归属节点", len(forwarded))
	}
	if len(failed) > 0 {
		message += fmt.Sprintf("，%d 个转发失败", len(failed))
	}
	if len(already) > 0 {
		message += fmt.Sprintf("，%d 个正在扫/已在队列（已跳过）", len(already))
	}
	if len(skipped) > 0 {
		message += fmt.Sprintf("，%d 个已停用/虚拟（已跳过）", len(skipped))
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("queued_count", PyNum{Raw: itoa(len(queued))})
	out.Set("already_count", PyNum{Raw: itoa(len(already))})
	out.Set("skipped_count", PyNum{Raw: itoa(len(skipped))})
	out.Set("forwarded_count", PyNum{Raw: itoa(len(forwarded))})
	out.Set("queued", queuedAny)
	out.Set("already", alreadyAny)
	out.Set("skipped", skippedAny)
	out.Set("forwarded", forwarded)
	out.Set("failed", failed)
	out.Set("message", message)
	writeJSON(w, http.StatusOK, out)
}

// ---------- 修复队列 ----------

// hRepairQueue 对齐 repair 队列端点（GET /libraries/repair/queue）。
func (s *Server) hRepairQueue(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	var total int64
	if err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM emby_items
		 WHERE repair_requested_at IS NOT NULL AND deleted_at IS NULL`).Scan(&total); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	rows, err := s.pool.Query(ctx, `
		SELECT guid, COALESCE(name,''), COALESCE(item_type,''), library_id,
		       repair_requested_at, file_path
		  FROM emby_items
		 WHERE repair_requested_at IS NOT NULL AND deleted_at IS NULL
		 ORDER BY repair_requested_at DESC LIMIT 200`)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		var guid, name, itemType string
		var libID *int64
		var requestedAt *time.Time
		var filePath *string
		if err := rows.Scan(&guid, &name, &itemType, &libID, &requestedAt, &filePath); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		fileExists := false
		if filePath != nil && *filePath != "" {
			if st, err := os.Stat(*filePath); err == nil && !st.IsDir() {
				fileExists = true
			}
		}
		o := newPyObj()
		o.Set("id", guid)
		o.Set("name", name)
		o.Set("type", itemType)
		o.Set("library_id", intPtrOrNil(libID))
		o.Set("requested_at", isoFullOrNil(requestedAt))
		o.Set("file_exists", fileExists)
		items = append(items, o)
	}
	if err := rows.Err(); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("total", PyNum{Raw: itoa64(total)})
	out.Set("items", items)
	writeJSON(w, http.StatusOK, out)
}

// hRepairRun 对齐 repair/run（POST /libraries/repair/run）。
func (s *Server) hRepairRun(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	rows, err := s.pool.Query(ctx, `
		SELECT id FROM emby_libraries WHERE COALESCE(is_enabled, true)`)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	ids := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			s.acctSecDetail(w, err)
			return
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	libraries := []any{}
	already := []any{}
	for _, id := range ids {
		created, _, err := pushScanRequestFull(id, "repair", false)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		if created {
			libraries = append(libraries, PyNum{Raw: itoa64(id)})
		} else {
			already = append(already, PyNum{Raw: itoa64(id)})
		}
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("libraries", libraries)
	out.Set("already", already)
	writeJSON(w, http.StatusOK, out)
}

// ---------- 动态媒体库 ----------

func (s *Server) dynamicRunner() *dynamiclibrary.Runner {
	return dynamiclibrary.New(s.pool, s.tmdb(), dynamiclibrary.ConfigFromEnv(os.Getenv), s.log)
}

// ruleToPyObj 把规范化 Rule 拼回 Python normalize_rule 的 dict 形态。
func ruleToPyObj(rule *dynamiclibrary.Rule) *PyObj {
	o := newPyObj()
	o.Set("version", PyNum{Raw: itoa(rule.Version)})
	cts := make([]any, 0, len(rule.ContentTypes))
	for _, t := range rule.ContentTypes {
		cts = append(cts, t)
	}
	o.Set("content_types", cts)
	ids := make([]any, 0, len(rule.SourceLibraryIDs))
	for _, id := range rule.SourceLibraryIDs {
		ids = append(ids, PyNum{Raw: itoa64(id)})
	}
	o.Set("source_library_ids", ids)
	if src, kind, window, pages, ok := dynamiclibrary.RuleChart(rule); ok {
		chart := newPyObj()
		chart.Set("source", src)
		chart.Set("media_kind", kind)
		if window == "" {
			chart.Set("window", nil)
		} else {
			chart.Set("window", window)
		}
		chart.Set("pages", PyNum{Raw: itoa(pages)})
		o.Set("chart", chart)
	} else {
		o.Set("chart", nil)
	}
	f := newPyObj()
	genres := make([]any, 0, len(rule.Filters.Genres))
	for _, g := range rule.Filters.Genres {
		genres = append(genres, g)
	}
	f.Set("genres", genres)
	f.Set("year_min", intPtrOrNilInt(rule.Filters.YearMin))
	f.Set("year_max", intPtrOrNilInt(rule.Filters.YearMax))
	if rule.Filters.RatingMin != nil {
		f.Set("rating_min", pyNumOfFloat(*rule.Filters.RatingMin))
	} else {
		f.Set("rating_min", nil)
	}
	if rule.Filters.PersonTMDBID != "" {
		f.Set("person_tmdb_id", rule.Filters.PersonTMDBID)
	} else {
		f.Set("person_tmdb_id", nil)
	}
	if rule.Filters.PersonName != "" {
		f.Set("person_name", rule.Filters.PersonName)
	} else {
		f.Set("person_name", nil)
	}
	ms := make([]any, 0, len(rule.Filters.MediaSources))
	for _, v := range rule.Filters.MediaSources {
		ms = append(ms, v)
	}
	f.Set("media_sources", ms)
	rs := make([]any, 0, len(rule.Filters.Resolutions))
	for _, v := range rule.Filters.Resolutions {
		rs = append(rs, v)
	}
	f.Set("resolutions", rs)
	o.Set("filters", f)
	o.Set("sort", rule.Sort)
	o.Set("limit", PyNum{Raw: itoa(rule.Limit)})
	rf := newPyObj()
	rf.Set("mode", rule.Refresh.Mode)
	rf.Set("time", rule.Refresh.Time)
	rf.Set("weekday", PyNum{Raw: itoa(rule.Refresh.Weekday)})
	o.Set("refresh", rf)
	return o
}

// intPtrOrNil 的 *int 版。
func intPtrOrNilInt(p *int) any {
	if p == nil {
		return nil
	}
	return PyNum{Raw: itoa(*p)}
}

// collectionTypeFor 对齐 dynamic_library.collection_type_for。
func collectionTypeFor(rule *dynamiclibrary.Rule) string {
	types := rule.ContentTypes
	if len(types) == 1 && types[0] == "movie" {
		return "movies"
	}
	if len(types) == 1 && types[0] == "series" {
		return "tvshows"
	}
	return "mixed"
}

// parseRuleBody 校验 body 的 rule 字段（dict 必填）并 NormalizeRule。
func (s *Server) parseRuleBody(w http.ResponseWriter, r *http.Request, needName bool) (*PyObj, *dynamiclibrary.Rule, bool) {
	body, ok := parseModelBody(w, r)
	if !ok {
		return nil, nil, false
	}
	if needName {
		if _, ok := validateFields(w, body, []fieldSpec{
			reqStrField("name"),
			{Name: "rule", Kind: KindDict, MinLen: -1, MaxLen: -1},
			boolField("is_enabled", true),
		}); !ok {
			return nil, nil, false
		}
	} else {
		if _, ok := validateFields(w, body, []fieldSpec{
			{Name: "rule", Kind: KindDict, MinLen: -1, MaxLen: -1},
		}); !ok {
			return nil, nil, false
		}
	}
	ruleObj := body.Vals["rule"].(*PyObj)
	rawMap := pyObjToPlainMap(ruleObj)
	runner := s.dynamicRunner()
	rule, err := dynamiclibrary.NormalizeRule(rawMap, runner.TMDBConfigured(r.Context()))
	if err != nil {
		writeDetail(w, 400, err.Error())
		return nil, nil, false
	}
	return body, rule, true
}

// pyObjToPlainMap 把 PyObj 转成普通 map（供 dynamiclibrary.NormalizeRule）。
func pyObjToPlainMap(o *PyObj) map[string]any {
	m := make(map[string]any, len(o.Keys))
	for _, k := range o.Keys {
		m[k] = pyValueToPlain(o.Vals[k])
	}
	return m
}

func pyValueToPlain(v any) any {
	switch t := v.(type) {
	case *PyObj:
		return pyObjToPlainMap(t)
	case []any:
		out := make([]any, len(t))
		for i, el := range t {
			out[i] = pyValueToPlain(el)
		}
		return out
	case PyNum:
		if strings.ContainsAny(t.Raw, ".eE") {
			if f, err := strconv.ParseFloat(t.Raw, 64); err == nil {
				return f
			}
		}
		if n, err := strconv.ParseInt(t.Raw, 10, 64); err == nil {
			return n
		}
		return t.Raw
	default:
		return v
	}
}

// refreshResultPy 对齐 refresh_library 的返回 dict 形态。
func refreshResultPy(res *dynamiclibrary.RefreshResult) *PyObj {
	o := newPyObj()
	o.Set("status", res.Status)
	switch res.Status {
	case "ok":
		stats := dynamiclibrary.ResultStats(res)
		so := newPyObj()
		if stats != nil {
			so.Set("chart_returned", PyNum{Raw: itoa(stats.ChartReturned)})
			so.Set("matched_local", PyNum{Raw: itoa(stats.MatchedLocal)})
			so.Set("after_filters", PyNum{Raw: itoa(stats.AfterFilters)})
			so.Set("total", PyNum{Raw: itoa(stats.Total)})
		}
		o.Set("stats", so)
		o.Set("generation", PyNum{Raw: itoa(res.Gen)})
	case "failed":
		o.Set("error", res.Error)
	case "skipped":
		o.Set("reason", res.Reason)
	}
	return o
}

// hDynamicSources 对齐 dynamic_library_sources（GET /libraries/dynamic/sources）。
func (s *Server) hDynamicSources(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	runner := s.dynamicRunner()
	charts := []any{}
	for _, c := range runner.ChartSources(ctx) {
		o := newPyObj()
		o.Set("id", c.ID)
		o.Set("name", c.Name)
		o.Set("available", c.Available)
		if c.Reason == "" {
			o.Set("reason", nil)
		} else {
			o.Set("reason", c.Reason)
		}
		kinds := make([]any, 0, len(c.MediaKinds))
		for _, k := range c.MediaKinds {
			kinds = append(kinds, k)
		}
		o.Set("media_kinds", kinds)
		windows := make([]any, 0, len(c.Windows))
		for _, wd := range c.Windows {
			windows = append(windows, wd)
		}
		o.Set("windows", windows)
		charts = append(charts, o)
	}
	genres := []any{}
	for _, g := range s.kindValuesBiz(ctx, "genre") {
		genres = append(genres, g)
	}
	libraries := []any{}
	rows, err := s.pool.Query(ctx, `
		SELECT id, COALESCE(name,'') FROM emby_libraries
		 WHERE COALESCE(kind,'local') = 'local' ORDER BY id`)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		o := newPyObj()
		o.Set("id", PyNum{Raw: itoa64(id)})
		o.Set("name", name)
		libraries = append(libraries, o)
	}
	if err := rows.Err(); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("charts", charts)
	out.Set("genres", genres)
	out.Set("media_sources", []any{"WEB-DL", "BluRay", "WEBRip", "HDTV", "DVDRip", "REMUX"})
	out.Set("resolutions", []any{"2160p", "1080p", "720p", "480p"})
	out.Set("sorts", []any{
		kvObj("chart", "榜单顺序"), kvObj("rating", "评分从高到低"),
		kvObj("year_desc", "年份从新到旧"), kvObj("date_added_desc", "入库从新到旧"),
		kvObj("name", "名称"),
	})
	out.Set("refresh_modes", []any{
		kvObj("manual", "只手动刷新"), kvObj("hourly", "每小时"),
		kvObj("daily", "每天定点"), kvObj("weekly", "每周定点"),
	})
	out.Set("libraries", libraries)
	out.Set("hard_limit", PyNum{Raw: "1000"})
	out.Set("default_limit", PyNum{Raw: "50"})
	writeJSON(w, http.StatusOK, out)
}

func kvObj(value, label string) *PyObj {
	o := newPyObj()
	o.Set("value", value)
	o.Set("label", label)
	return o
}

// kindValuesBiz 对齐 facets.kind_values（distinct、滤空、DB 返回序）。
func (s *Server) kindValuesBiz(ctx context.Context, kind string) []string {
	rows, err := s.pool.Query(ctx,
		`SELECT DISTINCT value FROM emby_item_facets WHERE kind = $1`, kind)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil
		}
		if v != "" {
			out = append(out, v)
		}
	}
	if rows.Err() != nil {
		return nil
	}
	return out
}

// hDynamicPreview 对齐 dynamic_library_preview（POST /libraries/dynamic/preview）。
func (s *Server) hDynamicPreview(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	_, rule, ok := s.parseRuleBody(w, r, false)
	if !ok {
		return
	}
	ctx := r.Context()
	runner := s.dynamicRunner()
	members, stats, err := runner.PreviewMembers(ctx, rule)
	if err != nil {
		var ce *dynamiclibrary.ChartError
		if errors.As(err, &ce) {
			writeDetail(w, 400, ce.Msg)
			return
		}
		s.acctSecDetail(w, err)
		return
	}
	top := members
	if len(top) > 30 {
		top = top[:30]
	}
	items := []any{}
	if len(top) > 0 {
		ids := make([]int64, 0, len(top))
		for _, m := range top {
			ids = append(ids, m.ItemID)
		}
		rows, err := s.pool.Query(ctx, `
			SELECT id, COALESCE(guid,''), name, production_year, community_rating,
			       COALESCE(item_type,''), primary_image_url, poster_path
			  FROM emby_items WHERE id = ANY($1)`, ids)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		defer rows.Close()
		byID := map[int64]*PyObj{}
		for rows.Next() {
			var id int64
			var guid, itemType string
			var name, posterPath, primaryImageURL *string
			var year *int
			var rating *float64
			if err := rows.Scan(&id, &guid, &name, &year, &rating, &itemType, &primaryImageURL, &posterPath); err != nil {
				s.acctSecDetail(w, err)
				return
			}
			o := newPyObj()
			o.Set("guid", guid)
			o.Set("name", strOrNil(name))
			if year != nil {
				o.Set("production_year", PyNum{Raw: itoa(*year)})
			} else {
				o.Set("production_year", nil)
			}
			if rating != nil {
				o.Set("community_rating", pyNumOfFloat(*rating))
			} else {
				o.Set("community_rating", nil)
			}
			o.Set("item_type", itemType)
			var poster any
			for _, cand := range []*string{primaryImageURL, posterPath} {
				if cand != nil && (strings.HasPrefix(*cand, "http://") || strings.HasPrefix(*cand, "https://")) {
					poster = *cand
					break
				}
			}
			o.Set("poster_url", poster)
			byID[id] = o
		}
		if err := rows.Err(); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		for _, m := range top {
			o, ok := byID[m.ItemID]
			if !ok {
				continue
			}
			item := newPyObj()
			item.Set("item_id", PyNum{Raw: itoa64(m.ItemID)})
			item.Set("guid", o.Vals["guid"])
			item.Set("name", o.Vals["name"])
			item.Set("production_year", o.Vals["production_year"])
			item.Set("community_rating", o.Vals["community_rating"])
			item.Set("item_type", o.Vals["item_type"])
			item.Set("rank", PyNum{Raw: itoa(m.Rank)})
			item.Set("poster_url", o.Vals["poster_url"])
			items = append(items, item)
		}
	}
	statsObj := newPyObj()
	statsObj.Set("chart_returned", PyNum{Raw: itoa(stats.ChartReturned)})
	statsObj.Set("matched_local", PyNum{Raw: itoa(stats.MatchedLocal)})
	statsObj.Set("after_filters", PyNum{Raw: itoa(stats.AfterFilters)})
	statsObj.Set("total", PyNum{Raw: itoa(stats.Total)})
	out := newPyObj()
	out.Set("total", PyNum{Raw: itoa(stats.Total)})
	out.Set("stats", statsObj)
	out.Set("items", items)
	writeJSON(w, http.StatusOK, out)
}

// hCreateDynamicLibrary 对齐 create_dynamic_library（POST /libraries/dynamic）。
func (s *Server) hCreateDynamicLibrary(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	runner := s.dynamicRunner()
	if !runner.Enabled() {
		writeDetail(w, 400, "动态媒体库总开关已关闭（ENABLE_DYNAMIC_LIBRARIES）")
		return
	}
	body, rule, ok := s.parseRuleBody(w, r, true)
	if !ok {
		return
	}
	ctx := r.Context()
	name := body.Vals["name"].(string)
	isEnabled := true
	if v := body.Vals["is_enabled"]; v != nil {
		isEnabled = v.(bool)
	}
	guid := newGUID32()
	realmID := s.activeRealmIDBiz(ctx)
	var libID int64
	err := s.pool.QueryRow(ctx, `
		INSERT INTO emby_libraries (guid, name, collection_type, paths, kind,
			is_enabled, dynamic_rule, realm_id, cover_auto_regen, is_scanning)
		VALUES ($1,$2,$3,'','dynamic',$4,$5,$6,false,false) RETURNING id`,
		guid, name, collectionTypeFor(rule), isEnabled,
		dumpPyJSON(ruleToPyObj(rule)), realmID).Scan(&libID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	res, err := runner.RefreshByID(ctx, libID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	lib, err := s.loadLibFull(ctx, s.pool, libID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("id", PyNum{Raw: itoa64(libID)})
	out.Set("guid", guid)
	out.Set("refresh", refreshResultPy(res))
	out.Set("dynamic", dynamicPayload(lib))
	writeJSON(w, http.StatusOK, out)
}

// hUpdateDynamicLibrary 对齐 update_dynamic_library（PUT /libraries/{lib_id}/dynamic）。
func (s *Server) hUpdateDynamicLibrary(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	libID, ok := parseIntParam(w, params["lib_id"], []any{"path", "lib_id"})
	if !ok {
		return
	}
	ctx := r.Context()
	lib, err := s.loadLibFull(ctx, s.pool, libID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if lib == nil {
		writeDetail(w, 404, "媒体库不存在")
		return
	}
	if lib.Kind != "dynamic" {
		writeDetail(w, 400, "该库不是动态媒体库")
		return
	}
	_, rule, ok := s.parseRuleBody(w, r, false)
	if !ok {
		return
	}
	next := dynamiclibrary.ComputeNextRefresh(rule, time.Now())
	if _, err := s.pool.Exec(ctx, `
		UPDATE emby_libraries SET dynamic_rule = $1, collection_type = $2,
			next_refresh_at = $3 WHERE id = $4`,
		dumpPyJSON(ruleToPyObj(rule)), collectionTypeFor(rule), next, libID); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	lib, err = s.loadLibFull(ctx, s.pool, libID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("dynamic", dynamicPayload(lib))
	writeJSON(w, http.StatusOK, out)
}

// hRefreshDynamicLibrary 对齐 refresh_dynamic_library（POST /libraries/{lib_id}/dynamic/refresh）。
func (s *Server) hRefreshDynamicLibrary(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	libID, ok := parseIntParam(w, params["lib_id"], []any{"path", "lib_id"})
	if !ok {
		return
	}
	ctx := r.Context()
	lib, err := s.loadLibFull(ctx, s.pool, libID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if lib == nil {
		writeDetail(w, 404, "媒体库不存在")
		return
	}
	if lib.Kind != "dynamic" {
		writeDetail(w, 400, "该库不是动态媒体库")
		return
	}
	runner := s.dynamicRunner()
	res, err := runner.RefreshByID(ctx, libID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	lib, err = s.loadLibFull(ctx, s.pool, libID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("success", res.Status == "ok")
	resObj := refreshResultPy(res)
	for _, k := range resObj.Keys {
		out.Set(k, resObj.Vals[k])
	}
	out.Set("dynamic", dynamicPayload(lib))
	writeJSON(w, http.StatusOK, out)
}

// ---------- 虚拟库 ----------

var platformLabels = map[string]string{
	"netflix": "Netflix", "disney": "Disney+", "appletv": "Apple TV+",
	"prime": "Prime Video", "max": "Max", "hulu": "Hulu",
	"paramount": "Paramount+", "peacock": "Peacock", "crunchyroll": "Crunchyroll",
}

// countVirtualItemsBiz 对齐 facets.count_virtual_items。
func (s *Server) countVirtualItemsBiz(ctx context.Context, platform *string) int64 {
	p := ""
	if platform != nil {
		p = strings.TrimSpace(*platform)
	}
	if p == "" {
		return 0
	}
	where := `is_hidden = false AND item_type IN ('movie','series') AND deleted_at IS NULL`
	args := []any{}
	if identityShelfGate {
		where += " AND " + identityClauseSQL("")
	}
	if s.facetsReadyBiz(ctx) {
		hits := []string{}
		lp := strings.ToLower(p)
		for _, v := range s.kindValuesBiz(ctx, "platform") {
			lv := strings.ToLower(v)
			if lv == lp || strings.Contains(lv, lp) {
				hits = append(hits, v)
			}
		}
		if len(hits) == 0 {
			return 0
		}
		args = append(args, hits)
		where += fmt.Sprintf(` AND EXISTS (SELECT 1 FROM emby_item_facets f
			WHERE f.item_id = emby_items.id AND f.kind = 'platform' AND f.value = ANY($%d))`, len(args))
	} else {
		args = append(args, "%"+p+"%")
		where += fmt.Sprintf(` AND platforms ILIKE $%d`, len(args))
	}
	var n int64
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM emby_items WHERE `+where, args...).Scan(&n); err != nil {
		return 0
	}
	return n
}

// facetsReadyBiz 对齐 facets 的就绪判定（水位 ≥ 最大条目 id）。
func (s *Server) facetsReadyBiz(ctx context.Context) bool {
	raw := s.cfgFresh(ctx, "item_facets_backfill_max_id", "")
	wm, _ := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	var maxID *int64
	if err := s.pool.QueryRow(ctx, `SELECT MAX(id) FROM emby_items`).Scan(&maxID); err != nil {
		return false
	}
	var maxv int64
	if maxID != nil {
		maxv = *maxID
	}
	return wm >= maxv
}

// hGenerateVirtualLibraries 对齐 generate_virtual_libraries（POST /libraries/virtual）。
func (s *Server) hGenerateVirtualLibraries(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		boolField("enabled", true),
		{Name: "source_library_id", Kind: KindInt, Optional: true, HasDef: true, Def: nil, MinLen: -1, MaxLen: -1},
		boolField("prune", false),
	})
	if !ok {
		return
	}
	platforms, platformsPresent, ok := strListField(w, body, "platforms", nil, true)
	if !ok {
		return
	}
	ctx := r.Context()
	var targets []string
	if platformsPresent && len(platforms) > 0 {
		unknown := []string{}
		for _, p := range platforms {
			if _, ok := platformLabels[p]; !ok {
				unknown = append(unknown, p)
			}
		}
		if len(unknown) > 0 {
			writeDetail(w, 400, "未知平台: "+strings.Join(unknown, ", "))
			return
		}
		seen := map[string]bool{}
		for _, p := range platforms {
			if !seen[p] {
				seen[p] = true
				targets = append(targets, p)
			}
		}
	} else {
		// Python `if requested:` —— 空列表/ null / 缺省都走
		// facets.kind_values 分支。
		targets = s.kindValuesBiz(ctx, "platform")
		sort.Strings(targets)
	}
	enabled := fields["enabled"].(bool)
	prune := fields["prune"].(bool)
	created := []any{}
	updated := []any{}
	for _, platform := range targets {
		label := platformLabels[platform]
		if label == "" {
			label = platform
		}
		var libID int64
		var libName string
		err := s.pool.QueryRow(ctx, `
			SELECT id, COALESCE(name,'') FROM emby_libraries
			 WHERE COALESCE(is_virtual,false) AND platform = $1
			 ORDER BY id LIMIT 1`, platform).Scan(&libID, &libName)
		if err == pgx.ErrNoRows {
			guid := newGUID32()
			if err := s.pool.QueryRow(ctx, `
				INSERT INTO emby_libraries (guid, name, collection_type, paths,
					is_enabled, is_virtual, platform, scrape_policy,
					cover_auto_regen, is_scanning)
				VALUES ($1,$2,'mixed','',$3,true,$4,'missing_only',false,false) RETURNING id`,
				guid, label, enabled, platform).Scan(&libID); err != nil {
				s.acctSecDetail(w, err)
				return
			}
			o := newPyObj()
			o.Set("id", PyNum{Raw: itoa64(libID)})
			o.Set("platform", platform)
			o.Set("name", label)
			created = append(created, o)
			libName = label
		} else if err != nil {
			s.acctSecDetail(w, err)
			return
		} else {
			name := libName
			if name == "" {
				name = label
			}
			if _, err := s.pool.Exec(ctx, `
				UPDATE emby_libraries SET is_enabled = $1, name = $2 WHERE id = $3`,
				enabled, name, libID); err != nil {
				s.acctSecDetail(w, err)
				return
			}
			o := newPyObj()
			o.Set("id", PyNum{Raw: itoa64(libID)})
			o.Set("platform", platform)
			o.Set("name", name)
			updated = append(updated, o)
		}
		count := s.countVirtualItemsBiz(ctx, &platform)
		if _, err := s.pool.Exec(ctx, `
			UPDATE emby_libraries SET item_count = $1 WHERE id = $2`, count, libID); err != nil {
			s.acctSecDetail(w, err)
			return
		}
	}
	pruned := []any{}
	if prune {
		rows, err := s.pool.Query(ctx, `
			SELECT id, platform, COALESCE(name,'') FROM emby_libraries
			 WHERE COALESCE(is_virtual,false)`)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		type vlib struct {
			id       int64
			platform *string
			name     string
		}
		vlibs := []vlib{}
		for rows.Next() {
			var v vlib
			if err := rows.Scan(&v.id, &v.platform, &v.name); err != nil {
				rows.Close()
				s.acctSecDetail(w, err)
				return
			}
			vlibs = append(vlibs, v)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		for _, v := range vlibs {
			if s.countVirtualItemsBiz(ctx, v.platform) == 0 {
				o := newPyObj()
				o.Set("id", PyNum{Raw: itoa64(v.id)})
				o.Set("platform", strOrNil(v.platform))
				o.Set("name", v.name)
				pruned = append(pruned, o)
				if _, err := s.pool.Exec(ctx, `DELETE FROM emby_libraries WHERE id = $1`, v.id); err != nil {
					s.acctSecDetail(w, err)
					return
				}
			}
		}
	}
	available := []any{}
	keys := make([]string, 0, len(platformLabels))
	for k := range platformLabels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		o := newPyObj()
		o.Set("platform", k)
		o.Set("name", platformLabels[k])
		available = append(available, o)
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("created", created)
	out.Set("updated", updated)
	out.Set("pruned", pruned)
	out.Set("available_platforms", available)
	writeJSON(w, http.StatusOK, out)
}

// ---------- fs-watch / 图片回填 ----------

// hFSWatchStatus 对齐 fs_watch_status（GET /emby/fs-watch/status）。
// 状态源是 fswatcher 工人发布的 Redis 快照（Status() 同形状 JSON，
// 见 workers.FSWatchStatusKey）；键缺失/过期/过期未更新时回未运行
// 的空状态（available=false），与 watcher 没起时的 Python 形状一致。
func (s *Server) hFSWatchStatus(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	if snap, ok := s.fsWatchPublished(r.Context()); ok {
		writeJSON(w, http.StatusOK, fsWatchStatusObj(snap))
		return
	}
	out := newPyObj()
	out.Set("available", false)
	out.Set("running", false)
	out.Set("sync_running", false)
	out.Set("debounce_sec", pyNumOfFloat(1.0))
	out.Set("min_interval_sec", pyNumOfFloat(60.0))
	out.Set("reconcile_interval_sec", pyNumOfFloat(fsReconcileInterval()))
	out.Set("last_reconcile_at", pyNumOfFloat(0))
	out.Set("last_reconcile_changed", nil)
	out.Set("watched_libraries", []any{})
	out.Set("degraded", newPyObj())
	out.Set("pending_retries", []any{})
	out.Set("stats", newPyObj())
	writeJSON(w, http.StatusOK, out)
}

// fsWatchPublished 读 fswatcher 发布的状态快照；ts 超过 60 秒未
// 更新视为已停跑（键 TTL 45 秒是第一道闸，这里是双保险）。
func (s *Server) fsWatchPublished(ctx context.Context) (map[string]any, bool) {
	rm := censusRedisMini()
	if rm == nil {
		return nil, false
	}
	raw, ok, err := rm.Get(ctx, workers.FSWatchStatusKey)
	if err != nil || !ok {
		return nil, false
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var snap map[string]any
	if err := dec.Decode(&snap); err != nil {
		return nil, false
	}
	tsNum, isNum := snap["ts"].(json.Number)
	if !isNum {
		return nil, false
	}
	ts, err := tsNum.Int64()
	if err != nil || time.Now().Unix()-ts > 60 {
		return nil, false
	}
	delete(snap, "ts")
	return snap, true
}

// fsWatchStatusObj 把发布快照组装成端点响应（字段与 Python
// watcher_status 逐一对应；数字保原文精度走 PyNum）。
func fsWatchStatusObj(snap map[string]any) *PyObj {
	out := newPyObj()
	out.Set("available", snap["available"] == true)
	out.Set("running", snap["running"] == true)
	out.Set("sync_running", snap["sync_running"] == true)
	out.Set("debounce_sec", jsonValToPy(snap["debounce_sec"]))
	out.Set("min_interval_sec", jsonValToPy(snap["min_interval_sec"]))
	out.Set("reconcile_interval_sec", jsonValToPy(snap["reconcile_interval_sec"]))
	out.Set("last_reconcile_at", jsonValToPy(snap["last_reconcile_at"]))
	out.Set("last_reconcile_changed", jsonValToPy(snap["last_reconcile_changed"]))
	out.Set("watched_libraries", jsonValToPy(snap["watched_libraries"]))
	out.Set("degraded", jsonValToPy(snap["degraded"]))
	out.Set("pending_retries", jsonValToPy(snap["pending_retries"]))
	out.Set("stats", jsonValToPy(snap["stats"]))
	return out
}

// jsonValToPy 把 UseNumber 解出的 JSON 值转成本包的响应值形态
// （数字 → PyNum、对象 → PyObj 按键排序、其余原样）。
func jsonValToPy(v any) any {
	switch t := v.(type) {
	case json.Number:
		return PyNum{Raw: t.String()}
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		obj := newPyObj()
		for _, k := range keys {
			obj.Set(k, jsonValToPy(t[k]))
		}
		return obj
	case []any:
		out := make([]any, 0, len(t))
		for _, e := range t {
			out = append(out, jsonValToPy(e))
		}
		return out
	default:
		return v
	}
}

// fsReconcileInterval 对齐 fs_watcher 的 reconcile 间隔 env 口径：
// int(FS_RECONCILE_INTERVAL_SEC or 900)，下限 60，解析失败回 900。
func fsReconcileInterval() float64 {
	raw := strings.TrimSpace(os.Getenv("FS_RECONCILE_INTERVAL_SEC"))
	if raw == "" {
		raw = "900"
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 900
	}
	if n < 60 {
		n = 60
	}
	return float64(n)
}

// thumbWidthsBiz 对齐 image_store.thumb_widths。
func thumbWidthsBiz() []int {
	raw := strings.TrimSpace(os.Getenv("EMBY_THUMB_WIDTHS"))
	if raw == "" {
		raw = "160,240,320,400,600,640,1280"
	}
	maxDim := 4096
	if v := strings.TrimSpace(os.Getenv("EMBY_THUMB_MAX_DIM")); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			maxDim = n
		}
	}
	if maxDim < 64 {
		maxDim = 64
	}
	out := []int{}
	for _, part := range strings.Split(raw, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil {
			continue
		}
		if n < 1 || n > maxDim {
			continue
		}
		dup := false
		for _, v := range out {
			if v == n {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		out = []int{320}
	}
	return out
}

// configIntBiz 读 system_configs 整数（坏值回 0，与 store 口径一致）。
func (s *Server) configIntBiz(ctx context.Context, key string) int64 {
	raw := s.cfgFresh(ctx, key, "")
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// hThumbsStatus 对齐 thumbs_backfill_status。
func (s *Server) hThumbsStatus(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	widths := []any{}
	for _, wd := range thumbWidthsBiz() {
		widths = append(widths, PyNum{Raw: itoa(wd)})
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("last_id", PyNum{Raw: itoa64(s.configIntBiz(ctx, "thumb_backfill_last_id"))})
	out.Set("widths", widths)
	// pil/vips 仍按能力等价映射（Go 无对应概念）；engine 如实回
	// Go 影像管线（thumbbackfill 用标准库 image＋x/image 缩放、
	// webpbackfill 用 gen2brain/webp 编码），不再回 Python 的
	// pillow 假值（审计 #94 标红项）。
	out.Set("pil", true)
	out.Set("vips", false)
	out.Set("engine", "go:image+x/image+gen2brain/webp")
	out.Set("enabled", envx.Flag(os.Getenv("EMBY_LOCALIZE_IMAGES"), false))
	writeJSON(w, http.StatusOK, out)
}

// hThumbsBackfill 对齐 thumbs_backfill_run。
func (s *Server) hThumbsBackfill(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	runner := thumbbackfill.New(thumbbackfill.ConfigFromEnv(s.envCfg),
		thumbbackfill.NewPgStore(s.pool), nil, s.log)
	res, err := runner.RunBatch(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("processed", PyNum{Raw: itoa(res.Processed)})
	out.Set("generated", PyNum{Raw: itoa(res.Generated)})
	out.Set("skipped", PyNum{Raw: itoa(res.Skipped)})
	out.Set("last_id", PyNum{Raw: itoa64(res.LastID)})
	out.Set("done", res.Done)
	writeJSON(w, http.StatusOK, out)
}

// hWebpStatus 对齐 webp_backfill_status。
func (s *Server) hWebpStatus(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	quality := 85
	if v := strings.TrimSpace(os.Getenv("EMBY_IMAGE_WEBP_QUALITY")); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			quality = n
		}
	}
	if quality < 1 {
		quality = 1
	}
	if quality > 100 {
		quality = 100
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("last_id", PyNum{Raw: itoa64(s.configIntBiz(ctx, "webp_backfill_last_id"))})
	out.Set("enabled", envx.Flag(os.Getenv("EMBY_IMAGE_WEBP_BACKFILL"), false))
	out.Set("pil", true)
	out.Set("quality", PyNum{Raw: itoa(quality)})
	writeJSON(w, http.StatusOK, out)
}

// hWebpBackfill 对齐 webp_backfill_run。
func (s *Server) hWebpBackfill(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	runner := webpbackfill.New(webpbackfill.ConfigFromEnv(s.envCfg),
		webpbackfill.NewPgStore(s.pool), nil, s.log)
	res, err := runner.RunBatch(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("processed", PyNum{Raw: itoa(res.Processed)})
	out.Set("converted", PyNum{Raw: itoa(res.Converted)})
	out.Set("skipped", PyNum{Raw: itoa(res.Skipped)})
	out.Set("last_id", PyNum{Raw: itoa64(res.LastID)})
	out.Set("done", res.Done)
	writeJSON(w, http.StatusOK, out)
}

// ---------- 条目列表与删除 ----------

// hAdminItems 对齐 admin_search_items（GET /api/admin/emby/items）。
func (s *Server) hAdminItems(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	q := r.URL.Query()
	search := q.Get("search")
	itemType := q.Get("type")
	limit := int64(50)
	offset := int64(0)
	if raw, present := q["limit"]; present && len(raw) > 0 {
		v, ok := parseIntParam(w, raw[0], []any{"query", "limit"})
		if !ok {
			return
		}
		limit = v
	}
	if raw, present := q["offset"]; present && len(raw) > 0 {
		v, ok := parseIntParam(w, raw[0], []any{"query", "offset"})
		if !ok {
			return
		}
		offset = v
	}
	ctx := r.Context()
	where := `deleted_at IS NULL`
	args := []any{}
	if search != "" {
		args = append(args, "%"+search+"%")
		where += fmt.Sprintf(` AND name ILIKE $%d`, len(args))
	}
	if itemType != "" {
		args = append(args, itemType)
		where += fmt.Sprintf(` AND item_type = $%d`, len(args))
	}
	var total int64
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM emby_items WHERE `+where, args...).Scan(&total); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	listArgs := append(append([]any{}, args...), limit, offset)
	rows, err := s.pool.Query(ctx, `
		SELECT COALESCE(guid,''), name, COALESCE(item_type,''), production_year,
		       library_id, file_path, size, duration_ticks, date_added
		  FROM emby_items WHERE `+where+`
		 ORDER BY date_added DESC LIMIT $`+strconv.Itoa(len(args)+1)+
		` OFFSET $`+strconv.Itoa(len(args)+2), listArgs...)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		var guid, itemType string
		var name, filePath *string
		var year *int
		var libID, size, duration *int64
		var added *time.Time
		if err := rows.Scan(&guid, &name, &itemType, &year, &libID, &filePath, &size, &duration, &added); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		o := newPyObj()
		o.Set("id", guid)
		o.Set("name", strOrNil(name))
		o.Set("type", itemType)
		o.Set("year", intPtrOrNilYear(year))
		o.Set("library_id", intPtrOrNil(libID))
		o.Set("file_path", strOrNil(filePath))
		o.Set("size", intPtrOrNil(size))
		o.Set("duration_ticks", intPtrOrNil(duration))
		o.Set("added_at", isoFullOrNil(added))
		items = append(items, o)
	}
	if err := rows.Err(); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("total", PyNum{Raw: itoa64(total)})
	out.Set("items", items)
	writeJSON(w, http.StatusOK, out)
}

func intPtrOrNilYear(p *int) any {
	if p == nil {
		return nil
	}
	return PyNum{Raw: itoa(*p)}
}

// hAdminDeleteItem 对齐 admin_delete_item（DELETE /items/{item_id}）。
func (s *Server) hAdminDeleteItem(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	guid := params["item_id"]
	var rootID int64
	err := s.pool.QueryRow(ctx, `
		SELECT id FROM emby_items WHERE guid = $1 AND deleted_at IS NULL`, guid).Scan(&rootID)
	if err == pgx.ErrNoRows {
		writeDetail(w, 404, "条目不存在")
		return
	}
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	// 子树（parent_id / series_id 指向 frontier，含已软删行）。
	subtree := []int64{rootID}
	seen := map[int64]bool{rootID: true}
	frontier := []int64{rootID}
	for len(frontier) > 0 {
		rows, err := tx.Query(ctx, `
			SELECT id FROM emby_items
			 WHERE parent_id = ANY($1) OR series_id = ANY($1)`, frontier)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		next := []int64{}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				s.acctSecDetail(w, err)
				return
			}
			if !seen[id] {
				seen[id] = true
				next = append(next, id)
				subtree = append(subtree, id)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		frontier = next
	}
	// 合并副本改指（fail-closed → 409）。
	store := &scan.Store{Pool: s.pool}
	rows, err := tx.Query(ctx, `
		SELECT id, library_id, COALESCE(item_type,''), name, tmdb_id, merged_into_id, deleted_at
		  FROM emby_items WHERE id = ANY($1)`, subtree)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	lites := []*scan.Item{}
	for rows.Next() {
		var id, libID int64
		var itemType string
		var name, tmdbID *string
		var mergedInto *int64
		var deletedAt *time.Time
		if err := rows.Scan(&id, &libID, &itemType, &name, &tmdbID, &mergedInto, &deletedAt); err != nil {
			rows.Close()
			s.acctSecDetail(w, err)
			return
		}
		nameStr := ""
		if name != nil {
			nameStr = *name
		}
		lites = append(lites, &scan.Item{
			ID: id, LibraryID: libID, ItemType: itemType, Name: nameStr,
			TmdbID: tmdbID, MergedIntoID: mergedInto, DeletedAt: deletedAt,
		})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	skip := map[int64]bool{}
	for _, id := range subtree {
		skip[id] = true
	}
	for _, it := range lites {
		if err := store.RehomeMergedChildren(ctx, tx, it, skip); err != nil {
			writeDetail(w, 409, "该条目有合并副本无法安全改指，暂不删除")
			return
		}
	}
	var leftover *int64
	err = tx.QueryRow(ctx, `
		SELECT id FROM emby_items
		 WHERE merged_into_id = ANY($1) AND NOT (id = ANY($1)) LIMIT 1`, subtree).Scan(&leftover)
	if err != nil && err != pgx.ErrNoRows {
		s.acctSecDetail(w, err)
		return
	}
	if leftover != nil {
		writeDetail(w, 409, "该条目仍有合并副本指向，暂不删除")
		return
	}
	if _, err := tx.Exec(ctx, `
		UPDATE emby_items SET parent_id = NULL, series_id = NULL, merged_into_id = NULL
		 WHERE id = ANY($1)`, subtree); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := store.PurgeItems(ctx, tx, subtree); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	// 列表去重缓存版本 bump（同事务）：删掉的条目立即从
	// 缓存列表失效，不等 TTL+SWR。
	{
		seenLib := map[int64]bool{}
		for _, it := range lites {
			if it.LibraryID != 0 && !seenLib[it.LibraryID] {
				seenLib[it.LibraryID] = true
				if err := s.bumpLibVersionTx(ctx, tx, it.LibraryID); err != nil {
					s.acctSecDetail(w, err)
					return
				}
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("success", true)
	writeJSON(w, http.StatusOK, out)
}

// ---------- 会话 ----------

// hAdminSessions 对齐 admin_sessions（GET /api/admin/emby/sessions）。
func (s *Server) hAdminSessions(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	rows, err := s.pool.Query(ctx, `
		SELECT s.session_key, COALESCE(u.username,''), i.name, COALESCE(i.item_type,''),
		       s.device_name, s.client_name, s.remote_addr, s.play_method,
		       s.position_ticks, i.duration_ticks, COALESCE(s.is_paused,false), s.start_time
		  FROM emby_playback_sessions s
		  JOIN web_users u ON u.id = s.user_id
		  JOIN emby_items i ON i.id = s.item_id
		 WHERE s.ended_at IS NULL AND i.deleted_at IS NULL
		 ORDER BY s.last_update_at DESC`)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer rows.Close()
	sessions := []any{}
	for rows.Next() {
		// session_key 可空口径：指针中转扫，NULL 按空串落值（R7 硬化）。
		var sessionKeyPtr *string
		var sessionKey, username, itemType string
		var itemName, device, client, remoteAddr, playMethod *string
		var position, duration *int64
		var isPaused bool
		var startTime *time.Time
		if err := rows.Scan(&sessionKeyPtr, &username, &itemName, &itemType, &device,
			&client, &remoteAddr, &playMethod, &position, &duration, &isPaused, &startTime); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		if sessionKeyPtr != nil {
			sessionKey = *sessionKeyPtr
		}
		o := newPyObj()
		o.Set("session_key", sessionKey)
		o.Set("username", username)
		o.Set("item", strOrNil(itemName))
		o.Set("item_type", itemType)
		o.Set("device", strOrNil(device))
		o.Set("client", strOrNil(client))
		o.Set("remote_addr", strOrNil(remoteAddr))
		o.Set("play_method", strOrNil(playMethod))
		o.Set("position_ticks", intPtrOrNil(position))
		o.Set("duration_ticks", intPtrOrNil(duration))
		o.Set("is_paused", isPaused)
		o.Set("started_at", isoFullOrNil(startTime))
		sessions = append(sessions, o)
	}
	if err := rows.Err(); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("sessions", sessions)
	writeJSON(w, http.StatusOK, out)
}

// hAdminStopSession 对齐 admin_stop_session（DELETE /sessions/{session_key}）：
// resolve 先 server_session_id 后 session_key；找不到也恒回 success。
func (s *Server) hAdminStopSession(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	key := params["session_key"]
	var id int64
	err := s.pool.QueryRow(ctx, `
		SELECT id FROM emby_playback_sessions WHERE server_session_id = $1
		 ORDER BY id LIMIT 1`, key).Scan(&id)
	if err == pgx.ErrNoRows {
		err = s.pool.QueryRow(ctx, `
			SELECT id FROM emby_playback_sessions WHERE session_key = $1
			 ORDER BY id LIMIT 1`, key).Scan(&id)
	}
	if err == nil {
		_, _ = s.pool.Exec(ctx, `
			UPDATE emby_playback_sessions SET ended_at = now() WHERE id = $1`, id)
	} else if err != pgx.ErrNoRows {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("success", true)
	writeJSON(w, http.StatusOK, out)
}

// ---------- reachability ----------

// resolveEmbyBaseURLWithSource 对齐 resolve_emby_base_url_with_source
// 的无请求形态（reachability 端点不传 request：request 来源永不命中，
// 兜底 localhost 占位 + source=none）。
func (s *Server) resolveEmbyBaseURLWithSource(ctx context.Context, realmID int64) (string, string) {
	if realm, err := s.realmFullByID(ctx, nil, realmID); err == nil && realm != nil {
		if strings.TrimSpace(realm.URL) != "" {
			return strings.TrimRight(strings.TrimSpace(realm.URL), "/"), "realm"
		}
	}
	mode := "managed_ea"
	ridPtr := realmID
	if v := s.realmConfigGet(ctx, nil, "emby_active_mode", &ridPtr, ""); v != "" {
		mode = strings.ToLower(v)
	}
	key := "emby_managed_url"
	if mode == "external" {
		key = "emby_external_url"
	}
	if v := strings.TrimRight(s.realmConfigGet(ctx, nil, key, &ridPtr, ""), "/"); v != "" {
		return v, "config"
	}
	legacyID, lerr := s.legacyRealmID(ctx, nil)
	if lerr == nil && realmID != legacyID {
		return "", "none"
	}
	if v := configuredPublicURL(); v != "" {
		return v, "env"
	}
	return "http://localhost:8000", "none"
}

// isLocalOnlyURL 对齐 reachability._is_local_only。
func isLocalOnlyURL(raw string) bool {
	text := strings.ToLower(strings.TrimSpace(raw))
	if text == "" {
		return false
	}
	host := text
	if idx := strings.Index(host, "//"); idx >= 0 {
		host = host[idx+2:]
	}
	if idx := strings.Index(host, "/"); idx >= 0 {
		host = host[:idx]
	}
	if strings.HasPrefix(host, "[") {
		if idx := strings.Index(host, "]"); idx >= 0 {
			host = host[1:idx]
		}
	} else if idx := strings.Index(host, ":"); idx >= 0 {
		host = host[:idx]
	}
	switch host {
	case "localhost", "127.0.0.1", "0.0.0.0", "::1", "::":
		return true
	}
	return strings.HasPrefix(text, "http://localhost")
}

// clientEndpointCheck 对齐 reachability.client_endpoint_check（无 request）。
func (s *Server) clientEndpointCheck(ctx context.Context, rc *reachCtx) *PyObj {
	url, source := s.resolveEmbyBaseURLWithSource(ctx, rc.realmID)
	if source == "none" {
		url = ""
	}
	gateway := embyGatewayEnabled()
	problems := []any{}
	addProblem := func(level, code, message, fix string) {
		p := newPyObj()
		p.Set("level", level)
		p.Set("code", code)
		p.Set("message", message)
		p.Set("fix", fix)
		p.Set("source", "")
		problems = append(problems, p)
	}
	if rc.playback == "panel" && !gateway {
		addProblem("bad", "gateway_off_but_panel_entry",
			"面板已关闭协议面（ENABLE_EMBY_GATEWAY=false），但媒体入口仍是「面板自己出流」：客户端会连到面板并拿到 404 指引页",
			"在「服务器」页把入口改成后端节点（EA）或已有 Emby")
	}
	if url != "" && isLocalOnlyURL(url) {
		level := "warn"
		if rc.playback == "panel" {
			level = "bad"
		}
		addProblem(level, "client_url_localhost",
			fmt.Sprintf("用户端账号卡显示的地址是 %s：只有这台机器自己能连", url),
			"填这台出流机器的对外地址（如 https://emby.example.com）")
	}
	if rc.playback == "ea" && gateway && url == "" {
		addProblem("warn", "ea_entry_missing_url",
			"入口是后端节点（EA），但还没填它的对外地址",
			"在「服务器」页填 EA 的地址与密钥，用户端才会显示正确地址")
	}
	if rc.playback == "ea" && gateway && url != "" {
		addProblem("warn", "panel_gateway_still_on",
			"面板自己还开着协议面（ENABLE_EMBY_GATEWAY=true），同时又配了 EA 入口：两个地址都能访问，排查时容易看错是哪套在出流",
			"分离部署建议把 EM 的 ENABLE_EMBY_GATEWAY 设为 false，只保留 EA 一个入口")
	}
	level := "ok"
	for _, p := range problems {
		lv := p.(*PyObj).Vals["level"].(string)
		if reachLevelOrder(lv) > reachLevelOrder(level) {
			level = lv
		}
	}
	var primary *PyObj
	for _, p := range problems {
		if p.(*PyObj).Vals["level"].(string) == "bad" {
			primary = p.(*PyObj)
			break
		}
	}
	if primary == nil && len(problems) > 0 {
		primary = problems[0].(*PyObj)
	}
	out := newPyObj()
	out.Set("level", level)
	if primary != nil {
		out.Set("code", primary.Vals["code"])
		out.Set("message", primary.Vals["message"])
		out.Set("fix", primary.Vals["fix"])
	} else {
		out.Set("code", "")
		out.Set("message", "用户端地址与当前出流方式一致")
		out.Set("fix", "")
	}
	out.Set("url", url)
	out.Set("url_source", source)
	out.Set("gateway_enabled", gateway)
	out.Set("playback", rc.playback)
	out.Set("playback_label", rc.label)
	out.Set("problems", problems)
	return out
}

func reachLevelOrder(level string) int {
	switch level {
	case "warn":
		return 1
	case "bad":
		return 2
	}
	return 0
}

// hReachability 对齐 reachability_report（GET /api/admin/emby/reachability）。
func (s *Server) hReachability(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	var scopePtr *int64
	if raw, present := r.URL.Query()["realm_id"]; present && len(raw) > 0 {
		v, ok := parseIntParam(w, raw[0], []any{"query", "realm_id"})
		if !ok {
			return
		}
		if v != 0 {
			scopePtr = &v
		}
	}
	rc := s.buildReachCtx(ctx, scopePtr)
	client := s.clientEndpointCheck(ctx, rc)
	// 逐库判定（scope_inclusive、按 id 序、跳过停用库）。
	rows, err := s.pool.Query(ctx, `
		SELECT `+libColsFull+` FROM emby_libraries
		 WHERE (realm_id IS NULL OR realm_id = $1)
		 ORDER BY id`, rc.realmID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	libs := []*libRowFull{}
	for rows.Next() {
		l, err := scanLibRowFull(rows)
		if err != nil {
			rows.Close()
			s.acctSecDetail(w, err)
			return
		}
		libs = append(libs, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	type libEntry struct {
		obj   *PyObj
		level string
	}
	entries := []libEntry{}
	counts := map[string]int{"ok": 0, "warn": 0, "bad": 0}
	for _, lib := range libs {
		if !lib.IsEnabled {
			continue
		}
		item := s.libraryReachability(rc, lib)
		item.Set("library_id", PyNum{Raw: itoa64(lib.ID)})
		item.Set("library_name", lib.Name)
		lv, _ := item.Vals["level"].(string)
		counts[lv]++
		entries = append(entries, libEntry{obj: item, level: lv})
	}
	sort.SliceStable(entries, func(i, j int) bool {
		return reachLevelOrder(entries[i].level) > reachLevelOrder(entries[j].level)
	})
	libArr := make([]any, 0, len(entries))
	worst := client.Vals["level"].(string)
	for _, e := range entries {
		libArr = append(libArr, e.obj)
		if reachLevelOrder(e.level) > reachLevelOrder(worst) {
			worst = e.level
		}
	}
	targets := []any{}
	for _, n := range rc.nodes {
		o := newPyObj()
		o.Set("id", PyNum{Raw: itoa64(n.ID)})
		o.Set("name", n.Name)
		o.Set("enabled", n.IsEnabled)
		o.Set("url", n.URL)
		o.Set("online", boolPtrOrNil(n.LastCheckOK))
		targets = append(targets, o)
	}
	playback := newPyObj()
	playback.Set("mode", rc.playback)
	playback.Set("label", rc.label)
	playback.Set("gateway_enabled", client.Vals["gateway_enabled"])
	playback.Set("targets", targets)
	playback.Set("client_url", client.Vals["url"])
	playback.Set("client_url_source", client.Vals["url_source"])
	countsObj := newPyObj()
	countsObj.Set("libraries", PyNum{Raw: itoa(len(entries))})
	countsObj.Set("ok", PyNum{Raw: itoa(counts["ok"])})
	countsObj.Set("warn", PyNum{Raw: itoa(counts["warn"])})
	countsObj.Set("bad", PyNum{Raw: itoa(counts["bad"])})
	realmName := "全部服"
	if name, ok := s.realmNameByID(ctx, rc.realmID); ok {
		realmName = name
	}
	out := newPyObj()
	out.Set("realm_id", PyNum{Raw: itoa64(rc.realmID)})
	out.Set("realm_name", realmName)
	out.Set("playback", playback)
	out.Set("ea_health_at", rc.eaHealthAt)
	out.Set("ea_health_ok", rc.eaHealthOK)
	out.Set("counts", countsObj)
	out.Set("level", worst)
	out.Set("client_endpoint", client)
	out.Set("libraries", libArr)
	writeJSON(w, http.StatusOK, out)
}
