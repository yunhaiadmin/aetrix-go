// Package relay 是定格清单的 Go 实现：Range 中继
// （挂载腿＋Drive 腿）、上游长连接池、预读、热缓存。行为逐项对齐 Python
// 侧 backend/emby_server/streaming.py 与 relay_hot_cache.py，规格见
// docs/go-migration/relay-spec.md。本文件是配置层：所有 env 键名、默认
// 值与钳制域与 Python 侧逐一对齐（出处写在每项注释里）。
package relay

import (
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

// 常量口径（streaming.py / relay_hot_cache.py 的模块常量）。
const (
	// SegmentSize 热缓存分段大小，与 streaming.READ_CHUNK 对齐（1MiB）。
	SegmentSize = 1048576
	// ReadChunk 上游读块大小（streaming.READ_CHUNK）。
	ReadChunk = 1048576
	// StreamChunk 结束位未知时的默认区间口径（streaming.CHUNK）；
	// 本步中继路径不直接用它，保留对齐记录。
	StreamChunk = 262144

	defaultRelayMaxConns       = 32
	defaultRelayKeepalive      = 16
	poolConnsMin               = 1
	poolConnsMax               = 512
	poolKeepaliveMin           = 0
	poolKeepaliveMax           = 512
	keepaliveExpirySeconds     = 30
	connectTimeoutSeconds      = 10.0
	readTimeoutSeconds         = 30.0
	writeTimeoutSeconds        = 30.0
	poolTimeoutSeconds         = 10.0
	redirectMaxConns           = 4
	redirectKeepalive          = 2
	redirectPoolTimeoutSec     = 3.0
	defaultStallTimeoutSeconds = 60.0
	defaultPrefetchChunks      = 3
	prefetchChunksMin          = 0
	prefetchChunksMax          = 8
	defaultFinalURLCacheTTL    = 120
	finalURLCacheTTLMin        = 0
	finalURLCacheTTLMax        = 600
	defaultBreakerThreshold    = 3
	breakerThresholdMin        = 1
	defaultBreakerCooldown     = 15.0
	breakerCooldownMin         = 1.0
	defaultSAFailoverAttempts  = 3
	defaultHotCacheDir         = "/data/relay-hot-cache"
	defaultHotCacheMaxBytes    = 20 << 30 // 20GiB，两腿共享一池
	hotCacheMaxBytesCeil       = 1000000000000000
	defaultMinFreeBytes        = 10 << 30 // 10GiB 磁盘余量护栏
	minFreeBytesCeil           = 1000000000000000
	defaultPrefetchBytes       = 128 << 20 // 跨请求预读窗口 128MB
	prefetchBytesCeil          = 256 << 20
	defaultPrefetchFetchBytes  = 32 << 20 // 单次取数粒度 32MB
	prefetchFetchBytesCeil     = 64 << 20
	defaultPrefetchConcurrency = 4
	prefetchConcurrencyMin     = 1
	prefetchConcurrencyMax     = 16
	defaultWarmupBytes         = 32 << 20 // PlaybackInfo 预热 32MB
	warmupBytesCeil            = 128 << 20
	defaultStartupBytes        = 16 << 20 // 起播大窗 16MB（relay-startup-boost）
	startupBytesCeil           = 128 << 20
	defaultStartupWaitMS       = 4000 // 起播合并等待上限（relay-startup-boost）
	startupWaitMSCeil          = 30000
	prefetchMaxTasks           = 16
	writeQueueSize             = 128
	generationDictCeil         = 4096
	generationIdleTTLSeconds   = 3600.0
	evictTargetPercent         = 95
	maxRedirects               = 5
	pinCacheTTLSeconds         = 300.0
	hotCacheMaxBytesConfigKey  = "relay_hot_cache_max_bytes"
	// 信号预存（预见层第三层）子额度：prefetch 类在盘总字节上限，
	// 与总上限同款 SystemConfig 热读；默认同为 20GiB（即默认不额外
	// 限制，收紧靠配置），0=停写预存。
	prefetchMaxBytesConfigKey   = "relay_hot_cache_prefetch_max_bytes"
	defaultPrefetchMaxBytes     = 20 << 30
	edgeCacheModeQueryIgnore    = "query_ignore"
	edgeCacheDebugHeader        = "X-Edge-Cache-Mode"
	edgeCacheDebugHeaderValue   = "query-ignore"
	defaultPan115UA             = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0 Safari/537.36"
	driveUsercontentBaseDefault = "https://drive.usercontent.google.com"
	driveAPIBaseDefault         = "https://www.googleapis.com"
)

// Config 是中继的全部运行口径（加载时一次性解析 env；热读键
// relay_hot_cache_max_bytes 不在这里，走 SystemConfig 读口，见 hotcache）。
type Config struct {
	// 热缓存（relay_hot_cache.py 的 env 口径）
	HotCacheEnabled        bool
	HotCacheDir            string
	HotCacheMinFreeBytes   uint64
	HotCachePartialEnabled bool
	PrefetchBytes          int64
	PrefetchFetchBytes     int64
	PrefetchConcurrency    int
	WarmupBytes            int64
	// 起播大窗字节数（RELAY_HOT_CACHE_STARTUP_BYTES）与请求路径对
	// 在途分段的有界等待（RELAY_HOT_CACHE_STARTUP_WAIT_MS）；
	// relay-startup-boost 新增，Python 侧无对应键。
	StartupBytes int64
	StartupWait  time.Duration

	// 连接池（streaming.py 的 httpx Limits 口径，两池独立）
	MountMaxConns   int
	MountKeepalive  int
	DriveMaxConns   int
	DriveKeepalive  int
	KeepaliveExpiry time.Duration
	ConnectTimeout  time.Duration
	ReadTimeout     time.Duration
	WriteTimeout    time.Duration
	PoolTimeout     time.Duration

	// 客户端停读看门狗（MOUNT_RELAY_STALL_TIMEOUT_SEC，0=关）
	StallTimeout time.Duration
	// Drive 腿流内预读块数（STREAM_RELAY_PREFETCH_CHUNKS，0=关）
	StreamPrefetchChunks int
	// Drive 最终 URL 缓存 TTL（DRIVE_RELAY_FINAL_URL_CACHE_TTL_SEC，0=关）
	FinalURLCacheTTL time.Duration
	// Drive 池熔断（DRIVE_RELAY_POOL_BREAKER_*）
	BreakerThreshold int
	BreakerCooldown  time.Duration
	// SA 换号总尝试次数（含首次）：Python 侧由调用方从 SystemConfig 键
	// drive_relay_sa_failover_max_attempts 传入、未传默认 3；独立 relay
	// 服务没有调用方，先以 env RELAY_SA_FAILOVER_MAX_ATTEMPTS 承接、
	// 默认 3，部署半步再接 SystemConfig。
	SAFailoverMaxAttempts int

	// SSRF 校验显式放行名单（EMBY_MEDIA_URL_ALLOWLIST，逗号分隔 host）
	MediaURLAllowlist []string
	// DNS pinning 总开关（EMBY_DNS_PINNING，默认开；取值不在
	// {1,true,yes,on} 内即关——dns_pinning.py 的原口径）
	DNSPinningEnabled bool
	// 边缘缓存调试头模式（EDGE_CACHE_MODE，仅 query_ignore 有行为）
	EdgeCacheMode string
	// 上游默认 UA（REMOTE_UA = MOUNT_UA 或 PAN115_UA）
	DefaultUA string
	// Drive URL 构造基址（测试可覆盖；生产恒为默认值）
	DriveUsercontentBase string
	DriveAPIBase         string
}

func envInt(c *config.Config, key string, def, lo, hi int) int {
	raw := c.Get(key, "")
	if strings.TrimSpace(raw) == "" {
		return def
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return def
	}
	if n < lo {
		return lo
	}
	if n > hi {
		return hi
	}
	return n
}

func envInt64(c *config.Config, key string, def, lo, hi int64) int64 {
	raw := c.Get(key, "")
	if strings.TrimSpace(raw) == "" {
		return def
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return def
	}
	if n < lo {
		return lo
	}
	if n > hi {
		return hi
	}
	return n
}

func envFloat(c *config.Config, key string, def float64) float64 {
	raw := c.Get(key, "")
	if strings.TrimSpace(raw) == "" {
		return def
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return def
	}
	return f
}

// envOn 对齐 relay_hot_cache._env_on：{1,true,yes,on}（小写去空白）为开，
// 缺失回默认。
func envOn(c *config.Config, key string, def bool) bool {
	raw, present := lookup(c, key)
	if !present {
		return def
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return def
}

// lookup 区分「键不存在」与「键为空串」：internal/config 的 Get 用默认
// 值吞掉了这个区别，这里直接查原始映射语义——Config.Get(key, "")
// 在键缺失与空串时都返回 ""，与 Python os.getenv 的 None/"" 之别在
// 本包所有键上都不改变结果（空串一律按未配处理），故不另设接口。
func lookup(c *config.Config, key string) (string, bool) {
	v := c.Get(key, "")
	if v == "" {
		return "", false
	}
	return v, true
}

// edgeCacheMode 对齐 edge_cache.mode()：别名 query-ignore/queryignore
// 归一为 query_ignore，非法值归一为 off。
func edgeCacheMode(c *config.Config) string {
	raw := strings.ToLower(strings.TrimSpace(c.Get("EDGE_CACHE_MODE", "off")))
	switch raw {
	case "query-ignore", "queryignore":
		return "query_ignore"
	case "off", "query_ignore", "header":
		return raw
	}
	return "off"
}

// pinningEnabled 对齐 dns_pinning_enabled()：缺失默认 "true"，
// strip+lower 后在 {1,true,yes,on} 内为开，其余（包括非法值）为关。
func pinningEnabled(c *config.Config) bool {
	switch strings.ToLower(strings.TrimSpace(c.Get("EMBY_DNS_PINNING", "true"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// alignDown 把字节数向下对齐到整分段（预读窗口/取数粒度/预热窗口口径）。
func alignDown(n int64) int64 {
	if n <= 0 {
		return 0
	}
	return n / SegmentSize * SegmentSize
}

// LoadConfig 按 Python 侧各 _env_* 函数的口径解析全部中继配置。
func LoadConfig(c *config.Config) Config {
	mountMax := envInt(c, "RELAY_MAX_CONNECTIONS", defaultRelayMaxConns, poolConnsMin, poolConnsMax)
	mountKeep := envInt(c, "RELAY_MAX_KEEPALIVE_CONNECTIONS", defaultRelayKeepalive, poolKeepaliveMin, poolKeepaliveMax)
	if mountKeep > mountMax {
		mountKeep = mountMax
	}
	driveMax := envInt(c, "DRIVE_RELAY_MAX_CONNECTIONS", defaultRelayMaxConns, poolConnsMin, poolConnsMax)
	driveKeep := envInt(c, "DRIVE_RELAY_MAX_KEEPALIVE_CONNECTIONS", defaultRelayKeepalive, poolKeepaliveMin, poolKeepaliveMax)
	if driveKeep > driveMax {
		driveKeep = driveMax
	}

	stall := envFloat(c, "MOUNT_RELAY_STALL_TIMEOUT_SEC", defaultStallTimeoutSeconds)
	if stall < 0 {
		stall = 0 // Python 口径 max(0.0, value)：负数钳到 0=关看门狗
	}
	cooldown := envFloat(c, "DRIVE_RELAY_POOL_BREAKER_COOLDOWN_SEC", defaultBreakerCooldown)
	if cooldown < breakerCooldownMin {
		cooldown = breakerCooldownMin
	}

	ua := c.Get("MOUNT_UA", "")
	if ua == "" {
		ua = c.Get("PAN115_USER_AGENT", defaultPan115UA)
	}

	var allowlist []string
	for _, part := range strings.Split(c.Get("EMBY_MEDIA_URL_ALLOWLIST", ""), ",") {
		if h := strings.ToLower(strings.TrimSpace(part)); h != "" {
			allowlist = append(allowlist, h)
		}
	}

	return Config{
		HotCacheEnabled:        envOn(c, "RELAY_HOT_CACHE_ENABLED", true),
		HotCacheDir:            c.Get("RELAY_HOT_CACHE_DIR", defaultHotCacheDir),
		HotCacheMinFreeBytes:   uint64(envInt64(c, "RELAY_HOT_CACHE_MIN_FREE_BYTES", defaultMinFreeBytes, 0, minFreeBytesCeil)),
		HotCachePartialEnabled: envOn(c, "RELAY_HOT_CACHE_PARTIAL_ENABLED", true),
		PrefetchBytes:          alignDown(envInt64(c, "RELAY_HOT_CACHE_PREFETCH_BYTES", defaultPrefetchBytes, 0, prefetchBytesCeil)),
		PrefetchFetchBytes:     alignDown(envInt64(c, "RELAY_HOT_CACHE_PREFETCH_FETCH_BYTES", defaultPrefetchFetchBytes, SegmentSize, prefetchFetchBytesCeil)),
		PrefetchConcurrency:    envInt(c, "RELAY_HOT_CACHE_PREFETCH_CONCURRENCY", defaultPrefetchConcurrency, prefetchConcurrencyMin, prefetchConcurrencyMax),
		WarmupBytes:            alignDown(envInt64(c, "RELAY_HOT_CACHE_WARMUP_BYTES", defaultWarmupBytes, 0, warmupBytesCeil)),
		StartupBytes:           alignDown(envInt64(c, "RELAY_HOT_CACHE_STARTUP_BYTES", defaultStartupBytes, 0, startupBytesCeil)),
		StartupWait:            time.Duration(envInt(c, "RELAY_HOT_CACHE_STARTUP_WAIT_MS", defaultStartupWaitMS, 0, startupWaitMSCeil)) * time.Millisecond,

		MountMaxConns:   mountMax,
		MountKeepalive:  mountKeep,
		DriveMaxConns:   driveMax,
		DriveKeepalive:  driveKeep,
		KeepaliveExpiry: keepaliveExpirySeconds * time.Second,
		ConnectTimeout:  time.Duration(connectTimeoutSeconds * float64(time.Second)),
		ReadTimeout:     time.Duration(readTimeoutSeconds * float64(time.Second)),
		WriteTimeout:    time.Duration(writeTimeoutSeconds * float64(time.Second)),
		PoolTimeout:     time.Duration(poolTimeoutSeconds * float64(time.Second)),

		StallTimeout:          time.Duration(stall * float64(time.Second)),
		StreamPrefetchChunks:  envInt(c, "STREAM_RELAY_PREFETCH_CHUNKS", defaultPrefetchChunks, prefetchChunksMin, prefetchChunksMax),
		FinalURLCacheTTL:      time.Duration(envInt(c, "DRIVE_RELAY_FINAL_URL_CACHE_TTL_SEC", defaultFinalURLCacheTTL, finalURLCacheTTLMin, finalURLCacheTTLMax)) * time.Second,
		BreakerThreshold:      envInt(c, "DRIVE_RELAY_POOL_BREAKER_THRESHOLD", defaultBreakerThreshold, breakerThresholdMin, 1<<30),
		BreakerCooldown:       time.Duration(cooldown * float64(time.Second)),
		SAFailoverMaxAttempts: envInt(c, "RELAY_SA_FAILOVER_MAX_ATTEMPTS", defaultSAFailoverAttempts, 1, 1<<30),

		MediaURLAllowlist:    allowlist,
		DNSPinningEnabled:    pinningEnabled(c),
		EdgeCacheMode:        edgeCacheMode(c),
		DefaultUA:            ua,
		DriveUsercontentBase: driveUsercontentBaseDefault,
		DriveAPIBase:         driveAPIBaseDefault,
	}
}
