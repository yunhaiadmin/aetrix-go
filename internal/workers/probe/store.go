package probe

import (
	"context"
	"time"
)

// ItemRow 是 emby_items 的探测所需行（NULL 已按各列语义归一）。
type ItemRow struct {
	ID            int64
	LibraryID     *int64
	ItemType      string
	Name          string
	FilePath      string
	GUID          string
	Size          int64 // 0 = NULL 或 0
	Container     string
	DurationTicks int64
	VideoCodec    string // "" = NULL/空
	AudioCodec    string
	Width         int
	Height        int
	Bitrate       int64
	MoovPosition  string
	FileMtime     float64
	HasFileMtime  bool
	ChaptersJSON  string

	ProbeStatus      string // "" = NULL
	ProbeAttempts    int
	ProbePriority    int
	ProbeNextRetryAt *time.Time
	ProbeClaimedAt   *time.Time
	ProbeLastError   string
	LastProbedAt     *time.Time
	DeletedAt        *time.Time
	MergedIntoID     *int64
}

// ClaimedRow 是认领产出（id＋file_path，口径同 _claim_rows）。
type ClaimedRow struct {
	ID       int64
	FilePath string
}

// TriageStats 对应 triage() 的返回计数。
type TriageStats struct {
	Skipped int64
	Done    int64
	Queued  int64
	Boosted int64
}

// StreamRow 是 emby_media_streams 的一行（写回/持久化共用）。
type StreamRow struct {
	StreamIndex   int
	StreamType    string
	Codec         *string
	Language      *string
	DisplayTitle  *string
	Title         *string
	IsExternal    bool
	Channels      *int
	BitRate       *int64
	FrameRate     *string
	VideoRange    *string
	Profile       *string
	Level         *string
	PixelFormat   *string
	AspectRatio   *string
	BitDepth      *int
	SampleRate    *int
	ChannelLayout *string
	SampleFormat  *string
	// 杜比/色彩元数据列（2026-12-12，见 StreamInfo 同名字段）。
	CodecTag       *string
	ColorPrimaries *string
	ColorSpace     *string
	ColorTransfer  *string
	DvVersionMajor *int
	DvVersionMinor *int
	DvProfile      *int
	DvLevel        *int
	DvRpuPresent   *int
	DvElPresent    *int
	DvBlPresent    *int
	DvBlCompatID   *int
	Hdr10Plus      *bool
}

// Store 是 probe 工人对 PG 的全部需求（pgstore.go 实现）。
type Store interface {
	MountStore

	// ClaimRows 原子认领一批 pending（FOR UPDATE SKIP LOCKED＋标
	// probing），谓词与排序同 _claim_rows；since 为本进程启动时刻
	// （_STREAMS_PERSISTED_SINCE 的等价物）。
	ClaimRows(ctx context.Context, limit int, excludePrefixes []string, since time.Time) ([]ClaimedRow, error)
	// Release 把抢到未处理的放回 pending（不计失败），对应 _release。
	Release(ctx context.Context, ids []int64, retryAt *time.Time) (int64, error)
	// ReclaimStale 回收租约过期的 probing；ttlSec=nil 表示全部回收。
	ReclaimStale(ctx context.Context, ttlSec *float64) (int64, error)
	// Triage 队列整理（分段 UPDATE＋最近播放提权），对应 triage()。
	Triage(ctx context.Context, chunk int, pause time.Duration) (TriageStats, error)
	// ReviveQuotaFailed 把 [quota] 判死行批量复活，对应 revive_quota_failed。
	ReviveQuotaFailed(ctx context.Context, limit int) (int64, error)

	LoadItem(ctx context.Context, id int64) (*ItemRow, error)
	HasInternalStreams(ctx context.Context, itemID int64) (bool, error)
	ListInternalStreams(ctx context.Context, itemID int64) ([]StreamRow, error)

	// FinishSkipFilled：抢后复核发现信息已补齐 → done（口径见
	// process_item：attempts=0、清 next/claimed，不动 last_error）。
	FinishSkipFilled(ctx context.Context, id int64) error
	// FinishFailed 对应 mark_failed。
	FinishFailed(ctx context.Context, id int64, reason string) error
	// FinishLongRetry 对应 mark_long_retry（不加 attempts）。
	FinishLongRetry(ctx context.Context, id int64, reason, kind string) error
	// FinishRetry 对应 mark_retry：attempts+1 后按上限分流（超时转
	// 长退避、其余判死、未达上限指数退避）。返回落定后的 probe_status。
	FinishRetry(ctx context.Context, id int64, reason string, isTimeout bool, maxAttempts int) (string, error)

	// ApplyWriteBack 对应 media_probe.write_back 全事务：标量写回＋
	// 轨道重建＋章节落库与片段同步＋同路径兄弟行同步＋收尾状态。
	ApplyWriteBack(ctx context.Context, id int64, info *ProbeInfo) error
	// ApplyRestore 对应 mediainfo_persist.deserialize 的写回部分：
	// 只填空＋（无内封轨时）轨道恢复＋（chapters_json 空时）章节
	// 恢复＋收尾 done。
	ApplyRestore(ctx context.Context, id int64, media RestoreMedia, streams []StreamInfo, chapters []Chapter) error

	// StatusCounts 返回 probe_status 分组计数（runtime_status 用）。
	StatusCounts(ctx context.Context) (map[string]int64, error)
	// HasActivePlayback 是否有未结束的播放会话（降并发判定）。
	HasActivePlayback(ctx context.Context) (bool, error)
}

// RestoreMedia 是持久化 JSON 的 media 段（字段口径同 serialize）。
type RestoreMedia struct {
	VideoCodec    string
	AudioCodec    string
	Width         int
	Height        int
	Bitrate       int64
	DurationTicks int64
	Container     string
	MoovPosition  string
}

// truncateRunes 按字符截断（对齐 Python 的 str[:n] 切片语义）。
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// clearClaimError 对应 _clear_claim 的 error 口径：(error or "")[:250]
// 或 None（空 → 返回 ""，落库时写 NULL 由 SQL 层处理）。
func clearClaimError(errText string) string {
	return truncateRunes(errText, 250)
}
