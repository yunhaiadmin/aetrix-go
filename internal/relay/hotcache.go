package relay

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// 本文件是 relay_hot_cache.py 的逐项移植：落盘布局、元数据、代际、
// 写队列、总字节记账、LRU 淘汰、统计键全部同名同义。所有公开函数
// fail-open（出错按未命中/丢弃处理，绝不把异常带进播放路径）。

// Meta 是身份元数据（meta.json）。字段名与 Python 落盘 JSON 逐字一致
// （可与 Python 侧互读同一缓存目录）。Python 里缺失的校验器写 null，
// 这里用指针承接。
type Meta struct {
	Identity     string  `json:"identity"`
	TotalSize    int64   `json:"total_size"`
	ETag         *string `json:"etag"`
	LastModified *string `json:"last_modified"`
	ContentType  *string `json:"content_type"`
	UpdatedAt    float64 `json:"updated_at"`
}

// hotStats 是进程内计数器：类型化原子（Go 1.19+ 惯例，审计 1b），
// 与对外快照 Stats（纯 int64，可安全按值传递）分开。
type hotStats struct {
	HitRequests     atomic.Int64
	HitBytes        atomic.Int64
	MissRequests    atomic.Int64
	SegmentsWritten atomic.Int64
	SegmentsDropped atomic.Int64
	SegmentsEvicted atomic.Int64
	PrefetchFetched atomic.Int64
	PrefetchBytes   atomic.Int64
	PrefetchBlocks  atomic.Int64
	PrefetchFetchMs atomic.Int64
	PartialRequests atomic.Int64
	PartialBytes    atomic.Int64
	// 信号预存（预见层第三层）：命中转正与子额度丢弃计数。
	PrefetchHitRequests atomic.Int64
	PrefetchHitSegments atomic.Int64
	PrefetchCapDrops    atomic.Int64
	// Phase 0 预读类别拆分（低基数两桶 regular / small_range）：
	// 触发次数、取回分段数/字节、预存取数命中（转正）请求/分段。
	PrefetchRegularTriggers       atomic.Int64
	PrefetchRegularFetched        atomic.Int64
	PrefetchRegularBytes          atomic.Int64
	PrefetchRegularHitRequests    atomic.Int64
	PrefetchRegularHitSegments    atomic.Int64
	PrefetchSmallRangeTriggers    atomic.Int64
	PrefetchSmallRangeFetched     atomic.Int64
	PrefetchSmallRangeBytes       atomic.Int64
	PrefetchSmallRangeHitRequests atomic.Int64
	PrefetchSmallRangeHitSegments atomic.Int64
}

// Stats 是进程内统计快照，键与 Python stats() 一致。
type Stats struct {
	HitRequests     int64 `json:"hit_requests"`
	HitBytes        int64 `json:"hit_bytes"`
	MissRequests    int64 `json:"miss_requests"`
	SegmentsWritten int64 `json:"segments_written"`
	SegmentsDropped int64 `json:"segments_dropped"`
	SegmentsEvicted int64 `json:"segments_evicted"`
	PrefetchFetched int64 `json:"prefetch_fetched"`
	PrefetchBytes   int64 `json:"prefetch_bytes"`
	PrefetchBlocks  int64 `json:"prefetch_blocks"`
	PrefetchFetchMs int64 `json:"prefetch_fetch_ms"`
	PartialRequests int64 `json:"partial_requests"`
	PartialBytes    int64 `json:"partial_bytes"`
	// 信号预存命中（prefetch 类段被真实播放服务并转正）。
	PrefetchHitRequests int64 `json:"prefetch_hit_requests"`
	PrefetchHitSegments int64 `json:"prefetch_hit_segments"`
	PrefetchCapDrops    int64 `json:"prefetch_cap_drops"`
	// Phase 0 预读类别拆分：prefetch_regular_* 常规大流、
	// prefetch_small_range_* 有界小块 Range / 显式标记收窄路径；
	// 命中率可按 hit_segments/fetched 或 hit_requests/triggers 计算。
	PrefetchRegularTriggers       int64 `json:"prefetch_regular_triggers"`
	PrefetchRegularFetched        int64 `json:"prefetch_regular_fetched"`
	PrefetchRegularBytes          int64 `json:"prefetch_regular_bytes"`
	PrefetchRegularHitRequests    int64 `json:"prefetch_regular_hit_requests"`
	PrefetchRegularHitSegments    int64 `json:"prefetch_regular_hit_segments"`
	PrefetchSmallRangeTriggers    int64 `json:"prefetch_small_range_triggers"`
	PrefetchSmallRangeFetched     int64 `json:"prefetch_small_range_fetched"`
	PrefetchSmallRangeBytes       int64 `json:"prefetch_small_range_bytes"`
	PrefetchSmallRangeHitRequests int64 `json:"prefetch_small_range_hit_requests"`
	PrefetchSmallRangeHitSegments int64 `json:"prefetch_small_range_hit_segments"`
}

// MaxBytesStore 是 SystemConfig 字符串读口（relay_hot_cache_max_bytes）。
type MaxBytesStore interface {
	GetValue(key string) (value string, found bool)
}

type genEntry struct {
	gen     int64
	touched float64 // monotonic seconds
}

type writeItem struct {
	identity string
	idx      int64
	data     []byte
	total    int64
	gen      int64
	// prefetch=true 表示信号预存类（淘汰优先、子额度记账）；
	// false 是真播写穿类（played）。
	prefetch bool
	barrier  chan struct{} // 非 nil 时是 flush 栅栏
}

// HotCache 是一个热缓存池实例（Python 侧是模块级单例；Go 侧按实例，
// 生产由 cmd/relay 建一个，与单例语义等价）。
type HotCache struct {
	cfg   Config
	store MaxBytesStore

	stats hotStats

	capMu     sync.Mutex
	capValue  int64
	capAt     time.Time
	capCached bool

	genMu sync.Mutex
	gens  map[string]genEntry

	totalMu    sync.Mutex
	totalKnown bool
	totalBytes int64
	totalDir   string

	writeCh   chan writeItem
	startOnce sync.Once

	pfMu       sync.Mutex
	pfInflight map[string]*prefetchTask
	pfSem      chan struct{}

	// 在途分段登记（inflight.go；起播加速新增）：segClaims 按身份
	// 挂当前在途取数的覆盖区间，供请求路径判定合并等待。
	segMu     sync.Mutex
	segClaims map[string][]*segClaim

	// 冷启起播登记（prefetch.go scheduleStartupCold）：按身份挂
	// 在飞的冷启句柄，并发冷请求共用同一条流（single-flight）。
	coldMu     sync.Mutex
	coldStarts map[string]*coldStart

	// 预存子额度热读缓存（relay_hot_cache_prefetch_max_bytes，
	// 与 MaxBytes 同款 60 秒进程内缓存）。
	pfCapMu     sync.Mutex
	pfCapValue  int64
	pfCapAt     time.Time
	pfCapCached bool

	// 分段类别记账（hotcache_class.go）：prefetch 类段集合
	// （identity → idx → 预存时刻 unix 秒），落盘 segclass.json；
	// pfBytes 是 prefetch 类在盘总字节（懒扫描初始化后纯增量）。
	classMu     sync.Mutex
	classByID   map[string]map[int64]int64
	classLoaded map[string]bool
	pfBytes     int64
	pfBytesInit bool
}

// NewHotCache 建池。store 为 nil 时 max_bytes 恒回默认 20GiB。
func NewHotCache(cfg Config, store MaxBytesStore) *HotCache {
	return &HotCache{
		cfg:         cfg,
		store:       store,
		gens:        make(map[string]genEntry),
		pfInflight:  make(map[string]*prefetchTask),
		pfSem:       make(chan struct{}, cfg.PrefetchConcurrency),
		segClaims:   make(map[string][]*segClaim),
		coldStarts:  make(map[string]*coldStart),
		classByID:   make(map[string]map[int64]int64),
		classLoaded: make(map[string]bool),
	}
}

// Enabled 对齐 enabled()：总开关开且缓存目录非空。
func (h *HotCache) Enabled() bool {
	return h.cfg.HotCacheEnabled && h.cfg.HotCacheDir != ""
}

// MaxBytes 对齐 max_bytes()：SystemConfig 热读（60 秒进程内缓存）、
// 无行/非法/读失败回默认 20GiB、钳 [0, 1e15]、0=关缓存。
func (h *HotCache) MaxBytes() int64 {
	now := time.Now()
	h.capMu.Lock()
	if h.capCached && now.Sub(h.capAt) < 60*time.Second {
		v := h.capValue
		h.capMu.Unlock()
		return v
	}
	h.capMu.Unlock()

	value := int64(defaultHotCacheMaxBytes)
	if h.store != nil {
		if raw, found := h.store.GetValue(hotCacheMaxBytesConfigKey); found {
			if n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64); err == nil {
				value = n
			}
		}
	}
	if value < 0 {
		value = 0
	}
	if value > hotCacheMaxBytesCeil {
		value = hotCacheMaxBytesCeil
	}
	h.capMu.Lock()
	h.capValue, h.capAt, h.capCached = value, now, true
	h.capMu.Unlock()
	return value
}

// Stats 返回统计快照。
func (h *HotCache) Stats() Stats {
	return Stats{
		HitRequests:         h.stats.HitRequests.Load(),
		HitBytes:            h.stats.HitBytes.Load(),
		MissRequests:        h.stats.MissRequests.Load(),
		SegmentsWritten:     h.stats.SegmentsWritten.Load(),
		SegmentsDropped:     h.stats.SegmentsDropped.Load(),
		SegmentsEvicted:     h.stats.SegmentsEvicted.Load(),
		PrefetchFetched:     h.stats.PrefetchFetched.Load(),
		PrefetchBytes:       h.stats.PrefetchBytes.Load(),
		PrefetchBlocks:      h.stats.PrefetchBlocks.Load(),
		PrefetchFetchMs:     h.stats.PrefetchFetchMs.Load(),
		PartialRequests:     h.stats.PartialRequests.Load(),
		PartialBytes:        h.stats.PartialBytes.Load(),
		PrefetchHitRequests: h.stats.PrefetchHitRequests.Load(),
		PrefetchHitSegments: h.stats.PrefetchHitSegments.Load(),
		PrefetchCapDrops:    h.stats.PrefetchCapDrops.Load(),

		PrefetchRegularTriggers:       h.stats.PrefetchRegularTriggers.Load(),
		PrefetchRegularFetched:        h.stats.PrefetchRegularFetched.Load(),
		PrefetchRegularBytes:          h.stats.PrefetchRegularBytes.Load(),
		PrefetchRegularHitRequests:    h.stats.PrefetchRegularHitRequests.Load(),
		PrefetchRegularHitSegments:    h.stats.PrefetchRegularHitSegments.Load(),
		PrefetchSmallRangeTriggers:    h.stats.PrefetchSmallRangeTriggers.Load(),
		PrefetchSmallRangeFetched:     h.stats.PrefetchSmallRangeFetched.Load(),
		PrefetchSmallRangeBytes:       h.stats.PrefetchSmallRangeBytes.Load(),
		PrefetchSmallRangeHitRequests: h.stats.PrefetchSmallRangeHitRequests.Load(),
		PrefetchSmallRangeHitSegments: h.stats.PrefetchSmallRangeHitSegments.Load(),
	}
}

// NoteHit / NoteMiss / NotePartial / NotePrefetch* 与 Python note_* 对应。
func (h *HotCache) NoteHit(n int64) {
	h.stats.HitRequests.Add(1)
	h.stats.HitBytes.Add(n)
}
func (h *HotCache) NoteMiss() { h.stats.MissRequests.Add(1) }
func (h *HotCache) NotePartial(n int64) {
	h.stats.PartialRequests.Add(1)
	h.stats.PartialBytes.Add(n)
}
func (h *HotCache) notePrefetchFetched() { h.stats.PrefetchFetched.Add(1) }
func (h *HotCache) notePrefetchBlock(fetchMs int64) {
	h.stats.PrefetchBlocks.Add(1)
	h.stats.PrefetchFetchMs.Add(fetchMs)
}
func (h *HotCache) notePrefetchBytes(n int64) { h.stats.PrefetchBytes.Add(n) }

// notePrefetchTrigger 记一次实际拉起取数块的后台预读触发（按类别）。
func (h *HotCache) notePrefetchTrigger(class prefetchClass) {
	if class == prefetchClassSmallRange {
		h.stats.PrefetchSmallRangeTriggers.Add(1)
		return
	}
	h.stats.PrefetchRegularTriggers.Add(1)
}

// notePrefetchFetchedClass / notePrefetchBytesClass 按类别记预读落盘
// 分段数与字节（与聚合 prefetch_fetched / prefetch_bytes 并行累加）。
func (h *HotCache) notePrefetchFetchedClass(class prefetchClass) {
	if class == prefetchClassSmallRange {
		h.stats.PrefetchSmallRangeFetched.Add(1)
		return
	}
	h.stats.PrefetchRegularFetched.Add(1)
}

func (h *HotCache) notePrefetchBytesClass(class prefetchClass, n int64) {
	if class == prefetchClassSmallRange {
		h.stats.PrefetchSmallRangeBytes.Add(n)
		return
	}
	h.stats.PrefetchRegularBytes.Add(n)
}

// notePrefetchHitClass 按请求类别记一次预存取数命中转正（仅 promoted>0
// 时调用；请求数 +1、转正分段数 +promoted）。
func (h *HotCache) notePrefetchHitClass(class prefetchClass, promoted int64) {
	if class == prefetchClassSmallRange {
		h.stats.PrefetchSmallRangeHitRequests.Add(1)
		h.stats.PrefetchSmallRangeHitSegments.Add(promoted)
		return
	}
	h.stats.PrefetchRegularHitRequests.Add(1)
	h.stats.PrefetchRegularHitSegments.Add(promoted)
}

// ---------------------------------------------------------------------------
// 身份代际（_GEN 的移植）
// ---------------------------------------------------------------------------

func monoSeconds() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}

func (h *HotCache) generation(identity string) int64 {
	h.genMu.Lock()
	defer h.genMu.Unlock()
	e, ok := h.gens[identity]
	if !ok {
		return 0
	}
	e.touched = monoSeconds()
	h.gens[identity] = e
	return e.gen
}

// CurrentGeneration 对齐 current_generation()。
func (h *HotCache) CurrentGeneration(identity string) int64 { return h.generation(identity) }

func (h *HotCache) bumpGeneration(identity string) int64 {
	h.genMu.Lock()
	defer h.genMu.Unlock()
	e := h.gens[identity]
	e.gen++
	e.touched = monoSeconds()
	h.gens[identity] = e
	h.pruneGenerationsLocked()
	return e.gen
}

func (h *HotCache) pruneGenerationsLocked() {
	if len(h.gens) <= generationDictCeil {
		return
	}
	now := monoSeconds()
	for id, e := range h.gens {
		if now-e.touched >= generationIdleTTLSeconds {
			delete(h.gens, id)
		}
	}
	if len(h.gens) <= generationDictCeil {
		return
	}
	type kv struct {
		id string
		e  genEntry
	}
	entries := make([]kv, 0, len(h.gens))
	for id, e := range h.gens {
		entries = append(entries, kv{id, e})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].e.touched < entries[j].e.touched })
	for _, en := range entries {
		if len(h.gens) <= generationDictCeil {
			break
		}
		if now-en.e.touched < 60.0 { // _GEN_PRUNE_MIN_IDLE_SEC
			continue
		}
		if h.identityHasSegments(en.id) {
			continue
		}
		delete(h.gens, en.id)
	}
}

func (h *HotCache) identityHasSegments(identity string) bool {
	names, err := os.ReadDir(h.identityDir(identity))
	if err != nil {
		return false
	}
	for _, n := range names {
		if strings.HasPrefix(n.Name(), "seg-") && strings.HasSuffix(n.Name(), ".bin") {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 落盘布局与元数据
// ---------------------------------------------------------------------------

func (h *HotCache) identityDir(identity string) string {
	sum := sha256.Sum256([]byte(identity))
	return filepath.Join(h.cfg.HotCacheDir, hex.EncodeToString(sum[:]))
}

func (h *HotCache) metaPath(identity string) string {
	return filepath.Join(h.identityDir(identity), "meta.json")
}

func (h *HotCache) segmentPath(identity string, idx int64) string {
	return filepath.Join(h.identityDir(identity), fmt.Sprintf("seg-%08d.bin", idx))
}

// GetMeta 对齐 get_meta()：不存在/损坏/total<=0 一律 nil。
func (h *HotCache) GetMeta(identity string) *Meta {
	if identity == "" {
		return nil
	}
	raw, err := os.ReadFile(h.metaPath(identity))
	if err != nil {
		return nil
	}
	var wire struct {
		Identity     string          `json:"identity"`
		TotalSize    json.RawMessage `json:"total_size"`
		ETag         *string         `json:"etag"`
		LastModified *string         `json:"last_modified"`
		ContentType  *string         `json:"content_type"`
		UpdatedAt    float64         `json:"updated_at"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil
	}
	total := parseMetaTotal(wire.TotalSize)
	if total <= 0 {
		return nil
	}
	return &Meta{
		Identity:     wire.Identity,
		TotalSize:    total,
		ETag:         wire.ETag,
		LastModified: wire.LastModified,
		ContentType:  wire.ContentType,
		UpdatedAt:    wire.UpdatedAt,
	}
}

// parseMetaTotal 近似 Python int(meta["total_size"])：接受整数、浮点与
// 数字字符串。
func parseMetaTotal(raw json.RawMessage) int64 {
	if len(raw) == 0 {
		return 0
	}
	if n, err := strconv.ParseInt(string(raw), 10, 64); err == nil {
		return n
	}
	if f, err := strconv.ParseFloat(string(raw), 64); err == nil {
		return int64(f)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil {
			return n
		}
	}
	return 0
}

func (h *HotCache) writeMeta(identity string, meta *Meta) error {
	dir := h.identityDir(identity)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, fmt.Sprintf(".meta-%d.tmp", os.Getpid()))
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, h.metaPath(identity))
}

// NoteValidators 对齐 note_validators()：总大小或校验器（双方都有值时）
// 变了 → 整身份失效后重建元数据；一致 → 原样返回已存的。
func (h *HotCache) NoteValidators(identity string, totalSize int64, etag, lastModified, contentType string) *Meta {
	if identity == "" || totalSize <= 0 {
		return nil
	}
	if !h.Enabled() || h.MaxBytes() <= 0 {
		return nil
	}
	existing := h.GetMeta(identity)
	if existing != nil {
		same := existing.TotalSize == totalSize
		if same && etag != "" && existing.ETag != nil && etag != *existing.ETag {
			same = false
		}
		if same && lastModified != "" && existing.LastModified != nil && lastModified != *existing.LastModified {
			same = false
		}
		if same {
			return existing
		}
		h.Invalidate(identity)
	}
	meta := &Meta{
		Identity:  identity,
		TotalSize: totalSize,
		UpdatedAt: float64(time.Now().UnixNano()) / 1e9,
	}
	if etag != "" {
		meta.ETag = &etag
	}
	if lastModified != "" {
		meta.LastModified = &lastModified
	}
	if contentType != "" {
		meta.ContentType = &contentType
	}
	if err := h.writeMeta(identity, meta); err != nil {
		return nil
	}
	return meta
}

// Invalidate 对齐 invalidate()：代际 +1 ＋删整个身份目录。
// 预存类别记账随目录一并清（hotcache_class.go 的 clearClass）。
func (h *HotCache) Invalidate(identity string) {
	if identity == "" {
		return
	}
	h.bumpGeneration(identity)
	h.clearClass(identity)
	_ = os.RemoveAll(h.identityDir(identity))
}

// ---------------------------------------------------------------------------
// 分段读
// ---------------------------------------------------------------------------

// SegmentExpectedLen 对齐 segment_expected_len()。
func SegmentExpectedLen(totalSize, idx int64) int64 {
	start := idx * SegmentSize
	if start >= totalSize {
		return 0
	}
	if rem := totalSize - start; rem < SegmentSize {
		return rem
	}
	return SegmentSize
}

// SegmentPresent 对齐 segment_present()：在盘且长度精确。
func (h *HotCache) SegmentPresent(identity string, meta *Meta, idx int64) bool {
	exp := SegmentExpectedLen(meta.TotalSize, idx)
	if exp <= 0 {
		return false
	}
	st, err := os.Stat(h.segmentPath(identity, idx))
	return err == nil && st.Size() == exp
}

type segPiece struct {
	file *os.File
	take int64
}

// segReader 顺序读多个已打开分段（各自已 seek 到段内起点）。
type segReader struct {
	pieces []segPiece
	cur    int
	off    int64 // 当前 piece 内已读
}

func (r *segReader) Read(p []byte) (int, error) {
	for r.cur < len(r.pieces) {
		pc := &r.pieces[r.cur]
		want := pc.take - r.off
		if want <= 0 {
			r.cur++
			r.off = 0
			continue
		}
		if int64(len(p)) > want {
			p = p[:want]
		}
		n, err := pc.file.Read(p)
		r.off += int64(n)
		if r.off >= pc.take {
			r.cur++
			r.off = 0
		}
		if n > 0 {
			return n, nil
		}
		if err != nil {
			return n, err
		}
	}
	return 0, io.EOF
}

func (r *segReader) Close() error {
	for _, pc := range r.pieces {
		_ = pc.file.Close()
	}
	return nil
}

// openPieces 按 open_segments 的口径打开 [start,end] 覆盖的全部分段；
// 任一缺失/长度不符 → 全关回 nil。
func (h *HotCache) openPieces(identity string, meta *Meta, start, end int64) []segPiece {
	total := meta.TotalSize
	first := start / SegmentSize
	last := end / SegmentSize
	var opened []segPiece
	fail := func() []segPiece {
		for _, pc := range opened {
			_ = pc.file.Close()
		}
		return nil
	}
	for idx := first; idx <= last; idx++ {
		segStart := idx * SegmentSize
		exp := SegmentExpectedLen(total, idx)
		path := h.segmentPath(identity, idx)
		st, err := os.Stat(path)
		if err != nil || st.Size() != exp {
			return fail()
		}
		fh, err := os.Open(path)
		if err != nil {
			return fail()
		}
		inOff := start - segStart
		if inOff < 0 {
			inOff = 0
		}
		segEnd := segStart + exp - 1
		upto := end
		if segEnd < upto {
			upto = segEnd
		}
		take := upto - (segStart + inOff) + 1
		if take <= 0 {
			_ = fh.Close()
			continue
		}
		if _, err := fh.Seek(inOff, 0); err != nil {
			_ = fh.Close()
			return fail()
		}
		opened = append(opened, segPiece{file: fh, take: take})
		now := time.Now()
		_ = os.Chtimes(path, now, now)
	}
	if len(opened) == 0 {
		return nil
	}
	return opened
}

// OpenSegments 对齐 open_segments()：整段全覆盖命中才返回读流。
func (h *HotCache) OpenSegments(identity string, meta *Meta, start, end int64) *segReader {
	pieces := h.openPieces(identity, meta, start, end)
	if pieces == nil {
		return nil
	}
	return &segReader{pieces: pieces}
}

// OpenCoveredPrefix 对齐 open_covered_prefix()：自起始段起的最长连续
// 覆盖前缀；起始段缺失 → nil。
func (h *HotCache) OpenCoveredPrefix(identity string, meta *Meta, start, end int64) (*segReader, int64) {
	total := meta.TotalSize
	first := start / SegmentSize
	last := end / SegmentSize
	var opened []segPiece
	var coveredEnd int64 = -1
	closeAll := func() {
		for _, pc := range opened {
			_ = pc.file.Close()
		}
	}
	for idx := first; idx <= last; idx++ {
		segStart := idx * SegmentSize
		exp := SegmentExpectedLen(total, idx)
		path := h.segmentPath(identity, idx)
		st, err := os.Stat(path)
		sizeOK := err == nil && st.Size() == exp
		if !sizeOK {
			if idx == first {
				closeAll()
				return nil, 0
			}
			break
		}
		fh, err := os.Open(path)
		if err != nil {
			closeAll()
			return nil, 0
		}
		inOff := start - segStart
		if inOff < 0 {
			inOff = 0
		}
		segEnd := segStart + exp - 1
		upto := end
		if segEnd < upto {
			upto = segEnd
		}
		take := upto - (segStart + inOff) + 1
		if take <= 0 {
			_ = fh.Close()
			continue
		}
		if _, err := fh.Seek(inOff, 0); err != nil {
			_ = fh.Close()
			closeAll()
			return nil, 0
		}
		opened = append(opened, segPiece{file: fh, take: take})
		coveredEnd = segStart + inOff + take - 1
		now := time.Now()
		_ = os.Chtimes(path, now, now)
	}
	if len(opened) == 0 || coveredEnd < start {
		closeAll()
		return nil, 0
	}
	return &segReader{pieces: opened}, coveredEnd
}

// CoveredPrefixLen 对齐 covered_prefix_len()（miss 打点用，扫描上限
// 512 段）。
func (h *HotCache) CoveredPrefixLen(identity string, meta *Meta, start, end int64) int64 {
	const maxScan = 512
	total := meta.TotalSize
	first := start / SegmentSize
	last := end / SegmentSize
	if last > first+maxScan-1 {
		last = first + maxScan - 1
	}
	var covered int64
	for idx := first; idx <= last; idx++ {
		if !h.SegmentPresent(identity, meta, idx) {
			break
		}
		segStart := idx * SegmentSize
		segEnd := segStart + SegmentExpectedLen(total, idx) - 1
		upto := end
		if segEnd < upto {
			upto = segEnd
		}
		covered = upto - start + 1
	}
	if covered < 0 {
		return 0
	}
	return covered
}

// ---------------------------------------------------------------------------
// Range 解析（parse_range / range_is_suffix 的移植）
// ---------------------------------------------------------------------------

// parsePyIntLoose 近似 Python int(str)：去空白、允许正负号。
func parsePyIntLoose(s string) (int64, bool) {
	t := strings.TrimSpace(s)
	if t == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(t, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// ParseRange 对齐 parse_range()：只认单段 bytes 区间；多段/畸形/越界
// 一律 ok=false（调用方回透传让上游处置，含 416）。无头 = 整文件。
func ParseRange(rangeHeader string, totalSize int64) (int64, int64, bool) {
	if totalSize <= 0 {
		return 0, 0, false
	}
	if rangeHeader == "" {
		return 0, totalSize - 1, true
	}
	spec := strings.TrimSpace(rangeHeader)
	if !strings.HasPrefix(strings.ToLower(spec), "bytes=") {
		return 0, 0, false
	}
	spec = strings.TrimSpace(spec[len("bytes="):])
	if strings.Contains(spec, ",") || strings.Count(spec, "-") != 1 {
		return 0, 0, false
	}
	parts := strings.SplitN(spec, "-", 2)
	a, b := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	if a == "" && b == "" {
		return 0, 0, false
	}
	if a == "" {
		n, ok := parsePyIntLoose(b)
		if !ok || n <= 0 {
			return 0, 0, false
		}
		start := totalSize - n
		if start < 0 {
			start = 0
		}
		return start, totalSize - 1, true
	}
	start, ok := parsePyIntLoose(a)
	if !ok {
		return 0, 0, false
	}
	end := totalSize - 1
	if b != "" {
		e, ok := parsePyIntLoose(b)
		if !ok {
			return 0, 0, false
		}
		end = e
	}
	if start < 0 || start >= totalSize {
		return 0, 0, false
	}
	if end > totalSize-1 {
		end = totalSize - 1
	}
	if end < start {
		return 0, 0, false
	}
	return start, end, true
}

// rangeStartLoose 在总长未知时宽松解析 Range 的起点（冷启准入
// 判定用）：只认单段 bytes=A-… 形态；后缀（A 为空）/多段/畸形回
// ok=false。完整合法性仍由 ParseRange 在 meta 到手后判定。
func rangeStartLoose(rangeHeader string) (int64, bool) {
	spec := strings.TrimSpace(rangeHeader)
	if !strings.HasPrefix(strings.ToLower(spec), "bytes=") {
		return 0, false
	}
	spec = strings.TrimSpace(spec[len("bytes="):])
	if strings.Contains(spec, ",") || strings.Count(spec, "-") != 1 {
		return 0, false
	}
	parts := strings.SplitN(spec, "-", 2)
	a := strings.TrimSpace(parts[0])
	if a == "" {
		return 0, false
	}
	return parsePyIntLoose(a)
}

// RangeIsSuffix 对齐 range_is_suffix()：bytes=-N 形态判定。
func RangeIsSuffix(rangeHeader string) bool {
	if rangeHeader == "" {
		return false
	}
	spec := strings.TrimSpace(rangeHeader)
	if !strings.HasPrefix(strings.ToLower(spec), "bytes=") {
		return false
	}
	spec = strings.TrimSpace(spec[len("bytes="):])
	if strings.Contains(spec, ",") || strings.Count(spec, "-") != 1 {
		return false
	}
	parts := strings.SplitN(spec, "-", 2)
	return strings.TrimSpace(parts[0]) == "" && strings.TrimSpace(parts[1]) != ""
}

// ---------------------------------------------------------------------------
// 分段写（有界队列 + 单写 goroutine）
// ---------------------------------------------------------------------------

func (h *HotCache) ensureWriter() {
	h.startOnce.Do(func() {
		h.writeCh = make(chan writeItem, writeQueueSize)
		go h.writerLoop()
	})
}

// currentTotalBytes 对齐 _current_total_bytes()：首次（或目录变更时）
// 扫描盘面初始化，之后纯增量。
func (h *HotCache) currentTotalBytes() int64 {
	h.totalMu.Lock()
	defer h.totalMu.Unlock()
	if !h.totalKnown || h.totalDir != h.cfg.HotCacheDir {
		h.totalBytes = h.scanTotalBytes()
		h.totalDir = h.cfg.HotCacheDir
		h.totalKnown = true
	}
	return h.totalBytes
}

func (h *HotCache) scanTotalBytes() int64 {
	var total int64
	root := h.cfg.HotCacheDir
	_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			name := info.Name()
			if strings.HasPrefix(name, "seg-") && strings.HasSuffix(name, ".bin") {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

// addTotal 对齐 _add_total()：纯增量，绝不扫描。
func (h *HotCache) addTotal(delta int64) {
	h.totalMu.Lock()
	defer h.totalMu.Unlock()
	if !h.totalKnown || h.totalDir != h.cfg.HotCacheDir {
		h.totalBytes = 0
		h.totalDir = h.cfg.HotCacheDir
		h.totalKnown = true
	}
	h.totalBytes += delta
	if h.totalBytes < 0 {
		h.totalBytes = 0
	}
}

func diskFreeBytes(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}

// SubmitSegment 对齐 submit_segment()：真播写穿类（played）。
func (h *HotCache) SubmitSegment(identity string, idx int64, data []byte, totalSize, gen int64) bool {
	return h.submitSegmentClass(identity, idx, data, totalSize, gen, false)
}

// SubmitSegmentPrefetch 是信号预存类的投递口：在 SubmitSegment 的
// 全部守卫之外再过预存子额度（relay_hot_cache_prefetch_max_bytes，
// 0=停写预存）；超额丢弃并记 PrefetchCapDrops。played 类不经此口、
// 不受子额度影响。
func (h *HotCache) SubmitSegmentPrefetch(identity string, idx int64, data []byte, totalSize, gen int64) bool {
	return h.submitSegmentClass(identity, idx, data, totalSize, gen, true)
}

// submitSegmentClass 是两类共用的投递实现（原 submit_segment
// 口径）：非阻塞投递；未启用/容量 0/长度不符/磁盘护栏/队列满 →
// 丢弃计数回 false。gen<0 表示用当前代际。
func (h *HotCache) submitSegmentClass(identity string, idx int64, data []byte, totalSize, gen int64, prefetch bool) bool {
	if identity == "" || len(data) == 0 {
		return false
	}
	if !h.Enabled() || h.MaxBytes() <= 0 {
		return false
	}
	if int64(len(data)) != SegmentExpectedLen(totalSize, idx) {
		return false
	}
	if prefetch {
		capBytes := h.PrefetchMaxBytes()
		if capBytes <= 0 {
			h.stats.PrefetchCapDrops.Add(1)
			return false
		}
		if h.PrefetchBytesTotal()+int64(len(data)) > capBytes {
			h.stats.PrefetchCapDrops.Add(1)
			return false
		}
	}
	if free, err := diskFreeBytes(h.cfg.HotCacheDir); err == nil {
		if free < h.cfg.HotCacheMinFreeBytes {
			h.stats.SegmentsDropped.Add(1)
			return false
		}
	} // 盘信息读不到不拦投递（与 Python 一致）
	h.currentTotalBytes() // 计数器初始化必须赶在本段落盘之前
	h.ensureWriter()
	if gen < 0 {
		gen = h.generation(identity)
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	item := writeItem{identity: identity, idx: idx, data: cp, total: totalSize, gen: gen, prefetch: prefetch}
	select {
	case h.writeCh <- item:
		return true
	default:
		h.stats.SegmentsDropped.Add(1)
		return false
	}
}

// FlushWrites 对齐 flush_writes()：等写队列排空（测试/对拍用）。
func (h *HotCache) FlushWrites() {
	h.ensureWriter()
	done := make(chan struct{})
	h.writeCh <- writeItem{barrier: done}
	<-done
}

func (h *HotCache) writerLoop() {
	for item := range h.writeCh {
		if item.barrier != nil {
			close(item.barrier)
			continue
		}
		h.writeOne(item)
	}
}

func (h *HotCache) writeOne(item writeItem) {
	if h.generation(item.identity) != item.gen {
		h.stats.SegmentsDropped.Add(1)
		return
	}
	path := h.segmentPath(item.identity, item.idx)
	tmp := fmt.Sprintf("%s.tmp-%d", path, os.Getpid())
	written := false
	defer func() {
		if !written {
			_ = os.Remove(tmp)
		}
	}()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		h.stats.SegmentsDropped.Add(1)
		return
	}
	var oldSize int64
	if st, err := os.Stat(path); err == nil {
		oldSize = st.Size()
	}
	if err := os.WriteFile(tmp, item.data, 0o644); err != nil {
		h.stats.SegmentsDropped.Add(1)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		h.stats.SegmentsDropped.Add(1)
		return
	}
	written = true
	if h.generation(item.identity) != item.gen {
		// 写入期间身份被失效：这段是旧校验器的字节，删掉不计账。
		_ = os.Remove(path)
		h.stats.SegmentsDropped.Add(1)
		return
	}
	now := time.Now()
	_ = os.Chtimes(path, now, now)
	h.addTotal(int64(len(item.data)) - oldSize)
	h.stats.SegmentsWritten.Add(1)
	// 类别记账在段落盘后、淘汰前：淘汰要按本段的最新类别决策。
	h.noteSegmentClass(item.identity, item.idx, int64(len(item.data)), item.prefetch)
	h.evictIfNeeded()
}

// evictIfNeeded 对齐 _evict_if_needed() 的触发与目标（超 cap 淘到
// 95%），但淘汰顺序按信号预存的类别口径改两段式：先淘 prefetch 类
// （mtime 旧→新），不够再淘 played 类（mtime 旧→新）——预存段绝不
// 挤掉真播过的段。仅写路径串行调用。
func (h *HotCache) evictIfNeeded() {
	capBytes := h.MaxBytes()
	if capBytes <= 0 {
		return
	}
	total := h.currentTotalBytes()
	if total <= capBytes {
		return
	}
	target := capBytes * evictTargetPercent / 100
	type entry struct {
		mtime    time.Time
		size     int64
		path     string
		identity string
		idx      int64
		prefetch bool
	}
	var entries []entry
	root := h.cfg.HotCacheDir
	dirs, _ := os.ReadDir(root)
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		dirPath := filepath.Join(root, d.Name())
		// 本目录的 prefetch 类集合（segclass.json 自带身份串）。
		pf := h.readClassFile(dirPath)
		files, _ := os.ReadDir(dirPath)
		for _, f := range files {
			name := f.Name()
			if f.IsDir() || !strings.HasPrefix(name, "seg-") || !strings.HasSuffix(name, ".bin") {
				continue
			}
			info, err := f.Info()
			if err != nil {
				continue
			}
			idx, perr := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(name, "seg-"), ".bin"), 10, 64)
			if perr != nil {
				continue
			}
			e := entry{mtime: info.ModTime(), size: info.Size(),
				path: filepath.Join(dirPath, name), idx: idx}
			if pf != nil {
				if _, ok := pf.segs[idx]; ok {
					e.prefetch = true
					e.identity = pf.identity
				}
			}
			entries = append(entries, e)
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].prefetch != entries[j].prefetch {
			return entries[i].prefetch // prefetch 类整组在前
		}
		return entries[i].mtime.Before(entries[j].mtime)
	})
	affected := map[string]bool{}
	for _, e := range entries {
		if total <= target {
			break
		}
		if err := os.Remove(e.path); err == nil {
			total -= e.size
			h.addTotal(-e.size)
			h.stats.SegmentsEvicted.Add(1)
			if e.prefetch && e.identity != "" {
				h.noteEvictedPrefetch(e.identity, e.idx, e.size)
				affected[e.identity] = true
			}
		}
	}
	for identity := range affected {
		h.persistClass(identity)
	}
}
