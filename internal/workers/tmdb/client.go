// Package tmdb 是第 3 步轻工人族的共享 TMDB 客户端：
// backend/emby_server/tmdb.py 的 TmdbClient 核心请求层移植，
// 只含轻工人要用的方法（details / season_episodes / person /
// search_person）与它们依赖的密钥轮询、逐 key 冷却、令牌桶、
// L1/L2 磁盘缓存、熔断。搜索（search）与榜单（trending/popular/
// top_rated）属补全/动态库路径，不在本包。
//
// 口径锚点（与 Python 逐字对齐，见规格 §13.1）：
//   - 密钥来源：env TMDB_API_KEYS/TMDB_API_KEY 优先，
//     否则 SystemConfig tmdb_api_keys；轮转起点随机、之后确定性；
//   - 429 按 Retry-After（上限 20s）退避＋换 key，全部 key 429 抛瞬态；
//     401 冷却 6h、全部 401 返回阴性；5xx/网络耗尽/解析失败抛瞬态；
//     4xx 阴性不喂熔断、只归还半开名额；
//   - L1 300s/上限 20000（淘汰到 75%）；L2 磁盘信封与 Python 共读
//     （{"at","v","hits","raw"}，sha1 分片键），search 7 天、
//     阴性 24h、详情 30 天；404 详情落持久阴性标记（只认真实 404）。
package tmdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// ErrTransient 是瞬态失败（网络耗尽/5xx/全 key 429/熔断/解析失败）：
// 调用方须把条目送回重试队列，绝不能当成阴性落终态。
type ErrTransient struct{ msg string }

func (e *ErrTransient) Error() string { return e.msg }

func transientf(format string, args ...any) *ErrTransient {
	return &ErrTransient{msg: fmt.Sprintf(format, args...)}
}

// IsTransient 判断 err 是否为瞬态失败。
func IsTransient(err error) bool {
	var t *ErrTransient
	return errors.As(err, &t)
}

const (
	defaultAPIBase    = "https://api.themoviedb.org/3"
	defaultImageBase  = "https://image.tmdb.org/t/p"
	defaultLanguage   = "zh-CN"
	settingsTTL       = 30 * time.Second
	l1TTL             = 300 * time.Second
	l1Max             = 20000
	l1KeepRatio       = 0.75
	defaultCooldown   = 900 * time.Second // 429 无 Retry-After 时的冷却
	defaultInvalidCD  = 6 * time.Hour     // 401 冷却
	defaultPerSec     = 4.0
	defaultMinPerSec  = 1.0
	defaultTimeout    = 10 * time.Second
	defaultNetRetries = 2
	retryAfterCap     = 20 * time.Second
	recoverAfter      = 50
)

var languageOptions = map[string]bool{
	"zh-CN": true, "zh-TW": true, "en-US": true, "ja-JP": true,
}

// settings 是镜像地址与冷却时长（env > SystemConfig > 默认），
// 30 秒 TTL 缓存（与 Python settings() 同口径）。
type settings struct {
	apiBase       string
	imageBase     string
	cooldownSec   time.Duration
	invalidCDSec  time.Duration
	preferredLang string
	keys          []string
}

// Client 是 TMDB 客户端。Settings 与 keys 每 30 秒热读一次
// （env 优先于 SystemConfig；保存后至多 30 秒生效）。
type Client struct {
	cfg       *config.Config
	sys       *workers.SysConfig
	http      *http.Client
	transport http.RoundTripper

	mu       sync.Mutex
	settings *settings
	setAt    time.Time

	keyMu     sync.Mutex
	keyIdx    int
	pickedKey string
	cooldown  map[string]*coolEntry // key -> 冷却条目

	limMu    sync.Mutex
	limiters map[string]*limiter // 每 key 一个独立桶

	l1Mu    sync.Mutex
	l1      map[string]l1Entry
	l1Order []string

	cache *diskCache

	statsMu sync.Mutex
	stats   Stats
}

type coolEntry struct {
	until  time.Time
	reason string
	hits   int
}

type l1Entry struct {
	at    time.Time
	value any // map[string]any / []any / nil（阴性）
}

// Stats 是运行观测（与 Python stats() 同键）。
type Stats struct {
	Retries       int
	NetFail       int
	ShortCircuits int
}

// New 建客户端。sys 可为 nil（此时只读 env；对拍/单测用）。
// httpClient 为 nil 时用默认 transport（10s 超时在每次请求上另设 deadline）。
func New(cfg *config.Config, sys *workers.SysConfig, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	return &Client{
		cfg:      cfg,
		sys:      sys,
		http:     httpClient,
		cooldown: map[string]*coolEntry{},
		limiters: map[string]*limiter{},
		l1:       map[string]l1Entry{},
		cache:    newDiskCache(cfg),
		keyIdx:   rand.IntN(1000000),
	}
}

// splitKeys 复刻 Python _splitKeys：逗号/换行/空白/分号分隔，去重保序。
func splitKeys(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '，' || r == '；' ||
			r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	seen := map[string]bool{}
	var out []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

func envFlag(raw string, def bool) bool {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return def
	}
	switch raw {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

func envFloat(cfg *config.Config, key string, def, lo float64) float64 {
	raw := strings.TrimSpace(cfg.Get(key, ""))
	if raw == "" {
		return def
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return def
	}
	if v < lo {
		return lo
	}
	return v
}

func envInt(cfg *config.Config, key string, def, lo, hi int) int {
	raw := strings.TrimSpace(cfg.Get(key, ""))
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	if v < lo {
		v = lo
	}
	if hi > 0 && v > hi {
		v = hi
	}
	return v
}

func normalizeBase(raw, def string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return def
	}
	if !strings.HasPrefix(v, "http://") && !strings.HasPrefix(v, "https://") {
		v = "https://" + v
	}
	return strings.TrimRight(v, "/")
}

// loadSettings 读配置（30 秒 TTL；env > SystemConfig > 默认）。
func (c *Client) loadSettings(ctx context.Context) *settings {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.settings != nil && time.Since(c.setAt) < settingsTTL {
		return c.settings
	}
	s := &settings{
		apiBase:       normalizeBase(c.cfg.Get("TMDB_API_BASE", ""), defaultAPIBase),
		imageBase:     normalizeBase(c.cfg.Get("TMDB_IMAGE_BASE", ""), defaultImageBase),
		preferredLang: defaultLanguage,
	}
	if v := strings.TrimSpace(c.cfg.Get("TMDB_LANGUAGE", "")); languageOptions[v] {
		s.preferredLang = v
	}
	// 冷却时长：env > SystemConfig > 默认
	coolSec := envFloat(c.cfg, "TMDB_KEY_COOLDOWN_SEC", 0, 0)
	invalidSec := envFloat(c.cfg, "TMDB_KEY_INVALID_COOLDOWN_SEC", 0, 0)
	if c.sys != nil {
		if v, err := c.sys.Get(ctx, "tmdb_api_base", ""); err == nil && strings.TrimSpace(v) != "" && strings.TrimSpace(c.cfg.Get("TMDB_API_BASE", "")) == "" {
			s.apiBase = normalizeBase(v, defaultAPIBase)
		}
		if v, err := c.sys.Get(ctx, "tmdb_image_base", ""); err == nil && strings.TrimSpace(v) != "" && strings.TrimSpace(c.cfg.Get("TMDB_IMAGE_BASE", "")) == "" {
			s.imageBase = normalizeBase(v, defaultImageBase)
		}
		if v, err := c.sys.Get(ctx, "tmdb_preferred_language", ""); err == nil && languageOptions[strings.TrimSpace(v)] && strings.TrimSpace(c.cfg.Get("TMDB_LANGUAGE", "")) == "" {
			s.preferredLang = strings.TrimSpace(v)
		}
		if coolSec == 0 {
			if v, err := c.sys.Get(ctx, "tmdb_key_cooldown_sec", ""); err == nil {
				if f, err2 := strconv.ParseFloat(strings.TrimSpace(v), 64); err2 == nil && f > 0 {
					coolSec = f
				}
			}
		}
		if invalidSec == 0 {
			if v, err := c.sys.Get(ctx, "tmdb_key_invalid_cooldown_sec", ""); err == nil {
				if f, err2 := strconv.ParseFloat(strings.TrimSpace(v), 64); err2 == nil && f > 0 {
					invalidSec = f
				}
			}
		}
		keys := splitKeys(c.cfg.Get("TMDB_API_KEYS", ""))
		if len(keys) == 0 {
			keys = splitKeys(c.cfg.Get("TMDB_API_KEY", ""))
		}
		if len(keys) == 0 {
			if v, err := c.sys.Get(ctx, "tmdb_api_keys", ""); err == nil {
				keys = splitKeys(v)
			}
		}
		s.keys = keys
	} else {
		keys := splitKeys(c.cfg.Get("TMDB_API_KEYS", ""))
		if len(keys) == 0 {
			keys = splitKeys(c.cfg.Get("TMDB_API_KEY", ""))
		}
		s.keys = keys
	}
	if coolSec <= 0 {
		coolSec = float64(defaultCooldown / time.Second)
	}
	if invalidSec <= 0 {
		invalidSec = float64(defaultInvalidCD / time.Second)
	}
	s.cooldownSec = time.Duration(coolSec * float64(time.Second))
	s.invalidCDSec = time.Duration(invalidSec * float64(time.Second))
	c.settings = s
	c.setAt = time.Now()
	return s
}

// Keys 返回当前密钥池（掩码只露后 4 位，绝不返回原文到日志外）。
func (c *Client) Keys(ctx context.Context) []string {
	return c.loadSettings(ctx).keys
}

// Configured 复刻 TmdbClient.configured：密钥池非空即已配置。
// refresh_person 用它决定是否走 TMDB 补头像。
func (c *Client) Configured(ctx context.Context) bool {
	return len(c.Keys(ctx)) > 0
}

// MaskedKeys 返回掩码后的密钥池（界面/观测用）。
func (c *Client) MaskedKeys(ctx context.Context) []string {
	keys := c.Keys(ctx)
	out := make([]string, len(keys))
	for i, k := range keys {
		if len(k) > 4 {
			out[i] = "****" + k[len(k)-4:]
		} else {
			out[i] = "****"
		}
	}
	return out
}

// PreferredLanguage 返回首选语言。
func (c *Client) PreferredLanguage(ctx context.Context) string {
	return c.loadSettings(ctx).preferredLang
}

// ImageBase 返回图片根地址。
func (c *Client) ImageBase(ctx context.Context) string {
	return c.loadSettings(ctx).imageBase
}

// Stats 返回运行观测。
func (c *Client) Stats() Stats {
	c.statsMu.Lock()
	defer c.statsMu.Unlock()
	return c.stats
}

// pickKey 复刻 Python _pick_key：从轮转起点按序取未排除、未冷却的 key；
// 全池冷却时 allowCooled 才放行。返回 "" 表示无 key。
func (c *Client) pickKey(keys []string, exclude map[string]bool, allowCooled bool) string {
	if len(keys) == 0 {
		return ""
	}
	c.keyMu.Lock()
	defer c.keyMu.Unlock()
	start := c.keyIdx % len(keys)
	now := time.Now()
	for step := 0; step < len(keys); step++ {
		idx := (start + step) % len(keys)
		key := keys[idx]
		if exclude[key] {
			continue
		}
		if e := c.cooldown[key]; e != nil && e.until.After(now) && !allowCooled {
			continue
		}
		c.keyIdx = (idx + 1) % len(keys)
		c.pickedKey = key
		return key
	}
	return ""
}

func (c *Client) coolKey(key, reason string, seconds time.Duration) {
	if seconds < time.Second {
		seconds = time.Second
	}
	c.keyMu.Lock()
	defer c.keyMu.Unlock()
	e := c.cooldown[key]
	if e == nil {
		e = &coolEntry{}
		c.cooldown[key] = e
	}
	until := time.Now().Add(seconds)
	if until.After(e.until) {
		e.until = until
	}
	e.reason = reason
	e.hits++
}

// noteKeyThrottled 复刻 Python：429 冷却 = Retry-After（无则配置值，
// 上限 20s），返回建议等待秒数。
func (c *Client) noteKeyThrottled(key string, retryAfter *float64, cooldownSec time.Duration) float64 {
	wait := 0.0
	if retryAfter != nil && *retryAfter > 0 {
		wait = *retryAfter
	}
	if wait <= 0 {
		wait = cooldownSec.Seconds()
	}
	cool := time.Duration(wait * float64(time.Second))
	if cool > retryAfterCap {
		cool = retryAfterCap
	}
	if cool <= 0 {
		cool = time.Duration(wait * float64(time.Second))
	}
	c.coolKey(key, "限流（HTTP 429）", cool)
	return wait
}

func (c *Client) noteKeyInvalid(key string, invalidCD time.Duration) {
	c.coolKey(key, "无效（HTTP 401）", invalidCD)
}

func (c *Client) limiterFor(key string) *limiter {
	c.limMu.Lock()
	defer c.limMu.Unlock()
	l, ok := c.limiters[key]
	if !ok {
		l = newLimiter(defaultPerSec, defaultMinPerSec, recoverAfter)
		c.limiters[key] = l
	}
	return l
}

// cacheGet 查 L1（过期视为未命中并删除）。
func (c *Client) cacheGet(key string) (any, bool) {
	c.l1Mu.Lock()
	defer c.l1Mu.Unlock()
	e, ok := c.l1[key]
	if !ok {
		return nil, false
	}
	if time.Since(e.at) > l1TTL {
		delete(c.l1, key)
		return nil, false
	}
	return e.value, true
}

// cachePut 写 L1：满了先清过期，再按写入顺序淘汰最旧一批到 75%。
func (c *Client) cachePut(key string, value any) {
	c.l1Mu.Lock()
	defer c.l1Mu.Unlock()
	if _, ok := c.l1[key]; !ok && len(c.l1) >= l1Max {
		now := time.Now()
		for k, e := range c.l1 {
			if now.Sub(e.at) > l1TTL {
				delete(c.l1, k)
			}
		}
		keep := int(float64(l1Max) * l1KeepRatio)
		if keep < 1 {
			keep = 1
		}
		// 按写入顺序淘汰最旧的（l1Order 保写入序）。
		for len(c.l1) > keep-1 && len(c.l1Order) > 0 {
			old := c.l1Order[0]
			c.l1Order = c.l1Order[1:]
			delete(c.l1, old)
		}
	}
	if _, ok := c.l1[key]; !ok {
		c.l1Order = append(c.l1Order, key)
	}
	c.l1[key] = l1Entry{at: time.Now(), value: value}
}

// retryAfterSeconds 复刻 Python _retry_after_seconds：
// Retry-After 秒数优先，否则解析 HTTP-date；都读不到返回 nil。
func retryAfterSeconds(resp *http.Response) *float64 {
	raw := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if raw == "" {
		return nil
	}
	if n, err := strconv.ParseFloat(raw, 64); err == nil {
		f := n
		return &f
	}
	if t, err := http.ParseTime(raw); err == nil {
		f := time.Until(t).Seconds()
		if f < 0 {
			f = 0
		}
		return &f
	}
	return nil
}

// doRequest 发一次带 key 的 GET：先过该 key 的令牌桶，再按
// TMDB_NET_RETRIES 退避重试网络异常。返回 resp 与它的 cancel
// （调用方读完/关掉 body 后再调 cancel——Do 一返回就 cancel 会
// 中断还没读完的响应体，读体随机报 context canceled，见对拍夹具）。
// 失败返回 (nil, nil)。
func (c *Client) doRequest(ctx context.Context, path string, params map[string]string, key string) (*http.Response, context.CancelFunc) {
	st := c.loadSettings(ctx)
	timeout := envFloat(c.cfg, "TMDB_TIMEOUT", float64(defaultTimeout/time.Second), 5.0)
	netRetries := envInt(c.cfg, "TMDB_NET_RETRIES", defaultNetRetries, 0, 4)
	lang := st.preferredLang
	q := url.Values{}
	q.Set("language", lang)
	for k, v := range params {
		q.Set(k, v)
	}
	q.Set("api_key", key)
	full := st.apiBase + path + "?" + q.Encode()
	delay := 0.5
	for attempt := 0; attempt <= netRetries; attempt++ {
		// 重试也要重新取 token：一次重试就是一次真的请求。
		c.limiterFor(key).acquire(ctx)
		reqCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout*float64(time.Second)))
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, full, nil)
		if err != nil {
			cancel()
			return nil, nil
		}
		resp, err := c.http.Do(req)
		if err == nil {
			return resp, cancel
		}
		cancel()
		if attempt >= netRetries {
			c.statsMu.Lock()
			c.stats.NetFail++
			c.statsMu.Unlock()
			return nil, nil
		}
		c.statsMu.Lock()
		c.stats.Retries++
		c.statsMu.Unlock()
		select {
		case <-ctx.Done():
			return nil, nil
		case <-time.After(time.Duration((delay + rand.Float64()*0.25) * float64(time.Second))):
		}
		delay = min(delay*2, 4.0)
	}
	return nil, nil
}

// getWithStatus 复刻 TmdbClient._get_with_status：
// 成功 → (data, 200)；4xx 阴性 → (nil, 码)；全部 key 401 → (nil, 401)；
// 未配置 → (nil, 0)；瞬态抛 *ErrTransient。
func (c *Client) getWithStatus(ctx context.Context, path string, params map[string]string) (map[string]any, int, error) {
	st := c.loadSettings(ctx)
	keys := st.keys
	if len(keys) == 0 {
		return nil, 0, nil
	}
	if !SharedAllow("tmdb") {
		c.statsMu.Lock()
		c.stats.ShortCircuits++
		c.statsMu.Unlock()
		return nil, 0, transientf("TMDB 熔断中（连续失败触发），暂不发请求")
	}
	total := len(keys)
	tried := map[string]bool{}
	lastWait := 0.0
	saw429 := false
	saw401 := false
	for {
		key := c.pickKey(keys, tried, false)
		if key == "" {
			key = c.pickKey(keys, tried, true)
		}
		if key == "" {
			break
		}
		tried[key] = true
		resp, cancel := c.doRequest(ctx, path, params, key)
		if resp == nil {
			SharedRecordFailure("tmdb", 0, "网络请求失败: "+path)
			return nil, 0, transientf("TMDB 网络请求失败（重试耗尽）: %s", path)
		}
		status := resp.StatusCode
		if status == 401 || status == 429 {
			ra := retryAfterSeconds(resp)
			_ = resp.Body.Close()
			cancel()
			if status == 429 {
				wait := c.limiterFor(key).noteThrottled(ra)
				c.noteKeyThrottled(key, &wait, st.cooldownSec)
				if wait > lastWait {
					lastWait = wait
				}
				saw429 = true
			} else {
				saw401 = true
				c.noteKeyInvalid(key, st.invalidCDSec)
			}
			if len(tried) < total {
				if status == 429 && lastWait > 0 {
					sleep := lastWait
					if sleep > 1.0 {
						sleep = 1.0
					}
					select {
					case <-ctx.Done():
						return nil, 0, ctx.Err()
					case <-time.After(time.Duration(sleep * float64(time.Second))):
					}
				}
				continue
			}
			break
		}
		if status >= 500 {
			_ = resp.Body.Close()
			cancel()
			SharedRecordFailure("tmdb", status, "服务端错误: "+path)
			return nil, 0, transientf("TMDB 服务端错误 HTTP %d: %s", status, path)
		}
		if status >= 400 {
			_ = resp.Body.Close()
			cancel()
			SharedReleaseProbe("tmdb")
			return nil, status, nil
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		cancel()
		if err != nil {
			SharedRecordFailure("tmdb", 0, "响应读取失败: "+path)
			return nil, 0, transientf("TMDB 响应读取失败: %s", path)
		}
		var data map[string]any
		if err := json.Unmarshal(body, &data); err != nil {
			SharedRecordFailure("tmdb", 0, "响应解析失败: "+path)
			return nil, 0, transientf("TMDB 响应解析失败: %s", path)
		}
		// 成功：清掉这把的冷却、桶记成功、熔断记成功。
		c.keyMu.Lock()
		delete(c.cooldown, key)
		c.keyMu.Unlock()
		c.limiterFor(key).noteSuccess()
		SharedRecordSuccess("tmdb")
		return data, 200, nil
	}
	if lastWait > 0 {
		select {
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		case <-time.After(time.Duration(lastWait * float64(time.Second))):
		}
	}
	if saw429 {
		SharedRecordFailure("tmdb", 429, "全部密钥限流: "+path)
		return nil, 0, transientf("TMDB 全部密钥限流（HTTP 429）: %s", path)
	}
	SharedReleaseProbe("tmdb")
	if saw401 {
		return nil, 401, nil
	}
	return nil, 0, nil
}

// get 薄封装：只要数据不要状态码。
func (c *Client) get(ctx context.Context, path string, params map[string]string) (map[string]any, error) {
	data, _, err := c.getWithStatus(ctx, path, params)
	return data, err
}

// hasCredits 判断详情载荷是否带 credits（老缓存无此键视为过期重拉）。
func hasCredits(data map[string]any) bool {
	if data == nil {
		return false
	}
	_, ok := data["credits"]
	return ok
}

func hasAggregateCast(data map[string]any) bool {
	if data == nil {
		return false
	}
	_, ok := data["cast"]
	return ok
}

// Details 复刻 TmdbClient.details：tv/movie 详情（append_to_response
// 带 alternative_titles,external_ids,credits）。真实 HTTP 404 落
// 持久阴性标记；200 无 id 的错误载荷不写 L2；瞬态抛错。
func (c *Client) Details(ctx context.Context, tmdbID, kind string, lang ...string) (map[string]any, error) {
	endpoint := "movie"
	if kind == "series" {
		endpoint = "tv"
	}
	lg := c.loadSettings(ctx).preferredLang
	if len(lang) > 0 && languageOptions[lang[0]] {
		lg = lang[0]
	}
	key := "details|" + endpoint + "|" + tmdbID + "|" + lg
	if v, ok := c.cacheGet(key); ok {
		if m, isMap := v.(map[string]any); isMap && hasCredits(m) {
			return m, nil
		}
		if v == nil {
			return nil, nil
		}
	}
	hit, data := c.cache.LoadDetails(endpoint, tmdbID, lg)
	if hit {
		if isDetailsNegative(data) {
			c.cachePut(key, nil)
			return nil, nil
		}
		if m, isMap := data.(map[string]any); isMap && hasCredits(m) {
			c.cachePut(key, m)
			return m, nil
		}
	}
	// 单飞：等锁期间别的 goroutine 可能已填好缓存，二次检查。
	unlock := c.cache.singleFlight(key)
	defer unlock()
	if v, ok := c.cacheGet(key); ok {
		if m, isMap := v.(map[string]any); isMap && hasCredits(m) {
			return m, nil
		}
		if v == nil {
			return nil, nil
		}
	}
	hit, data = c.cache.LoadDetails(endpoint, tmdbID, lg)
	if hit {
		if isDetailsNegative(data) {
			c.cachePut(key, nil)
			return nil, nil
		}
		if m, isMap := data.(map[string]any); isMap && hasCredits(m) {
			c.cachePut(key, m)
			return m, nil
		}
	}
	resp, status, err := c.getWithStatus(ctx, "/"+endpoint+"/"+tmdbID,
		map[string]string{"language": lg, "append_to_response": "alternative_titles,external_ids,credits"})
	if err != nil {
		return nil, err
	}
	if status == 404 {
		c.cache.SaveDetailsNegative(endpoint, tmdbID, lg)
	}
	if resp != nil {
		if _, hasID := resp["id"]; hasID {
			c.cache.SaveDetails(endpoint, tmdbID, resp, lg, nil)
		}
	}
	c.cachePut(key, resp)
	if resp == nil {
		return nil, nil
	}
	return resp, nil
}

// SeasonEpisodes 复刻 TmdbClient.season_episodes：返回单季集列表。
// 404/未配置返回 nil；200 无 episodes 数组抛瞬态。
func (c *Client) SeasonEpisodes(ctx context.Context, tmdbID string, seasonNumber int, lang ...string) ([]any, error) {
	lg := c.loadSettings(ctx).preferredLang
	if len(lang) > 0 && languageOptions[lang[0]] {
		lg = lang[0]
	}
	key := "season_episodes|" + tmdbID + "|" + strconv.Itoa(seasonNumber) + "|" + lg
	if v, ok := c.cacheGet(key); ok {
		if v == nil {
			return nil, nil
		}
		if eps, isList := v.([]any); isList {
			return eps, nil
		}
	}
	cacheKey := tmdbID + "_" + strconv.Itoa(seasonNumber)
	hit, data := c.cache.LoadDetails("season", cacheKey, lg)
	if hit {
		if m, isMap := data.(map[string]any); isMap {
			if eps, ok := m["episodes"]; ok {
				epsList, _ := eps.([]any)
				c.cachePut(key, epsList)
				return epsList, nil
			}
		}
	}
	unlock := c.cache.singleFlight(key)
	defer unlock()
	if v, ok := c.cacheGet(key); ok {
		if v == nil {
			return nil, nil
		}
		if eps, isList := v.([]any); isList {
			return eps, nil
		}
	}
	hit, data = c.cache.LoadDetails("season", cacheKey, lg)
	if hit {
		if m, isMap := data.(map[string]any); isMap {
			if eps, ok := m["episodes"]; ok {
				epsList, _ := eps.([]any)
				c.cachePut(key, epsList)
				return epsList, nil
			}
		}
	}
	resp, err := c.get(ctx, "/tv/"+tmdbID+"/season/"+strconv.Itoa(seasonNumber),
		map[string]string{"language": lg})
	if err != nil {
		return nil, err
	}
	if resp != nil {
		if eps, ok := resp["episodes"]; ok {
			epsList, _ := eps.([]any)
			c.cache.SaveDetails("season", cacheKey, resp, lg, nil)
			c.cachePut(key, epsList)
			return epsList, nil
		}
	}
	if resp == nil {
		c.cachePut(key, nil)
		return nil, nil
	}
	return nil, transientf("TMDB 季接口响应异常（无 episodes 数组）: tv=%s season=%d", tmdbID, seasonNumber)
}

// FindEpisode 在某季里找指定集（复刻 find_episode）。
func (c *Client) FindEpisode(ctx context.Context, tmdbID string, seasonNumber, episodeNumber int, lang ...string) (map[string]any, error) {
	eps, err := c.SeasonEpisodes(ctx, tmdbID, seasonNumber, lang...)
	if err != nil {
		return nil, err
	}
	for _, e := range eps {
		if m, ok := e.(map[string]any); ok {
			if n, ok := toInt(m["episode_number"]); ok && n == episodeNumber {
				return m, nil
			}
		}
	}
	return nil, nil
}

func toInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		return int(i), err == nil
	case string:
		i, err := strconv.Atoi(strings.TrimSpace(n))
		return i, err == nil
	}
	return 0, false
}

// Person 复刻 TmdbClient 对 /person/{id} 的调用（language=en-US）。
// 无缓存：refresh_person 的调用量小、且头像 URL 随配置变，直接走 _get。
func (c *Client) Person(ctx context.Context, personID string) (map[string]any, error) {
	return c.get(ctx, "/person/"+personID, map[string]string{"language": "en-US"})
}

// SearchPerson 复刻 refresh_person 用的 /search/person（只传 query）。
func (c *Client) SearchPerson(ctx context.Context, name string) (map[string]any, error) {
	return c.get(ctx, "/search/person", map[string]string{"query": name})
}
