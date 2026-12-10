package biz

// 扫描/刮削治理杂项（api/admin_scrape.py 的 chase-new / auto-scan /
// douban / altmeta / unified-fallback / requeue / items 段）。
// 进程内状态（豆瓣封禁、drive_changes 本地线程）在 biz 进程恒为
// 新启形态，与新启 Python 一致（登记 §17）。

import (
	"context"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// parseIDList 对齐 mounts.parse_id_list：全角逗号转半角、去重保序、
// 脏值忽略、上限 2^63-1。
func parseIDList(raw string) []int64 {
	var out []int64
	seen := map[int64]bool{}
	for _, part := range strings.Split(strings.ReplaceAll(raw, "，", ","), ",") {
		part = strings.TrimSpace(part)
		if part == "" || !pyIsDigit(part) {
			continue
		}
		v, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			// Unicode 数字 int() 能收：逐位换算
			v2, ok := pyUnicodeInt(part)
			if !ok {
				continue
			}
			v = v2
		}
		if v > 0 && v <= 9223372036854775807 && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// unicodeDigitValue 取 Nd 数字值：常见数字区段的起始码点表。
var unicodeDigitBases = []rune{
	0x0030, 0x0660, 0x06F0, 0x07C0, 0x0966, 0x09E6, 0x0A66, 0x0AE6,
	0x0B66, 0x0BE6, 0x0C66, 0x0CE6, 0x0D66, 0x0DE6, 0x0E50, 0x0ED0,
	0x0F20, 0x1040, 0x1090, 0x17E0, 0x1810, 0x1946, 0x19D0, 0x1A80,
	0x1A90, 0x1B50, 0x1BB0, 0x1C40, 0x1C50, 0xA620, 0xA8D0, 0xA900,
	0xA9D0, 0xA9F0, 0xAA50, 0xABF0, 0xFF10,
}

func unicodeDigitValue(r rune) (int64, bool) {
	for _, base := range unicodeDigitBases {
		if r >= base && r <= base+9 {
			return int64(r - base), true
		}
	}
	return 0, false
}

func pyUnicodeInt(s string) (int64, bool) {
	var v int64
	for _, r := range s {
		d, ok := unicodeDigitValue(r)
		if !ok {
			return 0, false
		}
		v = v*10 + d
		if v < 0 {
			return 0, false
		}
	}
	return v, true
}

func joinIDs(ids []int64) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.FormatInt(id, 10)
	}
	return strings.Join(parts, ",")
}

// ---- chase-new（change_watcher） ----

const (
	cfgChaseEnabled  = "chase_new_enabled"
	cfgChaseInterval = "chase_new_interval"
	cfgChaseExcluded = "chase_new_excluded"
	cfgChaseLibs     = "chase_new_libraries"
	cfgChaseLastChk  = "chase_new_last_check"
	cfgChaseLastFnd  = "chase_new_last_found"
)

// chaseParseInterval 对齐 _parse_interval：解析失败 → 10，钳 [5,120]。
func chaseParseInterval(raw string) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		// Python int() 收 "10.0"? 不收 → ValueError → 默认。float 串失败。
		return 10
	}
	if n < 5 {
		return 5
	}
	if n > 120 {
		return 120
	}
	return n
}

func (s *Server) chaseEnabledLibraryIDs(ctx context.Context) ([]int64, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id FROM emby_libraries WHERE is_enabled = true`)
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

// chaseResolveExcluded 对齐 resolve_excluded（含旧键迁移写副作用）。
func (s *Server) chaseResolveExcluded(ctx context.Context) ([]int64, error) {
	excludedRaw, err := s.cfgFreshErr(ctx, cfgChaseExcluded)
	if err != nil {
		return nil, err
	}
	if excludedRaw != nil {
		return parseIDList(*excludedRaw), nil
	}
	libsRaw := s.cfgFresh(ctx, cfgChaseLibs, "")
	included := parseIDList(libsRaw)
	if len(included) == 0 {
		return []int64{}, nil
	}
	enabledIDs, err := s.chaseEnabledLibraryIDs(ctx)
	if err != nil {
		return nil, err
	}
	inc := map[int64]bool{}
	for _, id := range included {
		inc[id] = true
	}
	var excluded []int64
	for _, id := range enabledIDs {
		if !inc[id] {
			excluded = append(excluded, id)
		}
	}
	sortIDs(excluded)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err := s.storeWriteDesc(ctx, tx,
		map[string]string{cfgChaseExcluded: joinIDs(excluded), cfgChaseLibs: ""},
		map[string]string{}); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return excluded, nil
}

func sortIDs(ids []int64) {
	for i := 1; i < len(ids); i++ {
		for j := i; j > 0 && ids[j] < ids[j-1]; j-- {
			ids[j], ids[j-1] = ids[j-1], ids[j]
		}
	}
}

// chaseGetConfig 对齐 change_watcher.get_config。
func (s *Server) chaseGetConfig(ctx context.Context) (*PyObj, error) {
	excluded, err := s.chaseResolveExcluded(ctx)
	if err != nil {
		return nil, err
	}
	enabled := truthyDefault(s.cfgFresh(ctx, cfgChaseEnabled, "1"), true)
	interval := chaseParseInterval(s.cfgFresh(ctx, cfgChaseInterval, "10"))
	lastFound, _ := strconv.ParseInt(strings.TrimSpace(
		s.cfgFresh(ctx, cfgChaseLastFnd, "0")), 10, 64)
	return newPyObj().
		withKV("enabled", enabled).
		withKV("interval", interval).
		withKV("excluded", joinIDs(excluded)).
		withKV("libraries", "").
		withKV("last_check", s.cfgFresh(ctx, cfgChaseLastChk, "")).
		withKV("last_found", lastFound), nil
}

// driveChangesStatus 对齐 drive_changes.status（biz 无本地线程 →
// heartbeat/none 支）。
func (s *Server) driveChangesStatus(ctx context.Context) *PyObj {
	out := newPyObj()
	raw := s.cfgFresh(ctx, "drive_changes_heartbeat", "")
	if raw != "" {
		if v, err := ParsePyJSON([]byte(raw)); err == nil {
			if obj, isObj := v.(*PyObj); isObj && obj != nil {
				lastPoll, _ := obj.Get("last_poll_at")
				changes := int64(0)
				libs := int64(0)
				if c, ok2 := obj.Get("changes"); ok2 {
					changes = pyIntOf(c)
				}
				if l, ok2 := obj.Get("libraries"); ok2 {
					libs = pyIntOf(l)
				}
				running := false
				var lastPollOut any
				if ts, ok2 := lastPoll.(string); ok2 && ts != "" {
					if t, perr := time.Parse(time.RFC3339, ts); perr == nil {
						age := time.Since(t).Seconds()
						interval := driveChangesInterval()
						running = age < float64(3*interval)
						lastPollOut = t.Format("2006-01-02T15:04:05.999999-07:00")
					}
				}
				if lastPollOut == nil {
					if lastPoll != nil {
						lastPollOut = lastPoll
					}
				}
				out.withKV("running", running)
				out.withKV("last_poll", lastPollOut)
				out.withKV("last_changes", changes)
				out.withKV("last_libs_triggered", libs)
				out.withKV("heartbeat_source", "shared")
				return out
			}
		}
	}
	out.withKV("running", false)
	out.withKV("last_poll", nil)
	out.withKV("last_changes", int64(0))
	out.withKV("last_libs_triggered", int64(0))
	out.withKV("heartbeat_source", "none")
	return out
}

func driveChangesInterval() int64 {
	raw := strings.TrimSpace(os.Getenv("DRIVE_CHANGES_INTERVAL"))
	if raw == "" {
		return 300
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 300
	}
	if n < 60 {
		return 60
	}
	return n
}

func (s *Server) hChaseNewGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	cfg, err := s.chaseGetConfig(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.withKV("success", true)
	for _, k := range cfg.Keys {
		v, _ := cfg.Get(k)
		out.withKV(k, v)
	}
	out.withKV("drive_changes", s.driveChangesStatus(ctx))
	// 追新统计：异常回落空（Python try/except 口径）。
	runs := []any{}
	alerts := []any{}
	var totalFound int64
	rows, qerr := s.pool.Query(ctx, `
		SELECT id, started_at, finished_at, source, libs_checked,
		       files_listed, new_found, scans_triggered, status, error
		FROM chase_run ORDER BY id DESC LIMIT 10`)
	if qerr == nil {
		defer rows.Close()
		for rows.Next() {
			var id, libs, files, found, scans int64
			var started, finished *time.Time
			var source, status string
			var errText *string
			if rows.Scan(&id, &started, &finished, &source, &libs, &files,
				&found, &scans, &status, &errText) == nil {
				runs = append(runs, newPyObj().
					withKV("id", id).
					withKV("started_at", isoOrNil(started)).
					withKV("finished_at", isoOrNil(finished)).
					withKV("source", source).
					withKV("libs_checked", libs).
					withKV("files_listed", files).
					withKV("new_found", found).
					withKV("scans_triggered", scans).
					withKV("status", status).
					withKV("error", strOrNil(errText)))
			}
		}
	}
	arows, aerr := s.pool.Query(ctx, `
		SELECT source_key, consec_failures, last_error, last_ok_at
		FROM chase_source_state WHERE consec_failures >= 3`)
	if aerr == nil {
		defer arows.Close()
		for arows.Next() {
			var key string
			var fails int64
			var lastErr *string
			var lastOK *time.Time
			if arows.Scan(&key, &fails, &lastErr, &lastOK) == nil {
				alerts = append(alerts, newPyObj().
					withKV("source_key", key).
					withKV("consec_failures", fails).
					withKV("last_error", strOrNil(lastErr)).
					withKV("last_ok_at", isoOrNil(lastOK)))
			}
		}
	}
	if err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(SUM(new_found), 0) FROM chase_run`).Scan(&totalFound); err != nil {
		s.log.Warn("chase total found read failed", "error", err)
	}
	out.withKV("recent_runs", runs)
	out.withKV("alerts", alerts)
	out.withKV("total_found", totalFound)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hChaseNewSave(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		optBoolField("enabled"),
		intField("interval", 10, true),
		optStrField("excluded", -1),
		optStrField("libraries", -1),
	})
	if !ok {
		return
	}
	ctx := r.Context()
	var enabled bool
	if v := fields["enabled"]; v != nil {
		enabled = v.(bool)
	} else {
		enabled = truthyDefault(s.cfgFresh(ctx, cfgChaseEnabled, "1"), true)
	}
	interval := chaseParseInterval(strconv.FormatInt(fields["interval"].(int64), 10))
	var ids []int64
	if libsRaw := fields["libraries"]; libsRaw != nil && fields["excluded"] == nil {
		// 旧语义：included → excluded = 已启用库 - included
		included := parseIDList(libsRaw.(string))
		enabledIDs, err := s.chaseEnabledLibraryIDs(ctx)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		inc := map[int64]bool{}
		for _, id := range included {
			inc[id] = true
		}
		for _, id := range enabledIDs {
			if !inc[id] {
				ids = append(ids, id)
			}
		}
		sortIDs(ids)
	} else {
		ex := ""
		if fields["excluded"] != nil {
			ex = fields["excluded"].(string)
		}
		ids = parseIDList(ex)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err := s.storeWriteDesc(ctx, tx, map[string]string{
		cfgChaseEnabled:  b01(enabled),
		cfgChaseInterval: strconv.FormatInt(interval, 10),
		cfgChaseExcluded: joinIDs(ids),
		cfgChaseLibs:     "",
	}, map[string]string{}); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	cfg, err := s.chaseGetConfig(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.withKV("success", true)
	for _, k := range cfg.Keys {
		v, _ := cfg.Get(k)
		out.withKV(k, v)
	}
	writeJSON(w, http.StatusOK, out)
}

// ---- auto-scan ----

var autoScanTimeRe = regexp.MustCompile(`^([01]\d|2[0-3]):([0-5]\d)$`)

func parseAutoScanTime(v string) (string, bool) {
	m := autoScanTimeRe.FindStringSubmatch(strings.TrimSpace(v))
	if m == nil {
		return "", false
	}
	return m[1] + ":" + m[2], true
}

func (s *Server) autoScanConfig(ctx context.Context) *PyObj {
	enabled := truthyStrict(s.cfgFresh(ctx, "auto_scan_enabled", "1"))
	tm := s.cfgFresh(ctx, "auto_scan_time", "03:00")
	if parsed, ok := parseAutoScanTime(tm); ok {
		tm = parsed
	} else {
		tm = "03:00"
	}
	return newPyObj().
		withKV("enabled", enabled).
		withKV("time", tm).
		withKV("last_run", strings.TrimSpace(s.cfgFresh(ctx, "auto_scan_last_run", "")))
}

func (s *Server) hAutoScanGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	cfg := s.autoScanConfig(r.Context())
	out := newPyObj()
	out.withKV("success", true)
	for _, k := range cfg.Keys {
		v, _ := cfg.Get(k)
		out.withKV(k, v)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hAutoScanSave(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		optBoolField("enabled"),
		defStrField("time", "03:00", 0, -1),
	})
	if !ok {
		return
	}
	ctx := r.Context()
	var enabled bool
	if v := fields["enabled"]; v != nil {
		enabled = v.(bool)
	} else {
		enabled = truthyStrict(s.cfgFresh(ctx, "auto_scan_enabled", "1"))
	}
	timeStr := fields["time"].(string)
	parsed, valid := parseAutoScanTime(timeStr)
	if !valid {
		writeDetail(w, http.StatusBadRequest,
			"时间格式非法，应为 HH:MM（24 小时制），收到："+pyReprStr(timeStr))
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err := s.storeWriteDesc(ctx, tx, map[string]string{
		"auto_scan_enabled": b01(enabled),
		"auto_scan_time":    parsed,
	}, map[string]string{
		"auto_scan_enabled": "定时扫描开关（元数据与刮削）",
		"auto_scan_time":    "定时扫描每天执行时间（HH:MM，服务器本地时间）",
	}); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	cfg := s.autoScanConfig(ctx)
	out := newPyObj()
	out.withKV("success", true)
	for _, k := range cfg.Keys {
		v, _ := cfg.Get(k)
		out.withKV(k, v)
	}
	writeJSON(w, http.StatusOK, out)
}

// ---- douban / altmeta / unified-fallback ----

func (s *Server) hDoubanConfigGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	writeJSON(w, http.StatusOK, newPyObj().
		withKV("enabled", s.doubanEnabledFresh(ctx)).
		withKV("min_interval", pyNumOfFloat(s.doubanMinIntervalFresh(ctx))))
}

func (s *Server) hDoubanConfigSave(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		boolField("enabled", true),
	})
	if !ok {
		return
	}
	iv, ok := pyFloatField(w, body, "min_interval", 1.0)
	if !ok {
		return
	}
	if iv < 0 {
		iv = 0
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err := s.storeWriteDesc(ctx, tx, map[string]string{
		cfgDoubanEnabled: b01(fields["enabled"].(bool)),
		cfgDoubanRate:    pyFloatRepr(iv),
	}, map[string]string{
		cfgDoubanEnabled: "豆瓣中文兜底总开关",
		cfgDoubanRate:    "豆瓣请求最小间隔秒数",
	}); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, newPyObj().
		withKV("success", true).
		withKV("enabled", s.doubanEnabledFresh(ctx)).
		withKV("min_interval", pyNumOfFloat(iv)))
}

const (
	cfgAltmetaDoubanRate  = "altmeta_douban_rate"
	cfgAltmetaBangumiRate = "altmeta_bangumi_rate"
)

func (s *Server) altmetaRate(ctx context.Context, key string) float64 {
	f, ok := parseFloatLoose(s.cfgFresh(ctx, key, "1.0"))
	if !ok {
		return 1.0
	}
	if f < 0 {
		return 0
	}
	return f
}

func (s *Server) hAltmetaRatesGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	writeJSON(w, http.StatusOK, newPyObj().
		withKV("douban_rate", pyNumOfFloat(s.altmetaRate(ctx, cfgAltmetaDoubanRate))).
		withKV("bangumi_rate", pyNumOfFloat(s.altmetaRate(ctx, cfgAltmetaBangumiRate))))
}

func (s *Server) hAltmetaRatesSave(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	dr, ok := pyFloatField(w, body, "douban_rate", 1.0)
	if !ok {
		return
	}
	br, ok := pyFloatField(w, body, "bangumi_rate", 1.0)
	if !ok {
		return
	}
	clampRate := func(f float64) float64 {
		if f < 0 {
			return 0
		}
		if f > 60 {
			return 60
		}
		return f
	}
	dr, br = clampRate(dr), clampRate(br)
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err := s.storeWriteDesc(ctx, tx, map[string]string{
		cfgAltmetaDoubanRate:  pyFloatRepr(dr),
		cfgAltmetaBangumiRate: pyFloatRepr(br),
	}, map[string]string{
		cfgAltmetaDoubanRate:  "备用链路（豆瓣 subject_suggest）请求最小间隔秒数",
		cfgAltmetaBangumiRate: "备用链路（Bangumi 兜底）请求最小间隔秒数",
	}); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, newPyObj().
		withKV("success", true).
		withKV("douban_rate", pyNumOfFloat(dr)).
		withKV("bangumi_rate", pyNumOfFloat(br)))
}

func (s *Server) hDoubanBanDowngradeGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	enabled := truthyDefault(s.cfgFresh(ctx, "enrich_douban_ban_downgrade", "1"), true)
	writeJSON(w, http.StatusOK, newPyObj().
		withKV("success", true).
		withKV("enabled", enabled).
		withKV("banned", false).
		withKV("ban_remaining_sec", pyNumOfFloat(0)))
}

func (s *Server) hDoubanBanDowngradeSave(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	if _, ok := validateFields(w, body, []fieldSpec{boolField("enabled", false)}); !ok {
		return
	}
	writeDetail(w, http.StatusGone,
		"该开关已改走环境变量 ENRICH_DOUBAN_BAN_DOWNGRADE，面板不可写")
}

func (s *Server) hUnifiedFallbackGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	writeJSON(w, http.StatusOK, newPyObj().
		withKV("success", true).
		withKV("enabled", truthyDefault(s.cfgFresh(ctx, "enrich_unified_fallback", "1"), true)))
}

func (s *Server) hUnifiedFallbackSave(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{optBoolField("enabled")})
	if !ok {
		return
	}
	ctx := r.Context()
	var enabled bool
	if v := fields["enabled"]; v != nil {
		enabled = v.(bool)
	} else {
		enabled = truthyDefault(s.cfgFresh(ctx, "enrich_unified_fallback", "1"), true)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err := s.storeWriteDesc(ctx, tx, map[string]string{
		"enrich_unified_fallback": b01(enabled),
	}, map[string]string{
		"enrich_unified_fallback": "兜底链路统一开关（链路规划 Step 2）：一个豆瓣入口，rich→多源引擎",
	}); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, newPyObj().
		withKV("success", true).
		withKV("enabled", truthyDefault(s.cfgFresh(ctx, "enrich_unified_fallback", "1"), true)))
}

// ---- missing-metadata requeue ----

const missingTopWhere = `
	enrich_status = 'done' AND deleted_at IS NULL AND merged_into_id IS NULL
	AND metadata_locked IS NOT TRUE AND manual_unbound IS NOT TRUE
	AND item_type IN ('series', 'movie')
	AND (COALESCE(tmdb_id, '') = '' OR poster_path IS NULL OR poster_path = ''
	     OR primary_image_url IS NULL OR primary_image_url = ''
	     OR overview IS NULL OR overview = '')`

func (s *Server) hMissingRequeue(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		intField("limit", 500, true),
		boolField("dry_run", true),
	})
	if !ok {
		return
	}
	limit := fields["limit"].(int64)
	if limit < 1 || limit > 5000 {
		// pydantic ge/le 422
		typ, msg, ctxv := "greater_than_equal", "Input should be greater than or equal to 1",
			map[string]any{"ge": PyNum{Raw: "1"}}
		if limit > 5000 {
			typ, msg = "less_than_equal", "Input should be less than or equal to 5000"
			ctxv = map[string]any{"le": PyNum{Raw: "5000"}}
		}
		writeFieldErrors(w, []fieldError{{typ: typ, loc: []any{"body", "limit"},
			msg: msg, input: PyNum{Raw: strconv.FormatInt(limit, 10)}, ctx: ctxv}})
		return
	}
	dryRun := fields["dry_run"].(bool)
	ctx := r.Context()
	var matched int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_items WHERE `+missingTopWhere).Scan(&matched); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	layers := newPyObj()
	for _, layer := range []struct{ key, extra string }{
		{"no_tmdb", ` AND COALESCE(tmdb_id, '') = ''`},
		{"no_poster", ` AND (poster_path IS NULL OR poster_path = '' OR primary_image_url IS NULL OR primary_image_url = '')`},
		{"no_overview", ` AND (overview IS NULL OR overview = '')`},
	} {
		var n int64
		if err := s.pool.QueryRow(ctx,
			`SELECT count(*) FROM emby_items WHERE `+missingTopWhere+layer.extra).Scan(&n); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		layers.withKV(layer.key, n)
	}
	requeued := int64(0)
	if !dryRun && matched > 0 {
		rows, err := s.pool.Query(ctx, `
			SELECT id, name, production_year, item_type,
			       COALESCE(tmdb_id, '') = ''
			FROM emby_items WHERE `+missingTopWhere+` ORDER BY id ASC LIMIT $1`, limit)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		var ids []int64
		type affectedRow struct {
			name string
			year *int
			kind string
		}
		var affected []affectedRow
		seenAffected := map[affectedRow]bool{}
		for rows.Next() {
			var id int64
			var name, itemType string
			var prodYear *int64
			var noTmdb bool
			if rows.Scan(&id, &name, &prodYear, &itemType, &noTmdb) == nil {
				ids = append(ids, id)
				if noTmdb {
					ar := affectedRow{name: name, kind: itemType}
					if prodYear != nil {
						y := int(*prodYear)
						ar.year = &y
					}
					if !seenAffected[ar] {
						seenAffected[ar] = true
						affected = append(affected, ar)
					}
				}
			}
		}
		rows.Close()
		if len(ids) > 0 {
			tag, err := s.pool.Exec(ctx, `
				UPDATE emby_items SET enrich_status = 'pending',
					enrich_attempts = 0, enrich_next_retry_at = NULL,
					enrich_priority = 50
				WHERE id = ANY($1)`, ids)
			if err != nil {
				s.acctSecDetail(w, err)
				return
			}
			requeued = tag.RowsAffected()
			if len(affected) > 0 {
				if cli := s.tmdb(); cli != nil {
					for _, ar := range affected {
						cli.InvalidateSearch(ctx, ar.name, ar.year, ar.kind)
					}
				}
			}
			if requeued > 0 {
				s.alertFlip(ctx, requeued)
			}
		}
	}
	writeJSON(w, http.StatusOK, newPyObj().
		withKV("success", true).
		withKV("matched", matched).
		withKV("requeued", requeued).
		withKV("by_layer", layers).
		withKV("dry_run", dryRun))
}

// ---- items/search + unidentified ----

func likePattern(kw string) string {
	kw = strings.ReplaceAll(kw, `\`, `\\`)
	kw = strings.ReplaceAll(kw, `%`, `\%`)
	kw = strings.ReplaceAll(kw, `_`, `\_`)
	return "%" + kw + "%"
}

func (s *Server) hItemsSearch(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	q := r.URL.Query().Get("q")
	if strings.TrimSpace(q) == "" {
		writeDetail(w, http.StatusBadRequest, "请填写搜索关键字")
		return
	}
	var year *int64
	if yv := r.URL.Query().Get("year"); yv != "" {
		if n, err := strconv.ParseInt(yv, 10, 64); err == nil {
			year = &n
		} else {
			writeFieldErrors(w, []fieldError{{typ: "int_parsing",
				loc:   []any{"query", "year"},
				msg:   "Input should be a valid integer, unable to parse string as an integer",
				input: yv}})
			return
		}
	}
	ctx := r.Context()
	items, err := s.queryBindSearchItems(ctx, q, year)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, newPyObj().withKV("items", items))
}

// queryBindSearchItems 是 items/search 的查询段（对齐 Python
// search_items_for_bind 的 ORM 查询）。可见口径：Python 的
// 全局 ORM 钩子（soft_delete._hide_soft_deleted）给所有
// MediaItem SELECT 自动拼 deleted_at IS NULL，软删条目滤掉；
// merged 副本钩子不管、本端点也没显式加过滤——两侧都不滤，
// 勿多加 merged_into_id 条件。
func (s *Server) queryBindSearchItems(ctx context.Context, q string, year *int64) ([]any, error) {
	sql := `SELECT id, name, production_year, item_type, tmdb_id,
	               COALESCE(metadata_locked, false), COALESCE(manual_unbound, false)
	        FROM emby_items
	        WHERE name ILIKE $1 ESCAPE '\' AND item_type IN ('movie', 'series')
	          AND deleted_at IS NULL`
	args := []any{likePattern(q)}
	if year != nil {
		sql += ` AND production_year = $2`
		args = append(args, *year)
	}
	sql += ` ORDER BY id DESC LIMIT 20`
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		var id int64
		var name, itemType string
		var prodYear *int64
		var tmdbID *string
		var locked, unbound bool
		if rows.Scan(&id, &name, &prodYear, &itemType, &tmdbID, &locked, &unbound) != nil {
			continue
		}
		items = append(items, newPyObj().
			withKV("id", id).
			withKV("name", name).
			withKV("year", intOrNil(prodYear)).
			withKV("item_type", itemType).
			withKV("tmdb_id", strOrNil(tmdbID)).
			withKV("metadata_locked", locked).
			withKV("manual_unbound", unbound))
	}
	return items, rows.Err()
}

func (s *Server) hLibraryUnidentified(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	libID, ok := parseIntParam(w, params["library_id"], []any{"path", "library_id"})
	if !ok {
		return
	}
	page, pageSize, ok := pageParams(w, r, 20, 100)
	if !ok {
		return
	}
	ctx := r.Context()
	var libExists bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM emby_libraries WHERE id = $1)`, libID).Scan(&libExists); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if !libExists {
		writeDetail(w, http.StatusNotFound, "媒体库不存在")
		return
	}
	where := `library_id = $1 AND item_type IN ('movie', 'series')
		AND tmdb_id IS NULL AND deleted_at IS NULL AND merged_into_id IS NULL`
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_items WHERE `+where, libID).Scan(&total); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, name, production_year, item_type, tmdb_id,
		       COALESCE(metadata_locked, false), COALESCE(manual_unbound, false),
		       metadata_source, enrich_status
		FROM emby_items WHERE `+where+`
		ORDER BY id DESC LIMIT $2 OFFSET $3`, libID, pageSize, (page-1)*pageSize)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		var id int64
		var name, itemType string
		var prodYear *int64
		var tmdbID, metaSource, enrichStatus *string
		var locked, unbound bool
		if rows.Scan(&id, &name, &prodYear, &itemType, &tmdbID, &locked, &unbound,
			&metaSource, &enrichStatus) != nil {
			continue
		}
		items = append(items, newPyObj().
			withKV("id", id).
			withKV("name", name).
			withKV("year", intOrNil(prodYear)).
			withKV("item_type", itemType).
			withKV("tmdb_id", strOrNil(tmdbID)).
			withKV("metadata_locked", locked).
			withKV("manual_unbound", unbound).
			withKV("metadata_source", strOrNil(metaSource)).
			withKV("enrich_status", strOrNil(enrichStatus)))
	}
	writeJSON(w, http.StatusOK, newPyObj().
		withKV("items", items).
		withKV("total", total).
		withKV("page", page).
		withKV("page_size", pageSize))
}
