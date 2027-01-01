package enrich

import (
	"context"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// 本文件对应 enrich_worker 的性能参数面（_ENRICH_TUNING_SPECS）：
// env 优先 → SystemConfig → 默认；60 秒 TTL 进程内缓存；解析永不
// 抛错、非法回默认。env-only 键（workers/batch）DB 旧行直接忽略。

type tuningSpec struct {
	key     string
	envName string
	def     string
	kind    string // workers | flag1 | int
	minimum *int
	envOnly bool
}

func intp(v int) *int { return &v }

var tuningSpecs = []tuningSpec{
	{"enrich_workers", "ENRICH_WORKERS", "8", "workers", nil, true},
	{"enrich_batch", "ENRICH_BATCH", "200", "int", intp(10), true},
	{"enrich_tmdb_batch", "ENRICH_TMDB_BATCH", "1", "flag1", nil, true},
	{"enrich_max_attempts", "ENRICH_MAX_ATTEMPTS", "5", "int", intp(1), false},
	{"enrich_retry_base_sec", "ENRICH_RETRY_BASE_SEC", "60", "int", intp(10), false},
	{"enrich_claim_lease_sec", "ENRICH_CLAIM_LEASE_SEC", "900", "int", intp(60), false},
	{"enrich_episode_day_quota", "", "2000", "int", intp(0), false},
	{"enrich_episode_quota_mode", "", "1", "flag1", nil, false},
	{"enrich_none_reschedule_days", "", "14", "int", intp(1), false},
	{"enrich_none_max_reschedules", "", "6", "int", intp(1), false},
	{"enrich_none_longtail_days", "", "30", "int", intp(1), false},
	{"enrich_dirty_done_patrol", "", "1", "flag1", nil, false},
	{"enrich_none_auto_reschedule", "", "1", "flag1", nil, false},
	{"enrich_failed_reschedule_days", "", "30", "int", intp(1), false},
	{"enrich_failed_max_reschedules", "", "3", "int", intp(1), false},
	{"enrich_failed_auto_reschedule", "", "1", "flag1", nil, false},
	{"enrich_field_completeness", "", "1", "flag1", nil, false},
	{"enrich_studios_backfill", "", "0", "flag1", nil, false},
	{"enrich_networks_backfill", "", "0", "flag1", nil, false},
	{"enrich_logos_backfill", "", "0", "flag1", nil, false},
	{"enrich_airdate_backfill", "", "0", "flag1", nil, false},
	{"enrich_announced_placeholder", "", "0", "flag1", nil, false},
	// 按需补资料（2027-01-01 立项）：读侧触发开关/优先级/冷却
	// 在 readapi 同键读取；此处登记供管理端 tuning 面展示与
	// 预刮削热门模式认领谓词使用。
	{"enrich_on_demand_enabled", "ENRICH_ON_DEMAND_ENABLED", "1", "flag1", nil, false},
	{"enrich_on_demand_priority", "ENRICH_ON_DEMAND_PRIORITY", "90", "int", intp(0), false},
	{"enrich_on_demand_cooldown_sec", "ENRICH_ON_DEMAND_COOLDOWN_SEC", "3600", "int", intp(60), false},
	{"enrich_prescrape_hot_only", "ENRICH_PRESCRAPE_HOT_ONLY", "0", "flag1", nil, false},
	{"enrich_prescrape_hot_days", "ENRICH_PRESCRAPE_HOT_DAYS", "30", "int", intp(1), false},
	{"enrich_prescrape_hot_priority", "ENRICH_PRESCRAPE_HOT_PRIORITY", "50", "int", intp(0), false},
}

// Tuning 是参数面的带缓存读取器。
type Tuning struct {
	sys *workers.SysConfig

	mu     sync.Mutex
	at     time.Time
	values map[string]any
	// 散键缓存（flags 等非 SPECS 键，同 60s TTL 随整表刷新）
	extra map[string]string
}

func NewTuning(sys *workers.SysConfig) *Tuning {
	return &Tuning{sys: sys, values: map[string]any{}, extra: map[string]string{}}
}

func parseTuningValue(kind string, minimum *int, raw, def string) any {
	switch kind {
	case "workers":
		v, err := strconv.Atoi(strings.TrimSpace(raw))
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
		return 8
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
		v, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			v, _ = strconv.Atoi(def)
		}
		if minimum != nil && v < *minimum {
			v = *minimum
		}
		return v
	}
}

func (t *Tuning) load(ctx context.Context) map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.values != nil && len(t.values) > 0 && time.Since(t.at) < 60*time.Second {
		return t.values
	}
	values := make(map[string]any, len(tuningSpecs))
	extra := map[string]string{}
	for _, spec := range tuningSpecs {
		envRaw := ""
		if spec.envName != "" {
			envRaw = os.Getenv(spec.envName)
		}
		taken := strings.TrimSpace(envRaw) != ""
		var s string
		switch {
		case spec.envOnly:
			if taken {
				s = strings.TrimSpace(envRaw)
			} else {
				s = spec.def
			}
		case taken:
			if spec.kind == "flag1" {
				s = envRaw // flag1 env 路径不 strip（原口径精确比较）
			} else {
				s = strings.TrimSpace(envRaw)
			}
		case t.sys != nil:
			v, err := t.sys.Get(ctx, spec.key, spec.def)
			if err != nil {
				s = spec.def
			} else {
				s = v
			}
		default:
			s = spec.def
		}
		values[spec.key] = parseTuningValue(spec.kind, spec.minimum, s, spec.def)
	}
	t.values = values
	t.extra = extra
	t.at = time.Now()
	return values
}

// Int 取 int 型参数。
func (t *Tuning) Int(ctx context.Context, key string) int {
	v := t.load(ctx)[key]
	if n, ok := v.(int); ok {
		return n
	}
	return 0
}

// Flag 取 flag1 型参数。
func (t *Tuning) Flag(ctx context.Context, key string) bool {
	v := t.load(ctx)[key]
	if b, ok := v.(bool); ok {
		return b
	}
	return false
}

// Workers 对应 enrich_workers（启动时解析，钳制 [1,16]，默认 8）。
func (t *Tuning) Workers(ctx context.Context) int { return t.Int(ctx, "enrich_workers") }

// BatchSize 每批认领条数（env-only，默认 200，下限 10）。
func (t *Tuning) BatchSize(ctx context.Context) int { return t.Int(ctx, "enrich_batch") }

// TMDBBatch 批量开关。
func (t *Tuning) TMDBBatch(ctx context.Context) bool { return t.Flag(ctx, "enrich_tmdb_batch") }

// MaxAttempts 异常失败重试上限。
func (t *Tuning) MaxAttempts(ctx context.Context) int { return t.Int(ctx, "enrich_max_attempts") }

// RetryBaseSec 退避基数秒。
func (t *Tuning) RetryBaseSec(ctx context.Context) int { return t.Int(ctx, "enrich_retry_base_sec") }

// ClaimLeaseSec 认领租约秒。
func (t *Tuning) ClaimLeaseSec(ctx context.Context) int {
	return t.Int(ctx, "enrich_claim_lease_sec")
}

// RawFlag 读任意 SystemConfig 开关键（60s 缓存随整表）：
// 值 ∈ {"1","true"}（小写归一）为开；读不到按 def。
func (t *Tuning) RawFlag(ctx context.Context, key string, def bool) bool {
	raw := t.RawValue(ctx, key, "")
	if raw == "" {
		return def
	}
	low := strings.ToLower(strings.TrimSpace(raw))
	return low == "1" || low == "true"
}

// RawValue 读任意 SystemConfig 键原值（带 60s 缓存）。
func (t *Tuning) RawValue(ctx context.Context, key, def string) string {
	t.load(ctx)
	t.mu.Lock()
	defer t.mu.Unlock()
	if v, ok := t.extra[key]; ok {
		return v
	}
	v := def
	if t.sys != nil {
		if got, err := t.sys.Get(ctx, key, def); err == nil {
			v = got
		}
	}
	t.extra[key] = v
	return v
}

// EpisodeSwitch 对应单集分项开关（env 优先、缺省开）：
// key ∈ title|overview|still。
func (t *Tuning) EpisodeSwitch(ctx context.Context, which string) bool {
	envName := map[string]string{
		"title":    "ENRICH_EPISODE_TITLE",
		"overview": "ENRICH_EPISODE_OVERVIEW",
		"still":    "ENRICH_EPISODE_STILL",
	}[which]
	if envName != "" {
		if v := os.Getenv(envName); v != "" {
			return v != "0"
		}
	}
	return t.RawFlag(ctx, "enrich_episode_"+which, true)
}

// NightConfig 对应 _episode_night_config：单集夜间窗口
// （02:00–06:00 Asia/Shanghai 默认；开关只认 DB 键
// enrich_episode_night_only，缺省开；env 覆盖起止与时区）。
type NightConfig struct {
	Enabled bool
	Start   int // 分钟数（本地时）
	End     int
	Loc     *time.Location
}

func parseHHMM(s string, defMin int) int {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 2 {
		return defMin
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return defMin
	}
	return h*60 + m
}

// Night 读夜间窗口配置。
func (t *Tuning) Night(ctx context.Context) NightConfig {
	enabled := t.RawFlag(ctx, "enrich_episode_night_only", true)
	startS := os.Getenv("ENRICH_NIGHT_START")
	endS := os.Getenv("ENRICH_NIGHT_END")
	tzName := os.Getenv("ENRICH_NIGHT_TZ")
	if startS == "" && endS == "" && tzName == "" && t.sys != nil {
		// env 三键全未设时窗口从 DB 读（Python _episode_night_config 口径：
		// 任一 env 设置即 env 整组接管，否则 DB 键 enrich_night_*）。
		startS, _ = t.sys.Get(ctx, "enrich_night_start", "")
		endS, _ = t.sys.Get(ctx, "enrich_night_end", "")
		tzName, _ = t.sys.Get(ctx, "enrich_night_tz", "")
	}
	if tzName == "" {
		tzName = "Asia/Shanghai"
	}
	loc, err := time.LoadLocation(tzName)
	if err != nil {
		loc = time.FixedZone("CST", 8*3600)
	}
	start := parseHHMM(startS, 2*60)
	end := parseHHMM(endS, 6*60)
	return NightConfig{Enabled: enabled, Start: start, End: end, Loc: loc}
}

// InWindow 判断时刻是否在夜间窗口内（本地时，跨午夜口径同 Python）。
func (n NightConfig) InWindow(now time.Time) bool {
	local := now.In(n.Loc)
	mins := local.Hour()*60 + local.Minute()
	if n.Start <= n.End {
		return mins >= n.Start && mins < n.End
	}
	return mins >= n.Start || mins < n.End
}
