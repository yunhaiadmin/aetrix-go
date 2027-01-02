package enrich

// process.go 对应 enrich_worker 的 _process_item / _process_batch /
// _apply_write_phase / _split_batch_for_inherit / _maybe_flip_inherit_children /
// _enqueue_item_images_after_commit / _note_enrich_batch_feed。
// 并发形态按 Go 定版：组内串行 pre（共享 ScanContext）、组间与 post 计算
// 走有界 FanOut，写库段主 goroutine 串行短事务。

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/safego"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/dedupcache"
)

// mountIDOf 从 file_path 解析 mount://<id>/ 的挂载 id（无则 0）。
func mountIDOf(it *Item) int64 {
	fp := it.Str("file_path")
	if !strings.HasPrefix(fp, "mount://") {
		return 0
	}
	rest := strings.TrimPrefix(fp, "mount://")
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		rest = rest[:i]
	}
	n, _ := strconv.ParseInt(rest, 10, 64)
	return n
}

// ProcessItem 处理一条已认领条目（单条路径）。返回处置结果字符串。
func (e *Env) ProcessItem(ctx context.Context, snap *Item, queue string) string {
	sc := NewScanContext()
	sf := e.ScanfileFromItem(ctx, snap)
	inherit := e.InheritParentInfo(ctx, snap)
	fc := e.FolderTitleCandidate(ctx, snap)
	f, tc := e.FetchPre(ctx, snap, sc, sf, inherit, fc)
	if tc != nil {
		f = e.FetchPost(ctx, snap, f, tc, nil)
	}
	outcome := e.disposeFetched(ctx, snap, f, queue)
	e.bumpDedupVersions(ctx, []*Item{snap}, []string{outcome})
	return outcome
}

// disposeFetched 对已算完的 fetched 做失败处置或写库（批/单共用）。
func (e *Env) disposeFetched(ctx context.Context, snap *Item, f *Fetched, queue string) string {
	token := snap.Str("enrich_claim_token")
	attempts := int(snap.Int("enrich_attempts"))
	if !f.OK {
		if f.DoubanBanned {
			return e.RequeueForDoubanBan(ctx, snap.ID(), token)
		}
		if f.Error == errMountUnavailable.Error() {
			return e.RequeueMountUnavailable(ctx, snap.ID(), token)
		}
		errText := f.Error
		if errText == "" {
			errText = "fetch failed"
		}
		return e.MarkFailed(ctx, snap.ID(), attempts, token, errText)
	}
	outcome, parentNewly, fresh := e.writePhase(ctx, snap, f, queue)
	if fresh != nil {
		e.EnqueueItemImages(ctx, fresh)
	}
	if parentNewly != 0 {
		e.MaybeFlipInheritChildren(ctx, parentNewly)
	}
	return outcome
}

func outcomeOf(it *Item) string {
	switch it.Str("enrich_status") {
	case "done":
		return "done"
	case "failed":
		return "failed"
	default:
		return "retry"
	}
}

// detailsFetcher 按条目所在库语言构造 TMDB details 拉取函数（两段式用）。
func (e *Env) detailsFetcher(ctx context.Context, it *Item) func(string, string) (map[string]any, error) {
	lang := e.itemLibLang(ctx, it).MetaLang
	return func(id, kind string) (map[string]any, error) {
		if lang != "" {
			return e.TMDB.Details(ctx, id, kind, lang)
		}
		return e.TMDB.Details(ctx, id, kind)
	}
}

// writePhase 写库段分发（对应 _apply_write_phase + _enrich_apply_two_stage）。
// 返回 (处置结果, 父级新获 tmdb 的 series id, 写后条目)。
func (e *Env) writePhase(ctx context.Context, snap *Item, f *Fetched, queue string) (string, int64, *Item) {
	token := snap.Str("enrich_claim_token")
	attempts := int(snap.Int("enrich_attempts"))
	fail := func(err error) (string, int64, *Item) {
		return e.MarkFailed(ctx, snap.ID(), attempts, token, err.Error()), 0, nil
	}
	if queue != "" && queue != "identify" && queue != "fill" {
		return fail(fmt.Errorf("unknown enrich queue: %q", queue))
	}
	doIdentify, doFill := IdentifyEnabled(), FillEnabled()
	if queue != "" {
		doIdentify = queue == "identify"
		doFill = queue == "fill"
	}
	if !doIdentify && !doFill {
		return e.writeClassic(ctx, snap, f, fail)
	}

	// 两段式：先读一次当前状态定 bound / had_tmdb（strip 口径）
	head, err := LoadItem(ctx, e.Pool, snap.ID())
	if err != nil || head == nil {
		return "skip", 0, nil
	}
	if !e.ClaimStillOurs(ctx, e.Pool, snap.ID(), token) {
		e.Log.Info("enrich 写库跳过（认领已失效）", "id", snap.ID())
		return "skip", 0, nil
	}
	hadTmdb := strings.TrimSpace(head.Str("tmdb_id")) != ""
	bound := head.IsBoundRow()

	if doIdentify {
		res, segFailed := e.segIdentify(ctx, snap, f)
		if segFailed {
			// 识别段异常：回落现行写库（不改变失败语义）
			return e.writeClassic(ctx, snap, f, fail)
		}
		if res != nil {
			bound = true
		}
		if !bound && !doFill {
			return e.writeClassic(ctx, snap, f, fail)
		}
	}
	if doFill {
		if !bound {
			return e.writeClassic(ctx, snap, f, fail)
		}
		return e.writeFill(ctx, snap, f, hadTmdb)
	}
	// 识别段开、补资料段关：身份已落库，回 pending 等刮削队列认领
	tx, err := e.Pool.Begin(ctx)
	if err != nil {
		return fail(err)
	}
	defer tx.Rollback(ctx)
	fresh, err := LoadItem(ctx, tx, snap.ID())
	if err != nil || fresh == nil {
		return "skip", 0, nil
	}
	fresh.Set("enrich_status", "pending")
	fresh.Set("enrich_next_retry_at",
		time.Now().Add(time.Duration(UnfilledRetrySec())*time.Second))
	fresh.Set("enrich_claimed_at", nil)
	fresh.Set("enrich_claim_token", nil)
	if err := SaveItem(ctx, tx, fresh); err != nil {
		return fail(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fail(err)
	}
	return "retry", 0, fresh
}

// writeClassic 经典单事务写库（_enrich_apply）。
func (e *Env) writeClassic(ctx context.Context, snap *Item, f *Fetched,
	fail func(error) (string, int64, *Item)) (string, int64, *Item) {
	tx, err := e.Pool.Begin(ctx)
	if err != nil {
		return fail(err)
	}
	defer tx.Rollback(ctx)
	fresh, err := LoadItem(ctx, tx, snap.ID())
	if err != nil || fresh == nil {
		return "skip", 0, nil
	}
	if !e.ClaimStillOurs(ctx, tx, snap.ID(), snap.Str("enrich_claim_token")) {
		e.Log.Info("enrich 写库跳过（认领已失效）", "id", snap.ID())
		return "skip", 0, nil
	}
	parentNewly, aerr := e.EnrichApply(ctx, tx, fresh, f)
	if aerr != nil {
		return fail(aerr)
	}
	if err := SaveItem(ctx, tx, fresh); err != nil {
		return fail(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fail(err)
	}
	return outcomeOf(fresh), parentNewly, fresh
}

// segIdentify 识别段（独立事务提交；空白绑定否决回滚整段）。
// 返回 (binding, 是否异常回落)。
func (e *Env) segIdentify(ctx context.Context, snap *Item, f *Fetched) (res *Binding, failed bool) {
	defer func() {
		if recover() != nil {
			res, failed = nil, true
		}
	}()
	tx, err := e.Pool.Begin(ctx)
	if err != nil {
		return nil, true
	}
	defer tx.Rollback(ctx)
	fresh, err := LoadItem(ctx, tx, snap.ID())
	if err != nil || fresh == nil {
		return nil, true
	}
	b := e.ApplyIdentity(ctx, tx, fresh, f, e.detailsFetcher(ctx, fresh))
	if b != nil && strings.TrimSpace(b.TMDBID) == "" &&
		strings.TrimSpace(b.ImdbID) == "" && strings.TrimSpace(b.DoubanID) == "" {
		// 空白绑定不是绑定：回滚该段记录，身份仍算未定
		return nil, false
	}
	if err := SaveItem(ctx, tx, fresh); err != nil {
		return nil, true
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, true
	}
	return b, false
}

// writeFill 补资料段（身份升级 + apply_fill 独立事务；失败只回 pending）。
func (e *Env) writeFill(ctx context.Context, snap *Item, f *Fetched, hadTmdb bool) (string, int64, *Item) {
	// 身份升级（imdb-only 盲区）：无 tmdb 且本轮带 TMDB 候选时先跑识别段
	head, err := LoadItem(ctx, e.Pool, snap.ID())
	if err == nil && head != nil && strings.TrimSpace(head.Str("tmdb_id")) == "" {
		hitID := ""
		if f.TMDBHit != nil {
			hitID = idStr(f.TMDBHit["id"])
		}
		if strings.TrimSpace(f.TMDBID) != "" || strings.TrimSpace(hitID) != "" {
			func() {
				defer func() { _ = recover() }()
				tx, err := e.Pool.Begin(ctx)
				if err != nil {
					return
				}
				defer tx.Rollback(ctx)
				fresh, err := LoadItem(ctx, tx, snap.ID())
				if err != nil || fresh == nil {
					return
				}
				e.ApplyIdentity(ctx, tx, fresh, f, e.detailsFetcher(ctx, fresh))
				if err := SaveItem(ctx, tx, fresh); err == nil {
					_ = tx.Commit(ctx)
				}
			}()
		}
	}

	failed := false
	var fresh *Item
	func() {
		defer func() {
			if recover() != nil {
				failed = true
			}
		}()
		tx, err := e.Pool.Begin(ctx)
		if err != nil {
			failed = true
			return
		}
		defer tx.Rollback(ctx)
		fr, err := LoadItem(ctx, tx, snap.ID())
		if err != nil || fr == nil {
			failed = true
			return
		}
		e.ApplyFill(ctx, tx, fr, f, e.detailsFetcher(ctx, fr))
		// 修复请求消费：图已落上才清标记
		if fr.RepairRequested() && (fr.PosterPath() != "" || fr.PrimaryImageURL() != "") {
			fr.Set("repair_requested_at", nil)
		}
		fr.Set("enrich_status", "done")
		ClearBlankIdentity(fr)
		fr.Set("enrich_attempts", int64(0))
		fr.Set("enrich_last_error", nil)
		fr.Set("enrich_next_retry_at", nil)
		if fr.TimePtr("last_scraped_at") == nil {
			fr.Set("last_scraped_at", time.Now())
		}
		fr.Set("enrich_claimed_at", nil)
		fr.Set("enrich_claim_token", nil)
		fr.Set("enrich_priority", int64(0))
		e.MaybeQueueProbe(fr)
		if err := SaveItem(ctx, tx, fr); err != nil {
			failed = true
			return
		}
		if err := tx.Commit(ctx); err != nil {
			failed = true
			return
		}
		fresh = fr
	}()
	if failed {
		// 补资料失败：身份已落库，只把本条打回 pending 重试补资料
		e.Log.Warn("enrich 补资料段失败，本条回 pending", "id", snap.ID())
		tx, err := e.Pool.Begin(ctx)
		if err == nil {
			defer tx.Rollback(ctx)
			if fr, err := LoadItem(ctx, tx, snap.ID()); err == nil && fr != nil {
				fr.Set("enrich_status", "pending")
				fr.Set("enrich_next_retry_at",
					time.Now().Add(time.Duration(UnfilledRetrySec())*time.Second))
				fr.Set("enrich_claimed_at", nil)
				fr.Set("enrich_claim_token", nil)
				_ = SaveItem(ctx, tx, fr)
				_ = tx.Commit(ctx)
			}
		}
		return "retry", 0, nil
	}
	var parentNewly int64
	if fresh != nil && fresh.Str("item_type") == "series" &&
		strings.TrimSpace(fresh.Str("tmdb_id")) != "" && !hadTmdb {
		parentNewly = fresh.ID()
	}
	return "done", parentNewly, fresh
}

// ---------- 批量路径 ----------

// SplitBatchForInherit 对应 _split_batch_for_inherit。
func SplitBatchForInherit(batch []*Item) [][]*Item {
	if !envx.FlagZeroOnly(os.Getenv("ENRICH_EPISODE_INHERIT_PARENT"), true) || len(batch) == 0 {
		return [][]*Item{batch}
	}
	var heads, eps []*Item
	for _, it := range batch {
		if it.Str("item_type") == "episode" {
			eps = append(eps, it)
		} else {
			heads = append(heads, it)
		}
	}
	if len(eps) == 0 || len(heads) == 0 {
		return [][]*Item{batch}
	}
	return [][]*Item{heads, eps}
}

// ProcessBatch 批量处理（同批父子分段、组并发 pre、TMDB 批量、并发 post、
// 串行写库）。返回与 batch 等长的处置结果。
func (e *Env) ProcessBatch(ctx context.Context, batch []*Item, queue string) []string {
	outcomes := make([]string, len(batch))
	index := make(map[int64]int, len(batch))
	for i, it := range batch {
		index[it.ID()] = i
	}
	ioWorkers := e.Tuning.Workers(ctx)
	if ioWorkers < 1 {
		ioWorkers = 1
	}
	for _, seg := range SplitBatchForInherit(batch) {
		e.processSegment(ctx, seg, queue, ioWorkers, index, outcomes)
	}
	e.NoteEnrichBatchFeed(ctx, batch, outcomes)
	e.bumpDedupVersions(ctx, batch, outcomes)
	return outcomes
}

// processedLibs 本批确有处置结果（非空、非 skip）的条目所属库
// （去重、首现序）。skip=认领失效未写库；空=未处理到；
// done/retry/failed 都已写库（身份/排序字段可能已变）。
func processedLibs(batch []*Item, outcomes []string) []int64 {
	seen := map[int64]bool{}
	var libs []int64
	for i, it := range batch {
		if i >= len(outcomes) || outcomes[i] == "" || outcomes[i] == "skip" {
			continue
		}
		lib := it.Int("library_id")
		if lib != 0 && !seen[lib] {
			seen[lib] = true
			libs = append(libs, lib)
		}
	}
	return libs
}

// bumpDedupVersions 刮削批后 bump 列表去重缓存版本（30 秒
// 进程内防抖，Python force=False 口径）：身份绑定改变货架
// 可见性、fill 改名/评分影响排序，不 bump 则新绑定条目要等
// TTL+SWR 才出现在列表。空批/全 skip 不 bump。失败只记日志
// ——缓存失效是优化面，不许拖垮刮削主链路（TTL 兜底仍在）。
func (e *Env) bumpDedupVersions(ctx context.Context, batch []*Item, outcomes []string) {
	libs := processedLibs(batch, outcomes)
	if len(libs) == 0 || e.Pool == nil {
		return
	}
	if _, err := dedupcache.BumpDebounced(ctx, e.Pool, libs, time.Now()); err != nil {
		e.Log.Warn("enrich 批后 bump 列表缓存版本失败（TTL 兜底）", "libs", libs, "err", err)
	}
}

func (e *Env) processSegment(ctx context.Context, seg []*Item, queue string,
	ioWorkers int, index map[int64]int, outcomes []string) {
	// Phase 1：按组（series_id||id）分组，组间并发、组内串行 pre
	type preRec struct {
		it *Item
		f  *Fetched
		tc *tmdbCtx
	}
	groups := map[int64][]*Item{}
	var gkeys []int64
	for _, it := range seg {
		gk := it.Int("series_id")
		if gk == 0 {
			gk = it.ID()
		}
		if _, ok := groups[gk]; !ok {
			gkeys = append(gkeys, gk)
		}
		groups[gk] = append(groups[gk], it)
	}
	pres := make(map[int64]*preRec, len(seg))
	var mu sync.Mutex
	tasks := make([]func(ctx context.Context) error, 0, len(gkeys))
	for _, gk := range gkeys {
		members := groups[gk]
		tasks = append(tasks, func(ctx context.Context) error {
			sc := NewScanContext()
			for _, it := range members {
				if ctx.Err() != nil {
					return nil
				}
				sf := e.ScanfileFromItem(ctx, it)
				inherit := e.InheritParentInfo(ctx, it)
				fc := e.FolderTitleCandidate(ctx, it)
				f, tc := e.FetchPre(ctx, it, sc, sf, inherit, fc)
				mu.Lock()
				pres[it.ID()] = &preRec{it: it, f: f, tc: tc}
				mu.Unlock()
			}
			return nil
		})
	}
	_ = workers.FanOut(ctx, ioWorkers, tasks)

	// Phase 2：TMDB 批量（开关开且计划 >1）
	var outs map[string]*batchOut
	if e.Tuning.TMDBBatch(ctx) {
		plans := map[string]*tmdbPlan{}
		var keys []string
		for _, it := range seg {
			rec := pres[it.ID()]
			if rec != nil && rec.tc != nil && rec.tc.Plan != nil {
				k := strconv.FormatInt(it.ID(), 10)
				plans[k] = rec.tc.Plan
				keys = append(keys, k)
			}
		}
		if len(plans) > 1 {
			outs = e.RunTMDBBatch(ctx, plans, keys)
		}
	}

	// Phase 3a：并发算 post；3b：串行处置（批内原序）
	fetched := make(map[int64]*Fetched, len(seg))
	postTasks := make([]func(ctx context.Context) error, 0, len(seg))
	for _, it := range seg {
		rec := pres[it.ID()]
		if rec == nil {
			continue
		}
		it, rec := it, rec
		postTasks = append(postTasks, func(ctx context.Context) error {
			f := rec.f
			if rec.tc != nil {
				var bo *batchOut
				if outs != nil {
					bo = outs[strconv.FormatInt(it.ID(), 10)]
				}
				f = e.FetchPost(ctx, it, rec.f, rec.tc, bo)
			}
			mu.Lock()
			fetched[it.ID()] = f
			mu.Unlock()
			return nil
		})
	}
	_ = workers.FanOut(ctx, ioWorkers, postTasks)
	for _, it := range seg {
		f := fetched[it.ID()]
		if f == nil {
			continue
		}
		outcomes[index[it.ID()]] = e.disposeFetched(ctx, it, f, queue)
	}
}

// ---------- 图文解耦（D-S2-11） ----------

// 图片队列对应 Python image_queue（进程内队列 + 工作线程）：固定 4 个
// worker 消费有界缓冲 channel；队列满时 EnqueueItemImages 阻塞等空位
// （背压，入队方 ctx 取消或队列停止则降级丢弃并记日志），不再为满队列
// 派生无界 goroutine（旧实现满队列时 go func(){ imgQ <- id }() 会随积压
// 无限起 goroutine）。
const (
	imageQueueSize         = 1024
	imageQueueWorkers      = 4
	imageQueueDrainTimeout = 30 * time.Second
	imageQueueStopTimeout  = 5 * time.Second
)

// ensureImageQueue 返回当前代队列与其生命周期 ctx。Stop 后
// imgStarted 复位，下一次调用重建新一代（新 channel/ctx/worker），
// Runner panic 重启或 RunOnce 二次调用后封面入队可恢复。
func (e *Env) ensureImageQueue() (chan int64, context.Context) {
	e.imgMu.Lock()
	if e.imgStarted {
		q, qctx := e.imgQ, e.imgQCtx
		e.imgMu.Unlock()
		return q, qctx
	}
	e.imgStarted = true
	q := make(chan int64, imageQueueSize)
	e.imgQ = q
	ctx, cancel := context.WithCancel(context.Background())
	e.imgQCtx, e.imgQCancel = ctx, cancel
	e.imgWorkerWg.Add(imageQueueWorkers)
	e.imgMu.Unlock()
	for i := 0; i < imageQueueWorkers; i++ {
		safego.Go(e.Log, "enrich-image-queue", func() {
			defer e.imgWorkerWg.Done()
			e.imageQueueWorker(ctx, q)
		})
	}
	return q, ctx
}

// imageQueueWorker 接收队列生命周期 ctx：取消（或 channel 关闭）时把
// 已排队未处理的任务计数归还后安全退出，避免 WaitGroup 悬空。
func (e *Env) imageQueueWorker(ctx context.Context, q chan int64) {
	for {
		select {
		case <-ctx.Done():
			for {
				select {
				case <-q:
					e.imgWg.Done()
				default:
					return
				}
			}
		case id, ok := <-q:
			if !ok {
				return
			}
			if ctx.Err() != nil {
				e.imgWg.Done()
				continue
			}
			safego.Run(e.Log, "enrich-image-item", func() {
				defer e.imgWg.Done()
				e.processItemImage(ctx, id)
			})
		}
	}
}

func (e *Env) processItemImage(parent context.Context, id int64) {
	defer func() { _ = recover() }()
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()
	it, err := LoadItem(ctx, e.Pool, id)
	if err != nil || it == nil {
		return
	}
	changed := false
	if it.PrimaryImageURL() != "" && it.PosterPath() == "" {
		if local := Localize(ctx, it.PrimaryImageURL(), true, 1); local != "" {
			it.Set("poster_path", local)
			changed = true
		}
	}
	if it.Str("backdrop_image_url") != "" && it.Str("backdrop_path") == "" {
		if local := Localize(ctx, it.Str("backdrop_image_url"), true, 1); local != "" {
			it.Set("backdrop_path", local)
			changed = true
		}
	}
	if changed {
		_ = SaveItem(ctx, e.Pool, it)
	}
}

// EnqueueItemImages 对应 _enqueue_item_images_after_commit：写库提交后
// 把封面下载交给图片队列后台落盘（失败不影响刮削结果）。
// 队列满时阻塞等待空位（背压）；入队方 ctx 取消或队列已停止则放弃
// 本次派发（有界降级并记日志），不派生无界 goroutine。
func (e *Env) EnqueueItemImages(ctx context.Context, fresh *Item) {
	if fresh == nil || !LocalizeEnabled() {
		return
	}
	needPoster := fresh.PrimaryImageURL() != "" && fresh.PosterPath() == ""
	needBackdrop := fresh.Str("backdrop_image_url") != "" && fresh.Str("backdrop_path") == ""
	if !needPoster && !needBackdrop {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	q, qctx := e.ensureImageQueue()
	if qctx.Err() != nil {
		e.Log.Warn("enrich 图片队列已停止，丢弃本次入队", "id", fresh.ID())
		return
	}
	e.imgWg.Add(1)
	select {
	case q <- fresh.ID():
	case <-ctx.Done():
		e.imgWg.Done()
		e.Log.Warn("enrich 图片队列背压等待被取消，丢弃本次入队",
			"id", fresh.ID(), "err", ctx.Err())
	case <-qctx.Done():
		e.imgWg.Done()
		e.Log.Warn("enrich 图片队列已停止，丢弃本次入队", "id", fresh.ID())
	}
}

// DrainImageQueue 等图片队列排空（ONCE 模式收尾用；常驻模式下队列持续
// 消费、不排空）。最多等待 timeout（<=0 用默认 30 秒），超时记日志并
// 返回 false，不阻塞收尾。
func (e *Env) DrainImageQueue(timeout time.Duration) bool {
	if timeout <= 0 {
		timeout = imageQueueDrainTimeout
	}
	done := make(chan struct{})
	safego.Go(nil, "enrich-image-drain", func() {
		e.imgWg.Wait()
		close(done)
	})
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		e.Log.Warn("enrich 图片队列排空超时，放弃等待剩余任务",
			"timeout", timeout.String())
		return false
	}
}

// StopImageQueue 停止图片队列：取消生命周期 ctx，唤醒被背压阻塞的
// 入队方，worker 归还未处理任务计数后退出；最多等 imageQueueStopTimeout。
func (e *Env) StopImageQueue() {
	e.imgMu.Lock()
	cancel := e.imgQCancel
	// 复位启动状态：本代停止后允许 ensureImageQueue 重建新一代；
	// 在途入队持有旧代 q/qctx，靠 qctx.Done 降级丢弃，不串代。
	e.imgStarted = false
	e.imgQCancel = nil
	e.imgMu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	done := make(chan struct{})
	safego.Go(nil, "enrich-image-stop", func() {
		e.imgWorkerWg.Wait()
		close(done)
	})
	timer := time.NewTimer(imageQueueStopTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		e.Log.Warn("enrich 图片队列 worker 退出超时")
	}
}

// ---------- 纯继承联动 ----------

// episodeLacksOwnData 对应 _episode_lacks_own_data。
func episodeLacksOwnData(it, parent *Item) bool {
	if strings.TrimSpace(it.Str("overview")) != "" {
		return false
	}
	if it.PosterPath() != parent.PosterPath() ||
		it.PrimaryImageURL() != parent.PrimaryImageURL() {
		return false
	}
	return true
}

// MaybeFlipInheritChildren 对应 _maybe_flip_inherit_children（commit 后执行）。
func (e *Env) MaybeFlipInheritChildren(ctx context.Context, parentID int64) {
	defer func() { _ = recover() }()
	parent, err := LoadItem(ctx, e.Pool, parentID)
	if err != nil || parent == nil || strings.TrimSpace(parent.Str("tmdb_id")) == "" {
		return
	}
	rows, err := e.Pool.Query(ctx, `
		SELECT id FROM emby_items
		WHERE item_type='episode' AND enrich_status='done'
		  AND metadata_source='inherit'
		  AND metadata_locked IS NOT TRUE AND manual_unbound IS NOT TRUE
		  AND merged_into_id IS NULL AND deleted_at IS NULL
		  AND (series_id=$1 OR parent_id=$1)`, parentID)
	if err != nil {
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	flipped := 0
	for _, id := range ids {
		it, err := LoadItem(ctx, e.Pool, id)
		if err != nil || it == nil {
			continue
		}
		if !episodeLacksOwnData(it, parent) {
			continue
		}
		if it.PosterPath() == parent.PosterPath() && parent.PosterPath() != "" {
			it.Set("poster_path", nil)
		}
		if it.PrimaryImageURL() == parent.PrimaryImageURL() && parent.PrimaryImageURL() != "" {
			it.Set("primary_image_url", nil)
		}
		if it.Str("backdrop_path") == parent.Str("backdrop_path") && parent.Str("backdrop_path") != "" {
			it.Set("backdrop_path", nil)
		}
		if it.Str("backdrop_image_url") == parent.Str("backdrop_image_url") && parent.Str("backdrop_image_url") != "" {
			it.Set("backdrop_image_url", nil)
		}
		it.Set("enrich_status", "pending")
		it.Set("enrich_attempts", int64(0))
		it.Set("enrich_next_retry_at", nil)
		it.Set("enrich_claimed_at", nil)
		it.Set("enrich_claim_token", nil)
		it.Set("enrich_priority", int64(50))
		if err := SaveItem(ctx, e.Pool, it); err == nil {
			flipped++
		}
	}
	if flipped > 0 {
		// Python 侧另有 enrich_flip_monitor 告警（PG 事件），Go 侧日志等价（D-S2-9 挂账）。
		e.Log.Info("enrich 父级新获 tmdb，纯继承子集翻回重刮", "parent_id", parentID, "flipped", flipped)
	}
}

// ---------- 批 feed 埋点 ----------

var (
	feedMu     sync.Mutex
	feedLastAt time.Time
)

// NoteEnrichBatchFeed 对应 _note_enrich_batch_feed（panel_feed.note_feed）。
func (e *Env) NoteEnrichBatchFeed(ctx context.Context, batch []*Item, outcomes []string) {
	defer func() { _ = recover() }()
	doneCount := 0
	var first *Item
	for i, oc := range outcomes {
		if oc == "done" {
			doneCount++
			if first == nil {
				first = batch[i]
			}
		}
	}
	if doneCount == 0 || first == nil {
		return
	}
	feedMu.Lock()
	if time.Since(feedLastAt) < 10*time.Minute {
		feedMu.Unlock()
		return
	}
	feedLastAt = time.Now()
	feedMu.Unlock()
	text := fmt.Sprintf("刮削更新 · 《%s》资料已补全", first.Str("name"))
	if doneCount > 1 {
		text = fmt.Sprintf("刮削更新 · 《%s》等 %d 部资料已补全", first.Str("name"), doneCount)
	}
	var libName *string
	var realmID *int64
	if lid := first.Int("library_id"); lid != 0 {
		var name string
		var rid *int64
		if err := e.Pool.QueryRow(ctx,
			`SELECT COALESCE(name,''), realm_id FROM emby_libraries WHERE id=$1`,
			lid).Scan(&name, &rid); err == nil {
			if name != "" {
				libName = &name
			}
			realmID = rid
		}
	}
	if r := []rune(text); len(r) > 300 {
		text = string(r[:300])
	}
	_, _ = e.Pool.Exec(ctx, `
		INSERT INTO panel_activity (text, event_type, library, realm_id, created_at)
		VALUES ($1, 'enrich', $2, $3, $4)`, text, libName, realmID, time.Now())
}

var _ = pgx.ErrNoRows
