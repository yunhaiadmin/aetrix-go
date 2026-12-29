package relay

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 本文件是跨请求预读的移植：_hot_prefetch_run（锚点/前沿/窗口/块切分
// /单飞接管）、_schedule_hot_prefetch、schedule_warmup_prefetch 与两腿
// 的取段 fetcher（_fetch_mount_segment_bytes / _fetch_drive_segment_
// bytes）。预读绝不外抛、绝不影响本次响应。

// segmentFetcher 取一个字节区间：成功回恰好 end-start+1 字节，任何
// 失败回 nil。
type segmentFetcher func(ctx context.Context, start, end int64) []byte

// ---------------------------------------------------------------------------
// 预读收窄策略（Phase 0）
// ---------------------------------------------------------------------------

// prefetchClass 是后台预读请求类别：仅 regular / small_range 两值，
// 供 Stats 低基数拆分与日志 req_class 使用（零高基数标签）。
type prefetchClass int

const (
	prefetchClassRegular prefetchClass = iota
	prefetchClassSmallRange
)

func (c prefetchClass) String() string {
	if c == prefetchClassSmallRange {
		return "small_range"
	}
	return "regular"
}

// prefetchPolicy 是一次请求的后台预读策略（窗口、并发、类别、是否收窄）。
type prefetchPolicy struct {
	class       prefetchClass
	window      int64
	concurrency int
	narrow      bool
	reason      string // "" | "marked" | "small_range"
}

// HasRemuxMarker 识别网页 remux 引擎的显式请求标记：
//   - query ?mse=1 / ?mse=true（推荐：不触发 CORS 预检；play_sign 只签
//     uid/exp/sign，不校验额外 query 字段，追加它不影响验签）；
//   - 请求头 X-Aetrix-Client: web-player（网页播放器既有标记头，
//     CORS Allow-Headers 已包含它；取流请求若带它同按 remux 处理）。
func HasRemuxMarker(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.URL != nil {
		v := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("mse")))
		if v == "1" || v == "true" {
			return true
		}
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Aetrix-Client")), "web-player")
}

// boundedRangeLen 取单段有界 Range（bytes=A-B，两端均显式给出）的长度；
// 无 Range、开放尾（bytes=A-）、后缀（bytes=-N）、多段与畸形均回 false。
// 不依赖文件总长（预读调度在 meta 之前判定，元信息只用于窗口钳制）。
func boundedRangeLen(rangeHeader string) (int64, bool) {
	spec := strings.TrimSpace(rangeHeader)
	if spec == "" || !strings.HasPrefix(strings.ToLower(spec), "bytes=") {
		return 0, false
	}
	spec = strings.TrimSpace(spec[len("bytes="):])
	if strings.Contains(spec, ",") || strings.Count(spec, "-") != 1 {
		return 0, false
	}
	parts := strings.SplitN(spec, "-", 2)
	a, b := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	if a == "" || b == "" {
		return 0, false
	}
	start, ok1 := parsePyIntLoose(a)
	end, ok2 := parsePyIntLoose(b)
	if !ok1 || !ok2 || start < 0 || end < start {
		return 0, false
	}
	return end - start + 1, true
}

// boundedSmallRange 判定有界小块 Range：单段有界且长度 <= maxBytes。
func boundedSmallRange(rangeHeader string, maxBytes int64) bool {
	if maxBytes <= 0 {
		return false
	}
	n, ok := boundedRangeLen(rangeHeader)
	return ok && n > 0 && n <= maxBytes
}

// PrefetchPolicyFor 判定本次请求的后台预读策略（Phase 0）：
//   - 显式标记（marked）且 RELAY_HOT_CACHE_PREFETCH_NARROW_ENABLED 开：
//     收窄（窗口 PrefetchNarrowBytes、并发 PrefetchNarrowConcurrency、
//     类别 small_range）；
//   - 未标记且 RELAY_HOT_CACHE_PREFETCH_SMALL_RANGE_ENABLED 开，且 Range
//     为有界小块（<= PrefetchSmallRangeMaxBytes）：同样收窄；
//   - 其余：维持常规 PrefetchBytes / PrefetchConcurrency（默认旧口径）。
//
// 窗口 0 = 不触发后台预读（安全关）。零值 Config 的收窄开关为关，
// 既有测试/自定义 Config 不设新字段时行为不变。
func (cfg Config) PrefetchPolicyFor(rangeHeader string, marked bool) prefetchPolicy {
	regular := prefetchPolicy{
		class: prefetchClassRegular, window: cfg.PrefetchBytes,
		concurrency: cfg.PrefetchConcurrency,
	}
	if !cfg.PrefetchNarrowEnabled {
		return regular
	}
	reason := ""
	if marked {
		reason = "marked"
	} else if cfg.PrefetchSmallRangeEnabled && boundedSmallRange(rangeHeader, cfg.PrefetchSmallRangeMaxBytes) {
		reason = "small_range"
	}
	if reason == "" {
		return regular
	}
	conc := cfg.PrefetchNarrowConcurrency
	if conc <= 0 {
		conc = defaultPrefetchNarrowConcurrency
	}
	return prefetchPolicy{
		class: prefetchClassSmallRange, window: cfg.PrefetchNarrowBytes,
		concurrency: conc, narrow: true, reason: reason,
	}
}

// StreamMeta 是流式取数在响应头到达（206 已确认）时经 onMeta 钩子
// 回传的元信息：Content-Range 解析出的文件总长与校验器。
type StreamMeta struct {
	Total        int64
	ETag         string
	LastModified string
	ContentType  string
}

// SegmentStreamFetcher 流式取数（起播大窗用，relay-startup-boost
// 新增）：顺序读 [start,end] 并把每个完整分段（按绝对偏移切
// 1MiB、末段可短）交给 emit；emit 回 false 即中止并回 false。
// 区间完整读完回 true，任何失败回 false。约定 start 分段对齐
// （起播恒为 0）。
//
// onMeta 钩子（relay-startup-converge 新增）：拿到 206 响应后、
// 读体前调用一次，回传 Content-Range 解析出的总长＋校验器；钩子
// 回 false 即中止本流并回 false。onMeta 为 nil 表示调用方不关心
// 元信息（钩子不触发，但读取仍按 Content-Range 的实际区间尾
// 钳制——上游可回比请求更短的区间，小文件末段据此读满）。
// Content-Range 缺失/不可解析时无从回传元信息：onMeta 非 nil 的
// 调用方视为本流失败（回 false）。
type SegmentStreamFetcher func(ctx context.Context, start, end int64, onMeta func(m StreamMeta) bool, emit func(idx int64, seg []byte) bool) bool

// startupFetchTimeout 起播大窗取数的总时长上限（后台 goroutine，
// 与触发它的请求解耦）。
const startupFetchTimeout = 60 * time.Second

type prefetchTask struct {
	identity  string
	anchorSeg int64
	reachSeg  int64
	cancel    context.CancelFunc
	done      chan struct{}
}

// schedulePrefetch 对齐 _schedule_hot_prefetch：未启用/窗口为 0/无
// meta/在途任务达上限 → 不挂。windowOverride>0 时用它（预热）。
// policy 携带 Phase 0 的收窄口径：窗口/并发/类别（常规或 small_range）。
func (h *HotCache) schedulePrefetch(identity, rangeHeader string, fetcher segmentFetcher, windowOverride int64, takeover bool, policy prefetchPolicy) {
	if !h.Enabled() {
		return
	}
	window := windowOverride
	if window <= 0 {
		window = policy.window
	}
	window = alignDown(window)
	if window <= 0 {
		return
	}
	if cap(h.pfSem) <= 0 {
		return
	}
	if h.GetMeta(identity) == nil {
		return
	}
	h.pfMu.Lock()
	if len(h.pfInflight) >= prefetchMaxTasks {
		h.pfMu.Unlock()
		return
	}
	h.pfMu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	task := &prefetchTask{identity: identity, cancel: cancel, done: make(chan struct{})}
	go h.runPrefetch(ctx, task, rangeHeader, fetcher, window, takeover, policy)
}

// scheduleWarmup 对齐 schedule_warmup_prefetch：锚点恒为字节 0、
// takeover=false；无 meta 时只按 total_size_hint 登记（已有 meta
// 绝不被 hint 改写）。
func (h *HotCache) scheduleWarmup(identity string, fetcher segmentFetcher, totalSizeHint int64) {
	if !h.Enabled() || h.MaxBytes() <= 0 {
		return
	}
	window := h.cfg.WarmupBytes
	if window <= 0 {
		return
	}
	if h.GetMeta(identity) == nil {
		if totalSizeHint <= 0 {
			return
		}
		if h.NoteValidators(identity, totalSizeHint, "", "", "") == nil {
			return
		}
	}
	// 预热恒为常规类别（window 由 WarmupBytes 覆盖）。
	policy := h.cfg.PrefetchPolicyFor("bytes=0-", false)
	policy.class = prefetchClassRegular
	policy.narrow = false
	h.schedulePrefetch(identity, "bytes=0-", fetcher, window, false, policy)
}

// runPrefetch 对齐 _hot_prefetch_run；policy 决定取数类别与本次并发
// 上限。并发分两层：全局 pfSem（cap=cfg.PrefetchConcurrency，所有预读
// 与起播任务共用，在 fetchBlock 内占位）一直不变；policy.concurrency
// 只在低于全局上限时于本任务内再套一层 localSem（收窄任务默认 1，
// 即只收本任务，不把全局 pfSem 改成 1）。
func (h *HotCache) runPrefetch(ctx context.Context, task *prefetchTask, rangeHeader string, fetcher segmentFetcher, window int64, takeover bool, policy prefetchPolicy) {
	defer close(task.done)
	defer func() { _ = recover() }() // 预读绝不外抛
	meta := h.GetMeta(task.identity)
	if meta == nil {
		return
	}
	total := meta.TotalSize
	start, _, ok := ParseRange(rangeHeader, total)
	if !ok {
		return
	}
	seg := int64(SegmentSize)
	anchorSeg := start / seg
	lastSeg := (total - 1) / seg
	reachSeg := anchorSeg + window/seg
	if reachSeg > lastSeg {
		reachSeg = lastSeg
	}
	// single-flight 登记（_HOT_PREFETCH_RUNNING 口径）：同锚点已有窗
	// → 返回；预热一律让路；新锚点落在在途窗覆盖内 → 不取消；越出
	// 窗外（真拖动）→ 取消旧窗接管。
	h.pfMu.Lock()
	if prev, exists := h.pfInflight[task.identity]; exists {
		select {
		case <-prev.done: // 已结束，当不存在
		default:
			if prev.anchorSeg == anchorSeg || !takeover ||
				(prev.anchorSeg <= anchorSeg && anchorSeg <= prev.reachSeg) {
				h.pfMu.Unlock()
				return
			}
			prev.cancel()
		}
	}
	task.anchorSeg, task.reachSeg = anchorSeg, reachSeg
	h.pfInflight[task.identity] = task
	h.pfMu.Unlock()
	defer func() {
		h.pfMu.Lock()
		if h.pfInflight[task.identity] == task {
			delete(h.pfInflight, task.identity)
		}
		h.pfMu.Unlock()
	}()

	gen := h.CurrentGeneration(task.identity)
	frontier := anchorSeg
	for frontier <= reachSeg && h.SegmentPresent(task.identity, meta, frontier) {
		frontier++
	}
	if frontier > lastSeg || frontier > reachSeg {
		return
	}
	winStart := frontier * seg
	winEnd := winStart + window
	if winEnd > total {
		winEnd = total
	}
	winEnd-- // [winStart, winEnd] 含尾
	fetchBytes := h.cfg.PrefetchFetchBytes
	if fetchBytes <= 0 {
		return
	}
	var blocks [][2]int64
	for pos := winStart; pos <= winEnd; {
		fend := pos + fetchBytes - 1
		if fend > winEnd {
			fend = winEnd
		}
		blocks = append(blocks, [2]int64{pos, fend})
		pos = fend + 1
	}
	blocks = h.subtractClaimed(task.identity, blocks)
	if len(blocks) == 0 {
		return
	}
	h.notePrefetchTrigger(policy.class)
	conc := policy.concurrency
	if conc <= 0 {
		conc = h.cfg.PrefetchConcurrency
	}
	if conc <= 0 {
		conc = defaultPrefetchConcurrency
	}
	// 两层信号量别混：global 是全局 pfSem 的容量（所有预读/起播任务
	// 共用）；conc 只是本任务的并发上限。conc 低于 global 才建任务内
	// localSem 收本任务的并发（收窄任务 conc=1 → localSem 容量 1），
	// global/pfSem 本身仍保持 cfg.PrefetchConcurrency（默认 4）。
	global := cap(h.pfSem)
	if global > 0 && conc > global {
		conc = global
	}
	var localSem chan struct{}
	if global > 0 && conc < global {
		localSem = make(chan struct{}, conc)
	}
	var wg sync.WaitGroup
	for _, b := range blocks {
		wg.Add(1)
		go func(bpos, bfend int64) {
			defer wg.Done()
			if localSem != nil {
				select {
				case localSem <- struct{}{}:
					defer func() { <-localSem }()
				case <-ctx.Done():
					return
				}
			}
			h.fetchBlock(ctx, task.identity, meta, bpos, bfend, gen, fetcher, policy.class)
		}(b[0], b[1])
	}
	wg.Wait()
}

// fetchBlock 对齐 _hot_prefetch_run 内的 _fetch_block：取数前后双验
// 代际；取得整块才切段投递，不全只丢该块。
func (h *HotCache) fetchBlock(ctx context.Context, identity string, meta *Meta, bpos, bfend, gen int64, fetcher segmentFetcher, class prefetchClass) {
	if h.CurrentGeneration(identity) != gen {
		return
	}
	select {
	case h.pfSem <- struct{}{}:
	case <-ctx.Done():
		return
	}
	defer func() { <-h.pfSem }()
	if h.CurrentGeneration(identity) != gen {
		return
	}
	claim := h.ClaimSegments(identity, bpos/SegmentSize, bfend/SegmentSize, false)
	defer claim.Release()
	// 整块已全落盘（写穿/起播取数刚送达）→ 不再开流取重复字节。
	allPresent := true
	for idx := bpos / SegmentSize; idx <= bfend/SegmentSize; idx++ {
		if !h.SegmentPresent(identity, meta, idx) {
			allPresent = false
			break
		}
	}
	if allPresent {
		return
	}
	t0 := time.Now()
	data := fetcher(ctx, bpos, bfend)
	ms := time.Since(t0).Milliseconds()
	if ctx.Err() != nil {
		return // 被接管取消：在途块不提交（Python gather 取消同义）
	}
	if int64(len(data)) != bfend-bpos+1 {
		return
	}
	h.notePrefetchBlock(ms)
	total := meta.TotalSize
	for off := bpos; off <= bfend; {
		idx := off / SegmentSize
		exp := SegmentExpectedLen(total, idx)
		if exp <= 0 || off-bpos+exp > int64(len(data)) {
			break // 块界未对齐整段：不拼凑
		}
		chunk := data[off-bpos : off-bpos+exp]
		if !h.SegmentPresent(identity, meta, idx) {
			if h.SubmitSegment(identity, idx, chunk, total, gen) {
				h.notePrefetchFetched()
				h.notePrefetchBytes(int64(len(chunk)))
				h.notePrefetchFetchedClass(class)
				h.notePrefetchBytesClass(class, int64(len(chunk)))
			}
		}
		off += exp
	}
}

// subtractClaimed 把候选取数块按在途登记切分：已被任一在途取数
// 覆盖的分段整段剔除，连续未覆盖段合并为子块（relay-startup-boost：
// 避免起播大窗/写穿/预读对同一批字节重复开流）。块界本来就分段
// 对齐，子块保持分段对齐。
func (h *HotCache) subtractClaimed(identity string, blocks [][2]int64) [][2]int64 {
	var out [][2]int64
	for _, b := range blocks {
		first := b[0] / SegmentSize
		last := b[1] / SegmentSize
		runStart := int64(-1)
		for idx := first; idx <= last; idx++ {
			if h.segmentCovered(identity, idx) {
				if runStart >= 0 {
					out = append(out, [2]int64{runStart * SegmentSize, idx*SegmentSize - 1})
					runStart = -1
				}
				continue
			}
			if runStart < 0 {
				runStart = idx
			}
		}
		if runStart >= 0 {
			out = append(out, [2]int64{runStart * SegmentSize, b[1]})
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// 两腿取段 fetcher 与调度入口（Relay 方法）
// ---------------------------------------------------------------------------

// fetchRangeBytes 是 fetcher 的共用收尾：silent 跟随、只要 206、
// 读全（多读 1 字节探溢出，由调用方按长度判定）。
func (rl *Relay) fetchRangeBytes(ctx context.Context, p *pool, rawurl string, forward http.Header, start, end int64) []byte {
	resp, _, _, err := rl.followRedirects(ctx, p, rawurl, forward, true)
	if err != nil || resp == nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != 206 {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, end-start+2))
	if err != nil {
		return nil
	}
	return data
}

// streamRangeBytes 是流式取数的共用收尾：silent 跟随、只要 206、
// 按整段逐段 emit（整段读满才回调，不全/出错即 false）。206 的
// Content-Range 解析出总长后：onMeta 非 nil 时先经钩子回传元信息
// （钩子拒收、总长非法或 Content-Range 无从解析 → 中止回 false）；
// 读取区间尾按 Content-Range 的实际尾钳制（上游回短区间时末段按
// 真实长度读满，不再因读不满整段而整流失败）。
func (rl *Relay) streamRangeBytes(ctx context.Context, p *pool, rawurl string, forward http.Header, start, end int64, onMeta func(m StreamMeta) bool, emit func(idx int64, seg []byte) bool) bool {
	resp, _, _, err := rl.followRedirects(ctx, p, rawurl, forward, true)
	if err != nil || resp == nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 206 {
		return false
	}
	if m := contentRangeRe.FindStringSubmatch(strings.TrimSpace(resp.Header.Get("Content-Range"))); m != nil {
		rangeEnd, _ := strconv.ParseInt(m[2], 10, 64)
		total, _ := strconv.ParseInt(m[3], 10, 64)
		if onMeta != nil {
			if total <= 0 || !onMeta(StreamMeta{
				Total:        total,
				ETag:         resp.Header.Get("ETag"),
				LastModified: resp.Header.Get("Last-Modified"),
				ContentType:  resp.Header.Get("Content-Type"),
			}) {
				return false
			}
		}
		if rangeEnd < end {
			end = rangeEnd
		}
	} else if onMeta != nil {
		return false // 元信息无从解析：关心元信息的调用方视为失败
	}
	remaining := end - start + 1
	off := start
	for remaining > 0 {
		segLen := int64(SegmentSize)
		if remaining < segLen {
			segLen = remaining
		}
		buf := make([]byte, segLen)
		if _, err := io.ReadFull(resp.Body, buf); err != nil {
			return false
		}
		if !emit(off/SegmentSize, buf) {
			return false
		}
		off += segLen
		remaining -= segLen
	}
	return true
}

// fetchMountRangeStream 是挂载腿的流式取数（streamRangeBytes +
// 挂载池、同一份 forward 头只换 Range、剔 X-Pickcode）。
func (rl *Relay) fetchMountRangeStream(ctx context.Context, rawurl string, headers http.Header, start, end int64, onMeta func(m StreamMeta) bool, emit func(idx int64, seg []byte) bool) bool {
	forward := headers.Clone()
	if forward == nil {
		forward = http.Header{}
	}
	forward.Del("X-Pickcode")
	forward.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	return rl.streamRangeBytes(ctx, rl.mountPool, rawurl, forward, start, end, onMeta, emit)
}

// fetchMountRange 对齐 _fetch_mount_segment_bytes（挂载池、同一份
// forward 头只换 Range、剔 X-Pickcode）。
func (rl *Relay) fetchMountRange(ctx context.Context, rawurl string, headers http.Header, start, end int64) []byte {
	forward := headers.Clone()
	if forward == nil {
		forward = http.Header{}
	}
	forward.Del("X-Pickcode")
	forward.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	return rl.fetchRangeBytes(ctx, rl.mountPool, rawurl, forward, start, end)
}

// fetchDriveRange 对齐 _fetch_drive_segment_bytes（Drive 池/熔断口径
// + 限速 try；令牌腿用本次令牌、SA 腿现取）。
func (rl *Relay) fetchDriveRange(ctx context.Context, driveID, fileID, accessToken string, start, end int64) []byte {
	token := accessToken
	if token == "" {
		if rl.tokens == nil {
			return nil
		}
		t, err := rl.tokens.Token(driveID, false)
		if err != nil || t == "" {
			return nil
		}
		token = t
	}
	rawurl := rl.cfg.DriveAPIMediaURL(rl.cfg.DriveUsercontentDownloadURL(fileID))
	forward := http.Header{
		"Authorization": []string{"Bearer " + token},
		"Range":         []string{fmt.Sprintf("bytes=%d-%d", start, end)},
	}
	p := rl.drivePool
	if rl.breaker.open() {
		p = rl.newColdPool()
	}
	if rl.RateLimitHook != nil {
		rl.RateLimitHook()
	}
	return rl.fetchRangeBytes(ctx, p, rawurl, forward, start, end)
}

// fetchDriveRangeStream 是 Drive 腿的流式取数（池/熔断/限速口径
// 与 fetchDriveRange 一致，只是逐段 emit）。
func (rl *Relay) fetchDriveRangeStream(ctx context.Context, driveID, fileID, accessToken string, start, end int64, onMeta func(m StreamMeta) bool, emit func(idx int64, seg []byte) bool) bool {
	token := accessToken
	if token == "" {
		if rl.tokens == nil {
			return false
		}
		t, err := rl.tokens.Token(driveID, false)
		if err != nil || t == "" {
			return false
		}
		token = t
	}
	rawurl := rl.cfg.DriveAPIMediaURL(rl.cfg.DriveUsercontentDownloadURL(fileID))
	forward := http.Header{
		"Authorization": []string{"Bearer " + token},
		"Range":         []string{fmt.Sprintf("bytes=%d-%d", start, end)},
	}
	p := rl.drivePool
	if rl.breaker.open() {
		p = rl.newColdPool()
	}
	if rl.RateLimitHook != nil {
		rl.RateLimitHook()
	}
	return rl.streamRangeBytes(ctx, p, rawurl, forward, start, end, onMeta, emit)
}

// scheduleStartup 起播大窗取数（relay-startup-boost）：单条上游
// 流式请求取 [0, StartupBytes)，逐段投递、逐段推进在途前沿；与
// 预读共享并发信号量（pfSem）。段 0 已有在途取数覆盖时让路
// （single-flight：写穿流/预读/另一个起播取数任一在途都不重复开流）。
func (h *HotCache) scheduleStartup(identity string, meta *Meta, stream SegmentStreamFetcher, class prefetchClass) {
	window := alignDown(h.cfg.StartupBytes)
	if window <= 0 || stream == nil {
		return
	}
	if h.segmentCovered(identity, 0) {
		return
	}
	total := meta.TotalSize
	winEnd := window
	if winEnd > total {
		winEnd = total
	}
	lastSeg := (winEnd - 1) / SegmentSize
	claim := h.ClaimSegments(identity, 0, lastSeg, true)
	gen := h.CurrentGeneration(identity)
	ctx, cancel := context.WithTimeout(context.Background(), startupFetchTimeout)
	go h.runStartup(ctx, cancel, identity, stream, claim, winEnd, meta, gen, class, nil)
}

// runStartup 是起播取数的执行体（scheduleStartup 与
// scheduleStartupCold 共用）：与预读共享并发信号量，逐段投递、
// 逐段推进在途前沿。class 是触发本次起播的请求所属预读类别
// （由 PrefetchPolicyFor 按 HasRemuxMarker / 有界小块 Range 判定），
// 起播窗逐段记账进对应桶，避免 remux 标记请求的起播取数被错记成
// prefetch_regular_*。fillMeta 非 nil 时是冷启形态：meta 入参为
// nil，流的 onMeta 回填时经 fillMeta 登记 meta 并把代际切到回填
// 后的值（以新代际为准）；回填被拒即中止本流（emit 在 meta 到手
// 前不会被调用，万一被调用也立即中止——不落半截缓存）。
func (h *HotCache) runStartup(ctx context.Context, cancel context.CancelFunc, identity string, stream SegmentStreamFetcher, claim *segClaim, winEnd int64, meta *Meta, gen int64, class prefetchClass, fillMeta func(m StreamMeta) (*Meta, int64, bool)) {
	defer cancel()
	defer claim.Release()
	defer func() { _ = recover() }() // 起播取数绝不外抛
	select {
	case h.pfSem <- struct{}{}:
		defer func() { <-h.pfSem }()
	case <-ctx.Done():
		return
	}
	if h.CurrentGeneration(identity) != gen {
		return
	}
	var onMeta func(m StreamMeta) bool
	if fillMeta != nil {
		onMeta = func(m StreamMeta) bool {
			nm, ng, ok := fillMeta(m)
			if !ok {
				return false
			}
			meta, gen = nm, ng
			return true
		}
	}
	t0 := time.Now()
	ok := stream(ctx, 0, winEnd-1, onMeta, func(idx int64, seg []byte) bool {
		if meta == nil {
			return false
		}
		if h.CurrentGeneration(identity) != gen {
			return false
		}
		landed := h.SegmentPresent(identity, meta, idx)
		if !landed && h.SubmitSegment(identity, idx, seg, meta.TotalSize, gen) {
			h.notePrefetchFetched()
			h.notePrefetchBytes(int64(len(seg)))
			// 类别与触发本次起播的请求一致（HasRemuxMarker / 有界小块
			// Range 判定）：不按窗口大小臆测类别；未传/零值为 regular。
			h.notePrefetchFetchedClass(class)
			h.notePrefetchBytesClass(class, int64(len(seg)))
			landed = true
		}
		if landed {
			claim.Advance(idx)
		}
		return true
	})
	if ok {
		h.notePrefetchBlock(time.Since(t0).Milliseconds())
	}
}

// coldStart 是一次冷启起播流的等待句柄：ready 在 meta 回填成功
// 或流在回填前退出时关闭（后者 meta 为 nil）；meta 在 ready 关闭
// 前写入，等待方经 ready 的关闭建立 happens-after 后读取。
type coldStart struct {
	ready chan struct{}
	meta  *Meta
}

// waitMeta 在预算内等冷启 meta：到手回 meta；流先死/超时/ctx
// 取消回 nil（调用方回落透传）。
func (cs *coldStart) waitMeta(ctx context.Context, timeout time.Duration) *Meta {
	if timeout <= 0 {
		select {
		case <-cs.ready:
			return cs.meta
		default:
			return nil
		}
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-cs.ready:
		return cs.meta
	case <-ctx.Done():
		return nil
	case <-timer.C:
		return nil
	}
}

// scheduleStartupCold 冷启起播取数（relay-startup-converge）：
// meta 尚不存在时同步登记 [0, 窗末段] 在途覆盖（single-flight：
// 并发冷请求共用同一条流、同一句柄），goroutine 内以流式取数器
// 拉起播窗，onMeta 回填 meta 后走与 planTee 相同的登记口径
// （NoteValidators；text/html 拒绝；回填后以新代际为准）。取数
// 区间先按整窗请求，实际读取由取数器按 Content-Range 钳制
// （小文件末段据此读满）。meta 已存在时回预置句柄（触发竞态的
// 兜底）；段 0 已被他人在途取数覆盖且无冷启登记时回 nil（调用
// 方回落既有路径）。class 随 runStartup 记账（同 scheduleStartup）。
func (h *HotCache) scheduleStartupCold(identity string, stream SegmentStreamFetcher, class prefetchClass) *coldStart {
	window := alignDown(h.cfg.StartupBytes)
	if window <= 0 || stream == nil {
		return nil
	}
	if meta := h.GetMeta(identity); meta != nil {
		cs := &coldStart{ready: make(chan struct{}), meta: meta}
		close(cs.ready)
		return cs
	}
	h.coldMu.Lock()
	if cs, ok := h.coldStarts[identity]; ok {
		h.coldMu.Unlock()
		return cs
	}
	if h.segmentCovered(identity, 0) {
		h.coldMu.Unlock()
		return nil
	}
	cs := &coldStart{ready: make(chan struct{})}
	h.coldStarts[identity] = cs
	h.coldMu.Unlock()

	lastSeg := window/SegmentSize - 1
	claim := h.ClaimSegments(identity, 0, lastSeg, true)
	gen := h.CurrentGeneration(identity)
	ctx, cancel := context.WithTimeout(context.Background(), startupFetchTimeout)
	fill := func(m StreamMeta) (*Meta, int64, bool) {
		if m.Total <= 0 {
			return nil, 0, false
		}
		if strings.HasPrefix(strings.ToLower(m.ContentType), "text/html") {
			return nil, 0, false // 与 planTee 同规：异常 HTML 页绝不登记
		}
		meta := h.NoteValidators(identity, m.Total, m.ETag, m.LastModified, m.ContentType)
		if meta == nil {
			return nil, 0, false
		}
		cs.meta = meta
		close(cs.ready)
		return meta, h.CurrentGeneration(identity), true
	}
	go func() {
		defer func() {
			h.coldMu.Lock()
			if h.coldStarts[identity] == cs {
				delete(h.coldStarts, identity)
			}
			h.coldMu.Unlock()
			// 流在回填前退出 → 关 ready 让等待方立即回落（fill 成功
			// 时 ready 已关，select 守卫防重复关闭）。
			select {
			case <-cs.ready:
			default:
				close(cs.ready)
			}
		}()
		h.runStartup(ctx, cancel, identity, stream, claim, window, nil, gen, class, fill)
	}()
	return cs
}

// maybeStartupFetch 起播大窗触发（relay-startup-boost）：段 0 未
// 落盘时调度 scheduleStartup。stream 为 nil（Drive 腿未注入）或
// 窗口为 0 时不触发；绝不阻塞调用方。class 是触发请求的预读类别
// （policy.class，按 HasRemuxMarker / 有界小块 Range 判定）。
func (rl *Relay) maybeStartupFetch(identity string, stream SegmentStreamFetcher, class prefetchClass) {
	hot := rl.hot
	if hot == nil || stream == nil || rl.cfg.StartupBytes <= 0 {
		return
	}
	if !hot.Enabled() || hot.MaxBytes() <= 0 {
		return
	}
	meta := hot.GetMeta(identity)
	if meta == nil {
		return
	}
	if hot.SegmentPresent(identity, meta, 0) {
		return
	}
	hot.scheduleStartup(identity, meta, stream, class)
}

// coldStartServe 冷启收敛出流（relay-startup-converge）：identity
// 的 meta 尚不存在、且本次请求落在起播窗内时，先触发
// scheduleStartupCold 由起播流回填 meta，再在 StartupWait 预算内
// 合并等待所需分段并走命中出流——把「探测冷开＋起播窗冷开」并
// 成一次开流。准入：stream 非 nil、StartupWait>0、非后缀 Range、
// 起点 < 起播窗、GetMeta==nil；整文件请求（无 Range）不进此路。
// 任一步失败/超时回 false，调用方回落既有等待/命中/透传路径
// （fail-open，绝不改变线形行为）。
func (rl *Relay) coldStartServe(ctx context.Context, w http.ResponseWriter, args MountArgs, identity, rangeHeader string, stream SegmentStreamFetcher) bool {
	hot := rl.hot
	if hot == nil || stream == nil || rl.cfg.StartupWait <= 0 {
		return false
	}
	if !hot.Enabled() || hot.MaxBytes() <= 0 {
		return false
	}
	window := alignDown(rl.cfg.StartupBytes)
	if window <= 0 || rangeHeader == "" || RangeIsSuffix(rangeHeader) {
		return false
	}
	start, ok := rangeStartLoose(rangeHeader)
	if !ok || start < 0 || start >= window {
		return false
	}
	if hot.GetMeta(identity) != nil {
		return false
	}
	deadline := time.Now().Add(rl.cfg.StartupWait)
	policy := rl.cfg.PrefetchPolicyFor(rangeHeader, args.Remux)
	cs := hot.scheduleStartupCold(identity, stream, policy.class)
	if cs == nil {
		return false
	}
	meta := cs.waitMeta(ctx, time.Until(deadline))
	if meta == nil {
		return false
	}
	s, e, ok := ParseRange(rangeHeader, meta.TotalSize)
	if !ok {
		return false
	}
	if first, last := s/SegmentSize, e/SegmentSize; last-first+1 <= 512 {
		if rem := time.Until(deadline); rem > 0 {
			hot.AwaitSegments(ctx, identity, meta, first, last, rem)
		}
	}
	return rl.tryHotCacheClass(w, identity, rangeHeader, args.MediaType, policy.class)
}

// scheduleMountPrefetch 对齐 _schedule_mount_hot_prefetch；policy 由
// serveMount 按请求标记 + Range 判定（Phase 0 收窄）。
func (rl *Relay) scheduleMountPrefetch(identity, rawurl string, forward http.Header, rangeHeader string, policy prefetchPolicy) {
	if rl.hot == nil {
		return
	}
	fetcher := func(ctx context.Context, start, end int64) []byte {
		return rl.fetchMountRange(ctx, rawurl, forward, start, end)
	}
	rl.hot.schedulePrefetch(identity, rangeHeader, fetcher, 0, true, policy)
}

// scheduleDrivePrefetch 对齐 _schedule_drive_hot_prefetch（accessToken
// 空 = SA 腿、fetcher 现取凭据）；marked 为网页 remux 显式标记。
func (rl *Relay) scheduleDrivePrefetch(driveID, fileID, accessToken string, r *http.Request, marked bool) {
	if rl.hot == nil {
		return
	}
	identity := "drive:" + driveID + ":" + fileID
	fetcher := func(ctx context.Context, start, end int64) []byte {
		return rl.fetchDriveRange(ctx, driveID, fileID, accessToken, start, end)
	}
	rangeHeader := r.Header.Get("Range")
	policy := rl.cfg.PrefetchPolicyFor(rangeHeader, marked)
	rl.hot.schedulePrefetch(identity, rangeHeader, fetcher, 0, true, policy)
}

// ScheduleMountWarmup 对齐 schedule_mount_warmup（PlaybackInfo 预热的
// 挂载腿入口；调用方是第 5 步的 PlaybackInfo，本步先落库函数）。
func (rl *Relay) ScheduleMountWarmup(identity, rawurl string, forward http.Header, totalSizeHint int64) {
	if rl.hot == nil {
		return
	}
	fetcher := func(ctx context.Context, start, end int64) []byte {
		return rl.fetchMountRange(ctx, rawurl, forward, start, end)
	}
	rl.hot.scheduleWarmup(identity, fetcher, totalSizeHint)
}

// ScheduleDriveWarmup 对齐 schedule_drive_warmup。
func (rl *Relay) ScheduleDriveWarmup(driveID, fileID string, totalSizeHint int64) {
	if rl.hot == nil {
		return
	}
	identity := "drive:" + driveID + ":" + fileID
	fetcher := func(ctx context.Context, start, end int64) []byte {
		return rl.fetchDriveRange(ctx, driveID, fileID, "", start, end)
	}
	rl.hot.scheduleWarmup(identity, fetcher, totalSizeHint)
}

// PrefetchMountWindow 是信号预存（预见层第三层）对挂载腿的预取
// 入口：用与播放同一条取流链（fetchMountRangeStream，挂载池＋
// forward 头）把 [firstSeg, lastSeg] 段窗口写进热缓存的 prefetch
// 类。只供后台预存路径（proto 内部口）调用，不在播放请求路径上。
func (rl *Relay) PrefetchMountWindow(identity, rawurl string, headers http.Header, firstSeg, lastSeg int64) PrefetchWindowResult {
	if rl.hot == nil {
		return PrefetchWindowResult{Reason: "disabled"}
	}
	stream := func(ctx context.Context, start, end int64, onMeta func(m StreamMeta) bool, emit func(idx int64, seg []byte) bool) bool {
		return rl.fetchMountRangeStream(ctx, rawurl, headers, start, end, onMeta, emit)
	}
	return rl.hot.PrefetchWindow(identity, firstSeg, lastSeg, stream)
}
