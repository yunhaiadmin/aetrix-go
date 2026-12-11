package enrich

// fetch2.go —— fetch 阶段的辅助族：绑定门回落、单集 TMDB、季海报 IO、
// 豆瓣 rich 兜底、多源采集与门控、轻量兜底、别名索引、文件夹候选、
// 父级继承快照。语义以 cedar 现行 enrich_worker.py 为准。

import (
	"context"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/metasources"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/altmeta"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/douban"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

// trunc200 是 Python 的 str(exc)[:200]。
func trunc200(s string) string {
	r := []rune(s)
	if len(r) > 200 {
		return string(r[:200])
	}
	return s
}

func trunc200Str(v any) string {
	if e, ok := v.(error); ok {
		return trunc200(e.Error())
	}
	return trunc200(strings.TrimSpace(strings.Repeat("", 0) + sprintAny(v)))
}

func sprintAny(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case error:
		return t.Error()
	default:
		return "panic"
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// rejectGateHitWithExistingFallback 是 _reject_gate_hit_with_existing_fallback：
// 摘除本轮命中，有存量编号时拉存量详情作兜底证据。
func (e *Env) rejectGateHitWithExistingFallback(ctx context.Context, f *Fetched, it *Item, kind, reason, existing string, lib libLang) {
	f.TMDBHit = nil
	f.TMDBID = ""
	f.TMDBDetails = nil
	f.TMDBHitFolderTitle = ""
	f.TMDBHitFolderYear = nil
	f.TMDBGateRejected = reason
	if existing == "" {
		return
	}
	det, err := e.detailsWithLang(ctx, existing, kind, lib.MetaLang)
	if err != nil {
		if tmdb.IsTransient(err) {
			f.OK = false
			f.Error = "tmdb transient, retry later"
		}
		return
	}
	if det != nil {
		f.TMDBDetails = det
		f.TMDBDetailsFallback = true
	}
}

// fetchEpisodeTMDB 是 _fetch_episode_tmdb。瞬态错误以 error 返回（上抛口径），
// 其余失败静默返回 nil。
func (e *Env) fetchEpisodeTMDB(ctx context.Context, it *Item, inherit *InheritInfo, f *Fetched) error {
	titleOn := e.Tuning.EpisodeSwitch(ctx, "title")
	overviewOn := e.Tuning.EpisodeSwitch(ctx, "overview")
	stillOn := e.Tuning.EpisodeSwitch(ctx, "still")
	// 三开关全关时本是直接 return；但缺播出日期的单集必须拉一次
	// 单集 TMDB 才能拿到 air_date（2026-12-09 日历数据落地 W1），
	// 故只在 premiere_date 已有值时才跳过。
	if !titleOn && !overviewOn && !stillOn && it.TimePtr("premiere_date") != nil {
		return nil
	}
	parentTMDB := ""
	if inherit != nil {
		parentTMDB = inherit.TMDBID
	}
	if parentTMDB == "" {
		f.EpisodeSkippedNoPID = true
		return nil
	}
	season := it.IntPtr("season_number")
	episode := it.IntPtr("episode_number")
	if season == nil || episode == nil {
		e.Log.Warn("单集 TMDB 跳过：季/集号缺失",
			slog.Int64("item", it.ID()), slog.String("name", it.Name()),
			slog.String("series_tmdb", parentTMDB))
		return nil
	}
	lib := e.itemLibLang(ctx, it)
	var ep map[string]any
	var err error
	if lib.MetaLang != "" {
		ep, err = e.TMDB.FindEpisode(ctx, parentTMDB, *season, *episode, lib.MetaLang)
	} else {
		ep, err = e.TMDB.FindEpisode(ctx, parentTMDB, *season, *episode)
	}
	if err != nil {
		if tmdb.IsTransient(err) {
			return err
		}
		e.Log.Debug("单集 TMDB 查询失败", slog.Any("err", err))
		return nil
	}
	if ep == nil {
		return nil
	}
	f.EpisodeTMDB = ep
	if still := mStr(ep, "still_path"); still != "" && stillOn {
		stillURL := e.TMDB.ImageBase(ctx) + "/w500" + still
		f.EpisodeStillURL = stillURL
		if PrewarmEnabled() {
			Prewarm(ctx, []string{stillURL})
		}
	}
	return nil
}

// fetchSeasonPosters 是 _apply_season_posters 的 IO 部分（写库部分在
// apply.go 的 ApplySeasonPosters）：拉本剧名下无图季的季海报 URL。
func (e *Env) fetchSeasonPosters(ctx context.Context, it *Item, f *Fetched) {
	if it.Str("item_type") != "series" || e.TMDB == nil {
		return
	}
	tmdbID := f.TMDBID
	if tmdbID == "" {
		tmdbID = it.TmdbID()
	}
	if tmdbID == "" {
		return
	}
	rows, err := e.Pool.Query(ctx, `
		SELECT id, season_number FROM emby_items
		WHERE series_id=$1 AND item_type='season' AND merged_into_id IS NULL
		  AND deleted_at IS NULL
		  AND COALESCE(poster_path,'')='' AND COALESCE(backdrop_path,'')=''
		  AND COALESCE(primary_image_url,'')='' AND COALESCE(backdrop_image_url,'')=''`, it.ID())
	if err != nil {
		return
	}
	defer rows.Close()
	type seasonRow struct {
		id  int64
		num *int
	}
	var seasons []seasonRow
	for rows.Next() {
		var r seasonRow
		var num *int64
		if err := rows.Scan(&r.id, &num); err != nil {
			return
		}
		if num != nil {
			n := int(*num)
			r.num = &n
		}
		seasons = append(seasons, r)
	}
	if rows.Err() != nil || len(seasons) == 0 {
		return
	}
	lib := e.itemLibLang(ctx, it)
	out := map[int64]string{}
	var urls []string
	for _, s := range seasons {
		if s.num == nil {
			continue
		}
		var url string
		var err error
		if lib.MetaLang != "" {
			url, err = e.TMDB.SeasonPoster(ctx, tmdbID, *s.num, lib.MetaLang)
		} else {
			url, err = e.TMDB.SeasonPoster(ctx, tmdbID, *s.num)
		}
		if err != nil {
			if tmdb.IsTransient(err) {
				// 瞬态上抛整条重试（Python 口径）：本轮整体作废。
				f.OK = false
				f.Error = "tmdb transient, retry later"
				return
			}
			e.Log.Warn("季海报拉取失败", slog.Int64("season_id", s.id), slog.Any("err", err))
			continue
		}
		if url != "" {
			out[s.id] = url
			urls = append(urls, url)
		}
	}
	if PrewarmEnabled() && len(urls) > 0 {
		Prewarm(ctx, urls)
	}
	if len(out) > 0 {
		f.SeasonPosters = out
	}
}

// ---- 豆瓣 rich 兜底 ----

// doubanFallbackEligible 是 rich 兜底/presearch 的共同触发条件：
// series/movie ∧ 无 tmdb_id ∧ 未锁 ∧ CJK 标题 ∧ 豆瓣开关开。
func (e *Env) doubanFallbackEligible(ctx context.Context, it *Item, kind string) bool {
	if kind != "series" && kind != "movie" {
		return false
	}
	if it.TmdbID() != "" {
		return false
	}
	if it.Bool("metadata_locked") {
		return false
	}
	if !douban.HasCJK(it.Name()) {
		return false
	}
	return e.DoubanSwitchOn(ctx)
}

// doubanBanPresearchSkip 是 _douban_ban_presearch_skip。
func (e *Env) doubanBanPresearchSkip(ctx context.Context, it *Item, kind string) bool {
	if e.Douban == nil {
		return false
	}
	if !e.doubanFallbackEligible(ctx, it, kind) {
		return false
	}
	return e.Douban.BanRemaining() > 0
}

// doubanRichFallback 是 _douban_fallback_on_tmdb_miss。
// 返回 ""（未命中/不适用）/ "hit" / "banned"。
func (e *Env) doubanRichFallback(ctx context.Context, it *Item, kind string, f *Fetched, nameOverride string, yearOverride *int) string {
	if e.Douban == nil || !e.doubanFallbackEligible(ctx, it, kind) {
		return ""
	}
	// 间隔以缓存配置覆盖客户端（Python：client._interval 由缓存间隔覆盖）。
	if on, interval := e.CachedDoubanCfg(ctx); on && interval > 0 {
		e.Douban.SetInterval(time.Duration(interval * float64(time.Second)))
	}
	name := it.Name()
	if nameOverride != "" {
		name = nameOverride
	}
	year := it.Year()
	if yearOverride != nil {
		year = yearOverride
	}
	hit, err := e.Douban.Search(ctx, name, year, kind)
	if err != nil {
		if douban.IsBanned(err) {
			f.DoubanFallbackTried = true
			return "banned"
		}
		f.DoubanFallbackTried = true
		return ""
	}
	if hit == nil {
		f.DoubanFallbackTried = true
		return ""
	}
	f.DoubanFallbackHit = &DoubanSearchHit{ID: hit.ID, Title: hit.Title, Year: hit.Year, Image: hit.Image, Type: hit.Type, URL: hit.URL}
	f.DoubanFallbackTried = true
	det, err := e.Douban.GetDetails(ctx, hit.ID)
	if err != nil {
		if douban.IsBanned(err) {
			return "banned"
		}
	} else if det != nil {
		f.DoubanDetails = &DoubanDetails{Title: det.Title, Overview: det.Overview, Rating: det.Rating, Year: det.Year, Image: det.Image, RuntimeTicks: det.RuntimeTicks}
	}
	celebs, err := e.Douban.GetCelebrities(ctx, hit.ID)
	if err != nil {
		if douban.IsBanned(err) {
			return "banned"
		}
	} else {
		f.DoubanCast = doubanCastRows(celebs)
	}
	return "hit"
}

// doubanCastRows 是 _douban_cast_rows：display_name 清洗、TMDB_CAST_LIMIT
// 截断、person_id 恒空。
func doubanCastRows(celebs []douban.Celebrity) []tmdb.CastRow {
	out := []tmdb.CastRow{}
	for _, c := range celebs {
		name := douban.DisplayName(c.Name)
		if name == "" {
			continue
		}
		out = append(out, tmdb.CastRow{Name: name, Role: c.Role, Image: c.Image, SortOrder: len(out)})
		if len(out) >= tmdb.CastLimit {
			break
		}
	}
	return out
}

// ---- 多源 ----

var msSemaphore = make(chan struct{}, 2)

// collectMultisourceGuarded 是 _collect_multisource_guarded：信号量非阻塞，
// 拿不到直接返回 False（调用方记 skip）。
func (e *Env) collectMultisourceGuarded(ctx context.Context, it *Item, kind string, f *Fetched) bool {
	select {
	case msSemaphore <- struct{}{}:
		defer func() { <-msSemaphore }()
	default:
		e.Log.Debug("多源并发已满(2)，跳过兜底", slog.String("name", it.Name()))
		return false
	}
	return e.collectMultisource(ctx, it, kind, f)
}

// collectMultisource 是 _collect_multisource：采集 + 降级从严 + 桥 tmdb 复核。
// 返回 True 表示已接管（结果存 f.Multisource）；降级从严丢弃返回 False。
func (e *Env) collectMultisource(ctx context.Context, it *Item, kind string, f *Fetched) bool {
	if e.MS == nil {
		return false
	}
	snap := metasources.SnapshotFromConfig(e.ConfigFunc(), e.MS.Specs())
	// S0 挂账 1 接线：豆瓣源 rate 以豆瓣客户端 MinInterval 覆盖。
	if e.Douban != nil {
		metasources.OverrideDoubanRate(snap, e.Douban.MinInterval(ctx).Seconds())
	}
	collected := e.MS.Collect(ctx, snap, it.Name(), it.Year(), kind, metasources.CollectOptions{ImdbID: it.ImdbID()})
	if collected == nil {
		collected = &metasources.CollectResult{Fields: map[string]any{}, ExternalIDs: map[string]string{}}
	}
	// 降级从严：归并命中须标题+年份都对上（年份走条目 production_year 裸值）。
	if e.BanDowngradeActive(ctx) {
		if !StrictHitOK(it.Name(), it.Year(), mStr(collected.Fields, "title"), collected.Fields["year"]) {
			e.Log.Info("豆瓣封禁降级期多源命中从严丢弃", slog.String("name", it.Name()))
			f.MultisourceStrictRej = true
			return false
		}
	}
	// 多源桥 tmdb 候选复核：桥给的 tmdb 编号过同一道认亲门。
	msTMDB := collected.ExternalIDs["tmdb"]
	var msDetails map[string]any
	msReason := ""
	if msTMDB != "" && msTMDB != it.TmdbID() && (kind == "series" || kind == "movie") && e.tmdbConfigured(ctx) {
		lib := e.itemLibLang(ctx, it)
		det, err := e.detailsWithLang(ctx, msTMDB, kind, lib.MetaLang)
		if err != nil {
			if tmdb.IsTransient(err) {
				msReason = "details_transient"
			} else {
				msReason = "details_not_found"
			}
		} else if det == nil {
			msReason = "details_not_found"
		} else {
			msDetails = det
			if r := BindingRejectReasonForItem(det, kind, it); r != "" {
				msReason = r
			} else if r := SearchBindingTitleRejectReason(det, it, nil); r != "" {
				msReason = r
			}
		}
		if msReason != "" {
			e.Log.Warn("多源桥 tmdb 候选复核拒绝",
				slog.Int64("id", it.ID()), slog.String("name", it.Name()),
				slog.String("tmdb_id", msTMDB), slog.String("reason", msReason))
			delete(collected.ExternalIDs, "tmdb")
			f.MultisourceTMDBRej = msReason
		}
	}
	if msDetails != nil && msReason == "" && len(collected.Cast) == 0 {
		if rows := tmdb.CastList(e.TMDB.ImageBase(ctx), msDetails, tmdb.CastLimit); len(rows) > 0 {
			cast := make([]metasources.CastRow, 0, len(rows))
			for _, r := range rows {
				cast = append(cast, metasources.CastRow{Name: r.Name, Role: r.Role, Image: r.Image, SortOrder: r.SortOrder})
			}
			collected.Cast = cast
		}
	}
	f.Multisource = collected
	return true
}

// msSnapshot 读多源配置快照（读不到按关处理与 Python 的 except 口径一致：
// Go 的 SnapshotFromConfig 不失败，Deps 为空时返回关快照）。
func (e *Env) msSnapshot() *metasources.Snapshot {
	if e.MS == nil {
		return &metasources.Snapshot{}
	}
	return metasources.SnapshotFromConfig(e.ConfigFunc(), e.MS.Specs())
}

// shouldMultisourceOnTMDBMiss 是 _should_multisource_on_tmdb_miss。
func (e *Env) shouldMultisourceOnTMDBMiss(ctx context.Context, it *Item, kind string) bool {
	if kind != "series" && kind != "movie" {
		return false
	}
	if it.TmdbID() != "" {
		return false
	}
	name := strings.TrimSpace(it.Name())
	if name == "" {
		return false
	}
	if !douban.HasCJK(name) {
		return false
	}
	snap := e.msSnapshot()
	if !snap.Enabled {
		return false
	}
	if e.UnifiedFallbackOn(ctx) {
		return true
	}
	return snap.TMDBMissFallback
}

// multisourceMasterOn 是 _multisource_master_on。
func (e *Env) multisourceMasterOn() bool {
	return e.msSnapshot().Enabled
}

// tmdbStageMissingFields 是 _tmdb_stage_missing_fields。
func tmdbStageMissingFields(it *Item, f *Fetched) []string {
	var missing []string
	details := f.TMDBDetails
	hit := f.TMDBHit
	var nfo *NFOData
	if f != nil {
		nfo = f.NFO
	}
	posterOK := it.PosterPath() != "" || it.PrimaryImageURL() != "" ||
		(f.Side != nil && f.Side.Poster != "") ||
		(details != nil && mStr(details, "poster_path") != "") ||
		(hit != nil && mStr(hit, "poster_path") != "")
	if !posterOK {
		missing = append(missing, "poster")
	}
	overviewOK := strings.TrimSpace(it.Overview()) != "" ||
		(nfo != nil && nfo.Plot != "") ||
		(details != nil && strings.TrimSpace(mStr(details, "overview")) != "") ||
		(hit != nil && strings.TrimSpace(mStr(hit, "overview")) != "")
	if !overviewOK {
		missing = append(missing, "overview")
	}
	genresOK := strings.TrimSpace(it.Genres()) != "" ||
		(nfo != nil && len(nfo.Genres) > 0) ||
		(details != nil && len(mList(details, "genres")) > 0)
	if !genresOK {
		missing = append(missing, "genres")
	}
	ratingOK := it.Rating() != nil ||
		(nfo != nil && nfo.Rating != nil) ||
		(details != nil && details["vote_average"] != nil)
	if !ratingOK {
		missing = append(missing, "rating")
	}
	return missing
}

// shouldMultisourceFillMissing 是 _should_multisource_fill_missing。
func (e *Env) shouldMultisourceFillMissing(ctx context.Context, it *Item, kind string, f *Fetched) bool {
	if kind != "series" && kind != "movie" {
		return false
	}
	if f.Multisource != nil {
		return false
	}
	identified := f.TMDBHit != nil || f.TMDBID != "" || it.TmdbID() != ""
	if !identified {
		return false
	}
	if len(tmdbStageMissingFields(it, f)) == 0 {
		return false
	}
	return e.multisourceMasterOn()
}

// fallbackUnified 是 _fallback_unified（Step 2 统一兜底链）。
func (e *Env) fallbackUnified(ctx context.Context, it *Item, kind string, f *Fetched, needsRepair bool) {
	defer func() { _ = recover() }()
	var goMS bool
	if e.tmdbConfigured(ctx) && !needsRepair {
		goMS = e.shouldMultisourceOnTMDBMiss(ctx, it, kind)
	} else {
		goMS = e.multisourceMasterOn()
	}
	if goMS && e.collectMultisourceGuarded(ctx, it, kind, f) {
		e.noteStage("enrich_multisource_fallback", 1)
	} else {
		e.noteStage("enrich_fallback_skip", 1)
	}
}

// altmetaLightFallback 是 post 旧 else 分支的轻量豆瓣 + Bangumi 兜底。
func (e *Env) altmetaLightFallback(ctx context.Context, it *Item, kind string, f *Fetched) {
	ok, interval, bgmInterval := e.CachedAltmetaCfg(ctx)
	if !ok {
		return
	}
	cfg := e.ConfigFunc()
	_ = cfg
	if !f.DoubanFallbackTried {
		if e.BanDowngradeActive(ctx) {
			e.Log.Info("豆瓣封禁降级激活：跳过轻量豆瓣搜索", slog.String("name", it.Name()))
		} else if !e.DoubanSwitchOn(ctx) {
			e.Log.Info("豆瓣开关已关闭：跳过轻量豆瓣搜索", slog.String("name", it.Name()))
		} else {
			if hit := altmeta.Search(ctx, it.Name(), it.Year(), kind, interval); hit != nil {
				f.DoubanHit = &AltHit{ID: hit.ID, Title: hit.Title, OriginalTitle: hit.OriginalTitle, Year: hit.Year, Image: hit.Image, Type: hit.Type, URL: hit.URL}
			}
		}
	}
	if f.DoubanHit == nil {
		if hit := altmeta.SearchBangumi(ctx, it.Name(), it.Year(), kind, bgmInterval); hit != nil {
			f.BangumiHit = &AltHit{ID: hit.ID, Title: hit.Title, OriginalTitle: hit.OriginalTitle, Year: hit.Year, Image: hit.Image, Type: hit.Type, URL: hit.URL}
		}
	}
	if f.BangumiHit != nil {
		rows := altmeta.FetchBangumiCharacters(ctx, f.BangumiHit.ID, bgmInterval)
		cast := make([]tmdb.CastRow, 0, len(rows))
		for _, r := range rows {
			cast = append(cast, tmdb.CastRow{Name: r.Name, Role: r.Role, Image: r.Image, SortOrder: r.SortOrder})
		}
		f.BangumiCast = cast
	}
}

// altmetaCfgVia 是 env.go 的 altmeta 配置读取（Enabled/两间隔）。
func altmetaCfgVia(cfg altmeta.ConfigFunc) (bool, float64, float64) {
	return altmeta.Enabled(cfg), altmeta.MinInterval(cfg), altmeta.MinIntervalBangumi(cfg)
}

// ---- 别名索引（_alias_tmdb_id） ----

type aliasIndex struct {
	mu   sync.Mutex
	rows map[string]string
	at   time.Time
}

// aliasTMDBID 是 _alias_tmdb_id：进程内 TTL 300s、上限 5 万行、先到先得。
func (e *Env) aliasTMDBID(ctx context.Context, name string) string {
	key := tmdb.NormText(name)
	if len([]rune(key)) < 2 {
		return ""
	}
	e.mu.Lock()
	if e.alias == nil {
		e.alias = &aliasIndex{}
	}
	idx := e.alias
	e.mu.Unlock()
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.rows == nil || time.Since(idx.at) > 300*time.Second {
		idx.rows = e.buildAliasIndex(ctx)
		idx.at = time.Now()
	}
	return idx.rows[key]
}

func (e *Env) buildAliasIndex(ctx context.Context) map[string]string {
	index := map[string]string{}
	rows, err := e.Pool.Query(ctx, `
		SELECT COALESCE(tmdb_id,''), COALESCE(name,''), COALESCE(aliases,'')
		FROM emby_items
		WHERE item_type IN ('series','movie') AND tmdb_id IS NOT NULL
		LIMIT 50000`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var tid, name, aliases string
			if err := rows.Scan(&tid, &name, &aliases); err != nil {
				break
			}
			names := []string{name}
			if aliases != "" {
				names = append(names, strings.Split(aliases, ",")...)
			}
			for _, a := range names {
				nk := tmdb.NormText(a)
				if nk != "" {
					if _, dup := index[nk]; !dup {
						index[nk] = tid
					}
				}
			}
		}
	}
	// 别名独立表（开关开时并入，列别名优先）。
	if envx.FlagZeroOnly(os.Getenv("MEDIA_ALIAS_TABLE_ENABLED"), false) {
		trows, err := e.Pool.Query(ctx, `
			SELECT a.alias, COALESCE(i.tmdb_id,'')
			FROM emby_media_aliases a JOIN emby_items i ON i.id = a.item_id
			WHERE i.tmdb_id IS NOT NULL`)
		if err == nil {
			defer trows.Close()
			for trows.Next() {
				var alias, tid string
				if err := trows.Scan(&alias, &tid); err != nil {
					break
				}
				if tid == "" {
					continue
				}
				nk := tmdb.NormText(alias)
				if nk != "" {
					if _, dup := index[nk]; !dup {
						index[nk] = tid
					}
				}
			}
		}
	}
	return index
}

// ---- 文件夹名并行候选 ----

var seasonFolderRe = regexp.MustCompile(`^(?:season|s)[\s._-]*\d{1,2}$|^第[0-9一二三四五六七八九十]{1,3}季$|^\d{1,2}$`)

var cjkRe = regexp.MustCompile(`[\x{4e00}-\x{9fff}\x{3040}-\x{30ff}]`)

// FolderCandidateFromPath 是 _folder_candidate_from_path。
func FolderCandidateFromPath(filePath, storedName string) *folderCandidate {
	if filePath == "" {
		return nil
	}
	parts := []string{}
	for _, p := range strings.Split(strings.ReplaceAll(filePath, "\\", "/"), "/") {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) < 2 {
		return nil
	}
	storedNorm := tmdb.NormText(tmdb.StripYearSuffix(storedName))
	dirs := parts[:len(parts)-1]
	if len(dirs) > 3 {
		dirs = dirs[len(dirs)-3:]
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		folder := strings.TrimSpace(dirs[i])
		if seasonFolderRe.MatchString(folder) {
			continue
		}
		year := tmdb.YearFromNameSuffix(folder)
		title := strings.TrimSpace(tmdb.StripYearSuffix(folder))
		if title == "" || len([]rune(title)) < 2 {
			continue
		}
		if year == nil && !cjkRe.MatchString(title) {
			continue
		}
		if tmdb.NormText(title) == storedNorm {
			return nil
		}
		return &folderCandidate{Title: title, Year: year}
	}
	return nil
}

// FolderTitleCandidate 是 _folder_title_candidate。
func (e *Env) FolderTitleCandidate(ctx context.Context, it *Item) *folderCandidate {
	kind := it.Str("item_type")
	if kind != "series" && kind != "movie" {
		return nil
	}
	if it.TmdbID() != "" {
		return nil
	}
	path := it.Str("file_path")
	if path == "" && it.ID() != 0 {
		var p *string
		err := e.Pool.QueryRow(ctx, `
			SELECT file_path FROM emby_items
			WHERE series_id=$1 AND item_type='episode' AND file_path IS NOT NULL
			LIMIT 1`, it.ID()).Scan(&p)
		if err == nil && p != nil {
			path = *p
		}
	}
	if path == "" {
		return nil
	}
	return FolderCandidateFromPath(path, it.Name())
}

// InheritParentInfo 是 _inherit_parent_info。
func (e *Env) InheritParentInfo(ctx context.Context, it *Item) *InheritInfo {
	if it.Str("item_type") != "episode" {
		return nil
	}
	if it.RepairRequested() {
		return nil
	}
	seriesID := it.Int("series_id")
	if seriesID == 0 {
		return nil
	}
	series, err := LoadItem(ctx, e.Pool, seriesID)
	if err != nil || series == nil {
		return nil
	}
	if series.Str("enrich_status") != "done" {
		return nil
	}
	if series.PosterPath() != "" || series.PrimaryImageURL() != "" || series.TmdbID() != "" {
		return &InheritInfo{SeriesID: seriesID, TMDBID: series.TmdbID()}
	}
	if envx.FlagZeroOnly(os.Getenv("ENRICH_EPISODE_INHERIT_PARENT"), true) &&
		series.MetadataSource() == "none" && series.TmdbID() == "" {
		return &InheritInfo{SeriesID: seriesID, Negative: true}
	}
	return nil
}
