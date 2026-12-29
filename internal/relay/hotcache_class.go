package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// 本文件是信号预存（预见层第三层）的类别记账层：热缓存段分两类——
// 真播写穿的 played 类与信号预存的 prefetch 类。类别不进 meta.json
// （那是与 Python 时代共读的布局，不动），单独落在身份目录内的
// segclass.json：{"identity": "...", "segs": {"<idx>": <预存时刻
// unix 秒>}}，只记 prefetch 类，文件缺失/某段不在表中即 played 类。
//
// 记账口径：
//   - 写路径（writeOne）在段落盘后调 noteSegmentClass 更新类别；
//   - 淘汰（evictIfNeeded）先读 segclass.json 决策顺序，淘掉后调
//     noteEvictedPrefetch 回账并 persistClass 落盘；
//   - 真播命中 prefetch 段由 NoteServed 转正（读路径唯一新增动作）；
//   - pfBytes（prefetch 类在盘总字节）进程内增量维护，首次使用时
//     全盘扫描 segclass.json 初始化（ensureClassInitLocked）。

// segClassFile 是 segclass.json 的内存形态。
type segClassFile struct {
	identity string
	segs     map[int64]int64 // idx → 预存时刻 unix 秒
}

type segClassWire struct {
	Identity string          `json:"identity"`
	Segs     map[int64]int64 `json:"segs"`
}

func classFilePath(dirPath string) string {
	return filepath.Join(dirPath, "segclass.json")
}

// readClassFile 读某身份目录的类别文件；缺失/损坏回 nil（全 played）。
func (h *HotCache) readClassFile(dirPath string) *segClassFile {
	raw, err := os.ReadFile(classFilePath(dirPath))
	if err != nil {
		return nil
	}
	var wire segClassWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil
	}
	segs := wire.Segs
	if segs == nil {
		segs = map[int64]int64{}
	}
	return &segClassFile{identity: wire.Identity, segs: segs}
}

// PrefetchMaxBytes 是预存子额度的热读（与 MaxBytes 同款 60 秒进程
// 内缓存）：无行/非法回默认 20GiB、钳 [0, 1e15]、0=停写预存。
func (h *HotCache) PrefetchMaxBytes() int64 {
	now := time.Now()
	h.pfCapMu.Lock()
	if h.pfCapCached && now.Sub(h.pfCapAt) < 60*time.Second {
		v := h.pfCapValue
		h.pfCapMu.Unlock()
		return v
	}
	h.pfCapMu.Unlock()

	value := int64(defaultPrefetchMaxBytes)
	if h.store != nil {
		if raw, found := h.store.GetValue(prefetchMaxBytesConfigKey); found {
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
	h.pfCapMu.Lock()
	h.pfCapValue, h.pfCapAt, h.pfCapCached = value, now, true
	h.pfCapMu.Unlock()
	return value
}

// ensureClassInitLocked 首次使用时全盘扫描 segclass.json 建账：
// 类别表与 pfBytes 都以盘面为准（段文件不在盘的条目不计）。
// 调用方须持 classMu。
func (h *HotCache) ensureClassInitLocked() {
	if h.pfBytesInit {
		return
	}
	h.pfBytesInit = true
	dirs, err := os.ReadDir(h.cfg.HotCacheDir)
	if err != nil {
		return
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		dirPath := filepath.Join(h.cfg.HotCacheDir, d.Name())
		cf := h.readClassFile(dirPath)
		if cf == nil || cf.identity == "" {
			continue
		}
		m := make(map[int64]int64, len(cf.segs))
		for idx, at := range cf.segs {
			st, err := os.Stat(filepath.Join(dirPath, fmt.Sprintf("seg-%08d.bin", idx)))
			if err != nil {
				continue
			}
			m[idx] = at
			h.pfBytes += st.Size()
		}
		h.classByID[cf.identity] = m
		h.classLoaded[cf.identity] = true
	}
}

// loadClassLocked 确保某身份的类别表已在内存：全盘初始化已覆盖在
// 盘身份；新身份从空表开始（本进程是缓存目录的唯一写方）。
// 调用方须持 classMu。
func (h *HotCache) loadClassLocked(identity string) map[int64]int64 {
	h.ensureClassInitLocked()
	if m, ok := h.classByID[identity]; ok {
		return m
	}
	m := map[int64]int64{}
	h.classByID[identity] = m
	h.classLoaded[identity] = true
	return m
}

// persistClassLocked 把某身份的类别表落盘（空表删文件）。
// 调用方须持 classMu。
func (h *HotCache) persistClassLocked(identity string) {
	m := h.classByID[identity]
	path := classFilePath(h.identityDir(identity))
	if len(m) == 0 {
		_ = os.Remove(path)
		return
	}
	raw, err := json.Marshal(segClassWire{Identity: identity, Segs: m})
	if err != nil {
		return
	}
	dir := h.identityDir(identity)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	tmp := filepath.Join(dir, fmt.Sprintf(".segclass-%d.tmp", os.Getpid()))
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

// persistClass 是 persistClassLocked 的加锁包装（淘汰路径用）。
func (h *HotCache) persistClass(identity string) {
	h.classMu.Lock()
	defer h.classMu.Unlock()
	h.persistClassLocked(identity)
}

// noteSegmentClass 在段落盘后记账：prefetch=true 进 prefetch 类
// （重复投递不重复计字节）；false 时若该段原是 prefetch 类则转
// played（写穿覆盖同段的口径——字节长度由 SegmentExpectedLen 钉
// 死，新旧同长，按本次 size 回账）。
func (h *HotCache) noteSegmentClass(identity string, idx int64, size int64, prefetch bool) {
	h.classMu.Lock()
	defer h.classMu.Unlock()
	m := h.loadClassLocked(identity)
	if prefetch {
		if _, ok := m[idx]; !ok {
			h.pfBytes += size
		}
		m[idx] = time.Now().Unix()
	} else {
		if _, ok := m[idx]; ok {
			delete(m, idx)
			h.pfBytes -= size
			if h.pfBytes < 0 {
				h.pfBytes = 0
			}
		}
	}
	h.persistClassLocked(identity)
}

// noteEvictedPrefetch 淘汰回账：段已从盘删除，类别表与 pfBytes 同步。
func (h *HotCache) noteEvictedPrefetch(identity string, idx int64, size int64) {
	h.classMu.Lock()
	defer h.classMu.Unlock()
	m := h.loadClassLocked(identity)
	if _, ok := m[idx]; ok {
		delete(m, idx)
		h.pfBytes -= size
		if h.pfBytes < 0 {
			h.pfBytes = 0
		}
	}
}

// clearClass 随 Invalidate 清某身份的类别记账（目录随后整删，
// 类别文件不单独落盘处理）。
func (h *HotCache) clearClass(identity string) {
	h.classMu.Lock()
	defer h.classMu.Unlock()
	m := h.loadClassLocked(identity)
	for idx := range m {
		if st, err := os.Stat(h.segmentPath(identity, idx)); err == nil {
			h.pfBytes -= st.Size()
		}
	}
	if h.pfBytes < 0 {
		h.pfBytes = 0
	}
	delete(h.classByID, identity)
	delete(h.classLoaded, identity)
}

// PrefetchBytesTotal 返回 prefetch 类当前在盘总字节（子额度判据）。
func (h *HotCache) PrefetchBytesTotal() int64 {
	h.classMu.Lock()
	defer h.classMu.Unlock()
	h.ensureClassInitLocked()
	return h.pfBytes
}

// NoteServed 是真播命中后的转正口：[firstSeg, lastSeg] 内原属
// prefetch 类的段转 played，并计 PrefetchHitSegments /
// PrefetchHitRequests（一次调用 = 一次命中请求）。全 played 区间
// 调用无副作用（除一次 map 查）。默认按常规大流类别归账；按请求
// 类别拆分走 NoteServedClass。
func (h *HotCache) NoteServed(identity string, firstSeg, lastSeg int64) {
	h.NoteServedClass(identity, firstSeg, lastSeg, prefetchClassRegular)
}

// NoteServedClass 是带请求类别的转正口（Phase 0）：除聚合计数外，
// 再按 class（regular / small_range）记预存取数命中请求数与分段数，
// 供命中率拆分（hit_segments/fetched 或 hit_requests/triggers）。
func (h *HotCache) NoteServedClass(identity string, firstSeg, lastSeg int64, class prefetchClass) {
	if identity == "" || lastSeg < firstSeg {
		return
	}
	h.classMu.Lock()
	m := h.loadClassLocked(identity)
	var promoted int64
	for idx := firstSeg; idx <= lastSeg; idx++ {
		if _, ok := m[idx]; !ok {
			continue
		}
		delete(m, idx)
		if st, err := os.Stat(h.segmentPath(identity, idx)); err == nil {
			h.pfBytes -= st.Size()
		}
		promoted++
	}
	if promoted > 0 {
		if h.pfBytes < 0 {
			h.pfBytes = 0
		}
		h.persistClassLocked(identity)
	}
	h.classMu.Unlock()
	if promoted > 0 {
		h.stats.PrefetchHitSegments.Add(promoted)
		h.stats.PrefetchHitRequests.Add(1)
		h.notePrefetchHitClass(class, promoted)
	}
}

// PrefetchWindowResult 是一次窗口预取的结果。
// Reason: ok / already_cached / cap_reached / fetch_failed /
// partial / disabled。
type PrefetchWindowResult struct {
	FetchedSegs  int64
	FetchedBytes int64
	Reason       string
}

// PrefetchWindow 按段区间 [firstSeg, lastSeg] 预取（信号预存的唯一
// 取流入口）：已存段跳过、窗口按文件总长钳制、预存子额度本地记账
// 达上限即停（在途未落盘段也算账，不等写队列回账）。取流失败不向
// 上抛（回 Reason），本函数只会被后台预存路径调用，绝不在播放
// 请求路径上。
func (h *HotCache) PrefetchWindow(identity string, firstSeg, lastSeg int64, stream SegmentStreamFetcher) PrefetchWindowResult {
	res := PrefetchWindowResult{Reason: "ok"}
	if identity == "" || stream == nil || !h.Enabled() || h.MaxBytes() <= 0 {
		res.Reason = "disabled"
		return res
	}
	if firstSeg < 0 {
		firstSeg = 0
	}
	if lastSeg < firstSeg {
		res.Reason = "already_cached"
		return res
	}
	capBytes := h.PrefetchMaxBytes()
	if capBytes <= 0 {
		res.Reason = "disabled"
		return res
	}
	meta := h.GetMeta(identity)
	present := func(idx int64) bool {
		m := meta
		if m == nil {
			m = h.GetMeta(identity)
		}
		if m == nil {
			_, err := os.Stat(h.segmentPath(identity, idx))
			return err == nil
		}
		return h.SegmentPresent(identity, m, idx)
	}
	missing := false
	for idx := firstSeg; idx <= lastSeg; idx++ {
		if !present(idx) {
			missing = true
			break
		}
	}
	if !missing {
		res.Reason = "already_cached"
		return res
	}
	localBytes := h.PrefetchBytesTotal()
	if localBytes >= capBytes {
		res.Reason = "cap_reached"
		return res
	}

	var total int64 = -1
	lastAllowed := lastSeg
	hitFileEnd := false
	gen := h.CurrentGeneration(identity)
	onMeta := func(m StreamMeta) bool {
		if m.Total > 0 {
			total = m.Total
			if maxSeg := (m.Total+SegmentSize-1)/SegmentSize - 1; maxSeg < lastAllowed {
				lastAllowed = maxSeg
			}
			if nm := h.NoteValidators(identity, m.Total, m.ETag, m.LastModified, m.ContentType); nm != nil {
				meta = nm
			}
		}
		return true
	}
	emit := func(idx int64, seg []byte) bool {
		if idx < firstSeg {
			return true
		}
		if idx > lastAllowed {
			// 窗口越过文件尾（调用方给的段号比文件大）：文件已取全。
			if lastAllowed < lastSeg {
				hitFileEnd = true
			}
			return false
		}
		if total <= 0 {
			res.Reason = "fetch_failed"
			return false
		}
		if present(idx) {
			return true
		}
		if localBytes+int64(len(seg)) > capBytes {
			res.Reason = "cap_reached"
			return false
		}
		if !h.SubmitSegmentPrefetch(identity, idx, seg, total, gen) {
			// 子额度在途口径与本地账不一致时以总量复核一次；
			// 其它原因（队列满等）跳过本段不中断整窗。
			if h.PrefetchBytesTotal()+res.FetchedBytes+int64(len(seg)) > capBytes {
				res.Reason = "cap_reached"
				return false
			}
			return true
		}
		res.FetchedSegs++
		res.FetchedBytes += int64(len(seg))
		localBytes += int64(len(seg))
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), startupFetchTimeout)
	defer cancel()
	okStream := stream(ctx, firstSeg*SegmentSize, (lastSeg+1)*SegmentSize-1, onMeta, emit)
	h.FlushWrites()
	if res.Reason == "cap_reached" {
		return res
	}
	if !okStream && !hitFileEnd {
		if res.FetchedSegs > 0 {
			res.Reason = "partial"
		} else if res.Reason == "ok" {
			res.Reason = "fetch_failed"
		}
		return res
	}
	if res.FetchedSegs == 0 && res.Reason == "ok" {
		// 流完整跑完但一段没存：窗口内全是已存段（present 复查口径）。
		res.Reason = "already_cached"
	}
	return res
}
