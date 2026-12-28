package enrich

// apply.go 对应 enrich_worker._enrich_apply（经典写库）与终态判定链、
// _parent_should_wait、_clear_blank_identity、_maybe_queue_probe、
// altmeta.apply。写库阶段在单条短事务内调用：只落字段、不做网络 IO
// （SetImage 的 localize 只认已预热本地文件，allow_download=False）。

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/metasources"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

// ClearBlankIdentity 对应 _clear_blank_identity：tmdb_id/imdb_id 纯空白清 NULL。
func ClearBlankIdentity(it *Item) {
	for _, col := range []string{"tmdb_id", "imdb_id"} {
		if s, ok := it.Get(col).(string); ok && strings.TrimSpace(s) == "" {
			it.Set(col, nil)
		}
	}
}

// NeedsProbe 对应 scanner.needs_probe(item, item.file_path, item.size) 在
// enrich 调用点的等价形态（size 恒等于 item.size）：
// 已探终态（degraded/probed_no_duration 且探过）不再重探；无时长或从未探过要探。
func NeedsProbe(it *Item) bool {
	st := it.Str("probe_status")
	probed := it.TimePtr("last_probed_at") != nil
	if (st == "degraded" || st == "probed_no_duration") && probed {
		return false
	}
	if it.Int("duration_ticks") == 0 || !probed {
		return true
	}
	return false
}

// MaybeQueueProbe 对应 _maybe_queue_probe：需要探测且未在队列中时排队。
// 无 file_path 不排队：series/season 与占位行不在探测形态内
// （ClaimRows shape 要求有路径），排进去只会被 Triage 扫成
// skipped、下一轮 enrich 再排回 pending 乒乓（2026-12-12 生产
// 2 条 series pending 残留）。文件后链接时 NeedsProbe 仍真、
// 状态非 pending，下一次 enrich 照常排队。
func (e *Env) MaybeQueueProbe(it *Item) {
	defer func() { _ = recover() }()
	if it.Str("file_path") == "" {
		return
	}
	if !NeedsProbe(it) {
		return
	}
	st := it.Str("probe_status")
	if st == "pending" || st == "probing" {
		return
	}
	it.Set("probe_status", "pending")
	if p := it.Int("probe_priority"); p < 100 {
		it.Set("probe_priority", int64(100))
	}
	it.Set("probe_attempts", int64(0))
	it.Set("probe_next_retry_at", nil)
}

// ParentShouldWait 对应 _parent_should_wait：单集等父级（计次＋指数退避）。
func (e *Env) ParentShouldWait(ctx context.Context, q Querier, it *Item) bool {
	noFalseNone := envx.FlagZeroOnly(os.Getenv("ENRICH_PARENT_WAIT_NO_FALSE_NONE"), true)
	parentStatus := ""
	parentMerged := false
	if sid := it.Int("series_id"); sid != 0 {
		if p, err := LoadItem(ctx, q, sid); err == nil && p != nil {
			parentStatus = p.Str("enrich_status")
			parentMerged = p.Int("merged_into_id") != 0
		}
	}
	if parentMerged || (parentStatus != "pending" && parentStatus != "enriching") {
		delete(e.parentWaits, it.ID())
		return false
	}
	waits := e.parentWaits[it.ID()] + 1
	if !noFalseNone && waits > 20 {
		delete(e.parentWaits, it.ID())
		e.Log.Warn("enrich 单集等待父级超限转 none", "id", it.ID(), "waits", waits)
		return false
	}
	e.parentWaits[it.ID()] = waits
	if len(e.parentWaits) > 20000 {
		e.parentWaits = map[int64]int{}
	}
	shift := waits - 1
	if shift > 16 {
		shift = 16
	}
	backoff := 300 * (1 << uint(shift))
	if backoff > 7200 {
		backoff = 7200
	}
	it.Set("enrich_status", "pending")
	it.Set("enrich_next_retry_at", time.Now().Add(time.Duration(backoff)*time.Second))
	it.Set("enrich_claimed_at", nil)
	it.Set("enrich_claim_token", nil)
	if !noFalseNone {
		it.Set("enrich_priority", int64(0))
	}
	return true
}

// FieldCompletenessMissing 对应 _field_completeness_missing（固定顺序）。
func (e *Env) FieldCompletenessMissing(ctx context.Context, q Querier, it *Item) []string {
	var missing []string
	if strings.TrimSpace(it.Str("name")) == "" {
		missing = append(missing, "title")
	}
	if it.IntPtr("production_year") == nil {
		missing = append(missing, "year")
	}
	if it.PosterPath() == "" && it.PrimaryImageURL() == "" {
		missing = append(missing, "poster")
	}
	if strings.TrimSpace(it.Str("overview")) == "" {
		missing = append(missing, "overview")
	}
	if strings.TrimSpace(it.Str("genres")) == "" {
		missing = append(missing, "genres")
	}
	has, err := HasPeopleRows(ctx, q, it.ID())
	if err != nil || !has {
		missing = append(missing, "cast")
	}
	return missing
}

// ApplyAltHit 对应 altmeta.apply（豆瓣/Bangumi 轻量命中落库）。
func (e *Env) ApplyAltHit(ctx context.Context, it *Item, hit *AltHit, source string) {
	if strings.TrimSpace(it.Str("tmdb_id")) == "" {
		it.Set("tmdb_id", nil)
	}
	if hit.Title != "" && strings.TrimSpace(it.Str("overview")) == "" &&
		it.PosterPath() == "" && it.PrimaryImageURL() == "" {
		if n := tmdb.CleanTitle(hit.Title); n != "" {
			it.SetName(n)
		}
	}
	if y := yearFromAny(hit.Year); y != nil && it.IntPtr("production_year") == nil {
		it.SetYear(*y)
	}
	if hit.Image != "" && it.PosterPath() == "" && it.PrimaryImageURL() == "" {
		SetImage(ctx, it, "Primary", hit.Image)
	}
	if it.TimePtr("last_scraped_at") == nil {
		it.Set("last_scraped_at", time.Now())
	}
	it.SetMetadataSource(source)
}

// EnqueueTerminalNone 对应 identify_review.maybe_enqueue_terminal_none：
// 开关（env IDENTIFY_REVIEW_QUEUE_ENABLED，默认关）开 + 有候选证据才入队；
// 证据抓取失败只跳过；入队写失败上抛（调用方整轮回滚走重试）。
func (e *Env) EnqueueTerminalNone(ctx context.Context, q Querier, it *Item, kind string) error {
	if !envx.FlagZeroOnly(os.Getenv("IDENTIFY_REVIEW_QUEUE_ENABLED"), false) {
		return nil
	}
	if kind != "series" && kind != "movie" {
		return nil
	}
	cands := e.TMDB.SearchCandidates(ctx, it.Str("name"), kind, 6)
	if len(cands) == 0 {
		return nil
	}
	ev := map[string]any{
		"query":         it.Str("name"),
		"kind":          kind,
		"searched_year": it.IntPtr("production_year"),
		"captured_at":   time.Now().Format("2006-01-02T15:04:05"),
		"candidates":    cands,
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return nil
	}
	return EnqueueReview(ctx, q, it, ReviewReasonLowConfidence, string(raw))
}

// ApplySeasonPostersWrite 对应 _apply_season_posters（写库半）。
func (e *Env) ApplySeasonPostersWrite(ctx context.Context, q Querier, posters map[int64]string) int {
	n := 0
	for seasonID, url := range posters {
		if url == "" {
			continue
		}
		row, err := LoadItem(ctx, q, seasonID)
		if err != nil || row == nil {
			continue
		}
		if row.PosterPath() != "" || row.PrimaryImageURL() != "" {
			continue
		}
		row.SetPrimaryImageURL(url)
		if local := Localize(ctx, url, false, 1); local != "" {
			row.Set("poster_path", local)
		}
		if err := SaveItem(ctx, q, row); err == nil {
			n++
		}
	}
	return n
}

// detailsNeededFor 详情落库门（EnrichApply 两处 TMDB 分支共用）：
// 修复请求 / 缺海报 / 缺 imdb / 缺 studios / 缺 premiere_date /
// 缺 networks（仅剧）任一成立，就需要把已取到的详情过一遍
// ApplyTmdbDetails（其内部各项均只填空）。
// studios 一项是 2026-12-07 播出平台治本补的：此前存量条目
// 海报与 imdb 齐全时详情永不落库，production_companies 随
// 详情取回来也写不进 studios 列（全站仅 NFO 来源的百余条
// 有值），回捞入队了也白跑。
// premiere_date 一项是 2026-12-09 日历数据落地 W1 补的：此前存量
// 剧/电影海报与 imdb 齐全时详情永不落库，first_air_date /
// release_date 随详情取回来也写不进 premiere_date 列（剧 265、
// 电影 160 有值），回捞入队了也白跑。
// networks 一项是 2026-12-09 播出平台 PR-2 补的：同款断腿，
// 剧缺 networks 时详情永不落库，networks 回捞入队也白跑；
// 电影不认 networks（详情天生无该字段）。
// logo 两项是 2026-12-09 播出平台 PR-3 补的：同款断腿，
// 缺 studios_logos（剧/电影）或 networks_logos（仅剧）时
// 详情永不落库，logo 回捞入队也白跑。
func detailsNeededFor(it *Item, needsRepair, hasPosterPair bool) bool {
	return needsRepair || !hasPosterPair || it.ImdbID() == "" ||
		strings.TrimSpace(it.Str("studios")) == "" ||
		it.TimePtr("premiere_date") == nil || networksMissing(it) ||
		studiosLogosMissing(it) || networksLogosMissing(it)
}

// EnrichApply 对应 _enrich_apply 全文。返回父级新获 tmdb_id 的 series item id
// （0=无），供 commit 后联动纯继承子集；err 仅来自审查入队写失败（整轮回滚）。
func (e *Env) EnrichApply(ctx context.Context, q Querier, it *Item, f *Fetched) (int64, error) {
	log := e.Log
	hadTmdb := strings.TrimSpace(it.Str("tmdb_id")) != ""
	kind := itemKind(it.Str("item_type"))
	needsRepair := it.RepairRequested()

	// 锁定早退
	if it.Bool("metadata_locked") {
		it.Set("enrich_status", "done")
		it.Set("enrich_last_error", nil)
		it.Set("enrich_claimed_at", nil)
		it.Set("enrich_claim_token", nil)
		ClearBlankIdentity(it)
		e.MaybeQueueProbe(it)
		return 0, nil
	}

	manualUnbound := it.Bool("manual_unbound")
	nfo := f.NFO

	// side 图（只填空）
	if f.Side != nil {
		if f.Side.Poster != "" && it.PosterPath() == "" {
			it.Set("poster_path", f.Side.Poster)
		}
		if f.Side.Fanart != "" && it.Str("backdrop_path") == "" {
			it.Set("backdrop_path", f.Side.Fanart)
		}
		// 外挂字幕全量刷新
		if f.Side.SubsKnown {
			if err := ReplaceExternalSubtitles(ctx, q, it.ID(), f.Side.Subs); err != nil {
				log.Warn("enrich 外挂字幕刷新失败", "id", it.ID(), "err", err)
			}
		}
	} else {
		// 无 scan_file：Python external_subs 恒空集 → 全量刷新为清空
		if err := ReplaceExternalSubtitles(ctx, q, it.ID(), nil); err != nil {
			log.Warn("enrich 外挂字幕刷新失败", "id", it.ID(), "err", err)
		}
	}

	// 单集分项开关
	epFields := map[string]bool{"title": true, "overview": true, "still": true}
	skipOverview := false
	if it.Str("item_type") == "episode" {
		for _, w := range []string{"title", "overview", "still"} {
			epFields[w] = e.Tuning.EpisodeSwitch(ctx, w)
		}
		skipOverview = !epFields["overview"]
	}

	hasPosterPair := func() bool {
		return it.PosterPath() != "" || it.PrimaryImageURL() != ""
	}
	details := f.TMDBDetails

	// TMDB 主分支
	switch {
	case f.TMDBID != "":
		if !manualUnbound && strings.TrimSpace(it.Str("tmdb_id")) == "" {
			it.SetTmdbID(f.TMDBID)
		}
		if details != nil && !manualUnbound {
			// 2026-12-09 残留修复：此前此处有
			// (nfo == nil || nfo.ImdbID == "") 闸，带 imdb 的
			// NFO 行即使详情取回也不落库，studios/premiere
			// 永写不进（其余两 TMDB 分支本就无此闸，不一致）。
			// 撤闸不丢 NFO 权威：下方的 ApplyNFO 会把 NFO 的
			// imdb/tmdb/类型/公司/标题/海报重新断言覆盖；
			// ApplyTmdbDetails 其余字段本就只填空。
			needsDetails := detailsNeededFor(it, needsRepair, hasPosterPair())
			if needsDetails {
				e.ApplyTmdbDetails(ctx, it, details)
			}
			if needsRepair || !hasPosterPair() {
				e.ApplyTmdbImages(ctx, it, details, f.TMDBImagesLang, f.TMDBPosterTextless1st)
			}
		}
		if nfo != nil {
			ApplyNFO(ctx, q, it.Str("name"), it, nfo, kind, skipOverview, e)
		}
	case f.TMDBHit != nil:
		e.ApplyTmdbHit(ctx, it, f.TMDBHit, kind)
		needsDetails := detailsNeededFor(it, needsRepair, hasPosterPair())
		if details != nil && needsDetails && !manualUnbound {
			e.ApplyTmdbDetails(ctx, it, details)
		}
		if nfo != nil {
			ApplyNFO(ctx, q, it.Str("name"), it, nfo, kind, skipOverview, e)
		}
	case nfo != nil:
		ApplyNFO(ctx, q, it.Str("name"), it, nfo, kind, skipOverview, e)
	case details != nil && it.Str("tmdb_id") != "" && f.TMDBHit == nil &&
		(f.TMDBGateRejected == "" || f.TMDBDetailsFallback):
		e.ApplyTmdbDetails(ctx, it, details)
		if !hasPosterPair() {
			e.ApplyTmdbImages(ctx, it, details, f.TMDBImagesLang, f.TMDBPosterTextless1st)
		}
		if it.MetadataSource() == "none" {
			it.SetMetadataSource("tmdb")
		}
	}

	// 演员：TMDB cast
	if !manualUnbound && details != nil {
		rows := tmdb.CastList(e.TMDB.ImageBase(ctx), details, tmdb.CastLimit)
		if len(rows) > 0 {
			ApplyPeopleRows(ctx, q, e.Log, it.ID(), rows, true)
		}
	}
	// 豆瓣 cast
	if len(f.DoubanCast) > 0 && !manualUnbound {
		ApplyPeopleRows(ctx, q, e.Log, it.ID(), f.DoubanCast, false)
	}
	// 时长只补空
	ApplyRuntime(it, details)

	// 单集 TMDB 数据
	if it.Str("item_type") == "episode" && f.EpisodeTMDB != nil {
		ApplyEpisodeTmdb(it, f.EpisodeTMDB, epFields)
		if epFields["still"] && f.EpisodeStillURL != "" && !hasPosterPair() {
			it.SetPrimaryImageURL(f.EpisodeStillURL)
			if local := Localize(ctx, f.EpisodeStillURL, false, 1); local != "" {
				it.Set("poster_path", local)
			}
		}
	}
	// 奇偶集号归一（best-effort，本体在 janitor.go）
	if it.Str("item_type") == "episode" {
		e.maybeParityRenumberSeason(ctx, q, it)
	}
	// 父级图物化
	if (it.Str("item_type") == "episode" || it.Str("item_type") == "season") && !hasPosterPair() {
		var parents []*Item
		seen := map[int64]bool{}
		for _, pid := range []int64{it.Int("parent_id"), it.Int("series_id")} {
			if pid == 0 || seen[pid] {
				continue
			}
			seen[pid] = true
			if p, err := LoadItem(ctx, q, pid); err == nil && p != nil {
				parents = append(parents, p)
			}
		}
		for _, p := range parents {
			if p.PosterPath() != "" || p.PrimaryImageURL() != "" {
				it.Set("poster_path", p.PosterPath())
				it.SetPrimaryImageURL(p.PrimaryImageURL())
				break
			}
		}
		if it.Str("backdrop_path") == "" && it.Str("backdrop_image_url") == "" {
			for _, p := range parents {
				if p.Str("backdrop_path") != "" || p.Str("backdrop_image_url") != "" {
					it.Set("backdrop_path", p.Str("backdrop_path"))
					it.Set("backdrop_image_url", p.Str("backdrop_image_url"))
					break
				}
			}
		}
	}
	// 季海报落库
	if it.Str("item_type") == "series" && len(f.SeasonPosters) > 0 {
		e.ApplySeasonPostersWrite(ctx, q, f.SeasonPosters)
	}
	// 修复请求消费
	if needsRepair {
		it.Set("repair_requested_at", nil)
	}

	// 豆瓣 rich 落库（整块失败按未命中处理）
	dbnHit := f.DoubanFallbackHit
	if dbnHit != nil {
		func() {
			defer func() {
				if recover() != nil {
					dbnHit = nil
				}
			}()
			filled := false
			if dbnHit.Title != "" && strings.TrimSpace(it.Str("overview")) == "" && !hasPosterPair() {
				if n := tmdb.CleanTitle(dbnHit.Title); n != "" {
					it.SetName(n)
					filled = true
				}
			}
			if y := yearFromAny(dbnHit.Year); y != nil && it.IntPtr("production_year") == nil {
				it.SetYear(*y)
			}
			if f.DoubanDetails != nil {
				if f.DoubanDetails.Overview != "" && strings.TrimSpace(it.Str("overview")) == "" {
					ov := f.DoubanDetails.Overview
					if r := []rune(ov); len(r) > 2000 {
						ov = string(r[:2000])
					}
					it.SetOverview(ov)
					filled = true
				}
				if f.DoubanDetails.RuntimeTicks > 0 && it.Int("metadata_runtime_ticks") == 0 {
					it.Set("metadata_runtime_ticks", f.DoubanDetails.RuntimeTicks)
					filled = true
				}
				if rv := anyFloatVal(f.DoubanDetails.Rating); rv != nil && *rv != 0 && it.Rating() == nil {
					it.SetRating(*rv)
					filled = true
				}
			}
			if dbnHit.Image != "" && !hasPosterPair() {
				SetImage(ctx, it, "Primary", dbnHit.Image)
				filled = true
			}
			if it.TimePtr("last_scraped_at") == nil {
				it.Set("last_scraped_at", time.Now())
			}
			if filled && it.MetadataSource() != "nfo" {
				it.SetMetadataSource("douban")
			}
			if dbnHit.ID != "" {
				it.MergeExternalID("douban", dbnHit.ID)
			}
		}()
	}

	// alt 轻量落库
	altHit := f.DoubanHit
	altSource := "douban"
	if altHit == nil {
		altHit = f.BangumiHit
		altSource = "bangumi"
	}
	if altHit != nil {
		e.ApplyAltHit(ctx, it, altHit, altSource)
		if altSource == "bangumi" && len(f.BangumiCast) > 0 {
			ApplyPeopleRows(ctx, q, e.Log, it.ID(), f.BangumiCast, true)
		}
	}

	// 多源落库
	multiPresent := false
	if f.Multisource != nil && (len(f.Multisource.Fields) > 0 || len(f.Multisource.Cast) > 0) {
		multiPresent = true
		func() {
			defer func() {
				if recover() != nil {
					multiPresent = false
				}
			}()
			metasources.ApplyToItem(it, f.Multisource, !needsRepair,
				func(rows []metasources.CastRow) bool {
					tr := make([]tmdb.CastRow, 0, len(rows))
					for _, r := range rows {
						tr = append(tr, tmdb.CastRow{Name: r.Name, Role: r.Role, Image: r.Image, SortOrder: r.SortOrder, PersonID: r.PersonID})
					}
					ok := ApplyPeopleRows(ctx, q, e.Log, it.ID(), tr, true)
					return ok
				})
			if it.TimePtr("last_scraped_at") == nil {
				it.Set("last_scraped_at", time.Now())
			}
		}()
	}

	// ---------- 终态判定链 ----------
	incomplete := false
	searchedNoHit := false
	terminalGateReason := ""
	fcRefill := false
	doubanBackfill := false
	configured := e.TMDB.Configured(ctx)

	if f.PureInherit {
		if s := it.MetadataSource(); s == "" || s == "none" {
			it.SetMetadataSource("inherit")
		}
		// 竞态：父级在本轮期间拿到 tmdb_id → 打回等继承
		if f.EpisodeSkippedNoPID && it.Int("series_id") != 0 {
			if p, err := LoadItem(ctx, q, it.Int("series_id")); err == nil && p != nil &&
				strings.TrimSpace(p.Str("tmdb_id")) != "" {
				it.Set("enrich_status", "pending")
				it.Set("enrich_attempts", int64(0))
				it.Set("enrich_next_retry_at", time.Now().Add(300*time.Second))
				it.Set("enrich_claimed_at", nil)
				it.Set("enrich_claim_token", nil)
				it.Set("enrich_priority", int64(0))
				e.MaybeQueueProbe(it)
				return 0, nil
			}
		}
	} else if kind == "series" || kind == "movie" {
		gateReason := f.TMDBGateRejected
		if gateReason == "" {
			gateReason = f.MultisourceTMDBRej
		}
		rejectedNoIdentity := false
		if gateReason != "" && f.OK && !needsRepair && (nfo == nil || nfo.TmdbID == "") {
			rejectedNoIdentity = !it.IsBoundRow()
		}
		outer := configured && it.Str("tmdb_id") == "" && dbnHit == nil &&
			((altHit == nil && !multiPresent) || rejectedNoIdentity)
		if outer {
			searchedNoHit = f.OK && !needsRepair && f.TMDBID == "" &&
				(nfo == nil || nfo.TmdbID == "") && f.TMDBHit == nil
			if searchedNoHit {
				if f.BanDowngradeSkipDouban && it.Int("enrich_priority") != -20 &&
					e.doubanFallbackEligible(ctx, it, kind) {
					doubanBackfill = true
					it.Set("enrich_status", "pending")
					it.Set("enrich_priority", int64(PriorityDoubanBackfill))
					it.Set("enrich_attempts", int64(0))
					it.Set("enrich_next_retry_at", nil)
					log.Info("enrich 封禁期跳过豆瓣，留补刮记号下轮补", "id", it.ID())
				} else {
					it.SetMetadataSource("none")
					log.Info("enrich 已搜无命中标 none", "id", it.ID(), "name", it.Str("name"))
					if gateReason != "" {
						terminalGateReason = gateReason
						log.Info("enrich 终态 none 含 TMDB 候选被拒", "id", it.ID(), "reason", gateReason)
					}
					if err := e.EnqueueTerminalNone(ctx, q, it, kind); err != nil {
						return 0, err
					}
				}
			} else {
				incomplete = true
			}
		}
	}

	// Step5 字段级完整度回填。Python 该块位于 elif kind in
	// (series, movie) 分支内——单集/季不进此口径。
	if (kind == "series" || kind == "movie") && !searchedNoHit && !incomplete && e.Tuning.Flag(ctx, "enrich_field_completeness") {
		missing := e.FieldCompletenessMissing(ctx, q, it)
		if e.Counters != nil {
			e.Counters.Inc("field_completeness_checked")
		}
		coreMiss, minorMiss := 0, 0
		for _, m := range missing {
			switch m {
			case "title", "year", "poster":
				coreMiss++
			default:
				minorMiss++
			}
		}
		hasCore := it.Str("tmdb_id") != "" || (3-coreMiss) >= 2
		if hasCore && minorMiss > 0 {
			if it.Bool("enrich_field_refill_done") {
				if e.Counters != nil {
					e.Counters.Inc("field_completeness_refill_terminalized")
				}
			} else {
				it.Set("enrich_status", "pending")
				it.Set("enrich_priority", int64(PriorityFieldRefill))
				it.Set("enrich_field_refill_done", true)
				it.Set("enrich_attempts", int64(0))
				it.Set("enrich_next_retry_at", nil)
				fcRefill = true
				if e.Counters != nil {
					e.Counters.Inc("field_completeness_refill_enqueued")
				}
				log.Info("enrich 字段级回填入队", "id", it.ID(), "missing", missing)
			}
		}
	}

	// 无简介且核心不齐 → 资料不全
	if !searchedNoHit && strings.TrimSpace(it.Str("overview")) == "" {
		present := 0
		if strings.TrimSpace(it.Str("name")) != "" {
			present++
		}
		if it.IntPtr("production_year") != nil {
			present++
		}
		if hasPosterPair() {
			present++
		}
		if it.Str("tmdb_id") == "" && present < 2 {
			incomplete = true
		}
	}

	// 单集等父级
	if it.Str("item_type") == "episode" && !f.PureInherit && it.MetadataSource() == "" {
		if e.ParentShouldWait(ctx, q, it) {
			e.MaybeQueueProbe(it)
			return 0, nil
		}
	}

	if !doubanBackfill && it.MetadataSource() == "" {
		switch kind {
		case "series", "movie", "season", "episode":
			it.SetMetadataSource("none")
		}
	}

	unearnedDone := (kind == "series" || kind == "movie") && !searchedNoHit && !it.IsBoundRow()

	maxAttempts := e.Tuning.MaxAttempts(ctx)
	baseSec := e.Tuning.RetryBaseSec(ctx)
	autoResched := e.Tuning.Flag(ctx, "enrich_none_auto_reschedule")

	switch {
	case fcRefill || doubanBackfill:
		// 保持 pending + 已设置的 priority
	case incomplete:
		attempts := it.Int("enrich_attempts") + 1
		it.Set("enrich_attempts", attempts)
		if attempts >= int64(maxAttempts) {
			if autoResched {
				it.Set("enrich_status", "done")
				ClearBlankIdentity(it)
				it.SetMetadataSource("none")
				it.Set("enrich_next_retry_at", time.Now())
				it.Set("last_scraped_at", time.Now())
			} else {
				it.Set("enrich_status", "failed")
				it.Set("enrich_next_retry_at", nil)
				it.Set("enrich_last_error",
					fmt.Sprintf("资料不全超限（attempts=%d）", attempts))
			}
		} else {
			it.Set("enrich_status", "pending")
			it.Set("enrich_next_retry_at",
				time.Now().Add(time.Duration(baseSec<<uint(attempts-1))*time.Second))
		}
	case unearnedDone:
		attempts := it.Int("enrich_attempts") + 1
		it.Set("enrich_attempts", attempts)
		if attempts >= int64(maxAttempts) {
			it.Set("enrich_status", "failed")
			it.Set("enrich_next_retry_at", nil)
			it.Set("enrich_last_error", fmt.Sprintf(
				"未执行 TMDB 搜索即到达终态判定（TMDB 未配置/钥匙未同步或搜索分支未进入），已拦截假完成 attempts=%d", attempts))
		} else {
			it.Set("enrich_status", "pending")
			it.Set("enrich_next_retry_at",
				time.Now().Add(time.Duration(baseSec<<uint(attempts-1))*time.Second))
			it.Set("enrich_last_error",
				"本轮未执行 TMDB 搜索，无身份条目不许标完成，已打回重试")
		}
	default:
		it.Set("enrich_status", "done")
		ClearBlankIdentity(it)
		if searchedNoHit {
			it.Set("enrich_attempts", it.Int("enrich_attempts")+1)
		} else {
			it.Set("enrich_attempts", int64(0))
		}
		it.Set("enrich_last_error", nil)
		switch {
		case searchedNoHit && terminalGateReason != "":
			// 复核门拒绝类记终态：候选已被门判定不匹配，周期回捞
			// 只会重复搜同一批候选再被拒。轮数置硬上限、next_retry
			// 清空，janitor 不再回捞；人工绑定/修复请求仍可救回。
			it.Set("enrich_none_reschedules", int64(e.Tuning.Int(ctx, "enrich_none_max_reschedules")+6))
			it.Set("enrich_next_retry_at", nil)
			it.Set("enrich_last_error", "TMDB 候选被复核门拒绝，记终态不再自动回捞："+terminalGateReason)
			it.Set("last_scraped_at", time.Now())
		case autoResched && (searchedNoHit || it.MetadataSource() == "none"):
			// none 终态必须锚定本轮时刻：janitor 以 next_retry 为
			// 回捞周期锚，清空会被当立即到期无限回捞（生产 2892 轮）。
			it.Set("enrich_next_retry_at", time.Now())
			if searchedNoHit {
				it.Set("last_scraped_at", time.Now())
			}
		default:
			it.Set("enrich_next_retry_at", nil)
		}
		if it.TimePtr("last_scraped_at") == nil {
			if it.MetadataSource() == "" {
				log.Warn("enrich done 但 metadata_source 为空（异常路径）", "id", it.ID())
			}
			it.Set("last_scraped_at", time.Now())
		}
	}

	it.Set("enrich_claimed_at", nil)
	it.Set("enrich_claim_token", nil)
	if !fcRefill && !doubanBackfill {
		it.Set("enrich_priority", int64(0))
	}

	var parentNewly int64
	if it.Str("item_type") == "series" && it.Str("tmdb_id") != "" && !hadTmdb {
		parentNewly = it.ID()
	}
	e.MaybeQueueProbe(it)
	if it.Str("enrich_status") == "done" {
		enabled := truthyFlag(sysVal0(e, ctx, "visibility_governance_enabled"))
		if err := MaybeEnqueueVisibility(ctx, q, it, enabled); err != nil {
			log.Warn("enrich 可见性治理入队失败", "id", it.ID(), "err", err)
		}
	}
	return parentNewly, nil
}
