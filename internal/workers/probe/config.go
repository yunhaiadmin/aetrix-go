package probe

import (
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

// Config 是 probe 工人的全部旋钮，键名与 Python env 逐字对齐
// （probe_worker.py / media_probe.py / scanner.py /
// mediainfo_persist.py 的模块级常量）。
type Config struct {
	// ---- 工人本体（probe_worker.py）----
	Enabled               bool            // PROBE_ONDEMAND_ENABLED，默认开（enabled()）
	ItemTypes             map[string]bool // PROBE_ITEM_TYPES，默认 movie,episode
	ItemTypesSorted       []string
	Workers               int     // PROBE_WORKERS，默认 6，钳 [1,16]
	RemoteConcurrency     int     // PROBE_REMOTE_CONCURRENCY，默认 4，钳 [1,16]
	LocalConcurrency      int     // PROBE_LOCAL_CONCURRENCY，默认 4，钳 [1,16]
	ClaimTTLSec           float64 // PROBE_CLAIM_TTL_SEC，默认 900
	TriageIntervalSec     float64 // PROBE_TRIAGE_INTERVAL_SEC，默认 21600
	BreakerThreshold      int     // PROBE_BREAKER_THRESHOLD，默认 3
	BreakerCooldownSec    float64 // PROBE_BREAKER_COOLDOWN_SEC，默认 300
	BreakerMaxCooldownSec float64 // PROBE_BREAKER_MAX_COOLDOWN_SEC，默认 3600
	BacklogFactor         int     // PROBE_BACKLOG_FACTOR，默认 2
	ClaimBatch            int     // PROBE_CLAIM_BATCH，默认 20，钳 [1,200]
	BufferMaxSec          float64 // PROBE_BUFFER_MAX_SEC，默认 60
	MinIntervalSec        float64 // PROBE_MIN_INTERVAL_SEC，默认 0.5
	SubmitBurst           int     // PROBE_SUBMIT_BURST，默认 = Workers
	PlaybackWorkers       int     // PROBE_PLAYBACK_WORKERS，默认 1
	PlaybackCheckSec      float64 // PROBE_PLAYBACK_CHECK_SEC，默认 30
	IdleSleepSec          float64 // PROBE_IDLE_SLEEP_SEC，默认 5
	IdleMaxSleepSec       float64 // PROBE_IDLE_MAX_SLEEP_SEC，默认 300
	CooldownSec           float64 // PROBE_COOLDOWN_SEC，默认 0
	ResolveTimeoutSec     float64 // PROBE_RESOLVE_TIMEOUT_SEC，默认 20
	ItemTimeoutSec        float64 // PROBE_ITEM_TIMEOUT_SEC，默认 60

	// ---- 判死/重试（media_probe.py）----
	MaxAttempts  int     // PROBE_MAX_ATTEMPTS，默认 3
	RetryBaseSec float64 // PROBE_RETRY_BASE_SEC，默认 60
	RetryMaxSec  float64 // PROBE_RETRY_MAX_SEC，默认 21600

	// ---- 探测管线（scanner.py probe_metadata）----
	FFprobeProbesize       int64   // FFPROBE_PROBESIZE，默认 10485760
	FFprobeAnalyzeDuration int64   // FFPROBE_ANALYZEDURATION，默认 10000000
	FileTimeoutSec         float64 // PROBE_FILE_TIMEOUT_SEC，默认 30，钳 ≥5
	RemoteTimeoutSec       float64 // PROBE_REMOTE_TIMEOUT_SEC，默认 90，钳 ≥10
	RemoteRangeBytes       int64   // PROBE_REMOTE_RANGE_BYTES，默认 1MiB，钳 ≥256KiB
	HeadTailEnabled        bool    // PROBE_HEADTAIL_ENABLED，默认开
	HeadTailHeadBytes      int64   // PROBE_HEADTAIL_HEAD_BYTES，默认 4MiB
	HeadTailTailBytes      int64   // PROBE_HEADTAIL_TAIL_BYTES，默认 16MiB
	HeadTailProbesize      int64   // PROBE_HEADTAIL_PROBESIZE，默认 5MiB
	HeadTailAnalyzeDur     int64   // PROBE_HEADTAIL_ANALYZEDURATION，默认 0
	HeadTailTimeoutSec     float64 // PROBE_HEADTAIL_TIMEOUT_SEC，默认 5，钳 ≥1（L-045）
	RemoteTailBytes        int64   // PROBE_REMOTE_TAIL_BYTES，默认 2MiB
	MoovMaxBytes           int64   // PROBE_MOOV_MAX_BYTES，默认 8MiB
	WholeFileMaxBytes      int64   // PROBE_WHOLE_FILE_MAX_BYTES，默认 200MiB
	HTTPTimeoutSec         float64 // PROBE_HTTP_TIMEOUT，默认 45
	ScanIONice             int     // SCAN_IO_NICE，默认 10，钳 [0,19]

	// ---- MediaInfo JSON 持久化（mediainfo_persist.py）----
	PersistMode string // MEDIAINFO_PERSIST_MODE，默认 "1"
	PersistDir  string // MEDIAINFO_JSON_DIR，默认 /data/mediainfo

	// ---- 挂载层（mounts.py / mount_rclone.py）----
	MountUA               string // MOUNT_UA（缺省回退 transfer115.PAN115_UA 的 env 同名口径）
	RcloneRCURL           string // MOUNT_RCLONE_RC_URL，默认 http://127.0.0.1:5572
	RcloneRCUser          string // MOUNT_RCLONE_RC_USER，默认 ""
	RcloneRCPass          string // MOUNT_RCLONE_RC_PASS，默认 ""
	BlockPrivateMediaURLs bool   // EMBY_BLOCK_PRIVATE_MEDIA_URLS（validate_remote_url）

	// ---- 第 4 步 S0 凭据地基接线（规格 §10.6 偏差 D-1/D-3 结案）----
	DriveAuth    DriveAuth // SA 凭据层（internal/driveauth 的适配）；nil 时 drive 挂载保持 deferred
	DriveAPIBase string    // Drive API 基址覆盖（仅对拍/测试用；空 = https://www.googleapis.com）
}

// 常量（Python 写死值，不走 env）。
const (
	AuthMaxAttempts       = 2     // PROBE_AUTH_MAX_ATTEMPTS
	QuotaRetrySec         = 86400 // PROBE_QUOTA_RETRY_SEC
	TriageChunk           = 5000  // TRIAGE_CHUNK
	RecentPlayDays        = 30
	RecentPlayPriority    = 800
	PreprobePriority      = 500
	OndemandPriority      = 1000
	StatusPublishInterval = 15 * time.Second
	ReclaimInterval       = 60 * time.Second
	QuotaReviveInterval   = 1800 * time.Second
	PauseCacheAge         = 10 * time.Second
	StatusRedisKey        = "aetrix:probe:status" // CacheManager 实际键再加 rb: 前缀
	PauseConfigKey        = "probe_worker_paused"
)

// envFlag 复刻 Python _env_flag：空→默认；不在 {0,false,no,off} 为真。
func envFlag(cfg *config.Config, key string, def bool) bool {
	raw := strings.ToLower(strings.TrimSpace(cfg.Get(key, "")))
	if raw == "" {
		return def
	}
	switch raw {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// envInt 复刻 Python env_int（非法回落默认＋上下限钳制）。
func envInt(cfg *config.Config, key string, def, lo, hi int) int {
	v := def
	if raw := strings.TrimSpace(cfg.Get(key, "")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			v = n
		}
	}
	if v < lo {
		v = lo
	}
	if hi > 0 && v > hi {
		v = hi
	}
	return v
}

func envInt64(cfg *config.Config, key string, def, lo int64) int64 {
	v := def
	if raw := strings.TrimSpace(cfg.Get(key, "")); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			v = n
		}
	}
	if v < lo {
		v = lo
	}
	return v
}

func envFloat(cfg *config.Config, key string, def float64, lo float64) float64 {
	v := def
	if raw := strings.TrimSpace(cfg.Get(key, "")); raw != "" {
		if f, err := strconv.ParseFloat(raw, 64); err == nil {
			v = f
		}
	}
	if v < lo {
		v = lo
	}
	return v
}

func envStr(cfg *config.Config, key, def string) string {
	if raw := strings.TrimSpace(cfg.Get(key, "")); raw != "" {
		return raw
	}
	return def
}

// ConfigFromEnv 按 Python 口径从配置层组装 Config。
func ConfigFromEnv(cfg *config.Config) Config {
	types := map[string]bool{}
	for _, t := range strings.Split(envStr(cfg, "PROBE_ITEM_TYPES", "movie,episode"), ",") {
		if t = strings.TrimSpace(t); t != "" {
			types[t] = true
		}
	}
	sorted := make([]string, 0, len(types))
	for t := range types {
		sorted = append(sorted, t)
	}
	sort.Strings(sorted)
	workers := envInt(cfg, "PROBE_WORKERS", 6, 1, 16)
	burst := envInt(cfg, "PROBE_SUBMIT_BURST", 0, 0, 0)
	if burst <= 0 {
		burst = workers
	}
	return Config{
		Enabled:               envFlag(cfg, "PROBE_ONDEMAND_ENABLED", true),
		ItemTypes:             types,
		ItemTypesSorted:       sorted,
		Workers:               workers,
		RemoteConcurrency:     envInt(cfg, "PROBE_REMOTE_CONCURRENCY", 4, 1, 16),
		LocalConcurrency:      envInt(cfg, "PROBE_LOCAL_CONCURRENCY", 4, 1, 16),
		ClaimTTLSec:           envFloat(cfg, "PROBE_CLAIM_TTL_SEC", 900, 0),
		TriageIntervalSec:     envFloat(cfg, "PROBE_TRIAGE_INTERVAL_SEC", 21600, 0),
		BreakerThreshold:      envInt(cfg, "PROBE_BREAKER_THRESHOLD", 3, 0, 0),
		BreakerCooldownSec:    envFloat(cfg, "PROBE_BREAKER_COOLDOWN_SEC", 300, 0),
		BreakerMaxCooldownSec: envFloat(cfg, "PROBE_BREAKER_MAX_COOLDOWN_SEC", 3600, 0),
		BacklogFactor:         envInt(cfg, "PROBE_BACKLOG_FACTOR", 2, 0, 0),
		ClaimBatch:            envInt(cfg, "PROBE_CLAIM_BATCH", 20, 1, 200),
		BufferMaxSec:          envFloat(cfg, "PROBE_BUFFER_MAX_SEC", 60, 0),
		MinIntervalSec:        envFloat(cfg, "PROBE_MIN_INTERVAL_SEC", 0.5, 0),
		SubmitBurst:           burst,
		PlaybackWorkers:       envInt(cfg, "PROBE_PLAYBACK_WORKERS", 1, 0, 0),
		PlaybackCheckSec:      envFloat(cfg, "PROBE_PLAYBACK_CHECK_SEC", 30, 0),
		IdleSleepSec:          envFloat(cfg, "PROBE_IDLE_SLEEP_SEC", 5, 0),
		IdleMaxSleepSec:       envFloat(cfg, "PROBE_IDLE_MAX_SLEEP_SEC", 300, 0),
		CooldownSec:           envFloat(cfg, "PROBE_COOLDOWN_SEC", 0, 0),
		ResolveTimeoutSec:     envFloat(cfg, "PROBE_RESOLVE_TIMEOUT_SEC", 20, 0),
		ItemTimeoutSec:        envFloat(cfg, "PROBE_ITEM_TIMEOUT_SEC", 60, 0),

		MaxAttempts:  envInt(cfg, "PROBE_MAX_ATTEMPTS", 3, 0, 0),
		RetryBaseSec: envFloat(cfg, "PROBE_RETRY_BASE_SEC", 60, 0),
		RetryMaxSec:  envFloat(cfg, "PROBE_RETRY_MAX_SEC", 21600, 0),

		FFprobeProbesize:       envInt64(cfg, "FFPROBE_PROBESIZE", 10485760, 0),
		FFprobeAnalyzeDuration: envInt64(cfg, "FFPROBE_ANALYZEDURATION", 10000000, 0),
		FileTimeoutSec:         envFloat(cfg, "PROBE_FILE_TIMEOUT_SEC", 30, 5),
		RemoteTimeoutSec:       envFloat(cfg, "PROBE_REMOTE_TIMEOUT_SEC", 90, 10),
		RemoteRangeBytes:       envInt64(cfg, "PROBE_REMOTE_RANGE_BYTES", 1048576, 262144),
		HeadTailEnabled:        envFlag(cfg, "PROBE_HEADTAIL_ENABLED", true),
		HeadTailHeadBytes:      envInt64(cfg, "PROBE_HEADTAIL_HEAD_BYTES", 4194304, 0),
		HeadTailTailBytes:      envInt64(cfg, "PROBE_HEADTAIL_TAIL_BYTES", 16777216, 0),
		HeadTailProbesize:      envInt64(cfg, "PROBE_HEADTAIL_PROBESIZE", 5242880, 0),
		HeadTailAnalyzeDur:     envInt64(cfg, "PROBE_HEADTAIL_ANALYZEDURATION", 0, 0),
		HeadTailTimeoutSec:     envFloat(cfg, "PROBE_HEADTAIL_TIMEOUT_SEC", 5, 1),
		RemoteTailBytes:        envInt64(cfg, "PROBE_REMOTE_TAIL_BYTES", 2097152, 0),
		MoovMaxBytes:           envInt64(cfg, "PROBE_MOOV_MAX_BYTES", 8388608, 0),
		WholeFileMaxBytes:      envInt64(cfg, "PROBE_WHOLE_FILE_MAX_BYTES", 209715200, 0),
		HTTPTimeoutSec:         envFloat(cfg, "PROBE_HTTP_TIMEOUT", 45, 0),
		ScanIONice:             envInt(cfg, "SCAN_IO_NICE", 10, 0, 19),

		PersistMode: envStr(cfg, "MEDIAINFO_PERSIST_MODE", "1"),
		PersistDir:  envStr(cfg, "MEDIAINFO_JSON_DIR", "/data/mediainfo"),

		MountUA:               mountUA(cfg),
		RcloneRCURL:           strings.TrimRight(envStr(cfg, "MOUNT_RCLONE_RC_URL", "http://127.0.0.1:5572"), "/"),
		RcloneRCUser:          cfg.Get("MOUNT_RCLONE_RC_USER", ""),
		RcloneRCPass:          cfg.Get("MOUNT_RCLONE_RC_PASS", ""),
		BlockPrivateMediaURLs: envFlag(cfg, "EMBY_BLOCK_PRIVATE_MEDIA_URLS", false),
	}
}

// mountUA 复刻 mounts.MOUNT_UA 的 env 链：MOUNT_UA 优先，其次
// PAN115_USER_AGENT（transfer115.PAN115_UA），都缺用代码默认值。
func mountUA(cfg *config.Config) string {
	if v := cfg.Get("MOUNT_UA", ""); v != "" {
		return v
	}
	if v := cfg.Get("PAN115_USER_AGENT", ""); v != "" {
		return v
	}
	return DefaultMountUA
}

// PersistEnabled 复刻 mediainfo_persist 的开关口径：
// 模式 "0"/false/no/off/none 为关，"restore-only" 只读不写，其余为开。
func (c Config) PersistEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(c.PersistMode)) {
	case "0", "false", "no", "off", "none":
		return false
	}
	return true
}

// PersistWritable 在 PersistEnabled 基础上排除 restore-only。
func (c Config) PersistWritable() bool {
	if !c.PersistEnabled() {
		return false
	}
	return strings.ToLower(strings.TrimSpace(c.PersistMode)) != "restore-only"
}
