package relay

import (
	"context"
	"fmt"
	"io"
	"net/http"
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

// SegmentStreamFetcher 流式取数（起播大窗用，relay-startup-boost
// 新增）：顺序读 [start,end] 并把每个完整分段（按绝对偏移切
// 1MiB、末段可短）交给 emit；emit 回 false 即中止并回 false。
// 区间完整读完回 true，任何失败回 false。约定 start 分段对齐
// （起播恒为 0）。
type SegmentStreamFetcher func(ctx context.Context, start, end int64, emit func(idx int64, seg []byte) bool) bool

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
func (h *HotCache) schedulePrefetch(identity, rangeHeader string, fetcher segmentFetcher, windowOverride int64, takeover bool) {
	if !h.Enabled() {
		return
	}
	window := windowOverride
	if window <= 0 {
		window = h.cfg.PrefetchBytes
	}
	if alignDown(window) <= 0 {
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
	go h.runPrefetch(ctx, task, rangeHeader, fetcher, alignDown(window), takeover)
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
	h.schedulePrefetch(identity, "bytes=0-", fetcher, window, false)
}

// runPrefetch 对齐 _hot_prefetch_run。
func (h *HotCache) runPrefetch(ctx context.Context, task *prefetchTask, rangeHeader string, fetcher segmentFetcher, window int64, takeover bool) {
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
	var wg sync.WaitGroup
	for _, b := range blocks {
		wg.Add(1)
		go func(bpos, bfend int64) {
			defer wg.Done()
			h.fetchBlock(ctx, task.identity, meta, bpos, bfend, gen, fetcher)
		}(b[0], b[1])
	}
	wg.Wait()
}

// fetchBlock 对齐 _hot_prefetch_run 内的 _fetch_block：取数前后双验
// 代际；取得整块才切段投递，不全只丢该块。
func (h *HotCache) fetchBlock(ctx context.Context, identity string, meta *Meta, bpos, bfend, gen int64, fetcher segmentFetcher) {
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
// 按整段逐段 emit（整段读满才回调，不全/出错即 false）。
func (rl *Relay) streamRangeBytes(ctx context.Context, p *pool, rawurl string, forward http.Header, start, end int64, emit func(idx int64, seg []byte) bool) bool {
	resp, _, _, err := rl.followRedirects(ctx, p, rawurl, forward, true)
	if err != nil || resp == nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 206 {
		return false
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
func (rl *Relay) fetchMountRangeStream(ctx context.Context, rawurl string, headers http.Header, start, end int64, emit func(idx int64, seg []byte) bool) bool {
	forward := headers.Clone()
	if forward == nil {
		forward = http.Header{}
	}
	forward.Del("X-Pickcode")
	forward.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	return rl.streamRangeBytes(ctx, rl.mountPool, rawurl, forward, start, end, emit)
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
func (rl *Relay) fetchDriveRangeStream(ctx context.Context, driveID, fileID, accessToken string, start, end int64, emit func(idx int64, seg []byte) bool) bool {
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
	return rl.streamRangeBytes(ctx, p, rawurl, forward, start, end, emit)
}

// scheduleStartup 起播大窗取数（relay-startup-boost）：单条上游
// 流式请求取 [0, StartupBytes)，逐段投递、逐段推进在途前沿；与
// 预读共享并发信号量（pfSem）。段 0 已有在途取数覆盖时让路
// （single-flight：写穿流/预读/另一个起播取数任一在途都不重复开流）。
func (h *HotCache) scheduleStartup(identity string, meta *Meta, stream SegmentStreamFetcher) {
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
	go func() {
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
		t0 := time.Now()
		ok := stream(ctx, 0, winEnd-1, func(idx int64, seg []byte) bool {
			if h.CurrentGeneration(identity) != gen {
				return false
			}
			landed := h.SegmentPresent(identity, meta, idx)
			if !landed && h.SubmitSegment(identity, idx, seg, total, gen) {
				h.notePrefetchFetched()
				h.notePrefetchBytes(int64(len(seg)))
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
	}()
}

// maybeStartupFetch 起播大窗触发（relay-startup-boost）：段 0 未
// 落盘时调度 scheduleStartup。stream 为 nil（Drive 腿未注入）或
// 窗口为 0 时不触发；绝不阻塞调用方。
func (rl *Relay) maybeStartupFetch(identity string, stream SegmentStreamFetcher) {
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
	hot.scheduleStartup(identity, meta, stream)
}

// scheduleMountPrefetch 对齐 _schedule_mount_hot_prefetch。
func (rl *Relay) scheduleMountPrefetch(identity, rawurl string, forward http.Header, rangeHeader string) {
	if rl.hot == nil {
		return
	}
	fetcher := func(ctx context.Context, start, end int64) []byte {
		return rl.fetchMountRange(ctx, rawurl, forward, start, end)
	}
	rl.hot.schedulePrefetch(identity, rangeHeader, fetcher, 0, true)
}

// scheduleDrivePrefetch 对齐 _schedule_drive_hot_prefetch（accessToken
// 空 = SA 腿、fetcher 现取凭据）。
func (rl *Relay) scheduleDrivePrefetch(driveID, fileID, accessToken string, r *http.Request) {
	if rl.hot == nil {
		return
	}
	identity := "drive:" + driveID + ":" + fileID
	fetcher := func(ctx context.Context, start, end int64) []byte {
		return rl.fetchDriveRange(ctx, driveID, fileID, accessToken, start, end)
	}
	rl.hot.schedulePrefetch(identity, r.Header.Get("Range"), fetcher, 0, true)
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
