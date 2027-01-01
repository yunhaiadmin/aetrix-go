package biz

// 刮削补全治理（api/admin_scrape.py 的 enrich-* 与 probe 段 +
// enrich_worker 的 stats/progress/tuning/night/fields 口径）。
// 进程内段（stages/throughput/mount_io/豆瓣封禁）在 biz 恒为新启
// 形态，与新启 Python 一致（登记 §17）。

import (
	"context"
	"math"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
	"github.com/yunhaiadmin/aetrix-go/internal/envx"
)

// ---- tuning（_ENRICH_TUNING_SPECS） ----

type tuningSpec struct {
	key, envName, def, kind string
	minimum                 *int64
	envOnly                 bool
	desc                    string
}

func i64p(v int64) *int64 { return &v }

var tuningSpecs = []tuningSpec{
	{"enrich_workers", "ENRICH_WORKERS", "8", "workers", nil, true,
		"补全 worker 线程数（环境变量专供，默认 8，上限 16；改完需重启 worker；面板只读）"},
	{"enrich_batch", "ENRICH_BATCH", "200", "int", i64p(10), true,
		"每批认领条数（环境变量专供，默认 200，下限 10；面板只读）"},
	{"enrich_tmdb_batch", "ENRICH_TMDB_BATCH", "1", "flag1", nil, true,
		"TMDB 批量开关：1=批量调 batch_search/batch_details，0=逐条原逻辑"},
	{"enrich_max_attempts", "ENRICH_MAX_ATTEMPTS", "5", "int", i64p(1), false,
		"异常失败重试上限次数（资料不全的退避基数见下一项）"},
	{"enrich_retry_base_sec", "ENRICH_RETRY_BASE_SEC", "60", "int", i64p(10), false,
		"重试退避基数（秒）：按 60s×2ⁿ 指数退避"},
	{"enrich_claim_lease_sec", "ENRICH_CLAIM_LEASE_SEC", "900", "int", i64p(60), false,
		"认领租约（秒）：worker 停滞超过租约即视为死亡、由 janitor 回收"},
	{"enrich_episode_day_quota", "", "2000", "int", i64p(0), false,
		"白天单集日配额（配额制开时生效；夜间窗口内不限；设 0 = 回到夜间禁令制）"},
	{"enrich_episode_quota_mode", "", "1", "flag1", nil, false,
		"单集认领配额制开关（链路规划 Step 3）：1=白天单集按日配额认领（夜间不限；默认），0=夜间窗口禁令制（行为与 Step 3 前一致）"},
	{"enrich_none_reschedule_days", "", "14", "int", i64p(1), false,
		"【Step 4】none 条目自动回捞周期（天）：enrich_none_auto_reschedule=1 时生效，开关关闭时改这里不影响实际行为（新剧 TMDB 上架常滞后数天到数周，14 天把最坏等待减半；存量仅数十条，配额可忽略）"},
	{"enrich_none_max_reschedules", "", "6", "int", i64p(1), false,
		"【Step 4】none 条目自动回捞轮数上限：达到上限的行永久保留 done，不再被 janitor 自动捞回（防搜不中的冷门条目无限空转；6 轮 × 14 天约覆盖 12 周，TMDB 滞后上架的大多数能赶上）"},
	{"enrich_none_longtail_days", "", "30", "int", i64p(1), false,
		"none 条目达到回捞轮数上限后的长尾周期（天）：达上限后长尾回捞周期按本值×2^n 指数退避（封顶 365 天）、总轮数硬上限为上限+6，超限永久终态；TMDB 滞后数月才上架的条目仍有机会被重新搜到，又不无限空转"},
	{"enrich_dirty_done_patrol", "", "1", "flag1", nil, false,
		"done 条目干净度巡检开关：1=开（janitor 每日一轮，无海报/无 tmdb 绑定/绑错的 done 剧/电影自动重排，错绑同时清 tmdb_id；默认），0=关"},
	{"enrich_none_auto_reschedule", "", "1", "flag1", nil, false,
		"【Step 4】none 条目定时自动回捞开关：1=开（超周期的 done+none 剧/电影由 janitor 按最旧优先、单轮 2000 条翻回 pending；资料不全 5 次后转 done+none 而非 failed；默认），0=关（行为与 Step 4 前完全一致）"},
	{"enrich_failed_reschedule_days", "", "30", "int", i64p(1), false,
		"【WS1/T1】failed 条目自动回捞周期（天）：enrich_failed_auto_reschedule=1 时生效，开关关闭时改这里不影响实际行为"},
	{"enrich_failed_max_reschedules", "", "3", "int", i64p(1), false,
		"【WS1/T1】failed 条目自动回捞轮数上限：达到上限的行永久保留 failed，不再被 janitor 自动捞回（防异常风暴无限空转）"},
	{"enrich_failed_auto_reschedule", "", "1", "flag1", nil, false,
		"【WS1/T1】failed 条目定时自动回捞开关：1=开（超周期的 failed 由 janitor 按最旧优先、单轮 2000 条翻回 pending，轮数上限见上一项；默认），0=关（行为与改前完全一致——failed 只进不出）"},
	{"enrich_field_completeness", "", "1", "flag1", nil, false,
		"【Step 5】完成口径字段级开关：1=开（核心字段齐但缺简介/类型/演员的条目进低优先级队列补一轮，priority=-10，天然排后；每条最多多跑一轮，补完无论拿到与否直接终态化，不反复重刮；默认），0=关（口径=旧的「标题/年份/海报三者有其二」）"},
	{"enrich_on_demand_enabled", "ENRICH_ON_DEMAND_ENABLED", "1", "flag1", nil, false,
		"按需补资料开关：1=开（详情/列表/搜索刷到待补条目时非阻塞提 enrich 优先级，浏览不等 TMDB；默认），0=关（行为与改前完全一致）"},
	{"enrich_on_demand_priority", "ENRICH_ON_DEMAND_PRIORITY", "90", "int", i64p(0), false,
		"按需补触发时条目 enrich_priority 提升到的下限（默认 90，高于管理员手动 50；只升不降）"},
	{"enrich_on_demand_cooldown_sec", "ENRICH_ON_DEMAND_COOLDOWN_SEC", "3600", "int", i64p(60), false,
		"按需补同条目触发冷却（秒，默认 3600，钳 [60,604800]）：冷却窗内重复刷到不重复触发"},
	{"enrich_prescrape_hot_only", "ENRICH_PRESCRAPE_HOT_ONLY", "0", "flag1", nil, false,
		"预刮削只保热门开关：1=开（认领只取热门条目，冷门等刷到按需补），0=关（默认，全部 pending 照常认领；积压大时再开）"},
	{"enrich_prescrape_hot_days", "ENRICH_PRESCRAPE_HOT_DAYS", "30", "int", i64p(1), false,
		"热门判据：入库天数内算热门（enrich_prescrape_hot_only=1 时生效，默认 30 天）"},
	{"enrich_prescrape_hot_priority", "ENRICH_PRESCRAPE_HOT_PRIORITY", "50", "int", i64p(0), false,
		"热门判据：enrich_priority 达到此值算热门（默认 50，管理员手动/按需补触发均达标；hot_only=1 时生效）"},
}

func tuningSpecByKey(key string) *tuningSpec {
	for i := range tuningSpecs {
		if tuningSpecs[i].key == key {
			return &tuningSpecs[i]
		}
	}
	return nil
}

// parseTuningValue 对齐 _parse_tuning_value。
func parseTuningValue(spec *tuningSpec, raw string) any {
	switch spec.kind {
	case "workers":
		v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil {
			v = 0
		}
		if v > 0 {
			if v < 1 {
				v = 1
			}
			if v > 16 {
				v = 16
			}
			return v
		}
		return int64(8)
	case "flag1":
		low := strings.ToLower(strings.TrimSpace(raw))
		if low == "true" || low == "1" {
			return true
		}
		if low == "false" || low == "0" {
			return false
		}
		return raw == "1"
	default: // int
		v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil {
			v, _ = strconv.ParseInt(spec.def, 10, 64)
		}
		if spec.minimum != nil && v < *spec.minimum {
			v = *spec.minimum
		}
		return v
	}
}

// tuningConfig 对齐 _enrich_tuning_config + get_enrich_tuning_config。
func (s *Server) tuningConfig(ctx context.Context) *PyObj {
	values := newPyObj()
	raws := newPyObj()
	fromEnv := newPyObj()
	for _, spec := range tuningSpecs {
		envRaw := ""
		if spec.envName != "" {
			envRaw = os.Getenv(spec.envName)
		}
		taken := strings.TrimSpace(envRaw) != ""
		var raw string
		switch {
		case spec.envOnly:
			if taken {
				raw = strings.TrimSpace(envRaw)
			} else {
				raw = spec.def
			}
			fromEnv.WithKV(spec.key, taken)
		case taken:
			if spec.kind == "flag1" {
				raw = envRaw
			} else {
				raw = strings.TrimSpace(envRaw)
			}
			fromEnv.WithKV(spec.key, true)
		default:
			raw = s.cfgFresh(ctx, spec.key, spec.def)
			fromEnv.WithKV(spec.key, false)
		}
		raws.WithKV(spec.key, raw)
		values.WithKV(spec.key, parseTuningValue(&spec, raw))
	}
	envOnly := []any{}
	order := []any{}
	defaults := newPyObj()
	descs := newPyObj()
	envNames := newPyObj()
	for _, spec := range tuningSpecs {
		if spec.envOnly {
			envOnly = append(envOnly, spec.key)
		}
		order = append(order, spec.key)
		defaults.WithKV(spec.key, spec.def)
		descs.WithKV(spec.key, spec.desc)
		if spec.envName == "" {
			envNames.WithKV(spec.key, nil)
		} else {
			envNames.WithKV(spec.key, spec.envName)
		}
	}
	return newPyObj().
		WithKV("values", values).
		WithKV("raw", raws).
		WithKV("from_env", fromEnv).
		WithKV("env_only", envOnly).
		WithKV("restart_required", []any{"enrich_workers"}).
		WithKV("order", order).
		WithKV("defaults", defaults).
		WithKV("descriptions", descs).
		WithKV("env_names", envNames)
}

func (s *Server) tuningValue(ctx context.Context, key string) any {
	spec := tuningSpecByKey(key)
	if spec == nil {
		return nil
	}
	envRaw := ""
	if spec.envName != "" {
		envRaw = os.Getenv(spec.envName)
	}
	taken := strings.TrimSpace(envRaw) != ""
	var raw string
	switch {
	case spec.envOnly:
		if taken {
			raw = strings.TrimSpace(envRaw)
		} else {
			raw = spec.def
		}
	case taken:
		if spec.kind == "flag1" {
			raw = envRaw
		} else {
			raw = strings.TrimSpace(envRaw)
		}
	default:
		raw = s.cfgFresh(ctx, key, spec.def)
	}
	return parseTuningValue(spec, raw)
}

// dbPoolConfig 对齐 db_pool_config（biz 进程按自身 env 计算）。
func dbPoolConfig() *PyObj {
	roleDefault := int64(25)
	if os.Getenv("AETRIX_ROLE") == "api" {
		roleDefault = 45
	}
	poolSize := envx.Int64Min(os.Getenv("DB_POOL_SIZE"), roleDefault, 1)
	maxOverflow := envx.Int64Min(os.Getenv("DB_MAX_OVERFLOW"), 10, 0)
	dbType := os.Getenv("DATABASE_TYPE")
	if dbType == "" {
		dbType = "postgresql"
	}
	return newPyObj().
		WithKV("pool_size", poolSize).
		WithKV("max_overflow", maxOverflow).
		WithKV("from_env", os.Getenv("DB_POOL_SIZE") != "").
		WithKV("env_name", "DB_POOL_SIZE").
		WithKV("default", roleDefault).
		WithKV("database_type", dbType).
		WithKV("restart_required", true)
}

// ---- 夜间窗口 / 单集分项 ----

const (
	cfgNightOnly  = "enrich_episode_night_only"
	cfgNightStart = "enrich_night_start"
	cfgNightEnd   = "enrich_night_end"
	cfgNightTZ    = "enrich_night_tz"
)

var nightTZOptions = []string{"Asia/Shanghai", "Asia/Tokyo", "Asia/Singapore",
	"Asia/Hong_Kong", "Europe/London", "Europe/Paris", "America/New_York",
	"America/Los_Angeles", "Australia/Sydney", "UTC"}

// parseHHMM 对齐 _parse_hhmm。
func parseHHMM(raw *string, def string) string {
	if raw == nil {
		return def
	}
	parts := strings.Split(*raw, ":")
	if len(parts) != 2 {
		return def
	}
	h, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	m, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil || h < 0 || h >= 24 || m < 0 || m >= 60 {
		return def
	}
	return twoDigit(h) + ":" + twoDigit(m)
}

func twoDigit(n int) string {
	if n < 10 {
		return "0" + strconv.Itoa(n)
	}
	return strconv.Itoa(n)
}

// parseTZName 对齐 _parse_tz：候选 (name, default, "UTC") 依次试。
func parseTZName(name *string, def string) string {
	candidates := []string{}
	if name != nil {
		candidates = append(candidates, *name)
	}
	candidates = append(candidates, def, "UTC")
	for _, c := range candidates {
		if _, err := time.LoadLocation(c); err == nil {
			return c
		}
	}
	return "UTC"
}

type nightCfg struct {
	Enabled  bool
	Start    string
	End      string
	TZ       string
	FromEnv  bool
	InWindow bool
}

// episodeNightConfig 对齐 _episode_night_config（鲜读）。
func (s *Server) episodeNightConfig(ctx context.Context) nightCfg {
	envStart := strings.TrimSpace(os.Getenv("ENRICH_NIGHT_START"))
	envEnd := strings.TrimSpace(os.Getenv("ENRICH_NIGHT_END"))
	envTZ := strings.TrimSpace(os.Getenv("ENRICH_NIGHT_TZ"))
	fromEnv := envStart != "" || envEnd != "" || envTZ != ""
	enabled := true
	{
		raw := strings.TrimSpace(strings.ToLower(
			s.cfgFresh(ctx, cfgNightOnly, "1")))
		enabled = raw == "1" || raw == "true" || raw == "yes" || raw == "on"
	}
	var start, end, tz string
	if fromEnv {
		var p *string
		if envStart != "" {
			p = &envStart
		}
		start = parseHHMM(p, "02:00")
		p = nil
		if envEnd != "" {
			p = &envEnd
		}
		end = parseHHMM(p, "06:00")
		p = nil
		if envTZ != "" {
			p = &envTZ
		}
		tz = parseTZName(p, "Asia/Shanghai")
	} else {
		st := s.cfgFresh(ctx, cfgNightStart, "02:00")
		start = parseHHMM(&st, "02:00")
		en := s.cfgFresh(ctx, cfgNightEnd, "06:00")
		end = parseHHMM(&en, "06:00")
		tzv := s.cfgFresh(ctx, cfgNightTZ, "Asia/Shanghai")
		tz = parseTZName(&tzv, "Asia/Shanghai")
	}
	cfg := nightCfg{Enabled: enabled, Start: start, End: end, TZ: tz, FromEnv: fromEnv}
	cfg.InWindow = inNightWindow(time.Now(), start, end, tz)
	return cfg
}

// inNightWindow 对齐 _in_night_window：naive 本地时刻转目标时区比对。
func inNightWindow(now time.Time, start, end, tzName string) bool {
	loc, err := time.LoadLocation(tzName)
	if err != nil {
		loc = time.UTC
	}
	t := now.In(loc)
	cur := t.Hour()*60 + t.Minute()
	s := hhmmMinutes(start)
	e := hhmmMinutes(end)
	if s <= e {
		return cur >= s && cur < e
	}
	return cur >= s || cur < e
}

func hhmmMinutes(s string) int {
	parts := strings.Split(s, ":")
	h, _ := strconv.Atoi(parts[0])
	m, _ := strconv.Atoi(parts[1])
	return h*60 + m
}

func (s *Server) hEnrichEpisodeNightGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	cfg := s.episodeNightConfig(r.Context())
	tzOpts := []any{}
	for _, t := range nightTZOptions {
		tzOpts = append(tzOpts, t)
	}
	writeJSON(w, http.StatusOK, newPyObj().
		WithKV("success", true).
		WithKV("enabled", cfg.Enabled).
		WithKV("night_start", cfg.Start).
		WithKV("night_end", cfg.End).
		WithKV("night_tz", cfg.TZ).
		WithKV("from_env", cfg.FromEnv).
		WithKV("in_window", cfg.InWindow).
		WithKV("defaults", newPyObj().
			WithKV("enabled", true).
			WithKV("night_start", "02:00").
			WithKV("night_end", "06:00").
			WithKV("night_tz", "Asia/Shanghai")).
		WithKV("tz_options", tzOpts))
}

func (s *Server) hEnrichEpisodeNightSave(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		optBoolField("enabled"),
		defStrField("night_start", "02:00", 0, -1),
		defStrField("night_end", "06:00", 0, -1),
		optStrField("night_tz", -1),
	})
	if !ok {
		return
	}
	ctx := r.Context()
	var enabled bool
	if v := fields["enabled"]; v != nil {
		enabled = v.(bool)
	} else {
		enabled = s.episodeNightConfig(ctx).Enabled
	}
	start := parseHHMM(strPtr(fields["night_start"].(string)), "02:00")
	end := parseHHMM(strPtr(fields["night_end"].(string)), "06:00")
	var tzPtr *string
	if v := fields["night_tz"]; v != nil {
		t := v.(string)
		tzPtr = &t
	}
	tz := parseTZName(tzPtr, "Asia/Shanghai")
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err := s.storeWriteDesc(ctx, tx, map[string]string{
		cfgNightOnly:  b01(enabled),
		cfgNightStart: start,
		cfgNightEnd:   end,
		cfgNightTZ:    tz,
	}, map[string]string{
		cfgNightOnly:  "单集仅夜间刮削开关（白天只刮顶层条目）",
		cfgNightStart: "夜间窗口开始（HH:MM，按 enrich_night_tz 时区解释）",
		cfgNightEnd:   "夜间窗口结束（HH:MM，按 enrich_night_tz 时区解释）",
		cfgNightTZ:    "夜间窗口时区（IANA 时区名，如 Asia/Shanghai）",
	}); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	// 对齐 save_enrich_episode_night：返回 {success, **cfg}，
	// 不带 GET 的 defaults/tz_options 节。
	cfg := s.episodeNightConfig(ctx)
	writeJSON(w, http.StatusOK, newPyObj().
		WithKV("success", true).
		WithKV("enabled", cfg.Enabled).
		WithKV("night_start", cfg.Start).
		WithKV("night_end", cfg.End).
		WithKV("night_tz", cfg.TZ).
		WithKV("from_env", cfg.FromEnv).
		WithKV("in_window", cfg.InWindow))
}

func strPtr(s string) *string { return &s }

// episodeFieldResolve 对齐 _episode_field_config 的 _resolve。
func (s *Server) episodeFieldResolve(ctx context.Context, envName, key string) bool {
	envRaw := os.Getenv(envName)
	low := strings.ToLower(envRaw)
	if low != "" && low != "0" && low != "false" && low != "no" && low != "off" {
		return true
	}
	if low == "0" || low == "false" || low == "no" || low == "off" {
		return false
	}
	return truthyDefault(s.cfgFresh(ctx, key, "1"), true)
}

func (s *Server) episodeFieldsConfig(ctx context.Context) (title, overview, still, fromEnv bool) {
	fromEnv = os.Getenv("ENRICH_EPISODE_TITLE") != "" ||
		os.Getenv("ENRICH_EPISODE_OVERVIEW") != "" ||
		os.Getenv("ENRICH_EPISODE_STILL") != ""
	return s.episodeFieldResolve(ctx, "ENRICH_EPISODE_TITLE", "enrich_episode_title"),
		s.episodeFieldResolve(ctx, "ENRICH_EPISODE_OVERVIEW", "enrich_episode_overview"),
		s.episodeFieldResolve(ctx, "ENRICH_EPISODE_STILL", "enrich_episode_still"),
		fromEnv
}

func (s *Server) hEnrichEpisodeFieldsGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	title, overview, still, fromEnv := s.episodeFieldsConfig(r.Context())
	writeJSON(w, http.StatusOK, newPyObj().
		WithKV("success", true).
		WithKV("title", title).
		WithKV("overview", overview).
		WithKV("still", still).
		WithKV("from_env", fromEnv).
		WithKV("defaults", newPyObj().
			WithKV("title", true).
			WithKV("overview", true).
			WithKV("still", true)))
}

func (s *Server) hEnrichEpisodeFieldsSave(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		boolField("title", true),
		boolField("overview", true),
		boolField("still", true),
	})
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
	if _, err := s.storeWriteDesc(ctx, tx, map[string]string{
		"enrich_episode_title":    b01(fields["title"].(bool)),
		"enrich_episode_overview": b01(fields["overview"].(bool)),
		"enrich_episode_still":    b01(fields["still"].(bool)),
	}, map[string]string{
		"enrich_episode_title":    "单集刮削：是否写入单集标题（默认开）",
		"enrich_episode_overview": "单集刮削：是否写入单集简介（默认开）",
		"enrich_episode_still":    "单集刮削：是否写入单集剧照（默认开）",
	}); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	// 对齐 save_enrich_episode_fields：返回 {success, **cfg}，
	// 不带 GET 的 defaults 节。
	title, overview, still, fromEnv := s.episodeFieldsConfig(ctx)
	writeJSON(w, http.StatusOK, newPyObj().
		WithKV("success", true).
		WithKV("title", title).
		WithKV("overview", overview).
		WithKV("still", still).
		WithKV("from_env", fromEnv))
}

// ---- enrich tuning GET/PUT ----

func (s *Server) hEnrichTuningGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	out := newPyObj()
	out.WithKV("success", true)
	cfg := s.tuningConfig(ctx)
	for _, k := range cfg.Keys {
		v, _ := cfg.Get(k)
		out.WithKV(k, v)
	}
	out.WithKV("db_pool", dbPoolConfig())
	out.WithKV("episode_quota", s.episodeQuotaStatus(ctx))
	writeJSON(w, http.StatusOK, out)
}

// episodeQuotaStatus 对齐 enrich_episode_quota_status（豆瓣封禁进程
// 内状态 biz 恒未封禁）。
func (s *Server) episodeQuotaStatus(ctx context.Context) *PyObj {
	mode := s.tuningValue(ctx, "enrich_episode_quota_mode").(bool)
	quota := s.tuningValue(ctx, "enrich_episode_day_quota").(int64)
	now := time.Now()
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	var used int64
	usedUnknown := false
	if err := s.pool.QueryRow(ctx, `
SELECT count(*) FROM emby_items
WHERE item_type = 'episode' AND enrich_claimed_at >= $1`, midnight).Scan(&used); err != nil {
		s.log.Error("episode quota read failed, used unknown", "error", err)
		usedUnknown = true
	}
	night := s.episodeNightConfig(ctx)
	effective := quota
	allowed := !usedUnknown && (!mode || !night.Enabled || night.InWindow || used < effective)
	return newPyObj().
		WithKV("mode", mode).
		WithKV("day_quota", quota).
		WithKV("used_today", used).
		WithKV("used_unknown", usedUnknown).
		WithKV("banned", false).
		WithKV("effective_quota", effective).
		WithKV("night_enabled", night.Enabled).
		WithKV("in_window", night.InWindow).
		WithKV("episode_allowed_now", allowed)
}

func (s *Server) hEnrichTuningSave(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{dictField("values", false)})
	if !ok {
		return
	}
	ctx := r.Context()
	valuesObj, _ := fields["values"].(*PyObj)
	var unknown []string
	if valuesObj != nil {
		for _, k := range valuesObj.Keys {
			if tuningSpecByKey(k) == nil {
				unknown = append(unknown, k)
			}
		}
	}
	if len(unknown) > 0 {
		writeDetail(w, http.StatusBadRequest, "未知参数: "+strings.Join(unknown, ", "))
		return
	}
	if valuesObj != nil && len(valuesObj.Keys) > 0 {
		values := map[string]string{}
		descs := map[string]string{}
		for _, k := range valuesObj.Keys {
			spec := tuningSpecByKey(k)
			if spec.envOnly {
				continue
			}
			raw, _ := valuesObj.Get(k)
			parsed := parseTuningValue(spec, pyRawText(raw))
			switch pv := parsed.(type) {
			case bool:
				values[k] = b01(pv)
			case int64:
				values[k] = strconv.FormatInt(pv, 10)
			}
			descs[k] = spec.desc
		}
		if len(values) > 0 {
			tx, err := s.pool.Begin(ctx)
			if err != nil {
				s.acctSecDetail(w, err)
				return
			}
			defer tx.Rollback(ctx)
			if _, err := s.storeWriteDesc(ctx, tx, values, descs); err != nil {
				s.acctSecDetail(w, err)
				return
			}
			if err := tx.Commit(ctx); err != nil {
				s.acctSecDetail(w, err)
				return
			}
		}
	}
	out := newPyObj()
	out.WithKV("success", true)
	cfg := s.tuningConfig(ctx)
	for _, k := range cfg.Keys {
		v, _ := cfg.Get(k)
		out.WithKV(k, v)
	}
	out.WithKV("db_pool", dbPoolConfig())
	writeJSON(w, http.StatusOK, out)
}

// ---- enrich stats / progress ----

const visibleItems = `deleted_at IS NULL AND merged_into_id IS NULL`

// ---- 状态分布计数（probe_status / enrich_status）短 TTL 缓存 ----
//
// 线上 pg_stat_statements（step178）：probe_status 分组计数累计 19.2
// 万次、均值 256ms（合计 49,158s），enrich_status 分组计数 19.2 万次、
// 均值 192ms（合计 36,826s）——健康聚合、管理端总览与进度页各自轮询，
// 同一份分布被反复全表 GROUP BY。它们是展示/积压告警用的近似计数，
// 不需要同秒精确；所有调用点共一份进程内短 TTL 缓存（默认 60s，与
// 健康聚合与 probe worker 自身快照缓存同量级；ADMIN_STATUS_COUNTS_TTL_SEC
// 可调，<=0 关闭），把全表扫描压到每 TTL 一次。查询也去掉了
// SELECT/GROUP BY 上的 COALESCE，直接按索引列分组，NULL 归 "unknown"
// 在 Go 侧合并。
const defaultStatusCountsTTLSeconds = 60.0

func statusCountsCacheTTL() time.Duration {
	sec := envx.Float(os.Getenv("ADMIN_STATUS_COUNTS_TTL_SEC"), defaultStatusCountsTTLSeconds)
	if sec <= 0 {
		return 0
	}
	return time.Duration(sec * float64(time.Second))
}

type statusCountsCacheEntry struct {
	at   time.Time
	vals map[string]int64
}

func cloneStatusCounts(in map[string]int64) map[string]int64 {
	out := make(map[string]int64, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// resetStatusCountsCache 清空状态计数缓存（单测用）。
func (s *Server) resetStatusCountsCache() {
	s.statusCountsCacheMu.Lock()
	s.statusCountsCacheEntries = nil
	s.statusCountsRefreshing = nil
	s.statusCountsCacheMu.Unlock()
}

// loadCachedStatusCounts 带短 TTL 缓存读取一份状态分布计数。
// 并发口径（2026-12-31，与 health 聚合 SWR 同款）：
//   - TTL 内：直接回缓存；
//   - 已过期但有旧值：先回旧值，后台单飞刷新（刷新失败保留旧值、
//     下次调用再试）——health 聚合与管理端轮询不再同步等一次
//     34–67ms 的全表 GROUP BY（生产量测），过期瞬间多路并发也
//     不再各自重复扫表；
//   - 无旧值（冷启动）：单飞合并，leader 查库、其余等同一次结果；
//   - TTL<=0（关缓存）：每次现查，与旧口径一致。
//
// 查询失败不写缓存、原样返回错误（冷启动 leader 失败时等待者
// 各自重试一次现查）。零值 Server 可用（懒初始化 map）。
func (s *Server) loadCachedStatusCounts(ctx context.Context, key string,
	load func(context.Context) (map[string]int64, error)) (map[string]int64, error) {
	ttl := statusCountsCacheTTL()
	if ttl <= 0 {
		return load(ctx)
	}
	for {
		s.statusCountsCacheMu.Lock()
		if e, ok := s.statusCountsCacheEntries[key]; ok {
			vals := cloneStatusCounts(e.vals)
			if time.Since(e.at) >= ttl && !s.statusCountsRefreshing[key] {
				if s.statusCountsRefreshing == nil {
					s.statusCountsRefreshing = map[string]bool{}
				}
				s.statusCountsRefreshing[key] = true
				go s.refreshStatusCounts(key, load)
			}
			s.statusCountsCacheMu.Unlock()
			return vals, nil
		}
		if ch, ok := s.statusCountsInflight[key]; ok {
			// 冷启动已有 leader 在查：等它完成再读缓存。
			s.statusCountsCacheMu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if s.statusCountsInflight == nil {
			s.statusCountsInflight = map[string]chan struct{}{}
		}
		ch := make(chan struct{})
		s.statusCountsInflight[key] = ch
		s.statusCountsCacheMu.Unlock()

		vals, err := load(ctx)
		s.statusCountsCacheMu.Lock()
		if err == nil {
			if s.statusCountsCacheEntries == nil {
				s.statusCountsCacheEntries = map[string]statusCountsCacheEntry{}
			}
			s.statusCountsCacheEntries[key] = statusCountsCacheEntry{at: time.Now(), vals: cloneStatusCounts(vals)}
		}
		delete(s.statusCountsInflight, key)
		close(ch)
		s.statusCountsCacheMu.Unlock()
		return vals, err
	}
}

// refreshStatusCounts 后台刷新一份过期状态计数：与请求 ctx 解耦、
// 总时长有界；失败保留旧值（时间戳不动，下次调用再触发刷新）。
func (s *Server) refreshStatusCounts(key string,
	load func(context.Context) (map[string]int64, error)) {
	defer func() {
		s.statusCountsCacheMu.Lock()
		delete(s.statusCountsRefreshing, key)
		s.statusCountsCacheMu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	vals, err := load(ctx)
	if err != nil {
		if s.log != nil {
			s.log.Warn("status counts refresh failed", "key", key, "error", err)
		}
		return
	}
	s.statusCountsCacheMu.Lock()
	if s.statusCountsCacheEntries == nil {
		s.statusCountsCacheEntries = map[string]statusCountsCacheEntry{}
	}
	s.statusCountsCacheEntries[key] = statusCountsCacheEntry{at: time.Now(), vals: cloneStatusCounts(vals)}
	s.statusCountsCacheMu.Unlock()
}

// statusColumnCounts 按某一状态列（内部常量列名，如 enrich_status）
// 分组计数可见条目；NULL 归 "unknown"，带短 TTL 缓存。
func (s *Server) statusColumnCounts(ctx context.Context, column string) (map[string]int64, error) {
	return s.loadCachedStatusCounts(ctx, column, func(ctx context.Context) (map[string]int64, error) {
		rows, err := s.pool.Query(ctx, `
SELECT `+column+`, count(*)
FROM emby_items WHERE `+visibleItems+` GROUP BY 1`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := map[string]int64{}
		for rows.Next() {
			var status *string
			var n int64
			if err := rows.Scan(&status, &n); err != nil {
				return nil, err
			}
			k := "unknown"
			if status != nil {
				k = *status
			}
			out[k] += n
		}
		return out, rows.Err()
	})
}

func (s *Server) statusCounts(ctx context.Context, column string) (*PyObj, error) {
	vals, err := s.statusColumnCounts(ctx, column)
	if err != nil {
		return nil, err
	}
	out := newPyObj()
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out.WithKV(k, vals[k])
	}
	return out, nil
}

// enrichCountsIndexDDL 是 enrich_status 分布计数的窄部分索引：只带
// enrich_status 一列，418k 可见行的索引体积远小于既有覆盖索引
// idx_item_enrich_claim_cover（后者带 15 个 INCLUDE 列，线上 EXPLAIN
// 扫它要 3.1 万 buffer、均值 192ms）。谓词与 visibleItems 逐字一致。
// 存档见 deploy/migrations/20261230_item_enrich_counts_index.sql，
// 两处须同步。
const enrichCountsIndexDDL = `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_item_enrich_counts
  ON emby_items (enrich_status)
  WHERE ` + visibleItems

// ensureEnrichCountsIndex 幂等建 enrich 状态计数部分索引（biz 启动时
// 建一次，失败只记日志不挡启动，与 ensureProbeCountsIndex 同口径）。
func (s *Server) ensureEnrichCountsIndex(ctx context.Context) error {
	_, err := dbx.EnsureIndex(ctx, s.pool, "idx_item_enrich_counts", enrichCountsIndexDDL)
	return err
}

// enrichNoneReschedulableNowSQL 是 enrich-none-stats 的
// reschedulable_now 口径：与 enrich 工人 NoneRescue 的候选扫描同谓词。
// 2026-12-28 线上 step157 实测：段尾少一个右括号，PG 每次都报
// syntax error；补括号后又暴露 $3 - make_interval(...) 在扩展协议下
// 会把 $3 推断成 interval（timestamp <= interval，42883），显式
// ::timestamp 定参型。抽成常量供真库回归测试直接执行绑定参数。
const enrichNoneReschedulableNowSQL = `
SELECT count(*) FROM emby_items
WHERE enrich_status = 'done' AND deleted_at IS NULL
AND (metadata_source = 'none' OR metadata_source IS NULL)
AND (poster_path IS NULL OR poster_path = '')
AND (primary_image_url IS NULL OR primary_image_url = '')
AND tmdb_id IS NULL
AND item_type IN ('series', 'movie')
AND (COALESCE(file_fingerprint, '') <> '' OR (
item_type = 'series' AND EXISTS (
SELECT 1 FROM emby_items c
WHERE c.series_id = emby_items.id
AND c.item_type = 'episode'
AND c.deleted_at IS NULL AND c.merged_into_id IS NULL
AND COALESCE(c.file_fingerprint, '') <> '')))
AND merged_into_id IS NULL
AND metadata_locked IS NOT TRUE
AND manual_unbound IS NOT TRUE
AND ((COALESCE(enrich_none_reschedules, 0) < $1
AND COALESCE(enrich_next_retry_at, last_scraped_at) IS NOT NULL
AND COALESCE(enrich_next_retry_at, last_scraped_at) <= $2)
OR (COALESCE(enrich_none_reschedules, 0) >= $1
AND COALESCE(enrich_none_reschedules, 0) < $1 + 6
AND enrich_next_retry_at IS NOT NULL
AND enrich_next_retry_at <= $3::timestamp - make_interval(days =>
    LEAST(365, $4 * (1 << LEAST(GREATEST(COALESCE(enrich_none_reschedules, 0) - $1, 0), 5))))))`

func (s *Server) hEnrichNoneStats(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	byType := newPyObj()
	var total int64
	rows, err := s.pool.Query(ctx, `
SELECT COALESCE(item_type, 'unknown'), count(id)
FROM emby_items
WHERE enrich_status = 'done' AND metadata_source = 'none'
AND tmdb_id IS NULL AND `+visibleItems+`
GROUP BY 1`)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var t string
		var n int64
		if rows.Scan(&t, &n) == nil {
			byType.WithKV(t, n)
			total += n
		}
	}
	rows.Close()
	days := s.tuningValue(ctx, "enrich_none_reschedule_days").(int64)
	maxRounds := s.tuningValue(ctx, "enrich_none_max_reschedules").(int64)
	longtailDays := s.tuningValue(ctx, "enrich_none_longtail_days").(int64)
	now := nowNaive()
	cutoff := now.AddDate(0, 0, -int(days))
	var reschedulable int64
	err = s.pool.QueryRow(ctx, enrichNoneReschedulableNowSQL,
		maxRounds, cutoff, now, longtailDays).Scan(&reschedulable)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	var leak int64
	err = s.pool.QueryRow(ctx, `
SELECT count(*) FROM emby_items
WHERE enrich_status = 'done' AND metadata_source IS NULL
AND tmdb_id IS NULL
AND (poster_path IS NULL OR poster_path = '')
AND (primary_image_url IS NULL OR primary_image_url = '')
AND item_type IN ('series', 'movie')
AND COALESCE(file_fingerprint, '') <> ''
AND merged_into_id IS NULL AND metadata_locked IS NOT TRUE
AND deleted_at IS NULL`).Scan(&leak)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, newPyObj().
		WithKV("success", true).
		WithKV("by_type", byType).
		WithKV("total", total).
		WithKV("reschedulable_now", reschedulable).
		WithKV("leak_null_source_noposter", leak).
		WithKV("cycle_days", days).
		WithKV("max_rounds", maxRounds).
		WithKV("longtail_days", longtailDays).
		WithKV("auto_reschedule_enabled",
			s.tuningValue(ctx, "enrich_none_auto_reschedule").(bool)).
		WithKV("batch_limit", int64(2000)))
}

func (s *Server) hEnrichFieldStats(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	base := `enrich_status = 'done'
AND metadata_source IS NOT NULL AND metadata_source <> 'none'
AND item_type IN ('series', 'movie')
AND merged_into_id IS NULL AND deleted_at IS NULL`
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_items WHERE `+base).Scan(&total); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	missing := newPyObj()
	rates := newPyObj()
	defs := []struct {
		key string
		sql string
	}{
		{"title", `(name IS NULL OR trim(name) = '')`},
		{"year", `production_year IS NULL`},
		{"poster", `(poster_path IS NULL OR trim(poster_path) = '')
AND (primary_image_url IS NULL OR trim(primary_image_url) = '')`},
		{"overview", `(overview IS NULL OR trim(overview) = '')`},
		{"genres", `(genres IS NULL OR trim(genres) = '')`},
		{"cast", `NOT EXISTS (SELECT 1 FROM emby_people p WHERE p.item_id = emby_items.id)`},
	}
	for _, d := range defs {
		var n int64
		if total > 0 {
			if err := s.pool.QueryRow(ctx,
				`SELECT count(*) FROM emby_items WHERE `+base+` AND `+d.sql).Scan(&n); err != nil {
				s.acctSecDetail(w, err)
				return
			}
		}
		missing.WithKV(d.key, n)
		var rate float64
		if total > 0 {
			rate = roundBanker(float64(n)/float64(total), 4)
		}
		rates.WithKV(d.key, pyNumOfFloat(rate))
	}
	writeJSON(w, http.StatusOK, newPyObj().
		WithKV("success", true).
		WithKV("total", total).
		WithKV("missing", missing).
		WithKV("rates", rates).
		WithKV("field_completeness_enabled",
			s.tuningValue(ctx, "enrich_field_completeness").(bool)))
}

// roundBanker 对齐 Python round(x, ndigits)（银行家舍入）。
func roundBanker(f float64, digits int) float64 {
	pow := 1.0
	for i := 0; i < digits; i++ {
		pow *= 10
	}
	return math.RoundToEven(f*pow) / pow
}

func (s *Server) hEnrichProgress(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	enrichCounts, err := s.statusCounts(ctx, "enrich_status")
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	// probe 分布：按 PROBE_ITEM_TYPES 过滤后合并（ProbeStatusCounts 与
	// 健康聚合/管理端总览共用短 TTL 缓存的 probe_status 分布）。
	probeCounts := newPyObj()
	if probeDist, qerr := s.probeStatusCounts(ctx, probeItemTypes()); qerr == nil {
		keys := make([]string, 0, len(probeDist))
		for k := range probeDist {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			probeCounts.WithKV(k, probeDist[k])
		}
	} else {
		s.acctSecDetail(w, qerr)
		return
	}
	var retrying int64
	if err := s.pool.QueryRow(ctx, `
SELECT count(*) FROM emby_items
WHERE `+visibleItems+` AND enrich_status = 'pending'
AND enrich_next_retry_at IS NOT NULL`).Scan(&retrying); err != nil {
		s.log.Warn("enrich retrying count read failed", "error", err)
	}
	enrichOut := newPyObj()
	for _, k := range []string{"pending", "enriching", "done", "failed"} {
		v, _ := enrichCounts.Get(k)
		if v == nil {
			v = int64(0)
		}
		enrichOut.WithKV(k, v)
	}
	enrichOut.WithKV("retrying", retrying)
	night := s.episodeNightConfig(ctx)
	workersVal := parseTuningValue(tuningSpecByKey("enrich_workers"),
		strings.TrimSpace(os.Getenv("ENRICH_WORKERS")))
	enabledRaw := os.Getenv("ENRICH_WORKER")
	if enabledRaw == "" {
		enabledRaw = "1"
	}
	enabled := !isFalsyFlag(enabledRaw)
	writeJSON(w, http.StatusOK, newPyObj().
		WithKV("success", true).
		WithKV("enrich", enrichOut).
		WithKV("probe", probeCounts).
		WithKV("workers", workersVal).
		WithKV("enabled", enabled).
		WithKV("episode_night", newPyObj().
			WithKV("enabled", night.Enabled).
			WithKV("night_start", night.Start).
			WithKV("night_end", night.End).
			WithKV("night_tz", night.TZ).
			WithKV("from_env", night.FromEnv).
			WithKV("in_window", night.InWindow)).
		WithKV("stages", newPyObj()).
		WithKV("throughput", newPyObj().
			WithKV("done_per_min", pyNumOfFloat(0)).
			WithKV("retry_per_min", pyNumOfFloat(0)).
			WithKV("failed_per_min", pyNumOfFloat(0)).
			WithKV("window_sec", int64(300)).
			WithKV("samples", int64(0)).
			WithKV("done_total", int64(0)).
			WithKV("retry_total", int64(0)).
			WithKV("failed_total", int64(0)).
			WithKV("last_done_at", nil).
			WithKV("idle_sec", nil)).
		WithKV("mount_io", newPyObj().
			WithKV("lists", int64(0)).
			WithKV("reused", int64(0)).
			WithKV("inflight", int64(0)).
			WithKV("peak_inflight", int64(0)).
			WithKV("last_at", nil)).
		WithKV("claim_lease_sec",
			s.tuningValue(ctx, "enrich_claim_lease_sec")))
}

func probeItemTypes() []string {
	raw := os.Getenv("PROBE_ITEM_TYPES")
	if raw == "" {
		raw = "movie,episode"
	}
	var out []string
	for _, t := range strings.Split(raw, ",") {
		if t = strings.TrimSpace(t); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func isFalsyFlag(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "0", "false", "no", "off":
		return true
	}
	return false
}

// ---- probe reset / pause / resume ----

// probeShapeWhere 与 probe 工人的 shapeClause 同口径：合并副本
// （merged_into_id 非空、未软删）现在也纳入探测，failed 重置同样覆盖。
const probeShapeWhere = `
item_type = ANY($1) AND COALESCE(file_path, '') <> ''
AND deleted_at IS NULL`

const probeMissingWhere = `
(COALESCE(video_codec, '') = ''
OR (COALESCE(duration_ticks, 0) <= 0 AND last_probed_at IS NULL))`

func (s *Server) hProbeReset(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		defStrField("scope", "stuck", 0, -1),
	})
	if !ok {
		return
	}
	scope := fields["scope"].(string)
	switch scope {
	case "stuck", "failed", "retrying", "all":
	default:
		writeFieldErrors(w, []fieldError{{typ: "string_pattern_mismatch",
			loc:   []any{"body", "scope"},
			msg:   "String should match pattern '^(stuck|failed|retrying|all)$'",
			input: scope,
			ctx:   map[string]any{"pattern": "^(stuck|failed|retrying|all)$"}}})
		return
	}
	ctx := r.Context()
	reset := newPyObj().
		WithKV("stuck", int64(0)).
		WithKV("failed", int64(0)).
		WithKV("retrying", int64(0))
	types := probeItemTypes()
	doStuck := scope == "stuck" || scope == "all"
	doFailed := scope == "failed" || scope == "all"
	doRetrying := scope == "retrying" || scope == "all"
	if doStuck {
		tag, err := s.pool.Exec(ctx, `
UPDATE emby_items SET probe_status = 'pending',
probe_claimed_at = NULL, probe_next_retry_at = NULL
WHERE probe_status = 'probing'`)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		reset.WithKV("stuck", tag.RowsAffected())
	}
	if doFailed {
		tag, err := s.pool.Exec(ctx, `
UPDATE emby_items SET probe_status = 'pending',
probe_attempts = 0, probe_next_retry_at = NULL,
probe_last_error = NULL
WHERE probe_status = 'failed' AND `+probeShapeWhere+`
AND `+probeMissingWhere, types)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		reset.WithKV("failed", tag.RowsAffected())
	}
	if doRetrying {
		tag, err := s.pool.Exec(ctx, `
UPDATE emby_items SET probe_next_retry_at = NULL
WHERE probe_status = 'pending' AND probe_next_retry_at IS NOT NULL`)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		reset.WithKV("retrying", tag.RowsAffected())
	}
	total := int64(0)
	for _, k := range reset.Keys {
		v, _ := reset.Get(k)
		total += v.(int64)
	}
	setAuditExtra(r, newPyObj().
		WithKV("scope", scope).
		WithKV("reset", reset).
		WithKV("reset_total", total))
	writeJSON(w, http.StatusOK, newPyObj().
		WithKV("success", true).
		WithKV("scope", scope).
		WithKV("reset", reset))
}

func (s *Server) probeSetPaused(w http.ResponseWriter, r *http.Request, paused bool) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err := s.storeWriteDesc(ctx, tx, map[string]string{
		"probe_worker_paused": b01(paused),
	}, map[string]string{
		"probe_worker_paused": "媒体信息探测 worker 暂停开关",
	}); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, newPyObj().
		WithKV("success", true).
		WithKV("paused", paused))
}

func (s *Server) hProbePause(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	s.probeSetPaused(w, r, true)
}

func (s *Server) hProbeResume(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	s.probeSetPaused(w, r, false)
}
