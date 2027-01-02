package scan

// scanner.go —— scan_library_sync 的移植（scanner.py 主入口）。
//
// 结构：占位守卫（进程内）→ begin（状态+流水，撞单运行索引 →
// ScanInProgress）→ 来源迭代（每源：枚举 → prepareBatch → emitBatch）
// → 缺失清理 → 对账时钟 → finish（状态/流水/条目数）。
// 列表缓存失效在终态同事务 bump（finishScan/endScan，见
// dedupcache）；新片播报/封面入队等通知钩子不在本批范围。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/safego"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/dedupcache"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/probe"
)

// ErrScanInProgress 本进程或别处已有同库扫描在跑。
var ErrScanInProgress = errors.New("scan: 该库已有扫描在进行中")

// Scanner 是扫描执行体（进程内单例语义由 scanqueue 的调度保证）。
type Scanner struct {
	Store    *Store
	Pool     *pgxpool.Pool
	Cfg      Config
	TMDB     *TmdbRunner
	ProbeCfg probe.Config

	// OnProgress 进度回调（scanqueue 的 flusher 消费；可空）。
	// phase 取值 enumerating/processing/cleanup。
	OnProgress func(libID int64, phase string, stats *ScanStats)

	mu     sync.Mutex
	active map[int64]bool
}

// NewScanner 构造。
func NewScanner(st *Store, pool *pgxpool.Pool, cfg Config, tmdb *TmdbRunner, probeCfg probe.Config) *Scanner {
	return &Scanner{Store: st, Pool: pool, Cfg: cfg, TMDB: tmdb, ProbeCfg: probeCfg, active: map[int64]bool{}}
}

func (s *Scanner) acquire(libID int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active[libID] {
		return false
	}
	s.active[libID] = true
	return true
}

func (s *Scanner) release(libID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.active, libID)
}

// SnapshotOf 构造快照（_snapshot）。
func SnapshotOf(lib *Library, forceFull bool) *Snapshot {
	paths := SplitLibraryPaths(lib.Paths)
	mountIDs := ParseIDList(lib.MountIDs)
	for _, row := range DeriveSourceRows(lib) {
		if row.MountID != nil && row.SubPath != "" && row.SubPath != "/" {
			found := false
			for _, id := range mountIDs {
				if id == *row.MountID {
					found = true
				}
			}
			if !found {
				mountIDs = append(mountIDs, *row.MountID)
			}
		}
	}
	incremental := envx.Flag(os.Getenv("SCAN_INCREMENTAL"), true)
	if lib.Incremental != nil && !*lib.Incremental {
		incremental = false
	}
	return &Snapshot{
		LibraryID: lib.ID, Name: lib.Name, CollectionType: lib.CollectionType,
		Paths: paths, ScrapePolicy: NormalizeScrapePolicy(lib.ScrapePolicy),
		MountIDs: mountIDs, IncrementalScan: incremental, ForceFull: forceFull,
	}
}

// ResumeScope 构造 resume_scope（定向才有）。
func ResumeScope(snap *Snapshot) map[string]any {
	if snap == nil || !snap.Targeted {
		return nil
	}
	return map[string]any{"targeted": true, "limit_prefixes": snap.LimitPrefixes}
}

// ScanLibrarySync scan_library_sync 主入口。
func (s *Scanner) ScanLibrarySync(ctx context.Context, libID int64, snap *Snapshot, trigger string, override []Source) (*ScanStats, error) {
	trigger = NormalizeTrigger(trigger)
	lib, err := s.Store.LoadLibrary(ctx, s.Pool, libID)
	if err != nil {
		return nil, err
	}
	if lib == nil {
		return nil, fmt.Errorf("scan: 库 %d 不存在", libID)
	}
	if snap == nil {
		snap = SnapshotOf(lib, false)
	}
	snap = AttachPolicyToSnapshot(ctx, s.Store, s.Pool, snap)
	if !s.acquire(libID) {
		return nil, ErrScanInProgress
	}
	defer s.release(libID)
	// begin（状态 + 流水，同事务；撞单运行索引回滚）。
	var runID *int64
	{
		tx, err := s.Pool.Begin(ctx)
		if err != nil {
			return nil, err
		}
		if err := s.Store.SetLibraryScanBegin(ctx, tx, libID); err != nil {
			tx.Rollback(ctx)
			return nil, err
		}
		if s.Cfg.RunKeep > 0 {
			var scopeJSON *string
			if scope := ResumeScope(snap); scope != nil {
				raw, _ := json.Marshal(scope)
				str := string(raw)
				scopeJSON = &str
			}
			id, busy, err := s.Store.InsertScanRun(ctx, tx, libID, trigger, scopeJSON)
			if err != nil {
				tx.Rollback(ctx)
				return nil, err
			}
			if busy {
				tx.Rollback(ctx)
				return nil, ErrScanInProgress
			}
			runID = &id
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
	}
	started := time.Now()
	stats := NewScanStats()
	stats.Targeted = snap.Targeted
	stats.ResumeScope = ResumeScope(snap)
	defer func() {
		if r := recover(); r != nil {
			s.failScan(ctx, libID, runID, started, fmt.Errorf("panic: %v", r))
			panic(r)
		}
	}()
	bodyErr := s.scanBody(ctx, lib, snap, override, stats)
	if bodyErr != nil {
		if strings.Contains(bodyErr.Error(), "interpreter shutdown") {
			bodyErr = errors.New("扫描进程已重启，本轮扫描未完成")
		}
		if StallTokenFrom(ctx).Fired() {
			// 看门狗中断：流水落 interrupted＋错误文本，与启动
			// 恢复的 interrupted 口径对齐（续扫读得到、状态可查）。
			s.endScan(ctx, libID, runID, started, "interrupted",
				fmt.Errorf("无进展超时被看门狗中断: %w", bodyErr))
			return stats, bodyErr
		}
		s.failScan(ctx, libID, runID, started, bodyErr)
		return stats, bodyErr
	}
	return stats, s.finishScan(ctx, lib, snap, runID, started, stats)
}

// scanCleanupDue 本轮是否执行缺失清理。定向轮不清理（既有
// 口径）；全量降频轮（walkDeferred）也不清理：本轮没 walk，
// SeenGUIDs 必然为空，进清理只会必然触发 removal 的零文件
// 守卫，把降频预期跳过误判成「来源整体不可用」partial
// （2026-12-07 生产 run 2265 实证：walk_deferred=true、
// walk_list_calls=0 却落 partial＋守卫文案）。跳过清理后
// deriveScanOutcome 的既有豁免（降频＋无真实失败＋无守卫
// 原因）成立，降频轮终态落 success；真实 walk 零文件的守卫
// 路径不受影响（walkDeferred=false 时照常进清理）。
func scanCleanupDue(snap *Snapshot, walkDeferred bool) bool {
	return !snap.Targeted && !walkDeferred
}

// scanBody 扫描主体（来源迭代 + 清理 + 对账）。
func (s *Scanner) scanBody(ctx context.Context, lib *Library, snap *Snapshot, override []Source, stats *ScanStats) error {
	if lib.IsVirtual {
		n, err := s.countVirtualItems(ctx, lib)
		if err != nil {
			return err
		}
		tx, err := s.Pool.Begin(ctx)
		if err != nil {
			return err
		}
		if err := s.Store.SetLibraryItemCount(ctx, tx, lib.ID, n); err != nil {
			tx.Rollback(ctx)
			return err
		}
		return tx.Commit(ctx)
	}
	if lib.Kind == "dynamic" {
		return nil
	}
	var sources []Source
	var failedSources []FailedSource
	if override != nil {
		sources = override
	} else {
		sources, failedSources = ReadLibrarySources(ctx, s.Store, s.Pool, lib)
	}
	mounts, _ := s.Store.LoadAllMounts(ctx, s.Pool)
	walkDeferred := false
	if !snap.Targeted {
		due, err := s.FullWalkDue(ctx, lib.ID, snap)
		if err == nil {
			walkDeferred = !due
		}
	}
	snap.WalkDeferred = walkDeferred
	stats.WalkDeferred = walkDeferred
	sc := NewScanContext(ctx, s.Store, s.Pool, lib, snap, stats, s.Cfg, s.tmdbOrNil())
	sc.ProbeCfg = s.ProbeCfg
	s.progress(lib.ID, "enumerating", stats)
	for _, fs := range failedSources {
		stats.AddFailedRoot(fs.Label + ": " + fs.Reason)
		stats.AddSourceEntry(SourceEntry{Label: fs.Label, Kind: "unavailable", Error: fs.Reason})
	}
	for _, src := range sources {
		if err := ctx.Err(); err != nil {
			return err
		}
		label := SourceLabel(src, mounts)
		before := stats.SnapshotCounters()
		files, err := s.scanSource(ctx, sc, src)
		if err != nil {
			stats.AddFailedRoot(label + ": " + err.Error())
		}
		if files == 0 && err == nil && !walkDeferred {
			s.guardEmptySource(ctx, s.Pool, lib, snap, src, label, stats)
		}
		after := stats.SnapshotCounters()
		delta := func(k string) int64 { return after[k] - before[k] }
		entry := SourceEntry{
			Label: label, Kind: src.Kind, Files: int64(files),
			Added: delta("added"), Updated: delta("updated"),
			Probed: delta("probed"), Scraped: delta("scraped"),
			Repaired: delta("repaired"), Unchanged: delta("unchanged"),
		}
		var errs []string
		for _, fr := range stats.FailedRoots {
			if strings.HasPrefix(fr, label+": ") {
				errs = append(errs, strings.TrimPrefix(fr, label+": "))
			}
		}
		if len(errs) > 0 {
			seenErr := map[string]bool{}
			var uniq []string
			for _, e := range errs {
				if !seenErr[e] {
					seenErr[e] = true
					uniq = append(uniq, e)
				}
			}
			entry.Error = strings.Join(uniq, "；")
		}
		stats.AddSourceEntry(entry)
	}
	if scanCleanupDue(snap, walkDeferred) {
		s.progress(lib.ID, "cleanup", stats)
		// 清理进度心跳：按批把查行数喂进 stats 的真实产出计数，
		// 看门狗据此区分清理「慢但在动」与「真僵死」。
		res, err := RemoveMissingItems(ctx, s.Store, s.Pool, lib, snap, sc.SeenGUIDs, s.Cfg,
			func(n int64) {
				stats.Inc("cleanup_walked", n)
				s.progress(lib.ID, "cleanup", stats)
			})
		if err != nil {
			slog.Warn("scan: 缺失清理失败", "library_id", lib.ID, "err", err)
			// L-049：清理失败不许只进日志——记进 stats 让终态
			// 落 partial 并把原因写进 error 列。ctx 已取消时
			// 不记：下面按 ctx.Err() 上抛走 interrupted/failed
			// 收尾，不让取消在清理段被洗成 partial。
			if ctx.Err() == nil {
				stats.NoteCleanupError(err)
			}
		} else {
			stats.AddRemoved(res.Removed)
			if res.Skipped != "" {
				stats.RemovalSkipped = true
				stats.RemovalGuard = res.Skipped
			}
		}
	}
	// 清理段吞错是既有口径（守卫拦截不算本轮失败），但 ctx 已
	// 取消（看门狗/关停）必须在此上抛收尾——否则取消落在清理
	// 段会被洗成本轮 success（run 1604 时看门狗即便触发也无用）。
	if err := ctx.Err(); err != nil {
		return err
	}
	if !walkDeferred && !snap.ForceFull && !snap.Targeted && len(stats.FailedRoots) == 0 && len(snap.MountIDs) > 0 {
		s.NoteFullWalk(ctx, lib.ID)
	}
	stats.DurationMs = time.Since(sc.Now).Milliseconds()
	return nil
}

func (s *Scanner) tmdbOrNil() *TmdbRunner {
	if s.TMDB != nil && s.TMDB.Configured() {
		return s.TMDB
	}
	return nil
}

// countVirtualItems count_virtual_items：按平台标签聚合计数。
func (s *Scanner) countVirtualItems(ctx context.Context, lib *Library) (int, error) {
	platform := strings.TrimSpace(lib.Platform)
	if platform == "" {
		return 0, nil
	}
	var n int
	err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM emby_items
		WHERE deleted_at IS NULL AND merged_into_id IS NULL
		AND (',' || COALESCE(platforms,'') || ',') LIKE $1`,
		"%,"+platform+",%").Scan(&n)
	return n, err
}

// scanSource 单来源扫描：枚举 → 分批 prepare/emit。返回枚举文件数。
func (s *Scanner) scanSource(ctx context.Context, sc *ScanContext, src Source) (int, error) {
	filesCh := make(chan *ScanFile, 256)
	errCh := make(chan error, 1)
	// enumerate 用派生 ctx：消费端在任何路径退出（含 flush 出错
	// 提前 return）都必须先取消它、并有界等它真正收束，绝不
	// 遗弃还在往 filesCh 发送的 walk。旧实现 flush 出错直接
	// return：filesCh 无人排空、任务 ctx 又无人取消，walk
	// worker 永久停泊在枚举回调的发送 select 上（2026-12-02
	// run 1604：3 个来源的 walk 被遗弃 6 小时，goroutine
	// 转储实证；回归锁 walkstall_test.go）。
	ectx, ecancel := context.WithCancel(ctx)
	enumDone := make(chan struct{})
	safego.Go(nil, "scan-enumerate", func() {
		defer close(enumDone)
		// 预置 panic 错误：enumerate panic 不得被当枚举完成。
		enumErr := fmt.Errorf("enumerate panic")
		defer func() {
			close(filesCh)
			errCh <- enumErr
		}()
		safego.Run(nil, "scan-enumerate", func() {
			enumErr = s.enumerate(ectx, sc, src, filesCh)
		})
	})
	defer func() {
		ecancel()
		// 有界 join：enumerate 的阻塞点（ListDir、回调发送）都
		// 吃 ctx，取消后至多一个 ListTimeout 量级必收束；兜底
		// 超时只记日志、不阻塞本轮收尾——join 本身不许成为
		// 新的永挂点（非流式 WalkMedia 收集路径不吃 ctx 时
		// 靠这条兜底，walk 本体留待其自身列举耗尽）。
		select {
		case <-enumDone:
		case <-time.After(ListTimeout() + 30*time.Second):
			slog.Error("scan: enumerate 取消后未在界内收束",
				"library_id", sc.LibID, "kind", src.Kind,
				"mount_id", src.MountID, "sub", src.SubPath)
		}
	}()
	count := 0
	var batch []*ScanFile
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		pendings, err := sc.prepareBatch(s.Pool, batch)
		if err != nil {
			return err
		}
		batch = batch[:0]
		if err := sc.emitBatch(pendings); err != nil {
			return err
		}
		s.progress(sc.LibID, "processing", sc.Stats)
		return nil
	}
	for sf := range filesCh {
		count++
		sc.Stats.NoteEnumerated(int64(count), sf.Path)
		// 枚举心跳：批量未满时也定期上报进度，scanqueue 的无进展
		// 看门狗靠它区分「慢但在动」与「真僵死」。
		if count%200 == 0 {
			s.progress(sc.LibID, "enumerating", sc.Stats)
		}
		batch = append(batch, sf)
		if len(batch) >= s.Cfg.BatchSize {
			if err := flush(); err != nil {
				// 放弃本来源前把错误打进日志：事故里这类错误
				// 只进内存 stats、run 不收尾就永不落库，事后
				// 无从查起（run 1604 的 flush 错误文本已不可考）。
				slog.Error("scan: 批次写入失败，中止本来源枚举",
					"library_id", sc.LibID, "kind", src.Kind,
					"mount_id", src.MountID, "sub", src.SubPath,
					"enumerated", count, "err", err)
				return count, err
			}
		}
	}
	// 先把尾批写掉再看枚举错误：流式枚举下错误只代表某个子目录
	// 失败，此前已发现的文件必须照常入库（旧顺序先看错误、尾批
	// 直接丢弃，与「已写不因中断丢失」的口径冲突）。
	if err := flush(); err != nil {
		slog.Error("scan: 尾批写入失败",
			"library_id", sc.LibID, "kind", src.Kind,
			"mount_id", src.MountID, "sub", src.SubPath,
			"enumerated", count, "err", err)
		return count, err
	}
	if err := <-errCh; err != nil {
		return count, err
	}
	return count, nil
}

// enumerate 按来源类型枚举文件（带 walk 计量）。
func (s *Scanner) enumerate(ctx context.Context, sc *ScanContext, src Source, out chan<- *ScanFile) error {
	start := time.Now()
	defer func() { sc.Stats.WalkMs += time.Since(start).Milliseconds() }()
	if sc.Snap.WalkDeferred && src.Kind != "local" {
		return nil
	}
	switch src.Kind {
	case "local":
		return s.enumLocalDir(ctx, sc, src, src.LocalPath, nil, out)
	case "mount":
		return s.enumMount(ctx, sc, src, out)
	}
	return nil
}

// targetedOutOfScope 定向轮里本来源是否完全不在定向范围内
// （targetedLocalRoots 裁为空切片：没有任何 LimitPrefixes 落进
// 本来源、也没有前缀覆盖整源）。非定向轮恒 false。
func targetedOutOfScope(src Source, snap *Snapshot) bool {
	if snap == nil || !snap.Targeted {
		return false
	}
	roots := targetedLocalRoots(src, snap)
	return roots != nil && len(roots) == 0
}

// guardEmptySource 空来源保护判定（Python _watch_empty_source 的
// 尾部判定，scanner.py:2789）：本来源本轮 0 产出且库里该来源路径
// 下还有可见条目 → 视为来源不可用，记 failed root——扫描据此跳
// 过清理、整轮落 partial，避免把「读不到」当成「文件全删了」。
// 计数失败不影响扫描本身（Python 同口径：记日志放行）。
//
// 定向豁免（DV-88）：Python scanner.py:2871 是整轮豁免
// （check_empty = not prefixes，定向轮全来源不判定）；Go 侧取
// 精确判据——只豁免完全不在定向范围内的来源：它们本轮根本不
// 会被 walk（walkRels 为空），0 产出是必然，误判即生产 83 条
// drive-changes run 全 partial 的成因（2026-12-03 定案）。
//
// 定向范围内计数口径（2026-12-26）：定向轮（limit_prefixes 落进
// 本来源）只数限前缀覆盖的可见条目，不再拿整源条目数对比。
// 生产实证：drive-changes 对新出现的电影目录（如「复仇大计 (2026)」
// 「冷藏 (2026)」「功夫 (2026)」）先发定向轮、目录里视频文件尚
// 未可见时 0 产出，旧判据拿整源 438–8896 条记录对比，24 小时内
// 误报 7 条「来源不可用」partial；改为按前缀计数后，新空目录 0 对 0
// 不判定，前缀下原有条目却真消失（0 文件）仍会判定，保护不弱化。
func (s *Scanner) guardEmptySource(ctx context.Context, q pgxQuerier, lib *Library, snap *Snapshot, src Source, label string, stats *ScanStats) {
	if targetedOutOfScope(src, snap) {
		return
	}
	if prefixes, wholeSource := targetedSourcePrefixes(src, snap); !wholeSource {
		if len(prefixes) == 0 {
			return
		}
		var cnt int64
		for _, p := range prefixes {
			n, err := s.Store.CountVisibleUnder(ctx, q, lib.ID, p)
			if err != nil {
				slog.Warn("scan: 来源空产出判定计数失败", "library_id", lib.ID, "source", label, "err", err)
				return
			}
			cnt += n
		}
		if cnt > 0 {
			stats.AddFailedRoot(fmt.Sprintf("%s: 本轮列出 0 个文件，但定向范围内库里还有 %d 条记录——视为来源不可用，本轮跳过清理", label, cnt))
		}
		return
	}
	cnt, err := s.Store.CountVisibleUnder(ctx, q, lib.ID, SourcePathPrefix(src))
	if err != nil {
		slog.Warn("scan: 来源空产出判定计数失败", "library_id", lib.ID, "source", label, "err", err)
		return
	}
	if cnt > 0 {
		stats.AddFailedRoot(fmt.Sprintf("%s: 本轮列出 0 个文件，但库里该来源下还有 %d 条记录——视为来源不可用，本轮跳过清理", label, cnt))
	}
}

// targetedSourcePrefixes 返回定向轮里落在本来源内、需要按前缀计数的
// 来源级路径（带尾斜杠）。wholeSource=true 表示任一限前缀覆盖整源
//（或非定向轮），调用方按整源口径计数（与原行为一致）。
func targetedSourcePrefixes(src Source, snap *Snapshot) (prefixes []string, wholeSource bool) {
	prefix := SourcePathPrefix(src)
	if snap == nil || !snap.Targeted {
		return nil, true
	}
	for _, raw := range snap.LimitPrefixes {
		p := strings.TrimRight(strings.TrimSpace(raw), "/")
		if p == "" {
			continue
		}
		pSlash := p + "/"
		if pSlash == prefix || strings.HasPrefix(prefix, pSlash) {
			return nil, true
		}
		if strings.HasPrefix(p, prefix) {
			prefixes = append(prefixes, pSlash)
		}
	}
	return prefixes, false
}

// targetedRoots 定向扫描时本来源要走的根（存储路径前缀 → 本地/远端根）。
// 返回 nil 表示整源；返回空切片表示本源不在定向范围内。
func targetedLocalRoots(src Source, snap *Snapshot) []string {
	if snap == nil || !snap.Targeted {
		return nil
	}
	prefix := SourcePathPrefix(src)
	var roots []string
	matched := false
	for _, p := range snap.LimitPrefixes {
		if p == prefix || strings.HasPrefix(p, prefix) {
			matched = true
			rel := strings.Trim(strings.TrimPrefix(p, prefix), "/")
			if src.Kind == "local" {
				roots = append(roots, filepath.Join(src.LocalPath, filepath.FromSlash(rel)))
			} else {
				// 挂载来源：rel 是相对来源根的，必须拼回 SubPath
				// 才是挂载根相对路径——与主 walk 的 walkRel=sub 同
				// 口径。旧实现直接拿 rel 当 walk 根，ListDir 发出的
				// remote 丢了来源前缀（如 MoviePilot/剧集/动漫/），
				// rcd 对裸挂载必然 404，定向轮每轮挂一个新目录
				// （2026-12-02 生产 partial 实证）。
				sub := strings.Trim(src.SubPath, "/")
				switch {
				case sub == "":
					roots = append(roots, rel)
				case rel == "":
					roots = append(roots, sub)
				default:
					roots = append(roots, sub+"/"+rel)
				}
			}
		} else if strings.HasPrefix(prefix, p) {
			return nil // 定向前缀覆盖整源
		}
	}
	if !matched {
		return []string{}
	}
	return roots
}

// enumLocalDir _local_dir_files（本机目录与本机可读挂载共用）。
// mountID 非 nil 时按挂载来源记账（stored_path 仍是本机路径）。
func (s *Scanner) enumLocalDir(ctx context.Context, sc *ScanContext, src Source, root string, mountID *int64, out chan<- *ScanFile) error {
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		sc.Stats.AddFailedRoot(SourceLabel(src, nil) + ": 本机目录不存在或不可读")
		return nil
	}
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() {
				sc.Stats.AddFailedRoot(SourceLabel(src, nil) + ": 子目录不可读 " + p)
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if p != root && IsDiscSubtreeDir(d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		name := d.Name()
		ext := strings.ToLower(path.Ext(name))
		if !VideoExts[ext] {
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr == nil && IsTransferDirRel(filepath.ToSlash(rel)) {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		mtimeNS := fi.ModTime().UnixNano()
		sf := &ScanFile{
			Path: p, Name: name, Size: fi.Size(),
			LocalDir: filepath.Dir(p),
			MtimeNS:  &mtimeNS,
			MountID:  mountID, SourceRowID: src.RowID,
		}
		localTgt := PlayTarget{Value: p}
		sf.localTgt = &localTgt
		if ext == ".strm" {
			target, terr := LocalPlayTarget(p)
			if terr != nil {
				slog.Warn("scan: strm 目标解析失败", "path", p, "err", terr)
				return nil
			}
			sf.localTgt = &target
			sf.DriveFileID = DriveFileIDFromURL(target.Value)
			sf.Container = StrmContainer(target.Value)
			if sf.Container == "" {
				sf.Container = "strm"
			}
		}
		select {
		case out <- sf:
		case <-ctx.Done():
			return ctx.Err()
		}
		return nil
	})
}

// enumMount _mount_files（挂载来源枚举）。
func (s *Scanner) enumMount(ctx context.Context, sc *ScanContext, src Source, out chan<- *ScanFile) error {
	if src.Provider == nil {
		return nil
	}
	mountID := src.MountID
	sub := strings.Trim(src.SubPath, "/")
	// 本机可读挂载：走本地目录（stored_path = 本机路径）。
	if localDir := src.Provider.LocalRoot(); localDir != "" {
		root := localDir
		if sub != "" {
			root = filepath.Join(localDir, filepath.FromSlash(sub))
		}
		if roots := targetedLocalRoots(src, sc.Snap); roots != nil {
			for _, r := range roots {
				if err := s.enumLocalDir(ctx, sc, src, filepath.Join(localDir, filepath.FromSlash(strings.Trim(r, "/"))), &mountID, out); err != nil {
					return err
				}
			}
			return nil
		}
		return s.enumLocalDir(ctx, sc, src, root, &mountID, out)
	}
	// 远程挂载：walk 相对路径。
	walkRels := []string{sub}
	if roots := targetedLocalRoots(src, sc.Snap); roots != nil {
		walkRels = walkRels[:0]
		for _, r := range roots {
			walkRels = append(walkRels, strings.Trim(r, "/"))
		}
	}
	// 流式优先：发现文件即送消费端分批写库，不等整源枚举结束。
	// walk 期间把已列目录回填 ctx 目录缓存（OnList），prepare 的
	// 指纹/计数直接命中，同一目录一轮内不二次列举。
	if streamer, ok := src.Provider.(WalkStreamer); ok {
		if rp, isRC := src.Provider.(*RcloneProvider); isRC {
			rp.OnList = func(rel string, ents []MountEntry) {
				sc.CacheMountDir(mountID, rel, ents)
			}
			defer func() { rp.OnList = nil }()
		}
		for _, walkRel := range walkRels {
			err := streamer.WalkMediaStream(ctx, walkRel, func(e MountFile) error {
				if IsTransferDirRel(e.Rel) {
					return nil
				}
				sf := s.mountScanFile(ctx, src, mountID, e)
				select {
				case out <- sf:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
			if err != nil {
				return err
			}
		}
		return nil
	}
	for _, walkRel := range walkRels {
		entries, err := src.Provider.WalkMedia(walkRel)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if IsTransferDirRel(e.Rel) {
				continue
			}
			sf := s.mountScanFile(ctx, src, mountID, e)
			select {
			case out <- sf:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	return nil
}

// mountScanFile 由 walk 产出构造 ScanFile（流式/收集两路共用）。
func (s *Scanner) mountScanFile(ctx context.Context, src Source, mountID int64, e MountFile) *ScanFile {
	stored := MountPathStr(mountID, e.Rel)
	sf := &ScanFile{
		Path: stored, Name: e.Name, Size: e.Entry.Size,
		DirRel:      path.Dir(e.Rel),
		RemoteModTS: e.Entry.ModTS,
		MountID:     &mountID, Rel: e.Rel, SourceRowID: src.RowID,
		DriveFileID: e.Entry.FileID,
		ContentHash: e.Entry.ContentHash, HashAlgo: e.Entry.HashAlgo,
		ETag: e.Entry.ETag, Revision: e.Entry.Revision,
	}
	sf.prov = src.Provider
	if strings.ToLower(path.Ext(e.Name)) == ".strm" {
		sf.Container = s.remoteStrmContainer(ctx, src, e.Rel)
	}
	return sf
}

// remoteStrmContainer _remote_strm_container。
func (s *Scanner) remoteStrmContainer(ctx context.Context, src Source, rel string) string {
	target, err := src.Provider.ResolveFinal(rel)
	if err != nil {
		return "strm"
	}
	if c := StrmContainer(target.Value); c != "" {
		return c
	}
	return "strm"
}

// FullWalkDue _full_walk_due。
func (s *Scanner) FullWalkDue(ctx context.Context, libID int64, snap *Snapshot) (bool, error) {
	if !FullWalkLowFreqEnabled() || snap.Targeted || snap.ForceFull {
		return true, nil
	}
	raw, ok, err := s.Store.ConfigRead(ctx, s.Pool, fmt.Sprintf("scan_full_walk_last_at:%d", libID))
	if err != nil || !ok || strings.TrimSpace(raw) == "" {
		return true, nil
	}
	last, err := time.Parse(time.RFC3339, strings.TrimSpace(raw))
	if err != nil {
		var n int64
		if _, serr := fmt.Sscanf(strings.TrimSpace(raw), "%d", &n); serr == nil {
			last = time.Unix(n, 0)
		} else {
			return true, nil
		}
	}
	return time.Now().After(last.Add(FullWalkReconcileAfter())), nil
}

// NoteFullWalk _note_full_walk。
func (s *Scanner) NoteFullWalk(ctx context.Context, libID int64) {
	key := fmt.Sprintf("scan_full_walk_last_at:%d", libID)
	_ = s.Store.ConfigWrite(ctx, s.Pool, key, time.Now().UTC().Format(time.RFC3339), "")
}

// deriveScanOutcome 整轮终态推导（finish_scan 口径，L-049）：
// 只有「来源全部可用、清理未失败且未被非预期拦截」才算 success。
//
//   - 任一来源中途中止（FailedRoots 非空：批次写入/flush/walk/
//     尾批失败、来源不可用、列出 0 文件但库里有记录）→ partial。
//     定向/降频豁免对真实来源失败不成立（与 Python
//     _is_expected_skip 要求 failed_roots 为空一致）。
//   - 清理段失败（CleanupError 非空）→ partial。
//   - 清理被守卫拦截（RemovalSkipped）且非预期跳过 → partial
//     （旧行为保持：定向/降频＋无真实失败＋无守卫原因时不判）。
//
// 旧推导只有第三条：来源断了但清理没被拦截的轮次（如 run
// 1607 两来源中止）照样落 success、error 列为空，缺陷被状态
// 藏住；run 1608 的 partial 又纯粹来自清理守卫，与来源健康
// 脱钩——同一词表两套口径。partial 时返回原因摘要（写 run 与
// 库行的 error 列，admin 可见）：failed_roots 以「；」连接 →
// 清理失败 → 守卫原因 → Python 兜底文案，整体按字符截 500
// （emby_scan_runs.error 列宽口径）。
func deriveScanOutcome(stats *ScanStats, snap *Snapshot) (string, string) {
	sourceFailed := len(stats.FailedRoots) > 0
	expectedSkip := (snap.Targeted || stats.WalkDeferred) &&
		!sourceFailed && stats.RemovalGuard == ""
	partial := sourceFailed || stats.CleanupError != "" ||
		(stats.RemovalSkipped && !expectedSkip)
	if !partial {
		return "success", ""
	}
	var parts []string
	if sourceFailed {
		parts = append(parts, strings.Join(stats.FailedRoots, "；"))
	}
	if stats.CleanupError != "" {
		parts = append(parts, "清理失败："+stats.CleanupError)
	}
	if stats.RemovalGuard != "" {
		parts = append(parts, stats.RemovalGuard)
	}
	summary := strings.Join(parts, "；")
	if summary == "" {
		summary = "媒体库没有可用来源，本轮已跳过清理"
	}
	return "partial", truncStr(summary, 500)
}

// finishScan finish_scan：写状态 + 流水 + 条目数（同事务）。
func (s *Scanner) finishScan(ctx context.Context, lib *Library, snap *Snapshot, runID *int64, started time.Time, stats *ScanStats) error {
	stats.DurationMs = time.Since(started).Milliseconds()
	status, summary := deriveScanOutcome(stats, snap)
	stats.SetFinalOutcome(status, summary)
	var errText *string
	if summary != "" {
		errText = &summary
	}
	statsJSON := stats.Encode()
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// 定向轮的来源合并只进库行（Python _write_scan_state 口径，
	// _merge_targeted_sources docstring 明示流水不跟着合并）：
	// 合并后的 JSON 里没走的来源是上一轮旧条目（含旧错误文案），
	// 写进流水会让后续成功轮的 stats 也带着旧错误（DV-88 次要
	// 项，生产 run 1597 实证）。流水记本轮自己的 stats。
	runStatsJSON := statsJSON
	if snap.Targeted {
		statsJSON = mergeTargetedSources(lib.ScanStats, statsJSON)
	}
	if err := s.Store.WriteLibraryScanState(ctx, tx, lib.ID, status, &statsJSON, errText); err != nil {
		return err
	}
	if n, err := s.Store.CountVisible(ctx, tx, lib.ID); err == nil {
		_ = s.Store.SetLibraryItemCount(ctx, tx, lib.ID, int(n))
	}
	if runID != nil {
		dur := stats.DurationMs
		if err := s.Store.FinishScanRun(ctx, tx, *runID, status, &dur, &runStatsJSON, errText); err != nil {
			return err
		}
		_ = s.Store.PruneScanRuns(ctx, tx, lib.ID, s.Cfg.RunKeep)
	}
	// 列表去重缓存版本 bump（与状态/流水同事务原子）：本轮
	// 入库/清理/定向写入的条目立即失效旧列表，不等 TTL+SWR。
	// 虚拟库/dynamic 库也走 finishScan——bump 无害（版本串
	// 变化只触发重算），口径统一不分叉。
	if _, err := dedupcache.BumpTx(ctx, tx, []int64{lib.ID}, time.Now()); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// failScan fail_scan。
func (s *Scanner) failScan(ctx context.Context, libID int64, runID *int64, started time.Time, err error) {
	s.endScan(ctx, libID, runID, started, "failed", err)
}

// endScan 终态落库（failed / interrupted 共用）：写状态 + 流水。
// 落库走 detachedWriteCtx——任务 ctx 已被看门狗取消时，沿用它
// 写库第一步 Begin 就失败、终态永远落不了（run 1604 教训）。
func (s *Scanner) endScan(ctx context.Context, libID int64, runID *int64, started time.Time, status string, err error) {
	errText := fmt.Sprintf("%T: %v", err, err)
	wctx, cancel := detachedWriteCtx(ctx)
	defer cancel()
	tx, berr := s.Pool.Begin(wctx)
	if berr != nil {
		return
	}
	defer tx.Rollback(wctx)
	_ = s.Store.WriteLibraryScanState(wctx, tx, libID, status, nil, &errText)
	if runID != nil {
		dur := time.Since(started).Milliseconds()
		_ = s.Store.FinishScanRun(wctx, tx, *runID, status, &dur, nil, &errText)
		_ = s.Store.PruneScanRuns(wctx, tx, libID, s.Cfg.RunKeep)
	}
	// 失败/中断终态同样 bump：本轮可能已部分写入条目（批次
	// 落库在失败点之前），不 bump 则已入库条目要等 TTL+SWR
	// 才出现在列表。尽力口径与本函数其余写一致。
	_, _ = dedupcache.BumpTx(wctx, tx, []int64{libID}, time.Now())
	_ = tx.Commit(wctx)
}

// mergeTargetedSources _merge_targeted_sources 的移植：本轮某来源
// files=0 且 walk_ms=0 且无 error 且 kind != unavailable 时，用旧条目替换。
func mergeTargetedSources(oldJSON *string, newJSON string) string {
	if oldJSON == nil || strings.TrimSpace(*oldJSON) == "" {
		return newJSON
	}
	var oldStats, newStats map[string]any
	if json.Unmarshal([]byte(*oldJSON), &oldStats) != nil {
		return newJSON
	}
	if json.Unmarshal([]byte(newJSON), &newStats) != nil {
		return newJSON
	}
	oldSources, _ := oldStats["sources"].([]any)
	newSources, _ := newStats["sources"].([]any)
	if len(oldSources) == 0 || len(newSources) == 0 {
		return newJSON
	}
	oldByLabel := map[string]any{}
	for _, e := range oldSources {
		if m, ok := e.(map[string]any); ok {
			if label, _ := m["label"].(string); label != "" {
				oldByLabel[label] = m
			}
		}
	}
	merged := make([]any, 0, len(newSources))
	for _, e := range newSources {
		m, ok := e.(map[string]any)
		if !ok {
			merged = append(merged, e)
			continue
		}
		label, _ := m["label"].(string)
		files, _ := m["files"].(float64)
		walkMs, _ := m["walk_ms"].(float64)
		errText, _ := m["error"].(string)
		kind, _ := m["kind"].(string)
		if files == 0 && walkMs == 0 && errText == "" && kind != "unavailable" {
			if old, ok := oldByLabel[label]; ok {
				merged = append(merged, old)
				continue
			}
		}
		merged = append(merged, e)
	}
	newStats["sources"] = merged
	out, err := marshalSortedJSON(newStats)
	if err != nil {
		return newJSON
	}
	return out
}

// InterruptedResumePrefixes resume 用：读最近一条 interrupted 流水的
// resume_scope（state_json 优先、回退 stats）。
func (s *Scanner) InterruptedResumePrefixes(ctx context.Context, libID int64) ([]string, bool, error) {
	var statsJSON, stateJSON *string
	err := s.Pool.QueryRow(ctx, `SELECT stats, state_json FROM emby_scan_runs
		WHERE library_id=$1 AND status='interrupted' ORDER BY id DESC LIMIT 1`, libID).Scan(&statsJSON, &stateJSON)
	if err != nil {
		return nil, false, nil
	}
	for _, raw := range []*string{stateJSON, statsJSON} {
		if raw == nil || strings.TrimSpace(*raw) == "" {
			continue
		}
		var doc map[string]any
		if json.Unmarshal([]byte(*raw), &doc) != nil {
			continue
		}
		scope, _ := doc["resume_scope"].(map[string]any)
		if scope == nil {
			if t, _ := doc["targeted"].(bool); t {
				scope = doc
			}
		}
		if scope == nil {
			continue
		}
		if t, _ := scope["targeted"].(bool); !t {
			continue
		}
		var prefixes []string
		if arr, ok := scope["limit_prefixes"].([]any); ok {
			for _, x := range arr {
				if str, ok := x.(string); ok {
					prefixes = append(prefixes, str)
				}
			}
		}
		return prefixes, true, nil
	}
	return nil, false, nil
}

// scanTriggers SCAN_TRIGGERS 白名单（未知回落 manual）。
var scanTriggers = map[string]bool{
	"manual": true, "client": true, "node": true, "repair": true,
	"auto": true, "fs-event": true, "drive-changes": true, "chase-new": true,
	"strm-gen": true, "rescrape": true, "resume": true, "byos_binding": true,
}

// NormalizeTrigger trigger 归一化。
func NormalizeTrigger(trigger string) string {
	if scanTriggers[trigger] {
		return trigger
	}
	return "manual"
}

// progress 转发进度回调（未装配时零开销）。
func (s *Scanner) progress(libID int64, phase string, stats *ScanStats) {
	if s.OnProgress != nil {
		s.OnProgress(libID, phase, stats)
	}
}
