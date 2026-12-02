package tmdb

// adminexports.go：管理后台（S5a scrape 面）需要的客户端状态导出。
// Python 侧这些都挂在同一个 TmdbClient 上（key_pool / stats 的
// rate/ceiling/throttled / clear_cooldowns / note_key_*），Go 侧
// 继续走这一个客户端，不另建管理面专用的第二套状态。

import (
	"context"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
)

// PoolRow 是 key_pool(db) 的一行（只给掩码与状态，不出原文）。
type PoolRow struct {
	Index             int
	Masked            string
	Current           bool
	Cooling           bool
	CooldownRemaining int
	Reason            string
	Hits              int
}

// KeyPool 复刻 TmdbClient.key_pool：逐把状态。current 的口径：
// 本进程最近一次 _pick_key 选中的 key；还没选过时按轮转起点
// （与 Python 启动随机起点同为不确定值，对拍侧归一化）。
func (c *Client) KeyPool(ctx context.Context) []PoolRow {
	keys := c.Keys(ctx)
	c.keyMu.Lock()
	defer c.keyMu.Unlock()
	now := time.Now()
	current := c.pickedKey
	if len(keys) > 0 {
		found := false
		for _, k := range keys {
			if k == current {
				found = true
				break
			}
		}
		if !found {
			// 还没选过 / 选中的已离场：Python _set_keys 后
			// api_key 恒为第一把，未刷新前为启动随机起点
			// （对拍侧归一化该字段）。
			current = keys[0]
		}
	}
	rows := make([]PoolRow, 0, len(keys))
	for i, key := range keys {
		var remaining float64
		var reason string
		var hits int
		if e := c.cooldown[key]; e != nil {
			remaining = math.Max(0, e.until.Sub(now).Seconds())
			reason = e.reason
			hits = e.hits
		}
		masked := "****"
		if len(key) > 4 {
			masked = "****" + key[len(key)-4:]
		}
		rows = append(rows, PoolRow{
			Index:             i + 1,
			Masked:            masked,
			Current:           key == current,
			Cooling:           remaining > 0,
			CooldownRemaining: int(math.RoundToEven(remaining)),
			Reason:            reason,
			Hits:              hits,
		})
	}
	return rows
}

// LimiterStats 复刻 stats() 的 rate/ceiling/throttled：_KeyedLimiter
// 口径——有 key 桶时报各桶之和（桶在 _set_keys 时按池同步创建，
// 未建桶的 key 按默认桶计），无 key 时报顶层桶。
func (c *Client) LimiterStats(ctx context.Context) (rate, ceiling float64, throttled int) {
	keys := c.Keys(ctx)
	perSec := adminPerSec()
	if len(keys) == 0 {
		return perSec, perSec, 0
	}
	c.limMu.Lock()
	defer c.limMu.Unlock()
	for _, key := range keys {
		if l, ok := c.limiters[key]; ok {
			l.mu.Lock()
			rate += l.rate
			ceiling += l.ceiling
			throttled += l.throttled
			l.mu.Unlock()
		} else {
			rate += perSec
			ceiling += perSec
		}
	}
	return rate, ceiling, throttled
}

// adminPerSec 对齐 env_float("ENRICH_TMDB_PER_SEC", 4.0, 1.0)：
// 解析失败回默认，下限 1.0。
func adminPerSec() float64 {
	raw := strings.TrimSpace(os.Getenv("ENRICH_TMDB_PER_SEC"))
	if raw == "" {
		return defaultPerSec
	}
	if f, err := strconv.ParseFloat(raw, 64); err == nil {
		if f < 1.0 {
			return 1.0
		}
		return f
	}
	return defaultPerSec
}

// ClearCooldowns 复刻 clear_cooldowns：清全部冷却，返回清除数。
func (c *Client) ClearCooldowns() int {
	c.keyMu.Lock()
	defer c.keyMu.Unlock()
	n := len(c.cooldown)
	c.cooldown = map[string]*coolEntry{}
	return n
}

// NoteKeyInvalid 复刻 note_key_invalid（401 长冷却）。
func (c *Client) NoteKeyInvalid(ctx context.Context, key string) {
	s := c.loadSettings(ctx)
	c.noteKeyInvalid(key, s.invalidCDSec)
}

// NoteKeyThrottled 复刻 note_key_throttled（无 Retry-After 时用
// 配置冷却值，上限 TMDB_RETRY_AFTER_CAP_SEC）。
func (c *Client) NoteKeyThrottled(ctx context.Context, key string) {
	s := c.loadSettings(ctx)
	c.noteKeyThrottled(key, nil, s.cooldownSec)
}

// KeySource 复刻 refresh_keys 的来源口径：env > db > none。
func (c *Client) KeySource(ctx context.Context) string {
	if envKeys := splitKeys(c.cfg.Get("TMDB_API_KEYS", "")); len(envKeys) > 0 {
		return "env"
	}
	if envKeys := splitKeys(c.cfg.Get("TMDB_API_KEY", "")); len(envKeys) > 0 {
		return "env"
	}
	if c.sys != nil {
		if v, err := c.sys.Get(ctx, "tmdb_api_keys", ""); err == nil &&
			len(splitKeys(v)) > 0 {
			return "db"
		}
	}
	return "none"
}

// SettingsView 是 settings() 给管理面的字段子集。
type SettingsView struct {
	APIBase            string
	ImageBase          string
	APIBaseFromEnv     bool
	ImageBaseFromEnv   bool
	CooldownSec        float64
	InvalidCooldownSec float64
}

// Settings 复刻 tmdb.settings() 的生效值计算（env > DB > 默认，
// 冷却时长 _positive_float 口径：解析失败回默认、下限 1.0）。
// 与 loadSettings 的差别：这里每次直读（管理 GET 用 refresh 口径），
// 且带 from_env 标记。
func (c *Client) Settings(ctx context.Context) SettingsView {
	envAPI := strings.TrimSpace(c.cfg.Get("TMDB_API_BASE", ""))
	envImage := strings.TrimSpace(c.cfg.Get("TMDB_IMAGE_BASE", ""))
	api := envAPI
	image := envImage
	coolRaw := strings.TrimSpace(c.cfg.Get("TMDB_KEY_COOLDOWN_SEC", ""))
	invalidRaw := strings.TrimSpace(c.cfg.Get("TMDB_KEY_INVALID_COOLDOWN_SEC", ""))
	if c.sys != nil {
		if api == "" {
			v, _ := c.sys.Get(ctx, "tmdb_api_base", "")
			api = v
		}
		if image == "" {
			v, _ := c.sys.Get(ctx, "tmdb_image_base", "")
			image = v
		}
		if coolRaw == "" {
			v, _ := c.sys.Get(ctx, "tmdb_key_cooldown_sec", "")
			coolRaw = strings.TrimSpace(v)
		}
		if invalidRaw == "" {
			v, _ := c.sys.Get(ctx, "tmdb_key_invalid_cooldown_sec", "")
			invalidRaw = strings.TrimSpace(v)
		}
	}
	return SettingsView{
		APIBase:            normalizeBase(api, defaultAPIBase),
		ImageBase:          normalizeBase(image, defaultImageBase),
		APIBaseFromEnv:     envAPI != "",
		ImageBaseFromEnv:   envImage != "",
		CooldownSec:        positiveFloat(coolRaw, 900, 1.0),
		InvalidCooldownSec: positiveFloat(invalidRaw, 21600, 1.0),
	}
}

// positiveFloat 对齐 _positive_float。
func positiveFloat(raw string, def, floor float64) float64 {
	if f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil {
		if f < floor {
			return floor
		}
		return f
	}
	return def
}
