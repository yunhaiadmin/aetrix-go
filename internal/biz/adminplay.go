package biz

// S5a F6 播放治理（api/playback_admin.py）：lines / risk / policy /
// stream-path-policies 导入与种子 / transfer-variants 三件 /
// direct-issue-logs。全部 get_current_admin（policy PUT 另有
// super-only 前缀规则，已在 currentAdmin 内）。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
)

// ---- lines（line_health.snapshot + line_stats 进程内计数） ----

// lineStats 是本进程播放计数（line_stats.py 口径：进程内、重启
// 清零）。biz 进程不经手播放字节，计数恒 0 —— 与 Python 的
// 「本进程」口径一致地如实报告本进程数字。
var lineStatsStartedAt = time.Now()

// playbackLinesCopy 生成播放路径卡的只读文案：按三个策略开关的
// 实际生效值组合出 302 直链 / 服务器中继口径。
func playbackLinesCopy(driveDirect, mountDirect, relay bool) (label, summary, scopeNote string) {
	if driveDirect || mountDirect {
		label = "302 直链"
		var parts []string
		if driveDirect {
			parts = append(parts, "Drive 文件 302 到谷歌直链（播放器自拉，字节不经本机）")
		}
		if mountDirect {
			parts = append(parts, "挂载源优先 302 直链（公网可直连且无需私有请求头，否则自动回落服务器中继）")
		}
		if relay {
			parts = append(parts, "服务器中继（自有盘/BYOS）已开启")
		} else {
			parts = append(parts, "服务器中继（自有盘/BYOS）已关闭")
		}
		summary = strings.Join(parts, "；") + "。"
		scopeNote = "流量计数只统计本进程（302 直链时代播放字节不经本机，出流量恒接近 0）。"
		return
	}
	label = "服务器中继"
	summary = "Drive 与挂载源的 302 直链均已关闭：挂载条目走挂载中继，字节经本机转发"
	if relay {
		summary += "；服务器中继（自有盘/BYOS）已开启。"
	} else {
		summary += "；服务器中继（自有盘/BYOS）已关闭。"
	}
	scopeNote = "流量计数只统计本进程（中继模式播放字节经本机，出流量即中继实测）。"
	return
}

func (s *Server) hPlaybackLines(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	label, summary, scopeNote := playbackLinesCopy(
		s.policyConfigBool(ctx, "drive_direct_play_enabled", true),
		s.policyConfigBool(ctx, "mount_direct_play_enabled", true),
		s.policyConfigBool(ctx, "drive_relay_enabled", false),
	)
	uptime := int64(time.Since(lineStatsStartedAt).Seconds())
	if uptime < 0 {
		uptime = 0
	}
	line := newPyObj()
	line.Set("line", "relay")
	line.Set("label", label)
	line.Set("requests", PyNum{Raw: "0"})
	line.Set("bytes_out", PyNum{Raw: "0"})
	line.Set("idle_seconds", nil)
	out := newPyObj()
	out.Set("path", "relay")
	out.Set("label", label)
	out.Set("summary", summary)
	out.Set("requests", PyNum{Raw: "0"})
	out.Set("bytes_out", PyNum{Raw: "0"})
	out.Set("idle_seconds", nil)
	out.Set("uptime_seconds", PyNum{Raw: itoa64(uptime)})
	out.Set("scope_note", scopeNote)
	out.Set("lines", []any{line})
	out.Set("total_users", PyNum{Raw: "0"})
	out.Set("default_line", "relay")
	writeJSON(w, 200, out)
}

// ---- risk（playback_risk.snapshot） ----

var riskCounterNames = []string{
	"redirect_302", "exists_cache_hit", "exists_cache_miss",
	"exists_404", "exists_503", "drive_403", "drive_429",
}

var riskStartedAt = time.Now()

// riskRedis 对齐 database.redis_client 的来源：REDIS_URL 单地址
// （缺省 redis://localhost:6379/0），连不上回 nil（回落本进程）。
func riskRedis() *redisClient {
	raw := os.Getenv("REDIS_URL")
	if raw == "" {
		raw = "redis://localhost:6379/0"
	}
	return redisClientFromURL(raw)
}

// pyRoundN 对齐 Python round(x, n)（银行家舍入）。
func pyRoundN(f float64, places int) float64 {
	mul := 1.0
	for i := 0; i < places; i++ {
		mul *= 10
	}
	return pyRoundEven(f*mul) / mul
}

func (s *Server) riskCounters() (*PyObj, string, any) {
	counters := newPyObj()
	vals := map[string]int64{}
	rc := riskRedis()
	if rc != nil {
		if raw, err := rc.do("HGETALL", "aetrix:playback_risk:counters"); err == nil {
			if arr, isArr := raw.([]any); isArr {
				m := map[string]string{}
				for i := 0; i+1 < len(arr); i += 2 {
					k, _ := arr[i].(string)
					v, _ := arr[i+1].(string)
					m[k] = v
				}
				parseOK := true
				for _, name := range riskCounterNames {
					rawV := m[name]
					if rawV == "" {
						vals[name] = 0
						continue
					}
					n, perr := strconv.ParseInt(strings.TrimSpace(rawV), 10, 64)
					if perr != nil {
						parseOK = false
						break
					}
					vals[name] = n
				}
				var since any
				if started := m["_started_at"]; started != "" {
					n, perr := strconv.ParseInt(strings.TrimSpace(started), 10, 64)
					if perr != nil {
						parseOK = false
					} else {
						since = PyNum{Raw: itoa64(n)}
					}
				}
				if !parseOK {
					goto processFallback
				}
				for _, name := range riskCounterNames {
					counters.Set(name, PyNum{Raw: itoa64(vals[name])})
				}
				return counters, "all_processes", since
			}
		}
	}
processFallback:
	for _, name := range riskCounterNames {
		counters.Set(name, PyNum{Raw: "0"})
	}
	return counters, "process", PyNum{Raw: itoa64(riskStartedAt.Unix())}
}

func (s *Server) hPlaybackRisk(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	counters, scope, since := s.riskCounters()
	var hit, miss int64
	if v, ok := counters.Get("exists_cache_hit"); ok {
		hit, _ = v.(PyNum).Int64()
	}
	if v, ok := counters.Get("exists_cache_miss"); ok {
		miss, _ = v.(PyNum).Int64()
	}
	var hitRate any
	if total := hit + miss; total > 0 {
		hitRate = pyNumOfFloat(pyRoundN(float64(hit)/float64(total), 4))
	}
	ttl := driveExistsCacheTTL()

	out := newPyObj()
	out.Set("scope", scope)
	out.Set("since", since)
	out.Set("counters", counters)
	out.Set("exists_cache_hit_rate", hitRate)
	out.Set("exists_cache_ttl_sec", PyNum{Raw: itoa64(ttl)})

	sessions, serr := s.riskActiveSessions(ctx)
	if serr != nil {
		out.Set("active_sessions", nil)
		out.Set("window_seconds", PyNum{Raw: "120"})
		out.Set("stack_threshold", PyNum{Raw: "2"})
		out.Set("stacked_items", PyNum{Raw: "0"})
		out.Set("top_items", []any{})
		out.Set("error", true)
		writeJSON(w, 200, out)
		return
	}
	for _, k := range sessions.Keys {
		v, _ := sessions.Get(k)
		out.Set(k, v)
	}
	writeJSON(w, 200, out)
}

// driveExistsCacheTTL 对齐 api.drive_exists_cache_ttl：env
// DRIVE_EXISTS_CACHE_TTL_SEC，默认 600，钳 [0, 86400]，非法回默认。
func driveExistsCacheTTL() int64 {
	raw := os.Getenv("DRIVE_EXISTS_CACHE_TTL_SEC")
	if raw == "" {
		return 600
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 600
	}
	if n < 0 {
		n = 0
	}
	if n > 86400 {
		n = 86400
	}
	return n
}

// riskActiveSessions 对齐 playback_risk.active_sessions（DB 口径）。
func (s *Server) riskActiveSessions(ctx context.Context) (*PyObj, error) {
	cutoff := nowNaive().Add(-120 * time.Second)
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_playback_sessions
		 WHERE ended_at IS NULL AND last_update_at >= $1`, cutoff).Scan(&total); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx,
		`SELECT item_id, count(DISTINCT user_id), count(id)
		 FROM emby_playback_sessions
		 WHERE ended_at IS NULL AND last_update_at >= $1
		 GROUP BY item_id
		 ORDER BY count(DISTINCT user_id) DESC, count(id) DESC
		 LIMIT 10`, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type agg struct {
		itemID   *int64
		viewers  int64
		sessions int64
	}
	var aggs []agg
	var itemIDs []int64
	for rows.Next() {
		var a agg
		if err := rows.Scan(&a.itemID, &a.viewers, &a.sessions); err != nil {
			return nil, err
		}
		aggs = append(aggs, a)
		if a.itemID != nil {
			itemIDs = append(itemIDs, *a.itemID)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	type meta struct {
		name       *string
		seriesName *string
		isDrive    bool
	}
	metas := map[int64]meta{}
	if len(itemIDs) > 0 {
		irows, err := s.pool.Query(ctx,
			`SELECT id, name, series_id, coalesce(drive_file_id, '')
			 FROM emby_items WHERE id = ANY($1)`, itemIDs)
		if err != nil {
			return nil, err
		}
		defer irows.Close()
		var seriesIDs []int64
		seriesOf := map[int64]*int64{}
		for irows.Next() {
			var id int64
			var name *string
			var seriesID *int64
			var dfid string
			if err := irows.Scan(&id, &name, &seriesID, &dfid); err != nil {
				return nil, err
			}
			metas[id] = meta{name: name, isDrive: strings.TrimSpace(dfid) != ""}
			seriesOf[id] = seriesID
			if seriesID != nil {
				seriesIDs = append(seriesIDs, *seriesID)
			}
		}
		seriesNames := map[int64]*string{}
		if len(seriesIDs) > 0 {
			srows, err := s.pool.Query(ctx,
				`SELECT id, name FROM emby_items WHERE id = ANY($1)`, seriesIDs)
			if err == nil {
				defer srows.Close()
				for srows.Next() {
					var id int64
					var name *string
					if err := srows.Scan(&id, &name); err == nil {
						seriesNames[id] = name
					}
				}
			}
		}
		for id, m := range metas {
			if sid := seriesOf[id]; sid != nil {
				m.seriesName = seriesNames[*sid]
				metas[id] = m
			}
		}
	}
	items := []any{}
	stacked := 0
	for _, a := range aggs {
		o := newPyObj()
		if a.itemID == nil {
			o.Set("item_id", nil)
		} else {
			o.Set("item_id", PyNum{Raw: itoa64(*a.itemID)})
		}
		var m meta
		if a.itemID != nil {
			m = metas[*a.itemID]
		}
		o.Set("name", strOrNil(m.name))
		o.Set("series_name", strOrNil(m.seriesName))
		o.Set("is_drive", m.isDrive)
		o.Set("viewers", PyNum{Raw: itoa64(a.viewers)})
		o.Set("sessions", PyNum{Raw: itoa64(a.sessions)})
		isStacked := a.viewers >= 2
		o.Set("stacked", isStacked)
		if isStacked {
			stacked++
		}
		items = append(items, o)
	}
	out := newPyObj()
	out.Set("active_sessions", PyNum{Raw: itoa64(total)})
	out.Set("window_seconds", PyNum{Raw: "120"})
	out.Set("stack_threshold", PyNum{Raw: "2"})
	out.Set("stacked_items", PyNum{Raw: itoa(stacked)})
	out.Set("top_items", items)
	return out, nil
}

// ---- policy（playback_policy） ----

// policyConfigBool 对齐 playback_policy._config_bool：
// store 热读（缺失/空 → 默认），其余 strip().lower() == "true"。
func (s *Server) policyConfigBool(ctx context.Context, key string, def bool) bool {
	raw := s.cfg.ReadValues(ctx, s.pool, []string{key},
		map[string]string{key: ""})[key]
	if strings.TrimSpace(raw) == "" {
		return def
	}
	return strings.ToLower(strings.TrimSpace(raw)) == "true"
}

// playbackPolicySpecs 是管理端可读写的播放策略键及缺省值（缺省与
// 消费方一致：直链默认开、中继默认关）。
var playbackPolicySpecs = []struct {
	Key string
	Def bool
}{
	{"drive_direct_play_enabled", true},
	{"drive_relay_enabled", false},
	{"mount_direct_play_enabled", true},
}

func (s *Server) policyPayload(ctx context.Context) *PyObj {
	p := newPyObj()
	for _, spec := range playbackPolicySpecs {
		p.Set(spec.Key, s.policyConfigBool(ctx, spec.Key, spec.Def))
	}
	return p
}

// collectPlaybackPolicyValues 从 PUT 的 policy 字典里按固定键表收集
// 已知策略键；未知键忽略（向前兼容），显式 null 跳过（不删行）。
func collectPlaybackPolicyValues(policy *PyObj) []bizcfg.KeyValue {
	values := make([]bizcfg.KeyValue, 0, len(playbackPolicySpecs))
	for _, spec := range playbackPolicySpecs {
		v, has := policy.Get(spec.Key)
		if !has || v == nil {
			continue
		}
		values = append(values, bizcfg.KeyValue{Key: spec.Key, Value: v})
	}
	return values
}

func (s *Server) hPlaybackPolicyGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	node := "panel"
	if n, err := s.seekHandlers().S.PlaybackNode(ctx, s.pool); err == nil {
		node = n
	}
	runtime := newPyObj()
	runtime.Set("playback_node", node)
	out := newPyObj()
	out.Set("policy", s.policyPayload(ctx))
	out.Set("keys", newPyObj())
	out.Set("runtime", runtime)
	writeJSON(w, 200, out)
}

func (s *Server) hPlaybackPolicyPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, ok := s.adminGuard(w, r)
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	policyVal, present := body.Get("policy")
	if !present || policyVal == nil {
		writeFieldErrors(w, []fieldError{{
			typ: "missing", loc: []any{"body", "policy"},
			msg: "Field required", input: body,
		}})
		return
	}
	policyObj, isObj := policyVal.(*PyObj)
	if !isObj {
		writeFieldErrors(w, []fieldError{{
			typ: "dict_type", loc: []any{"body", "policy"},
			msg: "Input should be a valid dictionary", input: policyVal,
		}})
		return
	}
	ctx := r.Context()
	values := collectPlaybackPolicyValues(policyObj)
	rawByKey := make(map[string]any, len(values))
	for _, kv := range values {
		rawByKey[kv.Key] = kv.Value
	}
	applied := newPyObj()
	appliedPlain := map[string]string{}
	if len(values) > 0 {
		descriptions := make(map[string]string, len(playbackPolicySpecs))
		for _, spec := range playbackPolicySpecs {
			descriptions[spec.Key] = "播放策略：" + spec.Key
		}
		saved, err := s.saveConfigTx(ctx, "playback", values, descriptions)
		if err != nil {
			writeConfigErr(w, err)
			return
		}
		for _, key := range saved {
			if norm := normalizedOf("playback", key, rawByKey[key]); norm != nil {
				applied.Set(key, *norm)
				appliedPlain[key] = *norm
			}
		}
	}
	// 失效本进程配置热读缓存（新值另由 SaveConfig 逐键失效）。
	s.cfg.Invalidate()
	details := map[string]any{"applied": appliedPlain}
	s.auditSync(ctx, admin.ID, "playback_policy_update",
		"system", nil, details, s.authlogClientIP(r))
	out := newPyObj()
	out.Set("success", true)
	out.Set("applied", applied)
	out.Set("policy", s.policyPayload(ctx))
	writeJSON(w, 200, out)
}

// ---- stream-path-policies 导入 / 种子 ----

type pathPolicy struct {
	mountID    int64
	prefix     string
	maxStreams int64
}

func normalizePathPrefix(raw any) (string, bool) {
	str, isStr := raw.(string)
	if !isStr {
		return "", false
	}
	prefix := strings.TrimSpace(str)
	if prefix == "" {
		return "", false
	}
	if !strings.HasPrefix(prefix, "/") {
		prefix = "/" + prefix
	}
	if len(prefix) > 1 {
		prefix = strings.TrimRight(prefix, "/")
	}
	if prefix == "" {
		prefix = "/"
	}
	return prefix, true
}

// parsePathPolicies 对齐 stream_limits.parse_policies（坏行跳过、
// 整体坏按无策略，永不抛）。
func parsePathPolicies(raw string) []pathPolicy {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parsed, err := ParsePyJSON([]byte(raw))
	if err != nil {
		return nil
	}
	arr, isArr := parsed.([]any)
	if !isArr {
		return nil
	}
	var out []pathPolicy
	for _, row := range arr {
		obj, isObj := row.(*PyObj)
		if !isObj {
			continue
		}
		mv, _ := obj.Get("mount_id")
		mountID, ok1 := laxInt(mv)
		sv, _ := obj.Get("max_streams")
		maxStreams, ok2 := laxInt(sv)
		pv, _ := obj.Get("prefix")
		prefix, ok3 := normalizePathPrefix(pv)
		if !ok1 || !ok2 || !ok3 || maxStreams < 1 {
			continue
		}
		out = append(out, pathPolicy{mountID: mountID, prefix: prefix, maxStreams: maxStreams})
	}
	return out
}

func (s *Server) hStreamPathImport(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, ok := s.adminGuard(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	raw := s.cfg.ReadValues(ctx, s.pool, []string{"stream_path_limits"},
		map[string]string{"stream_path_limits": ""})["stream_path_limits"]
	policies := parsePathPolicies(raw)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	imported, skipped := 0, 0
	for _, p := range policies {
		var exists bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM source_path_policies
			 WHERE mount_id = $1 AND path_prefix = $2)`,
			p.mountID, p.prefix).Scan(&exists); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		if exists {
			skipped++
			continue
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO source_path_policies
			   (mount_id, path_prefix, priority, max_concurrent_streams, created_at)
			 VALUES ($1, $2, 0, $3, $4)`,
			p.mountID, p.prefix, p.maxStreams, nowNaive()); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		imported++
	}
	result := newPyObj()
	result.Set("imported", PyNum{Raw: itoa(imported)})
	result.Set("skipped", PyNum{Raw: itoa(skipped)})
	details := map[string]any{
		"imported": int64(imported), "skipped": int64(skipped),
	}
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "stream_path_policies_import",
		ptrStr("system"), nil, details, ptrStr(s.authlogClientIP(r))); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("imported", PyNum{Raw: itoa(imported)})
	out.Set("skipped", PyNum{Raw: itoa(skipped)})
	writeJSON(w, 200, out)
}

func ptrStr(v string) *string { return &v }

func (s *Server) hStreamPathSeedTemplates(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	admin, ok := s.adminGuard(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	templates := newPyObj()
	details := map[string]any{}
	for _, name := range []string{"User", "RestrictedUser", "Admin"} {
		var id int64
		err := tx.QueryRow(ctx,
			`SELECT id FROM role_templates WHERE name = $1`, name).Scan(&id)
		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				s.acctSecDetail(w, err)
				return
			}
			if err := tx.QueryRow(ctx,
				`INSERT INTO role_templates (name, description, is_seed, created_at)
				 VALUES ($1, '', true, $2) RETURNING id`,
				name, nowNaive()).Scan(&id); err != nil {
				s.acctSecDetail(w, err)
				return
			}
		}
		templates.Set(name, PyNum{Raw: itoa64(id)})
		details[name] = id
	}
	if err := s.core.Audit.Write(ctx, tx, &admin.ID,
		"stream_path_policies_seed_templates", ptrStr("system"), nil,
		details, ptrStr(s.authlogClientIP(r))); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("templates", templates)
	writeJSON(w, 200, out)
}

// ---- transfer-variants（transfer_variant 服务面） ----

type transferError struct {
	kind string
	msg  string
}

func (e *transferError) Error() string { return e.msg }

// driveMountIDForItem 对齐 api._drive_mount_id_for_item：
// mount:// 路径 + 挂载存在/启用/类型 drive → DriveMount.drive_id
// （config.drive_id 覆盖优先，其次 path 的 drive:<id>）。
func (s *Server) driveMountIDForItem(ctx context.Context, filePath string) string {
	if !strings.HasPrefix(filePath, "mount://") {
		return ""
	}
	rest := filePath[len("mount://"):]
	mountIDStr, rel, _ := strings.Cut(rest, "/")
	if mountIDStr == "" {
		return ""
	}
	for _, c := range mountIDStr {
		if c < '0' || c > '9' {
			return ""
		}
	}
	mountID, err := strconv.ParseInt(mountIDStr, 10, 64)
	if err != nil {
		return ""
	}
	relPath := "/" + rel
	if strings.HasSuffix(strings.ToLower(relPath), ".strm") {
		return ""
	}
	var mountType, path string
	var configRaw *string
	var isEnabled *bool
	err = s.pool.QueryRow(ctx,
		`SELECT mount_type, coalesce(path, ''), config, is_enabled
		 FROM storage_mounts WHERE id = $1`, mountID).
		Scan(&mountType, &path, &configRaw, &isEnabled)
	if err != nil || isEnabled == nil || !*isEnabled || mountType != "drive" {
		return ""
	}
	pathDriveID := ""
	if strings.HasPrefix(strings.TrimSpace(path), "drive:") {
		pathDriveID = strings.TrimSpace(strings.TrimSpace(path)[len("drive:"):])
	}
	driveID := ""
	if configRaw != nil && strings.TrimSpace(*configRaw) != "" {
		if parsed, perr := ParsePyJSON([]byte(*configRaw)); perr == nil {
			if obj, isObj := parsed.(*PyObj); isObj {
				if dv, present := obj.Get("drive_id"); present && dv != nil {
					if truthy(dv) {
						driveID = strings.TrimSpace(PyStr(dv))
					}
				}
			}
		}
	}
	if driveID == "" {
		driveID = pathDriveID
	}
	return driveID
}

// truthy 对齐 Python 真值（字符串非空 / 数字非 0 / True）。
func truthy(v any) bool {
	switch t := v.(type) {
	case string:
		return t != ""
	case bool:
		return t
	case PyNum:
		f, err := strconv.ParseFloat(t.Raw, 64)
		return err == nil && f != 0
	case nil:
		return false
	}
	return true
}

// transferMasterEnabled 对齐 transfer_variant._env_on(
// "TRANSFER_VARIANT_ENABLED", "0")：不在 {0,false,no,off,""} 即开。
func transferMasterEnabled() bool {
	raw, present := os.LookupEnv("TRANSFER_VARIANT_ENABLED")
	if !present || raw == "" {
		raw = "0"
	}
	v := strings.ToLower(strings.TrimSpace(raw))
	return v != "0" && v != "false" && v != "no" && v != "off" && v != ""
}

func (s *Server) hTransferVariantTransfer(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, ok := s.adminGuard(w, r)
	if !ok {
		return
	}
	itemID, ok := parseIntParam(w, params["item_id"], []any{"path", "item_id"})
	if !ok {
		return
	}
	// body 可选（TransferRequest 默认 force=false）：空体按默认。
	force := false
	rawBody, _ := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if len(rawBody) > 0 {
		parsed, jerr := ParsePyJSON(rawBody)
		if jerr != nil {
			validationError(w, "json_invalid", []any{"body", jerr.Pos},
				"JSON decode error", newPyObj(), jerr.Msg)
			return
		}
		obj, isObj := parsed.(*PyObj)
		if !isObj {
			writeFieldErrors(w, []fieldError{{
				typ: "dict_type", loc: []any{"body"},
				msg: "Input should be a valid dictionary", input: parsed,
			}})
			return
		}
		fields, ok := validateFields(w, obj, []fieldSpec{
			{Name: "force", Kind: KindBool, Optional: true, HasDef: true, Def: false},
		})
		if !ok {
			return
		}
		force, _ = fields["force"].(bool)
	}
	ctx := r.Context()
	var filePath, driveFileID string
	err := s.pool.QueryRow(ctx,
		`SELECT coalesce(file_path, ''), coalesce(drive_file_id, '')
		 FROM emby_items WHERE id = $1 AND deleted_at IS NULL`, itemID).
		Scan(&filePath, &driveFileID)
	if err != nil {
		writeDetail(w, 404, "条目不存在")
		return
	}
	driveID := s.driveMountIDForItem(ctx, filePath)
	if driveID == "" {
		writeDetail(w, 409, "条目所在 Drive 盘不可定位")
		return
	}
	job, terr := s.createManualTransferJob(ctx, itemID, driveFileID, driveID, force)
	if terr != nil {
		status := 409
		if terr.kind == "no_drive_file" {
			status = 400
		}
		writeDetail(w, status, terr.msg)
		return
	}
	details := map[string]any{
		"job_id": job.id, "drive_id": driveID, "force": force,
	}
	s.auditSync(ctx, admin.ID, "transfer_variant_transfer",
		"emby_item", &itemID, details, "")
	out := newPyObj()
	out.Set("success", true)
	out.Set("job_id", PyNum{Raw: itoa64(job.id)})
	out.Set("item_id", PyNum{Raw: itoa64(itemID)})
	out.Set("status", job.status)
	writeJSON(w, 200, out)
}

type transferJob struct {
	id     int64
	status string
}

// createManualTransferJob 对齐 transfer_variant.create_manual_job
// （含 _stamp_job_cooldown 落字与 notify_transfer_wakeup 尽力唤醒）。
func (s *Server) createManualTransferJob(ctx context.Context, itemID int64, driveFileID, driveID string, force bool) (*transferJob, *transferError) {
	if !transferMasterEnabled() {
		return nil, &transferError{kind: "master_off", msg: "转存变体总闸未开"}
	}
	if strings.TrimSpace(driveFileID) == "" {
		return nil, &transferError{kind: "no_drive_file", msg: "条目没有 drive_file_id"}
	}
	var readyExists bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM emby_transfer_variants
		 WHERE item_id = $1 AND owner_scope = 'source' AND status = 'ready')`,
		itemID).Scan(&readyExists); err != nil {
		return nil, &transferError{kind: "error", msg: err.Error()}
	}
	if readyExists {
		return nil, &transferError{kind: "has_ready_variant", msg: "已有健康服主副本，不重复转存"}
	}
	now := nowNaive()
	if !force {
		var recent bool
		cutoff := now.Add(-86400 * time.Second)
		if err := s.pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM emby_transfer_jobs
			 WHERE item_id = $1 AND owner_scope = 'source' AND owner_ref IS NULL
			   AND (cooldown_until > $2
			        OR (cooldown_until IS NULL AND created_at >= $3)))`,
			itemID, now, cutoff).Scan(&recent); err != nil {
			return nil, &transferError{kind: "error", msg: err.Error()}
		}
		if recent {
			return nil, &transferError{kind: "throttled", msg: "24h 内已尝试过转存"}
		}
	}
	job := &transferJob{status: "pending"}
	cooldown := now.Add(86400 * time.Second)
	err := s.pool.QueryRow(ctx,
		`INSERT INTO emby_transfer_jobs
		   (item_id, trigger, drive_id, provider, owner_scope, status,
		    attempts, reschedule_count, created_at, updated_at, cooldown_until)
		 VALUES ($1, 'manual', $2, 'drive', 'source', 'pending', 0, 0, $3, $3, $4)
		 RETURNING id`,
		itemID, driveID, now, cooldown).Scan(&job.id)
	if err != nil {
		return nil, &transferError{kind: "error", msg: err.Error()}
	}
	// notify_transfer_wakeup：Redis publish 尽力唤醒（失败不回滚）。
	if rc := riskRedis(); rc != nil {
		channel := os.Getenv("TRANSFER_WORKER_WAKE_CHANNEL")
		if channel == "" {
			channel = "transfer:wake"
		}
		_, _ = rc.do("PUBLISH", channel, itoa64(job.id))
	}
	return job, nil
}

func (s *Server) hTransferVariantUnbind(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, ok := s.adminGuard(w, r)
	if !ok {
		return
	}
	itemID, ok := parseIntParam(w, params["item_id"], []any{"path", "item_id"})
	if !ok {
		return
	}
	ctx := r.Context()
	tag, err := s.pool.Exec(ctx,
		`UPDATE emby_transfer_variants SET status = 'released'
		 WHERE item_id = $1 AND status = 'ready'`, itemID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	released := tag.RowsAffected()
	if released == 0 {
		writeDetail(w, 404, "该条目无生效中的转存副本")
		return
	}
	details := map[string]any{"released": released}
	s.auditSync(ctx, admin.ID, "transfer_variant_unbind",
		"emby_item", &itemID, details, "")
	out := newPyObj()
	out.Set("success", true)
	out.Set("item_id", PyNum{Raw: itoa64(itemID)})
	out.Set("released", PyNum{Raw: itoa64(released)})
	writeJSON(w, 200, out)
}

func (s *Server) hTransferVariantsList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	limit, ok := optQueryInt(w, r, "limit")
	if !ok {
		return
	}
	lim := int64(50)
	if limit != nil {
		lim = *limit
	}
	if lim < 1 {
		lim = 1
	}
	if lim > 200 {
		lim = 200
	}
	rows, err := s.pool.Query(r.Context(),
		`SELECT id, item_id, source_file_id, variant_file_id,
			variant_drive_id, owner_scope, owner_ref, status, size_bytes,
			created_at, last_played_at, last_checked_at, stale_count
		 FROM emby_transfer_variants ORDER BY id DESC LIMIT $1`, lim)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		var id, itemID int64
		var srcFID, varFID string
		var varDrive, ownerRef *string
		var ownerScope, status string
		var sizeBytes *int64
		var created, lastPlayed, lastChecked *time.Time
		var staleCount int64
		if err := rows.Scan(&id, &itemID, &srcFID, &varFID, &varDrive,
			&ownerScope, &ownerRef, &status, &sizeBytes, &created,
			&lastPlayed, &lastChecked, &staleCount); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		o := newPyObj()
		o.Set("id", PyNum{Raw: itoa64(id)})
		o.Set("item_id", PyNum{Raw: itoa64(itemID)})
		o.Set("source_file_id", srcFID)
		o.Set("variant_file_id", varFID)
		o.Set("variant_drive_id", strOrNil(varDrive))
		o.Set("owner_scope", ownerScope)
		o.Set("owner_ref", strOrNil(ownerRef))
		o.Set("status", status)
		o.Set("size_bytes", intPtrOrNil(sizeBytes))
		o.Set("created_at", isoOrNil(created))
		o.Set("last_played_at", isoOrNil(lastPlayed))
		o.Set("last_checked_at", isoOrNil(lastChecked))
		o.Set("stale_count", PyNum{Raw: itoa64(staleCount)})
		items = append(items, o)
	}
	out := newPyObj()
	out.Set("items", items)
	writeJSON(w, 200, out)
}

func (s *Server) hTransferJobsList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	limit, ok := optQueryInt(w, r, "limit")
	if !ok {
		return
	}
	lim := int64(50)
	if limit != nil {
		lim = *limit
	}
	if lim < 1 {
		lim = 1
	}
	if lim > 200 {
		lim = 200
	}
	status := optQueryStr(r, "status")
	ctx := r.Context()
	q := `SELECT id, item_id, trigger, drive_id, status, attempts,
		error_kind, error_detail, next_retry_at, created_at, updated_at
		FROM emby_transfer_jobs`
	var args []any
	if status != nil && *status != "" {
		q += ` WHERE status = $1`
		args = append(args, *status)
	}
	q += fmt.Sprintf(` ORDER BY id DESC LIMIT $%d`, len(args)+1)
	args = append(args, lim)
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		var id, itemID, attempts int64
		var trigger, status string
		var driveID, errKind, errDetail *string
		var nextRetry, created, updated *time.Time
		if err := rows.Scan(&id, &itemID, &trigger, &driveID, &status,
			&attempts, &errKind, &errDetail, &nextRetry, &created, &updated); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		o := newPyObj()
		o.Set("id", PyNum{Raw: itoa64(id)})
		o.Set("item_id", PyNum{Raw: itoa64(itemID)})
		o.Set("trigger", trigger)
		o.Set("drive_id", strOrNil(driveID))
		o.Set("status", status)
		o.Set("attempts", PyNum{Raw: itoa64(attempts)})
		o.Set("error_kind", strOrNil(errKind))
		o.Set("error_detail", strOrNil(errDetail))
		o.Set("next_retry_at", isoOrNil(nextRetry))
		o.Set("created_at", isoOrNil(created))
		o.Set("updated_at", isoOrNil(updated))
		items = append(items, o)
	}
	out := newPyObj()
	out.Set("items", items)
	writeJSON(w, 200, out)
}

// ---- direct-issue-logs ----

// parseIssueTime 对齐 _parse_issue_time：ISO 解析、tz 后缀剥除、
// 非法回 (error) 由端点转 400。
func parseIssueTime(value *string, field string) (*time.Time, error) {
	if value == nil || *value == "" {
		return nil, nil
	}
	text := strings.TrimSpace(*value)
	if strings.HasSuffix(text, "Z") {
		text = text[:len(text)-1] + "+00:00"
	}
	t, err := parseIssueISODateTime(text)
	if err != nil {
		return nil, fmt.Errorf("%s 非法 ISO 时间：%s", field, *value)
	}
	naive := time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(),
		t.Second(), t.Nanosecond(), time.UTC)
	return &naive, nil
}

// parseIssueISODateTime 对齐 datetime.fromisoformat 的常用形态
// （日期 / 日期时间，含可选时区与小数秒；含纯日期形态，
// 与 tg.go 的 parseISODateTime 分开因后者不收纯日期）。
func parseIssueISODateTime(text string) (time.Time, error) {
	layouts := []string{
		"2006-01-02T15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02T15:04:05Z07:00",
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04",
		"2006-01-02 15:04",
		"2006-01-02",
	}
	for _, l := range layouts {
		if t, err := time.Parse(l, text); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid isoformat string: %q", text)
}

func (s *Server) hDirectIssueLogs(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	userID, ok := optQueryInt(w, r, "user_id")
	if !ok {
		return
	}
	itemID, ok := optQueryInt(w, r, "item_id")
	if !ok {
		return
	}
	limit, ok := optQueryInt(w, r, "limit")
	if !ok {
		return
	}
	since, err := parseIssueTime(optQueryStr(r, "since"), "since")
	if err != nil {
		writeDetail(w, 400, err.Error())
		return
	}
	until, err := parseIssueTime(optQueryStr(r, "until"), "until")
	if err != nil {
		writeDetail(w, 400, err.Error())
		return
	}
	lim := int64(50)
	if limit != nil && *limit != 0 {
		lim = *limit
	}
	if lim < 1 {
		lim = 1
	}
	if lim > 200 {
		lim = 200
	}
	ctx := r.Context()
	q := `SELECT id, created_at, user_id, item_id, variant_id,
		variant_file_id, via FROM emby_direct_issue_logs WHERE true`
	var args []any
	if userID != nil {
		args = append(args, *userID)
		q += fmt.Sprintf(" AND user_id = $%d", len(args))
	}
	if itemID != nil {
		args = append(args, *itemID)
		q += fmt.Sprintf(" AND item_id = $%d", len(args))
	}
	if since != nil {
		args = append(args, *since)
		q += fmt.Sprintf(" AND created_at >= $%d", len(args))
	}
	if until != nil {
		args = append(args, *until)
		q += fmt.Sprintf(" AND created_at <= $%d", len(args))
	}
	args = append(args, lim)
	q += fmt.Sprintf(" ORDER BY id DESC LIMIT $%d", len(args))
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer rows.Close()
	logs := []any{}
	for rows.Next() {
		var id, uid, iid int64
		var created *time.Time
		var variantID *int64
		var variantFID, via *string
		if err := rows.Scan(&id, &created, &uid, &iid, &variantID,
			&variantFID, &via); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		o := newPyObj()
		o.Set("id", PyNum{Raw: itoa64(id)})
		o.Set("created_at", isoOrNil(created))
		o.Set("user_id", PyNum{Raw: itoa64(uid)})
		o.Set("item_id", PyNum{Raw: itoa64(iid)})
		o.Set("variant_id", intPtrOrNil(variantID))
		o.Set("variant_file_id", strOrNil(variantFID))
		o.Set("via", strOrNil(via))
		logs = append(logs, o)
	}
	out := newPyObj()
	out.Set("logs", logs)
	writeJSON(w, 200, out)
}

var _ = pgx.ErrNoRows
var _ = fmt.Sprintf
