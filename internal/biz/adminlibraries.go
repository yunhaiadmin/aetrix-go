package biz

// F1 仪表盘 libraries/servers/realms 三个 part 的 builder（portal
// list_libraries、servers.summary、realms_overview 的服务层移植）+
// GET /api/admin/emby/libraries 列表本体共用。
//
// 对齐 emby_server/portal.py list_libraries、emby_server/reachability.py、
// emby_server/mounts.py（library_path_entries/mount_label）、servers.py
// summary、realms.py stats/realm_public_url。

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
)

// ---------- 通用小工具 ----------

// isoFull 对齐 datetime.isoformat()（默认精度：无微秒给秒级、有微秒 6 位）。
func isoFull(t *time.Time) string {
	if t == nil {
		return ""
	}
	if t.Nanosecond() == 0 {
		return t.Format("2006-01-02T15:04:05")
	}
	return t.Format("2006-01-02T15:04:05.000000")
}

func isoFullOrNil(t *time.Time) any {
	if t == nil {
		return nil
	}
	return isoFull(t)
}

// todayStartUTCNaive 对齐 panel._today_start_utc_naive：上海自然日
// 00:00 换算成 UTC naive 帧。
func todayStartUTCNaive() time.Time {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.UTC
	}
	now := time.Now().In(loc)
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	return start.UTC()
}

// shanghaiNowNaive 对齐 datetime.now(ZoneInfo("Asia/Shanghai")) 去 tz。
func shanghaiNowNaive() time.Time {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.Now()
	}
	n := time.Now().In(loc)
	return time.Date(n.Year(), n.Month(), n.Day(), n.Hour(), n.Minute(),
		n.Second(), n.Nanosecond(), time.UTC)
}

func round2Even(f float64) float64 {
	return pyRoundEven(f*100) / 100
}

// activeRealmIDBiz 对齐 realms.active_realm_id（只读版：空库不建默认服，
// 回 0；夹具恒有服行）。
func (s *Server) activeRealmIDBiz(ctx context.Context) int64 {
	raw := s.cfgFresh(ctx, "active_realm_id", "")
	if raw != "" && isAllDigitsStr(strings.TrimSpace(raw)) {
		if id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64); err == nil {
			var active *bool
			err := s.pool.QueryRow(ctx,
				`SELECT is_active FROM server_realms WHERE id=$1`, id).Scan(&active)
			if err == nil && active != nil && *active {
				return id
			}
		}
	}
	id, err := s.legacyRealmID(ctx, s.pool)
	if err != nil {
		return 0
	}
	return id
}

func isAllDigitsStr(v string) bool {
	if v == "" {
		return false
	}
	for _, r := range v {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// strPtrVal *string → string（nil → ""）。
func strPtrVal(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// realmConfigBiz 对齐 realms.realm_config：默认服读原键、他服读
// `<base>__r<id>`；缺失回 def。
func (s *Server) realmConfigBiz(ctx context.Context, base string, realmID int64, def string) string {
	legacy, _ := s.legacyRealmID(ctx, s.pool)
	key := base
	if realmID != legacy {
		key = base + "__r" + itoa64(realmID)
	}
	return s.cfgFresh(ctx, key, def)
}

// realmPublicURL 对齐 realms.realm_public_url。
func (s *Server) realmPublicURL(ctx context.Context, realmID int64, realmURL *string) string {
	if realmURL != nil && strings.TrimSpace(*realmURL) != "" {
		return strings.TrimRight(strings.TrimSpace(*realmURL), "/")
	}
	mode := s.realmConfigBiz(ctx, "emby_active_mode", realmID, "managed_ea")
	var url string
	if mode == "external" {
		url = s.realmConfigBiz(ctx, "emby_external_url", realmID, "")
	} else {
		url = s.realmConfigBiz(ctx, "emby_managed_url", realmID, "")
	}
	if strings.TrimSpace(url) != "" {
		return strings.TrimRight(strings.TrimSpace(url), "/")
	}
	legacy, _ := s.legacyRealmID(ctx, s.pool)
	if realmID == legacy {
		return strings.TrimRight(os.Getenv("EMBY_PUBLIC_URL"), "/")
	}
	return ""
}

// ---------- mounts 小件（mounts.py） ----------

var mountTypeLabels = map[string]string{
	"local":  "本地硬盘",
	"115":    "115 网盘",
	"rclone": "rclone",
	"drive":  "Google 云盘",
	"yun139": "139 云盘",
}

var mountTypeKinds = map[string]string{
	"local": "local", "115": "remote", "rclone": "remote", "drive": "remote",
	"yun139": "remote",
}

func mountLabelOf(name *string, mtype string) string {
	n := "挂载"
	if name != nil && *name != "" {
		n = *name
	}
	kind, ok := mountTypeLabels[mtype]
	if !ok {
		kind = mtype
	}
	return n + "（" + kind + "）"
}

// splitLibraryPaths 对齐 mounts.split_library_paths。
func splitLibraryPaths(raw *string) []string {
	out := []string{}
	if raw == nil {
		return out
	}
	seen := map[string]bool{}
	for _, part := range strings.Split(strings.ReplaceAll(*raw, "，", ","), ",") {
		item := strings.TrimSpace(part)
		if item != "" && !seen[item] {
			seen[item] = true
			out = append(out, item)
		}
	}
	return out
}

const mountPathPrefix = "mount://"

// parseMountPath 对齐 mounts.parse_mount_path。
func parseMountPath(path string) (int64, string, bool) {
	if !strings.HasPrefix(path, mountPathPrefix) {
		return 0, "", false
	}
	rest := path[len(mountPathPrefix):]
	idPart, rel, _ := strings.Cut(rest, "/")
	if !isAllDigitsStr(idPart) {
		return 0, "", false
	}
	id, err := strconv.ParseInt(idPart, 10, 64)
	if err != nil {
		return 0, "", false
	}
	if rel == "" {
		return id, "/", true
	}
	return id, "/" + rel, true
}

// detectMountType 对齐 mounts.detect_mount_type（PATH_TYPE_PREFIXES 序）。
var pathTypePrefixes = [][2]string{
	{"115:/", "115"},
	{"rclone:", "rclone"},
	{"drive:", "drive"},
	{"139:/", "yun139"},
	{"/media", "local"},
}

func detectMountType(path string) string {
	raw := strings.TrimSpace(path)
	for _, p := range pathTypePrefixes {
		if strings.HasPrefix(raw, p[0]) {
			return p[1]
		}
	}
	if strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "./") ||
		strings.HasPrefix(raw, "../") || strings.HasPrefix(raw, "~") {
		return "local"
	}
	return ""
}

var backendAliases = map[string]string{
	"local": "local", "disk": "local", "本地": "local",
	"rclone": "rclone", "115": "115", "pan115": "115",
}

// normalizeStorageBackend 对齐 mounts.normalize_storage_backend：
// 别名命中回规范值；MOUNT_* 本值原样；其余 strip+lower。
func normalizeStorageBackend(v string) string {
	t := strings.ToLower(strings.TrimSpace(v))
	if t == "" {
		return ""
	}
	if a, ok := backendAliases[t]; ok {
		return a
	}
	return t
}

var storageBackendLabels = [][2]string{
	{"local", "本地文件"},
	{"rclone", "Rclone"},
	{"115", "115 网盘"},
}

func storageBackendLabel(backend string) string {
	key := normalizeStorageBackend(backend)
	for _, p := range storageBackendLabels {
		if p[0] == key {
			return p[1]
		}
	}
	if l, ok := mountTypeLabels[key]; ok {
		return l
	}
	if key == "" {
		return "未知来源"
	}
	return key
}

// libraryPathEntries 对齐 mounts.library_path_entries。
func libraryPathEntries(libPaths, storedRaw *string, mounts map[int64]*mountRowLite, sourceNames map[[2]any]string) []any {
	raws := splitLibraryPaths(libPaths)
	stored := splitLibraryPaths(storedRaw)
	out := []any{}
	for idx, raw := range raws {
		remembered := ""
		if idx < len(stored) {
			remembered = normalizeStorageBackend(stored[idx])
		}
		if mid, rel, ok := parseMountPath(raw); ok {
			var m *mountRowLite
			if mounts != nil {
				m = mounts[mid]
			}
			backend := remembered
			if m != nil {
				if b := normalizeStorageBackend(m.MountType); b != "" {
					backend = b
				}
			}
			mname := ""
			if m != nil && m.Name != nil {
				mname = *m.Name
			}
			dn := ""
			if sourceNames != nil {
				dn = sourceNames[[2]any{mid, rel}]
			}
			e := newPyObj()
			e.Set("path", rel)
			e.Set("backend", backend)
			e.Set("backend_label", storageBackendLabel(backend))
			e.Set("mount_id", PyNum{Raw: itoa64(mid)})
			e.Set("mount_name", mname)
			e.Set("source", "mount")
			e.Set("raw", raw)
			e.Set("display_name", dn)
			out = append(out, e)
			continue
		}
		backend := remembered
		if backend == "" {
			backend = normalizeStorageBackend(detectMountType(raw))
		}
		if backend == "" {
			backend = "local"
		}
		source := "prefix"
		if strings.HasPrefix(raw, "/") {
			source = "local"
		}
		dn := ""
		if sourceNames != nil {
			dn = sourceNames[[2]any{nil, raw}]
		}
		e := newPyObj()
		e.Set("path", raw)
		e.Set("backend", backend)
		e.Set("backend_label", storageBackendLabel(backend))
		e.Set("mount_id", nil)
		e.Set("mount_name", "")
		e.Set("source", source)
		e.Set("raw", raw)
		e.Set("display_name", dn)
		out = append(out, e)
	}
	return out
}

type mountRowLite struct {
	ID        int64
	Name      *string
	MountType string
	IsEnabled bool
	RealmID   *int64
}

// ---------- reachability（reachability.py） ----------

var playbackLabels = map[string]string{
	"panel":    "面板本机（EM 一体化）",
	"ea":       "后端播放节点（EA）",
	"external": "已有的 Emby 服务器",
}

type reachCtx struct {
	realmID    int64
	hasRealm   bool
	playback   string
	label      string
	selfNodeID *int64
	nodes      []*serverRowLite // kind='ea'（仅 playback==ea 时填）
	mounts     map[int64]*mountRowLite
	eaHealth   map[int64]map[string]any
	eaHealthAt any
	eaHealthOK bool
}

type serverRowLite struct {
	ID          int64
	Name        string
	Kind        string
	URL         string
	IsEnabled   bool
	IsActive    bool
	LastCheckOK *bool
	NodeKey     *string
	RealmID     *int64
}

// playbackNodeForRealm 对齐 mount_health.playback_node（指定服）。
func (s *Server) playbackNodeForRealm(ctx context.Context, realmID int64) string {
	cfg := func(base, def string) string {
		return strings.TrimSpace(s.realmConfigBiz(ctx, base, realmID, def))
	}
	mode := cfg("emby_active_mode", "")
	if mode == "managed_ea" &&
		strings.ToLower(cfg("emby_managed_enabled", "false")) == "true" {
		return "ea"
	}
	if mode == "external" &&
		strings.ToLower(cfg("emby_external_enabled", "false")) == "true" {
		return "external"
	}
	return "panel"
}

func (s *Server) buildReachCtx(ctx context.Context, realmID *int64) *reachCtx {
	rid := int64(0)
	has := false
	if realmID != nil {
		rid = *realmID
		has = true
	} else {
		rid = s.activeRealmIDBiz(ctx)
		has = true
	}
	mode := s.playbackNodeForRealm(ctx, rid)
	rc := &reachCtx{realmID: rid, hasRealm: has, playback: mode,
		label: playbackLabels[mode], mounts: map[int64]*mountRowLite{},
		eaHealth: map[int64]map[string]any{}}
	rc.selfNodeID = s.selfNodeID(ctx)
	if mode == "ea" {
		rows, _ := s.queryServerRows(ctx, "ea", realmScopePtr(rid, has))
		rc.nodes = rows
	}
	mounts, _ := s.queryMountRows(ctx, realmScopePtr(rid, has))
	for _, m := range mounts {
		rc.mounts[m.ID] = m
	}
	// EA 体检快照（mount_health.read_ea_health / ea_mount_map）。
	key := "emby_managed_mounts_health"
	legacy, _ := s.legacyRealmID(ctx, s.pool)
	if has && rid != legacy {
		key = key + "__r" + itoa64(rid)
	}
	raw := s.cfgFresh(ctx, key, "")
	if raw != "" {
		if v, jerr := ParsePyJSON([]byte(raw)); jerr == nil {
			if obj, ok := v.(*PyObj); ok {
				if ca, ok2 := obj.Vals["checked_at"]; ok2 {
					rc.eaHealthAt = ca
				}
				if okv, ok2 := obj.Vals["ok"].(bool); ok2 {
					rc.eaHealthOK = okv
				}
				if arr, ok2 := obj.Vals["mounts"].([]any); ok2 {
					for _, it := range arr {
						io, ok3 := it.(*PyObj)
						if !ok3 {
							continue
						}
						idv, ok4 := io.Vals["id"]
						if !ok4 {
							continue
						}
						mid := pyIntOf(idv)
						m := map[string]any{}
						for i, k := range io.Keys {
							m[k] = io.Vals[io.Keys[i]]
						}
						rc.eaHealth[mid] = m
					}
				}
			}
		}
	}
	return rc
}

func optRealmPtr(id int64, has bool) *int64 {
	if !has {
		return nil
	}
	return &id
}

func realmScopePtr(id int64, has bool) *int64 { return optRealmPtr(id, has) }

// queryServerRows 读 remote_servers（kind 过滤可空；scope: realm_id
// 匹配或（仅内容自动化口径外）——reachability 用 scope_inclusive：
// realm_id IS NULL OR = rid）。
func (s *Server) queryServerRows(ctx context.Context, kind string, scopeRealm *int64) ([]*serverRowLite, error) {
	q := `SELECT id, name, kind, url, is_enabled, is_active, last_check_ok, node_key, realm_id
		FROM remote_servers WHERE 1=1`
	args := []any{}
	if kind != "" {
		args = append(args, kind)
		q += ` AND kind=$` + itoa(len(args))
	}
	if scopeRealm != nil {
		args = append(args, *scopeRealm)
		q += ` AND (realm_id IS NULL OR realm_id=$` + itoa(len(args)) + `)`
	}
	q += ` ORDER BY id`
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*serverRowLite{}
	for rows.Next() {
		r := &serverRowLite{}
		// is_enabled/is_active 可空口径：指针中转扫，NULL 按
		// falsy 落 false（R7 硬化）。
		var isEnabled, isActive *bool
		if err := rows.Scan(&r.ID, &r.Name, &r.Kind, &r.URL, &isEnabled,
			&isActive, &r.LastCheckOK, &r.NodeKey, &r.RealmID); err != nil {
			return nil, err
		}
		if isEnabled != nil {
			r.IsEnabled = *isEnabled
		}
		if isActive != nil {
			r.IsActive = *isActive
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Server) queryMountRows(ctx context.Context, scopeRealm *int64) ([]*mountRowLite, error) {
	q := `SELECT id, name, mount_type, is_enabled, realm_id FROM storage_mounts WHERE 1=1`
	args := []any{}
	if scopeRealm != nil {
		args = append(args, *scopeRealm)
		q += ` AND (realm_id IS NULL OR realm_id=$` + itoa(len(args)) + `)`
	}
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*mountRowLite{}
	for rows.Next() {
		m := &mountRowLite{}
		// is_enabled 可空口径：指针中转扫，NULL 按 falsy 落 false（R7 硬化）。
		var isEnabled *bool
		if err := rows.Scan(&m.ID, &m.Name, &m.MountType, &isEnabled, &m.RealmID); err != nil {
			return nil, err
		}
		if isEnabled != nil {
			m.IsEnabled = *isEnabled
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func reachProblem(level, code, message, fix, source string) *PyObj {
	p := newPyObj()
	p.Set("level", level)
	p.Set("code", code)
	p.Set("message", message)
	p.Set("fix", fix)
	p.Set("source", source)
	return p
}

// libraryReachability 对齐 reachability.library_reachability。
func (s *Server) libraryReachability(rc *reachCtx, lib *libRowFull) *PyObj {
	localSources := []string{}
	sharedSources := []string{}
	problems := []*PyObj{}

	paths := ""
	if lib.Paths != nil {
		paths = *lib.Paths
	}
	for _, raw := range strings.Split(strings.ReplaceAll(paths, "，", ","), ",") {
		p := strings.TrimSpace(raw)
		if p != "" {
			localSources = append(localSources, p)
		}
	}
	for _, mid := range parseIDList(strPtrVal(lib.MountIDs)) {
		mount := rc.mounts[mid]
		if mount == nil {
			problems = append(problems, reachProblem("bad", "mount_missing",
				"挂载 #"+itoa64(mid)+" 不存在（可能已被删除）",
				"在「存储来源」页里重新选一条挂载，或删掉这条库里的引用",
				"#"+itoa64(mid)))
			continue
		}
		label := mountLabelOf(mount.Name, mount.MountType)
		if !mount.IsEnabled {
			problems = append(problems, reachProblem("bad", "mount_disabled",
				"来源「"+label+"」已停用：扫描会跳过它，客户端也不会有内容",
				"在「存储来源」页启用这条挂载，或把它从库里移除", label))
			continue
		}
		kind := mountTypeKinds[mount.MountType]
		if kind == "" {
			kind = "local"
		}
		if kind != "remote" {
			localSources = append(localSources, label)
		} else {
			sharedSources = append(sharedSources, label)
		}
	}

	out := newPyObj()
	if lib.IsVirtual {
		out.Set("level", "ok")
		out.Set("code", "")
		out.Set("message", "虚拟库：内容来自其它媒体库，可达性随来源库")
		out.Set("fix", "")
		out.Set("playback", rc.playback)
		out.Set("playback_label", rc.label)
		out.Set("targets", []any{})
		out.Set("local_sources", []any{})
		out.Set("shared_sources", []any{})
		out.Set("upstream_sources", []any{})
		out.Set("problems", []any{})
		out.Set("checked_at", rc.eaHealthAt)
		return out
	}

	// targets_for
	var targets []*serverRowLite
	if lib.NodeID != nil {
		for _, n := range rc.nodes {
			if n.ID == *lib.NodeID {
				targets = append(targets, n)
			}
		}
	} else {
		targets = rc.nodes
	}
	remoteTargets := []*serverRowLite{}
	for _, t := range targets {
		if rc.selfNodeID == nil || t.ID != *rc.selfNodeID {
			remoteTargets = append(remoteTargets, t)
		}
	}
	targetNames := []string{}
	for _, t := range remoteTargets {
		targetNames = append(targetNames, t.Name)
	}
	if len(targetNames) == 0 {
		for _, t := range targets {
			targetNames = append(targetNames, t.Name)
		}
	}
	nodeHint := func() string {
		if len(targetNames) == 1 {
			return "节点「" + targetNames[0] + "」"
		}
		if len(targetNames) > 0 {
			parts := make([]string, len(targetNames))
			for i, n := range targetNames {
				parts[i] = "「" + n + "」"
			}
			return "节点 " + strings.Join(parts, "、")
		}
		return "播放节点"
	}
	eaColocated := os.Getenv("AETRIX_ROLE") == "all"
	hasRealRemote := len(remoteTargets) > 0 && !(eaColocated && rc.selfNodeID == nil)
	onOther := (rc.playback == "ea" || rc.playback == "external") &&
		(rc.playback == "external" || hasRealRemote || (len(targets) == 0 && !eaColocated))

	mountForSource := func(label string) *mountRowLite {
		if mid, _, ok := parseMountPath(label); ok {
			if m := rc.mounts[mid]; m != nil {
				return m
			}
		}
		for _, mid := range parseIDList(strPtrVal(lib.MountIDs)) {
			m := rc.mounts[mid]
			if m != nil && mountLabelOf(m.Name, m.MountType) == label {
				return m
			}
		}
		return nil
	}

	if len(localSources) == 0 && len(sharedSources) == 0 {
		problems = append(problems, reachProblem("warn", "no_sources",
			"这条库没有配置任何来源（路径、挂载或上游源）",
			"在「媒体库」里补一条来源，否则扫描与播放都没有内容", ""))
	} else if len(localSources) == 0 && !onOther {
		// 共享来源 + 本机出流：无问题
	} else if len(localSources) > 0 && onOther {
		for _, source := range localSources {
			mount := mountForSource(source)
			if mount != nil {
				item := rc.eaHealth[mount.ID]
				if item != nil {
					if okv, isBool := item["ok"].(bool); isBool && !okv {
						msg := "探测失败"
						if mv, ok2 := item["message"].(string); ok2 && mv != "" {
							msg = mv
						}
						problems = append(problems, reachProblem("bad", "mount_unreachable_on_node",
							"「"+source+"」在"+nodeHint()+"上读不到："+truncateRunesBiz(msg, 120),
							"把这条来源换成共享挂载（WebDAV / rclone / 115 / AList），让两台机器读同一份存储；或把库的「归属节点」改成由本机出流",
							source))
						continue
					}
					if _, hasOk := item["ok"]; !hasOk || item["ok"] == nil {
						problems = append(problems, reachProblem("warn", "host_local_unchecked",
							"「"+source+"」是本机路径类型的来源，还没在"+nodeHint()+"上体检过，无法确认那边也有同样的路径",
							"在「存储来源」页点「拉取 EA 体检」核实；换成共享挂载最稳",
							source))
						continue
					}
					sharedSources = append(sharedSources, source)
					continue
				}
				problems = append(problems, reachProblem("warn", "host_local_unchecked",
					"「"+source+"」是本机路径类型的来源，还没在"+nodeHint()+"上体检过，无法确认那边也有同样的路径",
					"在「存储来源」页点「拉取 EA 体检」核实；换成共享挂载最稳",
					source))
				continue
			}
			problems = append(problems, reachProblem("warn", "local_path_unchecked",
				"来源「"+source+"」填的是本机目录：面板扫描没问题，但"+nodeHint()+"上如果没有同样的路径，客户端会看得到条目却播不了",
				"把来源换成共享挂载（WebDAV / rclone / 115 / AList），或确认两台机器挂载的是同一份存储",
				source))
		}
	}

	if onOther && len(sharedSources) > 0 && rc.playback == "ea" {
		for _, source := range sharedSources {
			mount := mountForSource(source)
			if mount == nil {
				continue
			}
			item := rc.eaHealth[mount.ID]
			if item != nil {
				if okv, isBool := item["ok"].(bool); isBool && !okv {
					msg := "探测失败"
					if mv, ok2 := item["message"].(string); ok2 && mv != "" {
						msg = mv
					}
					problems = append(problems, reachProblem("bad", "mount_unreachable_on_node",
						"「"+source+"」在"+nodeHint()+"上读不到："+truncateRunesBiz(msg, 120),
						"在「存储来源」页点「拉取 EA 体检」看具体报错（地址 / 账号 / 权限），再修好这条挂载",
						source))
				} else if _, hasOk := item["ok"]; !hasOk || item["ok"] == nil {
					problems = append(problems, reachProblem("warn", "mount_unchecked",
						"「"+source+"」还没在"+nodeHint()+"上体检过，无法确认那边能读到这份存储",
						"在「存储来源」页点「拉取 EA 体检」核实（EA 与面板的地址、账号必须都填对）",
						source))
				}
			} else {
				problems = append(problems, reachProblem("warn", "mount_unchecked",
					"「"+source+"」还没在"+nodeHint()+"上体检过，无法确认那边能读到这份存储",
					"在「存储来源」页点「拉取 EA 体检」核实（EA 与面板的地址、账号必须都填对）",
					source))
			}
		}
	}

	if rc.playback == "external" && len(localSources) > 0 {
		problems = append(problems, reachProblem("warn", "external_emby_local_path",
			"当前入口是已有的 Emby 服务器：它按自己的媒体库出流，看不到这台机器的本机目录",
			"这台机器的路径只对「面板自己出流」有意义；已有 Emby 请用它自己的库", ""))
	}

	level := "ok"
	order := map[string]int{"ok": 0, "warn": 1, "bad": 2}
	var primary *PyObj
	for _, p := range problems {
		lv, _ := p.Vals["level"].(string)
		if order[lv] > order[level] {
			level = lv
		}
		if primary == nil && lv == "bad" {
			primary = p
		}
	}
	if primary == nil && len(problems) > 0 {
		primary = problems[0]
	}
	msg := "出流节点能拿到这条库的内容"
	code, fix := "", ""
	if primary != nil {
		msg, _ = primary.Vals["message"].(string)
		code, _ = primary.Vals["code"].(string)
		fix, _ = primary.Vals["fix"].(string)
	}
	targetsAny := make([]any, len(targetNames))
	for i, n := range targetNames {
		targetsAny[i] = n
	}
	localAny := make([]any, len(localSources))
	for i, v := range localSources {
		localAny[i] = v
	}
	sharedAny := make([]any, len(sharedSources))
	for i, v := range sharedSources {
		sharedAny[i] = v
	}
	probAny := make([]any, len(problems))
	for i, p := range problems {
		probAny[i] = p
	}
	out.Set("level", level)
	out.Set("code", code)
	out.Set("message", msg)
	out.Set("fix", fix)
	out.Set("playback", rc.playback)
	out.Set("playback_label", rc.label)
	out.Set("targets", targetsAny)
	out.Set("local_sources", localAny)
	out.Set("shared_sources", sharedAny)
	out.Set("upstream_sources", []any{})
	out.Set("problems", probAny)
	out.Set("checked_at", rc.eaHealthAt)
	return out
}

// ---------- portal list_libraries ----------

type libRowFull struct {
	ID                  int64
	GUID                *string
	Name                string
	CollectionType      *string
	Kind                string
	Paths               *string
	StorageBackends     *string
	MountIDs            *string
	IsEnabled           bool
	IsScanning          bool
	ScrapePolicy        *string
	IsVirtual           bool
	Platform            *string
	CoverPath           *string
	CoverTemplate       *string
	CoverTitle          *string
	CoverSubtitle       *string
	CoverAutoRegen      bool
	CoverSource         *string
	CoverRefreshMode    *string
	IncrementalScan     *bool
	FSWatch             *bool
	MergeSame           *bool
	EnableMerge         *bool
	DirectPlay          *bool
	MetadataLanguage    *string
	PosterLanguage      *string
	PosterTextlessFirst *bool
	Account115ID        *int64
	LastScanAt          *time.Time
	ScanStatus          *string
	ScanError           *string
	ScanStats           *string
	ScanProgress        *string
	ItemCount           int64
	RealmID             *int64
	NodeID              *int64
	DynamicRule         *string
	RefreshStats        *string
	LastRefreshAt       *time.Time
	LastRefreshStatus   *string
	LastRefreshError    *string
	NextRefreshAt       *time.Time
}

const libColsFull = `id, guid, name, collection_type, COALESCE(kind,'local'), paths,
	storage_backends, mount_ids, is_enabled, is_scanning, scrape_policy,
	COALESCE(is_virtual,false), platform, cover_path, cover_template,
	cover_title, cover_subtitle, COALESCE(cover_auto_regen,false),
	cover_source, cover_refresh_mode, incremental_scan, fs_watch, merge_same,
	enable_merge, direct_play, metadata_language, poster_language,
	poster_textless_first, account_115_id, last_scan_at, scan_status,
	scan_error, scan_stats, scan_progress, COALESCE(item_count,0), realm_id,
	node_id, dynamic_rule, refresh_stats, last_refresh_at,
	last_refresh_status, last_refresh_error, next_refresh_at`

func scanLibRowFull(rows pgx.Rows) (*libRowFull, error) {
	l := &libRowFull{}
	// is_enabled/is_scanning/is_virtual/cover_auto_regen 可空
	// （审计 R4）：指针中转扫，NULL 按 Python falsy 落 false。
	// is_virtual/cover_auto_regen 在 libColsFull 里虽有
	// COALESCE 兜底，扫描器本体不依赖调用方列单，一并硬化。
	var isEnabled, isScanning, isVirtual, coverAutoRegen *bool
	err := rows.Scan(&l.ID, &l.GUID, &l.Name, &l.CollectionType, &l.Kind,
		&l.Paths, &l.StorageBackends, &l.MountIDs, &isEnabled, &isScanning,
		&l.ScrapePolicy, &isVirtual, &l.Platform, &l.CoverPath,
		&l.CoverTemplate, &l.CoverTitle, &l.CoverSubtitle, &coverAutoRegen,
		&l.CoverSource, &l.CoverRefreshMode, &l.IncrementalScan, &l.FSWatch,
		&l.MergeSame, &l.EnableMerge, &l.DirectPlay, &l.MetadataLanguage,
		&l.PosterLanguage, &l.PosterTextlessFirst, &l.Account115ID,
		&l.LastScanAt, &l.ScanStatus, &l.ScanError, &l.ScanStats,
		&l.ScanProgress, &l.ItemCount, &l.RealmID, &l.NodeID, &l.DynamicRule,
		&l.RefreshStats, &l.LastRefreshAt, &l.LastRefreshStatus,
		&l.LastRefreshError, &l.NextRefreshAt)
	if err != nil {
		return nil, err
	}
	if isEnabled != nil {
		l.IsEnabled = *isEnabled
	}
	if isScanning != nil {
		l.IsScanning = *isScanning
	}
	if isVirtual != nil {
		l.IsVirtual = *isVirtual
	}
	if coverAutoRegen != nil {
		l.CoverAutoRegen = *coverAutoRegen
	}
	return l, nil
}

func boolOr(v *bool, def bool) bool {
	if v == nil {
		return def
	}
	return *v
}

// dynamicPayload 对齐 dynamic_library.library_dynamic_payload。
func dynamicPayload(l *libRowFull) any {
	if l.Kind != "dynamic" {
		return nil
	}
	var stats any
	if l.RefreshStats != nil && *l.RefreshStats != "" {
		if v, err := ParsePyJSON([]byte(*l.RefreshStats)); err == nil {
			stats = v
		}
	}
	var rule any
	if l.DynamicRule != nil && *l.DynamicRule != "" {
		if v, err := ParsePyJSON([]byte(*l.DynamicRule)); err == nil {
			rule = v
		}
	}
	o := newPyObj()
	o.Set("rule", rule)
	o.Set("last_refresh_at", isoFullOrNil(l.LastRefreshAt))
	o.Set("last_refresh_status", strOrNil(l.LastRefreshStatus))
	o.Set("last_refresh_error", strOrNil(l.LastRefreshError))
	o.Set("next_refresh_at", isoFullOrNil(l.NextRefreshAt))
	o.Set("member_count", PyNum{Raw: itoa64(l.ItemCount)})
	o.Set("refresh_stats", stats)
	return o
}

// scanResultPayload 对齐 scanner.scan_result_payload + _scan_metrics。
func scanResultPayload(l *libRowFull) any {
	status := ""
	if l.ScanStatus != nil {
		status = *l.ScanStatus
	}
	if status == "" && l.LastScanAt == nil {
		return nil
	}
	stats := decodeStatsObj(l.ScanStats)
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
	o := newPyObj()
	if status == "" {
		status = "success"
	}
	o.Set("status", status)
	o.Set("finished_at", isoFullOrNil(l.LastScanAt))
	var dur any
	if stats != nil {
		if dv, ok := stats.Vals["duration_ms"]; ok && dv != nil {
			dur = PyNum{Raw: itoa64(pyIntOf(dv))}
		}
	}
	o.Set("duration_ms", dur)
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
	o.Set("error", strOrNil(l.ScanError))
	return o
}

var fuseFSTypes = map[string]bool{
	"fuse": true, "fuseblk": true, "fuse.sshfs": true, "fuse.rclone": true,
	"fuse.rclonefs": true, "fuse.glusterfs": true, "fuse.portal": true,
	"rclone": true, "sshfs": true, "ntfs-3g": true, "ntfs3": true,
	"exfat": true, "cifs": true, "smb3": true, "afpfs": true, "davfs": true,
	"gfs2": true, "ceph": true, "9p": true, "virtiofs": true,
}

// fstypeOf 对齐 fs_watcher.fstype_of（/proc/self/mountinfo 最长前缀）。
func fstypeOf(path string) string {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return ""
	}
	best := ""
	bestLen := 0
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		mp := fields[4]
		// mountinfo 的 fstype 在 " - " 分隔之后第一段。
		sep := strings.Index(line, " - ")
		if sep < 0 {
			continue
		}
		rest := strings.Fields(line[sep+3:])
		if len(rest) < 1 {
			continue
		}
		fstype := rest[0]
		mp = strings.ReplaceAll(mp, "\\040", " ")
		if path == mp || strings.HasPrefix(path, strings.TrimRight(mp, "/")+"/") {
			if len(mp) >= bestLen {
				best, bestLen = fstype, len(mp)
			}
		}
	}
	return best
}

// localReadState 对齐 portal._local_read_state。
func localReadState(l *libRowFull) *bool {
	var ok *bool
	missing := false
	denied := false
	remote := false
	for _, raw := range splitLibraryPaths(l.Paths) {
		if _, _, isMount := parseMountPath(raw); isMount || !strings.HasPrefix(raw, "/") {
			remote = true
			continue
		}
		if fst := fstypeOf(raw); fst != "" && fuseFSTypes[fst] {
			remote = true
			continue
		}
		f, err := os.Open(raw)
		if err != nil {
			if os.IsNotExist(err) {
				missing = true
			} else if os.IsPermission(err) {
				denied = true
			} else if enotdir(err) {
				missing = true
			} else {
				denied = true
			}
			continue
		}
		_, rerr := f.Readdirnames(1)
		f.Close()
		if rerr != nil && rerr.Error() != "EOF" {
			if os.IsPermission(rerr) {
				denied = true
			} else if os.IsNotExist(rerr) {
				missing = true
			} else {
				denied = true
			}
			continue
		}
		t := true
		ok = &t
	}
	_ = remote
	if missing || denied {
		f := false
		return &f
	}
	return ok
}

func enotdir(err error) bool {
	return errors.Is(err, syscall.ENOTDIR)
}

// listLibrariesBuilder 对齐 portal.list_libraries（realm 参数 nil=活动服）。
func (s *Server) listLibrariesBuilder(ctx context.Context, realmParam *int64) (*PyObj, error) {
	var scopeID *int64
	if realmParam != nil && *realmParam == 0 {
		scopeID = nil
	} else if realmParam != nil {
		scopeID = realmParam
	} else {
		id := s.activeRealmIDBiz(ctx)
		scopeID = &id
	}
	q := `SELECT ` + libColsFull + ` FROM emby_libraries WHERE 1=1`
	args := []any{}
	if scopeID != nil {
		args = append(args, *scopeID)
		q += ` AND (realm_id IS NULL OR realm_id=$` + itoa(len(args)) + `)`
	}
	q += ` ORDER BY id`
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	libs := []*libRowFull{}
	for rows.Next() {
		l, err := scanLibRowFull(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		libs = append(libs, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// 节点（kind='ea' 全量）、服名、挂载、来源显示名。
	nodes := map[int64]*serverRowLite{}
	if nrows, err := s.queryServerRows(ctx, "ea", nil); err == nil {
		for _, n := range nrows {
			nodes[n.ID] = n
		}
	}
	realmNames := map[int64]string{}
	{
		rrows, err := s.pool.Query(ctx, `SELECT id, name FROM server_realms`)
		if err == nil {
			for rrows.Next() {
				var id int64
				var name string
				if err := rrows.Scan(&id, &name); err == nil {
					realmNames[id] = name
				}
			}
			rrows.Close()
		}
	}
	mounts := map[int64]*mountRowLite{}
	if mrows, err := s.queryMountRows(ctx, nil); err == nil {
		for _, m := range mrows {
			mounts[m.ID] = m
		}
	}
	sourceNames := map[int64]map[[2]any]string{}
	{
		srows, err := s.pool.Query(ctx,
			`SELECT library_id, mount_id, sub_path, display_name FROM library_sources`)
		if err == nil {
			for srows.Next() {
				var libID int64
				var mountID *int64
				var subPath, disp *string
				if err := srows.Scan(&libID, &mountID, &subPath, &disp); err != nil {
					continue
				}
				name := ""
				if disp != nil {
					name = strings.TrimSpace(*disp)
				}
				if name == "" {
					continue
				}
				if sourceNames[libID] == nil {
					sourceNames[libID] = map[[2]any]string{}
				}
				var mk any
				if mountID != nil {
					mk = *mountID
				}
				sp := ""
				if subPath != nil {
					sp = *subPath
				}
				sourceNames[libID][[2]any{mk, sp}] = name
			}
			srows.Close()
		}
	}

	reachCtxs := map[int64]*reachCtx{}
	reachCtxFor := func(libRealm *int64) *reachCtx {
		key := int64(0)
		if libRealm != nil {
			key = *libRealm
		}
		if rc, ok := reachCtxs[key]; ok {
			return rc
		}
		var rp *int64
		if libRealm != nil {
			rp = libRealm
		} else {
			rp = scopeID
		}
		rc := s.buildReachCtx(ctx, rp)
		reachCtxs[key] = rc
		return rc
	}

	libArr := []any{}
	for _, lib := range libs {
		o := newPyObj()
		o.Set("id", PyNum{Raw: itoa64(lib.ID)})
		o.Set("guid", strOrNil(lib.GUID))
		o.Set("name", lib.Name)
		o.Set("collection_type", strOrNil(lib.CollectionType))
		kind := lib.Kind
		if kind == "" {
			kind = "local"
		}
		o.Set("kind", kind)
		o.Set("dynamic", dynamicPayload(lib))
		pathsArr := []any{}
		if lib.Paths != nil {
			for _, p := range strings.Split(*lib.Paths, ",") {
				if p != "" {
					pathsArr = append(pathsArr, p)
				}
			}
		}
		o.Set("paths", pathsArr)
		o.Set("path_entries", libraryPathEntries(lib.Paths, lib.StorageBackends, mounts, sourceNames[lib.ID]))
		if lr := localReadState(lib); lr == nil {
			o.Set("local_dirs_readable", nil)
		} else {
			o.Set("local_dirs_readable", *lr)
		}
		mids := parseIDList(strPtrVal(lib.MountIDs))
		midArr := make([]any, len(mids))
		for i, m := range mids {
			midArr[i] = PyNum{Raw: itoa64(m)}
		}
		o.Set("mount_ids", midArr)
		o.Set("is_enabled", lib.IsEnabled)
		o.Set("is_scanning", lib.IsScanning)
		// scan_live：进程内任务（biz 恒无）→ running 时 "other" 形态。
		var live any
		if lib.ScanStatus != nil && *lib.ScanStatus == "running" {
			lo := newPyObj()
			lo.Set("library_id", PyNum{Raw: itoa64(lib.ID)})
			lo.Set("name", lib.Name)
			lo.Set("state", "running")
			lo.Set("source", "other")
			lo.Set("message", "正在由归属节点扫描（进度只在执行那台机器上）")
			lo.Set("progress", decodeProgressObj(lib.ScanProgress))
			live = lo
		}
		o.Set("scan_live", live)
		o.Set("scrape_policy", normalizeScrapePolicyBiz(strPtrVal(lib.ScrapePolicy)))
		o.Set("is_virtual", lib.IsVirtual)
		o.Set("platform", strOrNil(lib.Platform))
		var coverURL any
		if lib.CoverPath != nil && *lib.CoverPath != "" {
			coverURL = "/api/admin/emby/libraries/" + itoa64(lib.ID) + "/cover"
		}
		o.Set("cover_url", coverURL)
		o.Set("cover_template", strOrNil(lib.CoverTemplate))
		o.Set("cover_title", strOrNil(lib.CoverTitle))
		o.Set("cover_subtitle", strOrNil(lib.CoverSubtitle))
		o.Set("cover_auto_regen", lib.CoverAutoRegen)
		o.Set("cover_source", coverSourceOf(lib))
		o.Set("cover_refresh_mode", coverRefreshModeOf(lib))
		o.Set("incremental_scan", boolOr(lib.IncrementalScan, true))
		o.Set("fs_watch", boolOr(lib.FSWatch, true))
		o.Set("merge_same", boolOr(lib.MergeSame, true))
		o.Set("enable_merge", boolOr(lib.EnableMerge, false))
		o.Set("direct_play", boolOr(lib.DirectPlay, false))
		o.Set("metadata_language", strOrNil(lib.MetadataLanguage))
		o.Set("poster_language", strOrNil(lib.PosterLanguage))
		o.Set("poster_textless_first", boolOr(lib.PosterTextlessFirst, false))
		o.Set("account_115_id", intOrNil(lib.Account115ID))
		o.Set("last_scan_at", isoFullOrNil(lib.LastScanAt))
		o.Set("last_scan", scanResultPayload(lib))
		o.Set("item_count", PyNum{Raw: itoa64(lib.ItemCount)})
		o.Set("realm_id", intOrNil(lib.RealmID))
		realmName := ""
		if lib.RealmID != nil {
			realmName = realmNames[*lib.RealmID]
		}
		o.Set("realm_name", realmName)
		o.Set("node_id", intOrNil(lib.NodeID))
		nodeName := ""
		var nodeOnline any
		if lib.NodeID != nil {
			if n, ok := nodes[*lib.NodeID]; ok {
				nodeName = n.Name
				// Python: nodes[id].last_check_ok is True → bool。
				nodeOnline = n.LastCheckOK != nil && *n.LastCheckOK
			}
		}
		o.Set("node_name", nodeName)
		o.Set("node_online", nodeOnline)
		o.Set("playback", s.libraryReachability(reachCtxFor(lib.RealmID), lib))
		libArr = append(libArr, o)
	}

	out := newPyObj()
	out.Set("libraries", libArr)
	out.Set("realm_id", intOrNil(scopeID))
	out.Set("active_realm_id", PyNum{Raw: itoa64(s.activeRealmIDBiz(ctx))})
	policies := []any{}
	for _, p := range [][2]string{
		{"missing_only", "仅缺失时刮削"}, {"3m", "3 个月重刮"},
		{"6m", "半年重刮"}, {"1y", "一年重刮"}, {"all", "全部重刮"},
	} {
		po := newPyObj()
		po.Set("value", p[0])
		po.Set("label", p[1])
		policies = append(policies, po)
	}
	out.Set("scrape_policies", policies)
	backends := []any{}
	for _, b := range storageBackendLabels {
		bo := newPyObj()
		bo.Set("value", b[0])
		bo.Set("label", b[1])
		backends = append(backends, bo)
	}
	out.Set("storage_backends", backends)
	return out, nil
}

// normalizeScrapePolicyBiz 对齐 scanner.normalize_scrape_policy。
func normalizeScrapePolicyBiz(v string) string {
	switch v {
	case "missing_only", "3m", "6m", "1y", "all":
		return v
	}
	return "missing_only"
}

// coverSourceOf 对齐 library_covers.cover_source_of。
func coverSourceOf(l *libRowFull) any {
	raw := ""
	if l.CoverSource != nil {
		raw = strings.TrimSpace(*l.CoverSource)
	}
	if raw == "generated" || raw == "upload" {
		return raw
	}
	if l.CoverPath == nil || *l.CoverPath == "" {
		return nil
	}
	if l.CoverTemplate != nil && *l.CoverTemplate != "" {
		return "generated"
	}
	return "upload"
}

// coverRefreshModeOf 对齐 library_covers.cover_refresh_mode_of。
func coverRefreshModeOf(l *libRowFull) string {
	raw := ""
	if l.CoverRefreshMode != nil {
		raw = strings.TrimSpace(*l.CoverRefreshMode)
	}
	switch raw {
	case "off", "on_new", "daily":
		return raw
	}
	if l.CoverAutoRegen {
		return "on_new"
	}
	return "off"
}

// ---------- servers summary（servers.py registry.summary） ----------

var serverKindMeta = []struct {
	Value, Label, Short, Group string
	Activatable                bool
}{
	{"ea", "后端服（EA）", "后端服", "播放", true},
	{"emby", "已有 Emby 服", "Emby 服", "播放", true},
	{"moviepilot", "MoviePilot", "MoviePilot", "内容自动化", false},
	{"qbittorrent", "qBittorrent", "qB 下载器", "内容自动化", false},
}

var serverPushTargets = []string{"moviepilot", "qbittorrent"}

// serversSummaryBuilder 对齐 servers.summary（realm_id=None 跨服汇总）。
func (s *Server) serversSummaryBuilder(ctx context.Context) (*PyObj, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, kind, is_enabled, is_active, last_check_ok, name, url
		 FROM remote_servers ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type srow struct {
		id              int64
		kind            string
		enabled, active bool
		ok              *bool
		name, url       string
	}
	all := []srow{}
	for rows.Next() {
		var r srow
		// is_enabled/is_active 可空口径：指针中转扫，NULL 按
		// falsy 落 false（R7 硬化）。
		var isEnabled, isActive *bool
		if err := rows.Scan(&r.id, &r.kind, &isEnabled, &isActive, &r.ok,
			&r.name, &r.url); err != nil {
			return nil, err
		}
		if isEnabled != nil {
			r.enabled = *isEnabled
		}
		if isActive != nil {
			r.active = *isActive
		}
		all = append(all, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	byKind := newPyObj()
	for _, meta := range serverKindMeta {
		total, enabled, reachable := 0, 0, 0
		var current *srow
		for i := range all {
			r := &all[i]
			if r.kind != meta.Value {
				continue
			}
			total++
			if r.enabled {
				enabled++
			}
			if r.ok != nil && *r.ok {
				reachable++
			}
			if current == nil && r.active && r.enabled {
				current = r
			}
		}
		ko := newPyObj()
		ko.Set("kind", meta.Value)
		ko.Set("label", meta.Label)
		ko.Set("short", meta.Short)
		ko.Set("group", meta.Group)
		ko.Set("activatable", meta.Activatable)
		ko.Set("total", PyNum{Raw: itoa(total)})
		ko.Set("enabled", PyNum{Raw: itoa(enabled)})
		ko.Set("reachable", PyNum{Raw: itoa(reachable)})
		if current != nil {
			ko.Set("active_id", PyNum{Raw: itoa64(current.id)})
			ko.Set("active_name", current.name)
			ko.Set("active_url", current.url)
		} else {
			ko.Set("active_id", nil)
			ko.Set("active_name", "")
			ko.Set("active_url", "")
		}
		byKind.Set(meta.Value, ko)
	}
	reachable, unchecked := 0, 0
	for _, r := range all {
		if r.ok != nil && *r.ok {
			reachable++
		}
		if r.ok == nil {
			unchecked++
		}
	}
	pushReady := []any{}
	for _, k := range serverPushTargets {
		for _, r := range all {
			if r.kind == k && r.enabled && r.ok != nil && *r.ok {
				pushReady = append(pushReady, k)
				break
			}
		}
	}
	out := newPyObj()
	out.Set("kinds", byKind)
	out.Set("total", PyNum{Raw: itoa(len(all))})
	out.Set("reachable", PyNum{Raw: itoa(reachable)})
	out.Set("unchecked", PyNum{Raw: itoa(unchecked)})
	out.Set("realm_id", nil)
	out.Set("push_ready", pushReady)
	return out, nil
}

// ---------- realms overview（realms.stats / realms_overview） ----------

// realmsOverviewBuilder 对齐 api/realms.realms_overview + _summary。
func (s *Server) realmsOverviewBuilder(ctx context.Context) (*PyObj, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, name, slug, url, is_active FROM server_realms
		 ORDER BY sort_order, id`)
	if err != nil {
		return nil, err
	}
	type rrow struct {
		id       int64
		name     string
		slug     string
		url      *string
		isActive bool
	}
	realms := []rrow{}
	for rows.Next() {
		var r rrow
		// is_active 可空口径：指针中转扫，NULL 按 falsy 落 false（R7 硬化）。
		var isActive *bool
		if err := rows.Scan(&r.id, &r.name, &r.slug, &r.url, &isActive); err != nil {
			rows.Close()
			return nil, err
		}
		if isActive != nil {
			r.isActive = *isActive
		}
		realms = append(realms, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	legacy, _ := s.legacyRealmID(ctx, s.pool)
	statsByID := map[int64]*PyObj{}
	arr := []any{}
	var sumLib, sumItems, sumPlans, sumActive, sumSubs, sumNodes, sumOnline, sumPending int64
	enabledRealms := 0
	for _, r := range realms {
		st, err := s.realmStats(ctx, nil, r.id)
		if err != nil {
			return nil, err
		}
		statsByID[r.id] = st
		sumLib += pyIntOf(st.Vals["libraries"])
		sumItems += pyIntOf(st.Vals["items"])
		sumPlans += pyIntOf(st.Vals["plans"])
		sumActive += pyIntOf(st.Vals["active_subscriptions"])
		sumSubs += pyIntOf(st.Vals["subscribers"])
		sumNodes += pyIntOf(st.Vals["nodes"])
		sumOnline += pyIntOf(st.Vals["nodes_online"])
		sumPending += pyIntOf(st.Vals["pending_requests"])
		if r.isActive {
			enabledRealms++
		}
		o := newPyObj()
		o.Set("id", PyNum{Raw: itoa64(r.id)})
		o.Set("name", r.name)
		o.Set("slug", r.slug)
		o.Set("url", strOrEmpty(r.url))
		o.Set("is_active", r.isActive)
		o.Set("is_default", r.id == legacy)
		o.Set("public_url", s.realmPublicURL(ctx, r.id, r.url))
		o.Set("stats", st)
		arr = append(arr, o)
	}
	summary := newPyObj()
	summary.Set("total_realms", PyNum{Raw: itoa(len(realms))})
	summary.Set("enabled_realms", PyNum{Raw: itoa(enabledRealms)})
	summary.Set("libraries", PyNum{Raw: itoa64(sumLib)})
	summary.Set("items", PyNum{Raw: itoa64(sumItems)})
	summary.Set("plans", PyNum{Raw: itoa64(sumPlans)})
	summary.Set("active_subscriptions", PyNum{Raw: itoa64(sumActive)})
	summary.Set("subscribers", PyNum{Raw: itoa64(sumSubs)})
	summary.Set("nodes", PyNum{Raw: itoa64(sumNodes)})
	summary.Set("nodes_online", PyNum{Raw: itoa64(sumOnline)})
	summary.Set("pending_requests", PyNum{Raw: itoa64(sumPending)})
	out := newPyObj()
	out.Set("realms", arr)
	out.Set("active_realm_id", PyNum{Raw: itoa64(s.activeRealmIDBiz(ctx))})
	out.Set("summary", summary)
	return out, nil
}

// hListLibraries 对齐 portal.list_libraries 端点本体
// （GET /api/admin/emby/libraries?realm_id=）：realm_id 缺省=活动服、
// 0=全部服、其他=指定服。响应体即 listLibrariesBuilder 的输出。
func (s *Server) hListLibraries(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	var realmParam *int64
	if raw := r.URL.Query().Get("realm_id"); raw != "" {
		n, ok := optQueryInt(w, r, "realm_id")
		if !ok {
			return
		}
		if n != nil {
			realmParam = n
		}
	}
	out, err := s.listLibrariesBuilder(r.Context(), realmParam)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
