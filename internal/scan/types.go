// Package scan 是 cedar-stack backend/emby_server/scanner.py +
// scan_queue.py + scan_queue_redis.py 的 Go 移植（Go 迁移第 4 步 S4）。
//
// 语义基线：cedar-step4-read faf17d78。逐项口径见
// docs/go-migration/scan-scrape-spec.md §5.2 与各文件头注。
package scan

import (
	"context"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------- env 口径

func envInt(key string, def, lo, hi int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func envFlag(key string, def bool) bool {
	raw := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	if raw == "" {
		return def
	}
	return raw != "0" && raw != "false" && raw != "no" && raw != "off"
}

// Config 是 scanner.py 的模块级 env 常量集合（进程启动时读定，与 Python
// import 时读定同口径；SCAN_FAST_SKIP 等运行时开关单独走函数）。
type Config struct {
	BatchSize       int  // SCAN_BATCH（默认 400）
	Workers         int  // SCAN_WORKERS（Python 为核数自适应，见 D-S4）
	Layered         bool // SCAN_LAYERED（默认开）
	ForceRemote     bool // SCAN_FORCE_REMOTE（默认关；生产开）
	ProbeBackground bool // SCAN_PROBE_MODE=background
	Incremental     bool // SCAN_INCREMENTAL（默认开）
	CleanupBatch    int  // SCAN_CLEANUP_BATCH（默认 5000，钳 20–100000）
	MissingGrace    int  // SCAN_MISSING_GRACE_SCANS（默认 3）
	RunKeep         int  // EMBY_SCAN_HISTORY（默认 20，钳 0–10000；0=不建流水）
	SoftDelete      bool // MEDIA_SOFT_DELETE_ENABLED（默认开）
	SoftDeleteDays  int  // MEDIA_SOFT_DELETE_PURGE_DAYS（默认 30，0=不回收）
	PinyinSort      bool // PINYIN_SORT_ENABLED（默认开）
}

func LoadConfig() Config {
	// SCAN_WORKERS 未配置回落对齐 Python cpu_budget.background_workers
	// （非 io_bound 形态）：核数/2、封顶 16；已配置取 min(值, 核数-1)、
	// 下限 1、封顶 16（永远给前台留一核）。
	workers := runtime.NumCPU() / 2
	if workers > 16 {
		workers = 16
	}
	if workers < 1 {
		workers = 1
	}
	if raw := strings.TrimSpace(os.Getenv("SCAN_WORKERS")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			if maxW := runtime.NumCPU() - 1; v > maxW {
				v = maxW
			}
			if v > 16 {
				v = 16
			}
			if v < 1 {
				v = 1
			}
			workers = v
		}
	}
	return Config{
		BatchSize:       envInt("SCAN_BATCH", 400, 1, 100000),
		Workers:         workers,
		Layered:         envFlag("SCAN_LAYERED", true),
		ForceRemote:     envFlag("SCAN_FORCE_REMOTE", false),
		ProbeBackground: strings.EqualFold(strings.TrimSpace(os.Getenv("SCAN_PROBE_MODE")), "background"),
		Incremental:     envFlag("SCAN_INCREMENTAL", true),
		CleanupBatch:    envInt("SCAN_CLEANUP_BATCH", 5000, 20, 100000),
		MissingGrace:    envInt("SCAN_MISSING_GRACE_SCANS", 3, 0, 1000),
		RunKeep:         envInt("EMBY_SCAN_HISTORY", 20, 0, 10000),
		SoftDelete:      envFlag("MEDIA_SOFT_DELETE_ENABLED", true),
		SoftDeleteDays:  envInt("MEDIA_SOFT_DELETE_PURGE_DAYS", 30, 0, 3650),
		PinyinSort:      envFlag("PINYIN_SORT_ENABLED", true),
	}
}

// DirRecheckAfter 方法形态（prepare 的 c.Cfg.DirRecheckAfter() 调用）。
func (c Config) DirRecheckAfter() time.Duration { return DirRecheckAfter() }

// SnapshotsEnabled 方法形态（prepare 的 c.Cfg.SnapshotsEnabled() 调用）。
func (c Config) SnapshotsEnabled() bool { return SnapshotsEnabled() }

func envFloat(key string, def float64) float64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return def
	}
	return v
}

// 运行时开关（Python 每次调用读 env，Go 同口径）。

// FastSkipEnabled 对应 _fast_skip_enabled（SCAN_FAST_SKIP 默认开）。
func FastSkipEnabled() bool { return envFlag("SCAN_FAST_SKIP", true) }

// DirDueEnabled 对应 _dir_due_enabled（SCAN_DIR_DUE 默认开）。
func DirDueEnabled() bool { return envFlag("SCAN_DIR_DUE", true) }

// SnapshotsEnabled 对应 scan_snapshots.snapshots_enabled
// （SCAN_SOURCE_SNAPSHOT_ENABLED，默认开，运行时读 env）。
func SnapshotsEnabled() bool { return envFlag("SCAN_SOURCE_SNAPSHOT_ENABLED", true) }

// FullWalkLowFreqEnabled 对应 _full_walk_low_freq_enabled（默认开）。
func FullWalkLowFreqEnabled() bool { return envFlag("SCAN_FULL_WALK_LOW_FREQ", true) }

// DirRecheckAfter 对应 _dir_recheck_after（SCAN_DIR_RECHECK_SEC
// 默认 86400 秒，钳 300～2592000）。
func DirRecheckAfter() time.Duration {
	return time.Duration(envInt("SCAN_DIR_RECHECK_SEC", 86400, 300, 2592000)) * time.Second
}

// FullWalkReconcileAfter 对应 _full_walk_reconcile_after（默认 7 天，钳 1h～90d）。
func FullWalkReconcileAfter() time.Duration {
	return time.Duration(envInt("SCAN_FULL_WALK_RECONCILE_SEC", 7*86400, 3600, 90*86400)) * time.Second
}

// ---------------------------------------------------------------- 库与快照

// Library 是 emby_libraries 的扫描相关列（字段与 store.LoadLibrary 的
// 显式 SQL 对齐）。
type Library struct {
	ID               int64
	Name             string
	CollectionType   string
	Paths            string
	MountIDs         string
	ScrapePolicy     string
	Incremental      *bool
	IsVirtual        bool
	Kind             string
	Platform         string
	IsScanning       bool
	ScanStatus       *string
	ScanStats        *string
	ScanError        *string
	ScanProgress     *string
	LastScanAt       *time.Time
	ScanStartedAt    *time.Time
	ItemCount        int
	CoverTemplate    *string
	CoverSource      *string
	CoverRefreshMode *string
	CoverAutoRegen   bool
}

// Snapshot 对应 LibrarySnapshot（任务入队时刻固定）。
type Snapshot struct {
	LibraryID       int64
	Name            string
	CollectionType  string
	Paths           []string
	ScrapePolicy    string
	MountIDs        []int64
	IncrementalScan bool
	ForceFull       bool
	LimitPrefixes   []string
	Targeted        bool
	WalkDeferred    bool
	// L10 库级扫描预设（library_scan_presets.attach_policy_to_snapshot 填写）
	PolicyParseType   string
	PolicyExtensions  map[string]bool // nil = 不限
	PolicyPathFilters []string
}

// ParseType 对应 effective_parse_type：预设覆盖优先，否则 collection_type。
func (s *Snapshot) ParseType() string {
	if s.PolicyParseType != "" {
		return s.PolicyParseType
	}
	return s.CollectionType
}

// ---------------------------------------------------------------- 挂载条目

// MountEntry 对应 mounts.MountEntry。
type MountEntry struct {
	Name        string
	IsDir       bool
	Size        int64
	FileID      string
	ModTS       float64 // Unix 秒
	ContentHash string
	HashAlgo    string
	ETag        string
	Revision    string
}

// MountFile 对应 mounts.MountFile（walk 产出）。
type MountFile struct {
	Rel   string
	Name  string
	Entry MountEntry
}

// ---------------------------------------------------------------- 播放目标

// PlayTarget 对应 providers 的解析结果（value + headers）。
type PlayTarget struct {
	Value   string
	Headers map[string]string
}

// Provider 是来源提供方接口，对应 Python 的 provider 对象 + 本机 os 层。
// LocalRoot 非空表示本机可读来源（local 挂载 / 媒体库本机路径）。
type Provider interface {
	LocalRoot() string
	// ListDir 列一层目录（挂载走 RC operations/list；本机走 os.ReadDir）。
	// ctx 贯穿扫描上下文：取消/超时必须能打断单次列举。
	ListDir(ctx context.Context, rel string) ([]MountEntry, error)
	// WalkMedia 递归产出媒体文件（rel 前缀内）。
	WalkMedia(rel string) ([]MountFile, error)
	// ResolveFinal 解析播放目标（strm 先读内容当直链）。
	ResolveFinal(rel string) (PlayTarget, error)
	// ReadText 读小文件全文（strm / NFO 用），超限报错。
	ReadText(rel string) (string, error)
}

// WalkStreamer 是可选的流式 walk 能力（远程挂载实现）：发现文件
// 即回调 emit、不整树收集，扫描得以边扫边写。emit 可能被并发
// 调用，回调方须保证并发安全；emit 返回 error 中止 walk。
type WalkStreamer interface {
	WalkMediaStream(ctx context.Context, rel string, emit func(MountFile) error) error
}

// ---------------------------------------------------------------- 扫描文件

// ScanFile 对应 scanner.ScanFile。
type ScanFile struct {
	Path        string // stored_path（入库 file_path）
	Name        string
	LocalDir    string // 本机目录；远程挂载为空
	DirRel      string // 远程挂载里的目录（相对挂载根），默认 "/"
	Size        int64
	Container   string // 已知容器（strm 取直链里的真实容器）
	MountID     *int64
	Rel         string
	DriveFileID string
	SourceRowID *int64
	MtimeNS     *int64  // 本机文件 st_mtime_ns；远程为 nil
	RemoteModTS float64 // 远端 ModTime（Unix 秒；拿不到 0）
	ContentHash string
	HashAlgo    string
	ETag        string
	Revision    string

	prov     Provider
	localTgt *PlayTarget
	target   *PlayTarget
}

// PlayTarget 懒解析播放目标（对应 ScanFile.play_target）。
func (sf *ScanFile) PlayTarget() (PlayTarget, error) {
	if sf.target != nil {
		return *sf.target, nil
	}
	if sf.localTgt != nil {
		sf.target = sf.localTgt
		return *sf.target, nil
	}
	t, err := sf.prov.ResolveFinal(sf.Rel)
	if err != nil {
		return PlayTarget{}, err
	}
	sf.target = &t
	return t, nil
}

// ProbeInput 对应 ScanFile.probe_input。
func (sf *ScanFile) ProbeInput() (string, map[string]string, error) {
	t, err := sf.PlayTarget()
	if err != nil {
		return "", nil, err
	}
	return t.Value, t.Headers, nil
}

// Source 是一条已解析的扫描来源（read_library_sources 的产出元素）。
type Source struct {
	Kind        string // local / mount
	LocalPath   string // Kind=local 时的本机根路径
	MountID     int64  // Kind=mount 时的挂载 id
	SubPath     string // 挂载子目录（"" 或 "/" = 根）
	Provider    Provider
	RowID       *int64 // library_sources 行 id（新表来源才有）
	DisplayName string
	// TargetedPrefix 为定向扫描时本来源的前缀过滤（""=整源）
	TargetedPrefix string
}

// Stats 是扫描统计（键集合与 Python stats dict 对齐，白名单见 scanner.go）。
type Stats struct {
	M map[string]int64
}

func NewStats() *Stats { return &Stats{M: map[string]int64{}} }

func (s *Stats) Inc(key string, n int64) {
	if s == nil {
		return
	}
	s.M[key] += n
}

func (s *Stats) Get(key string) int64 {
	if s == nil {
		return 0
	}
	return s.M[key]
}

func (s *Stats) Set(key string, n int64) {
	if s == nil {
		return
	}
	s.M[key] = n
}
