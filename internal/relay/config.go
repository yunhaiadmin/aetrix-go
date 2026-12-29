// Package relay 是定格清单的 Go 实现：Range 中继
// （挂载腿＋Drive 腿）、上游长连接池、预读、热缓存。行为逐项对齐 Python
// 侧 backend/emby_server/streaming.py 与 relay_hot_cache.py，规格见
// docs/go-migration/relay-spec.md。本文件是配置层：所有 env 键名、默认
// 值与钳制域与 Python 侧逐一对齐（出处写在每项注释里）。
package relay

import (
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/envx"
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
	// 预读收窄（Phase 0）：显式标记（?mse=1 / X-Aetrix-Client: web-player）
	// 或开启小 Range 自动收窄时，把跨请求预读窗口/并发收窄到以下默认值。
	// 窗口 128MB→16MB（8 倍）；并发只收「单个收窄任务内的 localSem」
	// 4→1（见 prefetch.go runPrefetch），全局共享的 pfSem 仍是
	// PrefetchConcurrency（默认 4，所有预读/起播任务共用），并未改成 1。
	// 目的：避免 remux 引擎的 6MB 级有界 Range 触发 128MB 后台预读
	// 放大；默认完全不改未标记请求的既有口径。
	defaultPrefetchNarrowBytes        = 16 << 20
	prefetchNarrowBytesCeil           = 256 << 20
	defaultPrefetchNarrowConcurrency  = 1
	defaultPrefetchSmallRangeMaxBytes = 8 << 20 // 有界小块 Range 判定上限 8MiB
	prefetchSmallRangeMaxBytesCeil    = 256 << 20
	defaultWarmupBytes                = SegmentSize // PlaybackInfo 预热只拉最小一段（1MiB，省下载额度；env 可调大）
	warmupBytesCeil                   = 128 << 20
	defaultStartupBytes               = 16 << 20 // 起播大窗 16MB（relay-startup-boost）
	startupBytesCeil                  = 128 << 20
	defaultStartupWaitMS              = 4000 // 起播合并等待上限（relay-startup-boost）
	startupWaitMSCeil                 = 30000
	prefetchMaxTasks                  = 16
	writeQueueSize                    = 128
	generationDictCeil                = 4096
	generationIdleTTLSeconds          = 3600.0
	evictTargetPercent                = 95
	maxRedirects                      = 5
	pinCacheTTLSeconds                = 300.0
	hotCacheMaxBytesConfigKey         = "relay_hot_cache_max_bytes"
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
	// 预读收窄（Phase 0）：显式标记请求与有界小块 Range 的收窄策略。
	// NarrowEnabled 是显式标记路径总开关（默认开；标记只来自 Phase 1
	// remux 引擎，旧客户端不带，故默认开也零旧流量影响）；
	// SmallRangeEnabled 是未标记小 Range 的自动识别开关（默认关，
	// 避免误伤现有 libmedia 的 5MiB 顺序读与 Emby 客户端）。
	PrefetchNarrowEnabled      bool
	PrefetchSmallRangeEnabled  bool
	PrefetchSmallRangeMaxBytes int64
	PrefetchNarrowBytes        int64
	PrefetchNarrowConcurrency  int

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
	mountMax := envx.Int(c.Get("RELAY_MAX_CONNECTIONS", ""), defaultRelayMaxConns, poolConnsMin, poolConnsMax)
	mountKeep := envx.Int(c.Get("RELAY_MAX_KEEPALIVE_CONNECTIONS", ""), defaultRelayKeepalive, poolKeepaliveMin, poolKeepaliveMax)
	if mountKeep > mountMax {
		mountKeep = mountMax
	}
	driveMax := envx.Int(c.Get("DRIVE_RELAY_MAX_CONNECTIONS", ""), defaultRelayMaxConns, poolConnsMin, poolConnsMax)
	driveKeep := envx.Int(c.Get("DRIVE_RELAY_MAX_KEEPALIVE_CONNECTIONS", ""), defaultRelayKeepalive, poolKeepaliveMin, poolKeepaliveMax)
	if driveKeep > driveMax {
		driveKeep = driveMax
	}

	stall := envx.Float(c.Get("MOUNT_RELAY_STALL_TIMEOUT_SEC", ""), defaultStallTimeoutSeconds)
	if stall < 0 {
		stall = 0 // Python 口径 max(0.0, value)：负数钳到 0=关看门狗
	}
	cooldown := envx.Float(c.Get("DRIVE_RELAY_POOL_BREAKER_COOLDOWN_SEC", ""), defaultBreakerCooldown)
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
		HotCacheEnabled:            envx.FlagStrict(c.Get("RELAY_HOT_CACHE_ENABLED", ""), true),
		HotCacheDir:                c.Get("RELAY_HOT_CACHE_DIR", defaultHotCacheDir),
		HotCacheMinFreeBytes:       uint64(envx.Int64(c.Get("RELAY_HOT_CACHE_MIN_FREE_BYTES", ""), defaultMinFreeBytes, 0, minFreeBytesCeil)),
		HotCachePartialEnabled:     envx.FlagStrict(c.Get("RELAY_HOT_CACHE_PARTIAL_ENABLED", ""), true),
		PrefetchBytes:              alignDown(envx.Int64(c.Get("RELAY_HOT_CACHE_PREFETCH_BYTES", ""), defaultPrefetchBytes, 0, prefetchBytesCeil)),
		PrefetchFetchBytes:         alignDown(envx.Int64(c.Get("RELAY_HOT_CACHE_PREFETCH_FETCH_BYTES", ""), defaultPrefetchFetchBytes, SegmentSize, prefetchFetchBytesCeil)),
		PrefetchConcurrency:        envx.Int(c.Get("RELAY_HOT_CACHE_PREFETCH_CONCURRENCY", ""), defaultPrefetchConcurrency, prefetchConcurrencyMin, prefetchConcurrencyMax),
		WarmupBytes:                alignDown(envx.Int64(c.Get("RELAY_HOT_CACHE_WARMUP_BYTES", ""), defaultWarmupBytes, 0, warmupBytesCeil)),
		StartupBytes:               alignDown(envx.Int64(c.Get("RELAY_HOT_CACHE_STARTUP_BYTES", ""), defaultStartupBytes, 0, startupBytesCeil)),
		StartupWait:                time.Duration(envx.Int(c.Get("RELAY_HOT_CACHE_STARTUP_WAIT_MS", ""), defaultStartupWaitMS, 0, startupWaitMSCeil)) * time.Millisecond,
		PrefetchNarrowEnabled:      envx.FlagStrict(c.Get("RELAY_HOT_CACHE_PREFETCH_NARROW_ENABLED", ""), true),
		PrefetchSmallRangeEnabled:  envx.FlagStrict(c.Get("RELAY_HOT_CACHE_PREFETCH_SMALL_RANGE_ENABLED", ""), false),
		PrefetchSmallRangeMaxBytes: envx.Int64(c.Get("RELAY_HOT_CACHE_PREFETCH_SMALL_RANGE_MAX_BYTES", ""), defaultPrefetchSmallRangeMaxBytes, 0, prefetchSmallRangeMaxBytesCeil),
		PrefetchNarrowBytes:        alignDown(envx.Int64(c.Get("RELAY_HOT_CACHE_PREFETCH_NARROW_BYTES", ""), defaultPrefetchNarrowBytes, 0, prefetchNarrowBytesCeil)),
		PrefetchNarrowConcurrency:  envx.Int(c.Get("RELAY_HOT_CACHE_PREFETCH_NARROW_CONCURRENCY", ""), defaultPrefetchNarrowConcurrency, prefetchConcurrencyMin, prefetchConcurrencyMax),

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
		StreamPrefetchChunks:  envx.Int(c.Get("STREAM_RELAY_PREFETCH_CHUNKS", ""), defaultPrefetchChunks, prefetchChunksMin, prefetchChunksMax),
		FinalURLCacheTTL:      time.Duration(envx.Int(c.Get("DRIVE_RELAY_FINAL_URL_CACHE_TTL_SEC", ""), defaultFinalURLCacheTTL, finalURLCacheTTLMin, finalURLCacheTTLMax)) * time.Second,
		BreakerThreshold:      envx.Int(c.Get("DRIVE_RELAY_POOL_BREAKER_THRESHOLD", ""), defaultBreakerThreshold, breakerThresholdMin, 1<<30),
		BreakerCooldown:       time.Duration(cooldown * float64(time.Second)),
		SAFailoverMaxAttempts: envx.Int(c.Get("RELAY_SA_FAILOVER_MAX_ATTEMPTS", ""), defaultSAFailoverAttempts, 1, 1<<30),

		MediaURLAllowlist:    allowlist,
		DNSPinningEnabled:    pinningEnabled(c),
		EdgeCacheMode:        edgeCacheMode(c),
		DefaultUA:            ua,
		DriveUsercontentBase: driveUsercontentBaseDefault,
		DriveAPIBase:         driveAPIBaseDefault,
	}
}
