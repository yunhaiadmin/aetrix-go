package probe

import (
	"sort"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/envx"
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

	// MergedPreprobePriority 是 Triage 收编存量合并副本（merged_into_id
	// 非空）的优先级：低于主条目默认入队（enrich 100）与 PreprobePriority
	// （500），存量 5 万级副本回补不会抢占新入库主条目的实时探测；
	// 最近播放（800）与按需播放（1000）仍可随时提权。
	MergedPreprobePriority = 50
)

// ConfigFromEnv 按 Python 口径从配置层组装 Config。
func ConfigFromEnv(cfg *config.Config) Config {
	types := map[string]bool{}
	for _, t := range strings.Split(envx.Str(cfg.Get("PROBE_ITEM_TYPES", ""), "movie,episode"), ",") {
		if t = strings.TrimSpace(t); t != "" {
			types[t] = true
		}
	}
	sorted := make([]string, 0, len(types))
	for t := range types {
		sorted = append(sorted, t)
	}
	sort.Strings(sorted)
	workers := envx.IntClampDef(cfg.Get("PROBE_WORKERS", ""), 6, 1, 16)
	burst := envx.IntClampDef(cfg.Get("PROBE_SUBMIT_BURST", ""), 0, 0, 0)
	if burst <= 0 {
		burst = workers
	}
	return Config{
		Enabled:               envx.Flag(cfg.Get("PROBE_ONDEMAND_ENABLED", ""), true),
		ItemTypes:             types,
		ItemTypesSorted:       sorted,
		Workers:               workers,
		RemoteConcurrency:     envx.IntClampDef(cfg.Get("PROBE_REMOTE_CONCURRENCY", ""), 4, 1, 16),
		LocalConcurrency:      envx.IntClampDef(cfg.Get("PROBE_LOCAL_CONCURRENCY", ""), 4, 1, 16),
		ClaimTTLSec:           envx.FloatMinClampDef(cfg.Get("PROBE_CLAIM_TTL_SEC", ""), 900, 0),
		TriageIntervalSec:     envx.FloatMinClampDef(cfg.Get("PROBE_TRIAGE_INTERVAL_SEC", ""), 21600, 0),
		BreakerThreshold:      envx.IntClampDef(cfg.Get("PROBE_BREAKER_THRESHOLD", ""), 3, 0, 0),
		BreakerCooldownSec:    envx.FloatMinClampDef(cfg.Get("PROBE_BREAKER_COOLDOWN_SEC", ""), 300, 0),
		BreakerMaxCooldownSec: envx.FloatMinClampDef(cfg.Get("PROBE_BREAKER_MAX_COOLDOWN_SEC", ""), 3600, 0),
		BacklogFactor:         envx.IntClampDef(cfg.Get("PROBE_BACKLOG_FACTOR", ""), 2, 0, 0),
		ClaimBatch:            envx.IntClampDef(cfg.Get("PROBE_CLAIM_BATCH", ""), 20, 1, 200),
		BufferMaxSec:          envx.FloatMinClampDef(cfg.Get("PROBE_BUFFER_MAX_SEC", ""), 60, 0),
		MinIntervalSec:        envx.FloatMinClampDef(cfg.Get("PROBE_MIN_INTERVAL_SEC", ""), 0.5, 0),
		SubmitBurst:           burst,
		PlaybackWorkers:       envx.IntClampDef(cfg.Get("PROBE_PLAYBACK_WORKERS", ""), 1, 0, 0),
		PlaybackCheckSec:      envx.FloatMinClampDef(cfg.Get("PROBE_PLAYBACK_CHECK_SEC", ""), 30, 0),
		IdleSleepSec:          envx.FloatMinClampDef(cfg.Get("PROBE_IDLE_SLEEP_SEC", ""), 5, 0),
		IdleMaxSleepSec:       envx.FloatMinClampDef(cfg.Get("PROBE_IDLE_MAX_SLEEP_SEC", ""), 300, 0),
		CooldownSec:           envx.FloatMinClampDef(cfg.Get("PROBE_COOLDOWN_SEC", ""), 0, 0),
		ResolveTimeoutSec:     envx.FloatMinClampDef(cfg.Get("PROBE_RESOLVE_TIMEOUT_SEC", ""), 20, 0),
		ItemTimeoutSec:        envx.FloatMinClampDef(cfg.Get("PROBE_ITEM_TIMEOUT_SEC", ""), 60, 0),

		MaxAttempts:  envx.IntClampDef(cfg.Get("PROBE_MAX_ATTEMPTS", ""), 3, 0, 0),
		RetryBaseSec: envx.FloatMinClampDef(cfg.Get("PROBE_RETRY_BASE_SEC", ""), 60, 0),
		RetryMaxSec:  envx.FloatMinClampDef(cfg.Get("PROBE_RETRY_MAX_SEC", ""), 21600, 0),

		FFprobeProbesize:       envx.Int64MinClampDef(cfg.Get("FFPROBE_PROBESIZE", ""), 10485760, 0),
		FFprobeAnalyzeDuration: envx.Int64MinClampDef(cfg.Get("FFPROBE_ANALYZEDURATION", ""), 10000000, 0),
		FileTimeoutSec:         envx.FloatMinClampDef(cfg.Get("PROBE_FILE_TIMEOUT_SEC", ""), 30, 5),
		RemoteTimeoutSec:       envx.FloatMinClampDef(cfg.Get("PROBE_REMOTE_TIMEOUT_SEC", ""), 90, 10),
		RemoteRangeBytes:       envx.Int64MinClampDef(cfg.Get("PROBE_REMOTE_RANGE_BYTES", ""), 1048576, 262144),
		HeadTailEnabled:        envx.Flag(cfg.Get("PROBE_HEADTAIL_ENABLED", ""), true),
		HeadTailHeadBytes:      envx.Int64MinClampDef(cfg.Get("PROBE_HEADTAIL_HEAD_BYTES", ""), 4194304, 0),
		HeadTailTailBytes:      envx.Int64MinClampDef(cfg.Get("PROBE_HEADTAIL_TAIL_BYTES", ""), 16777216, 0),
		HeadTailProbesize:      envx.Int64MinClampDef(cfg.Get("PROBE_HEADTAIL_PROBESIZE", ""), 5242880, 0),
		HeadTailAnalyzeDur:     envx.Int64MinClampDef(cfg.Get("PROBE_HEADTAIL_ANALYZEDURATION", ""), 0, 0),
		HeadTailTimeoutSec:     envx.FloatMinClampDef(cfg.Get("PROBE_HEADTAIL_TIMEOUT_SEC", ""), 5, 1),
		RemoteTailBytes:        envx.Int64MinClampDef(cfg.Get("PROBE_REMOTE_TAIL_BYTES", ""), 2097152, 0),
		MoovMaxBytes:           envx.Int64MinClampDef(cfg.Get("PROBE_MOOV_MAX_BYTES", ""), 8388608, 0),
		WholeFileMaxBytes:      envx.Int64MinClampDef(cfg.Get("PROBE_WHOLE_FILE_MAX_BYTES", ""), 209715200, 0),
		HTTPTimeoutSec:         envx.FloatMinClampDef(cfg.Get("PROBE_HTTP_TIMEOUT", ""), 45, 0),
		ScanIONice:             envx.IntClampDef(cfg.Get("SCAN_IO_NICE", ""), 10, 0, 19),

		PersistMode: envx.Str(cfg.Get("MEDIAINFO_PERSIST_MODE", ""), "1"),
		PersistDir:  envx.Str(cfg.Get("MEDIAINFO_JSON_DIR", ""), "/data/mediainfo"),

		MountUA:               mountUA(cfg),
		RcloneRCURL:           strings.TrimRight(envx.Str(cfg.Get("MOUNT_RCLONE_RC_URL", ""), "http://127.0.0.1:5572"), "/"),
		RcloneRCUser:          cfg.Get("MOUNT_RCLONE_RC_USER", ""),
		RcloneRCPass:          cfg.Get("MOUNT_RCLONE_RC_PASS", ""),
		BlockPrivateMediaURLs: envx.Flag(cfg.Get("EMBY_BLOCK_PRIVATE_MEDIA_URLS", ""), false),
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
