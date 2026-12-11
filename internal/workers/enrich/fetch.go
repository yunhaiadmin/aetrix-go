package enrich

// fetch.go —— IO 阶段（_enrich_fetch 家族）：side/NFO → TMDB（plan/批量/单条）
// → 降级从严 / 绑定复核门 → 原语言海报 → 豆瓣 rich 兜底 → 多源 → 图片预热。
// 全程不写库；写库在 apply.go（EnrichApply）。语义以 cedar 现行
// enrich_worker.py 为准，函数注释标注对应 Python 函数名。

import (
	"context"
	"log/slog"
	"os"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/metasources"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

// Fetched 是一条条目一轮取数的全部产物（Python 的 result dict）。
type Fetched struct {
	OK    bool
	Error string

	// pre 阶段
	Side            *sideResult
	NFO             *NFOData
	PureInherit     bool
	InheritNegative bool

	// TMDB
	TMDBID              string
	TMDBHit             map[string]any
	TMDBDetails         map[string]any
	TMDBHitFolderTitle  string
	TMDBHitFolderYear   *int
	TMDBStrictRejected  bool
	TMDBGateRejected    string
	TMDBDetailsFallback bool // tmdb_details_fallback_existing
	EpisodeTMDB         map[string]any
	EpisodeStillURL     string
	EpisodeSkippedNoPID bool
	SeasonPosters       map[int64]string

	// 原语言海报预取
	TMDBImagesLang        map[string]any
	TMDBPosterTextless1st bool

	// 豆瓣 rich 兜底
	DoubanBanned           bool
	DoubanFallbackTried    bool
	DoubanFallbackHit      *DoubanSearchHit
	DoubanDetails          *DoubanDetails
	DoubanCast             []tmdb.CastRow
	BanDowngradeSkipDouban bool

	// 轻量兜底（altmeta；统一兜底链开启时不走这条）
	DoubanHit   *AltHit
	BangumiHit  *AltHit
	BangumiCast []tmdb.CastRow

	// 多源
	Multisource          *metasources.CollectResult
	MultisourceError     string
	MultisourceStrictRej bool
	MultisourceTMDBRej   string

	ImagesPrewarmed bool
}

// DoubanSearchHit 是豆瓣 rich 兜底的搜索命中（douban.SearchResult 的本地形状）。
type DoubanSearchHit struct {
	ID    string
	Title string
	Year  any
	Image string
	Type  string
	URL   string
}

// DoubanDetails 是豆瓣详情（douban.Details 的本地形状）。
type DoubanDetails struct {
	Title        string
	Overview     string
	Rating       any
	Year         any
	Image        string
	RuntimeTicks int64
}

// AltHit 是 altmeta 命中（轻量豆瓣 / Bangumi 共用形状）。
type AltHit struct {
	ID            string
	Title         string
	OriginalTitle string
	Year          any
	Image         string
	Type          string
	URL           string
}

// InheritInfo 是 _inherit_parent_info 的父级快照。
type InheritInfo struct {
	SeriesID int64
	TMDBID   string
	Negative bool
}

// tmdbCtx 是 pre→post 的上下文（Python tmdb_ctx dict）。
type tmdbCtx struct {
	Kind            string
	NeedsRepair     bool
	Plan            *tmdbPlan
	FolderCandidate *folderCandidate
}

type folderCandidate struct {
	Title string
	Year  *int
}

// tmdbPlan 是 _tmdb_plan_for_item 的计划。
type tmdbPlan struct {
	Op             string // details|search|none
	TMDBID         string
	Why            string // nfo|alias|stored
	Kind           string
	Name           string
	Year           *int
	ExistingID     string
	YearFromSuffix bool
	Lang           string
}

// libLang 是库级语言三项（_item_library_lang）。
type libLang struct {
	MetaLang   string // "" = 无覆盖（调用不带 lang，与旧签名逐字一致）
	PosterPref string
	Textless   bool
}

func (e *Env) itemLibLang(ctx context.Context, it *Item) libLang {
	out := libLang{PosterPref: "system"}
	lib, err := LoadLibrary(ctx, e.Pool, it.Int("library_id"))
	if err == nil && lib != nil {
		out.MetaLang = lib.MetadataLanguage
		out.PosterPref = lib.PosterLanguage
		out.Textless = lib.PosterTextlessFirst
		if out.PosterPref == "" {
			out.PosterPref = "system"
		}
		return out
	}
	// 读不到回落全局口径，绝不抛错（Python 同）。
	if e.TMDB != nil {
		out.PosterPref = e.TMDB.PosterLanguage(ctx)
	}
	if v, ok := e.sysValue(ctx, "tmdb_poster_textless_first", "0"); ok {
		out.Textless = truthyFlag(v)
	}
	return out
}

// FetchPre 是 _enrich_fetch_pre：阴性继承 → side → 纯继承 → NFO →
// 无文件分流 → 单集补拉 → plan + 封禁预搜索跳过。
// 返回 (fetched, ctx)；ctx 为 nil 表示 pre 已终结（纯继承或判死）。
func (e *Env) FetchPre(ctx context.Context, it *Item, sc *ScanContext, sf *ScanFile, inherit *InheritInfo, fc *folderCandidate) (*Fetched, *tmdbCtx) {
	f := &Fetched{OK: true}
	kind := it.Str("item_type")
	if kind != "series" && kind != "season" && kind != "episode" && kind != "movie" {
		kind = ""
	}

	// 阴性继承先于 side/NFO：父级已确认搜过没有，本集不再付挂载 IO。
	if inherit != nil && inherit.Negative && kind == "episode" {
		f.PureInherit = true
		f.InheritNegative = true
		e.noteStage("enrich_inherit_negative", 1)
		return f, nil
	}

	if sf != nil {
		// 1. side 图片 / 外挂字幕（失败只 debug，不挡主链路）
		side := sf.SideInfo(sc)
		f.Side = &side

		// 1.5 纯继承快路径：父级已 done、本集没有自己的 NFO。
		if inherit != nil && kind == "episode" && !sf.EpisodeHasOwnNFO(sc) {
			f.PureInherit = true
			e.noteStage("enrich_pure_inherit", 1)
			if err := e.fetchEpisodeTMDB(ctx, it, inherit, f); err != nil {
				// 瞬态上抛：整条进重试队列（apply 侧按 ok=False 处置，
				// 错误文案与 Python 的 TmdbTransientError 口径对齐）。
				f.OK = false
				f.Error = "tmdb transient, retry later"
			}
			return f, nil
		}

		// 2. NFO
		if kind != "" {
			f.NFO = FindNFO(sc, sf, kind)
		}
	} else if kind == "episode" && it.Str("upstream_source_id") != "" {
		// 上游托管单集无本地文件：父级具备继承条件时同纯继承语义。
		if envx.FlagZeroOnly(os.Getenv("ENRICH_UPSTREAM_EPISODE_INHERIT"), true) && inherit != nil {
			f.PureInherit = true
			e.noteStage("enrich_pure_inherit", 1)
			if err := e.fetchEpisodeTMDB(ctx, it, inherit, f); err != nil {
				f.OK = false
				f.Error = "tmdb transient, retry later"
			}
			return f, nil
		}
		e.Log.Debug("enrich upstream episode without file_path", slog.String("name", it.Name()))
	} else {
		switch {
		case it.Str("upstream_source_id") != "":
			e.Log.Debug("enrich upstream row without file_path", slog.String("name", it.Name()))
		case kind == "episode" || kind == "movie":
			// 真正需要本地文件却没有 → 判失败让退避重试。
			f.OK = false
			f.Error = "无 file_path，无法重建 ScanFile"
			return f, nil
		default:
			e.Log.Debug("enrich container row without file_path", slog.String("name", it.Name()))
		}
	}

	// 单集 TMDB 补拉：有自带 NFO 的单集（未走纯继承）也拉本集数据。
	if kind == "episode" && inherit != nil && !f.PureInherit && f.EpisodeTMDB == nil {
		if err := e.fetchEpisodeTMDB(ctx, it, inherit, f); err != nil {
			if tmdb.IsTransient(err) {
				f.OK = false
				f.Error = "tmdb transient, retry later"
				return f, nil
			}
		}
	}

	// NFO tmdb_id 无条件落 result。
	if f.NFO != nil && f.NFO.TmdbID != "" {
		f.TMDBID = f.NFO.TmdbID
	}
	needsRepair := it.RepairRequested()
	plan := e.tmdbPlan(ctx, it, f.NFO, kind, needsRepair)
	// 封禁预搜索跳过：注定走豆瓣兜底的 CJK 条目在封禁期不烧 TMDB 预搜索；
	// 降级激活时不延后、预搜索照常跑。repair 不跳过。
	if plan.Op == "search" && !needsRepair && e.doubanBanPresearchSkip(ctx, it, kind) {
		if e.BanDowngradeActive(ctx) {
			e.Log.Info("豆瓣封禁降级激活：不延后，TMDB 预搜索照常跑", slog.String("name", it.Name()))
		} else {
			f.OK = false
			f.DoubanBanned = true
			f.Error = "douban banned; tmdb pre-search skipped during ban"
			plan = &tmdbPlan{Op: "none"}
		}
	}
	return f, &tmdbCtx{Kind: kind, NeedsRepair: needsRepair, Plan: plan, FolderCandidate: fc}
}

// wantDetailsForNFO 是 NFO 分支的详情取数决策（tmdbPlan 与
// fetchPostMain 单条回退共用）：修复请求 / 缺海报 / 缺播出日期 /
// 缺 studios / 缺 networks（仅剧）任一成立就要取详情。studios
// 一项是 2026-12-09 残留修复补的：此前只认前三项，海报与播出
// 日期齐全的 NFO 行计划为 none、详情永不取，回填翻队也白跑
// （与 #187 修的 premiere_date 断腿同款——那次只补了日期，
// 漏了 studios）。networks 一项是 2026-12-09 播出平台 PR-2
// 补的：同款断腿，缺 networks 的剧同样计划为 none、详情永不
// 取。电影不认 networks（详情天生无该字段）。
// logo 两项是 2026-12-09 播出平台 PR-3 补的：同款断腿，
// 缺 studios_logos（剧/电影）或 networks_logos（仅剧）
// 的行同样要取详情，否则 logo 回填翻队白跑。
func wantDetailsForNFO(it *Item, needsRepair bool) bool {
	return needsRepair || !it.HasPoster() ||
		it.TimePtr("premiere_date") == nil ||
		strings.TrimSpace(it.Str("studios")) == "" ||
		networksMissing(it) ||
		studiosLogosMissing(it) || networksLogosMissing(it)
}

// tmdbPlanFor 是 _tmdb_plan_for_item（纯规划；别名索引走进程内缓存）。
func (e *Env) tmdbPlan(ctx context.Context, it *Item, nfo *NFOData, kind string, needsRepair bool) *tmdbPlan {
	lib := e.itemLibLang(ctx, it)
	name := it.Name()
	year := it.Year()
	suffixUsed := false
	if year == nil {
		if sy := tmdb.YearFromNameSuffix(name); sy != nil {
			year = sy
			suffixUsed = true
		}
	}
	if nfo != nil && nfo.TmdbID != "" {
		// 缺 studios 也要取详情（wantDetailsForNFO）：否则回填翻队
		// 把有海报的剧/电影翻回 pending 也白跑（2026-12-09 残留断腿）。
		if wantDetailsForNFO(it, needsRepair) && e.tmdbConfigured(ctx) {
			return &tmdbPlan{Op: "details", TMDBID: nfo.TmdbID, Why: "nfo", Kind: kind, Name: name, Year: year, Lang: lib.MetaLang}
		}
		return &tmdbPlan{Op: "none"}
	}
	if storedID := it.TmdbID(); storedID != "" && (kind == "series" || kind == "movie") {
		// 已存 id 分支（2026-12-09 日历断腿第二修）：rclone 挂载
		// 拿不到 NFO（LocalDir 只给 local 挂载设），NFO 分支是死
		// 代码；已绑定条目缺详情时直接按存的 id 取详情，不走按名
		// 搜索（搜索会命中错误 id，如“七宗罪”存 807、搜中 71018，
		// 再被降级从严＋复核门连详情一起丢弃）。已存 id 优先于
		// alias（alias 是给未绑定条目找 id 的）。与 NFO 分支同一
		// wantDetails 条件；已绑且已填好的行直接 none，不烧 TMDB。
		// networks 一项是 2026-12-09 播出平台 PR-2 补的（仅剧）：
		// 缺 networks 的剧同样要取详情，否则 networks 回填翻队白跑。
		// studios 一项是 2026-12-09 PR-1 收尾补的：缺 studios 的行
		// 同样要取详情，否则 studios 回填翻队白跑。
		// logo 两项是 2026-12-09 播出平台 PR-3 补的：同决策，
		// 缺 studios_logos（剧/电影）或 networks_logos（仅剧）
		// 的行同样要取详情，否则 logo 回填翻队白跑。
		wantDetails := needsRepair || !it.HasPoster() || it.TimePtr("premiere_date") == nil || networksMissing(it) || strings.TrimSpace(it.Str("studios")) == "" || studiosLogosMissing(it) || networksLogosMissing(it)
		if wantDetails && e.tmdbConfigured(ctx) {
			return &tmdbPlan{Op: "details", TMDBID: storedID, Why: "stored", Kind: kind, Name: name, Year: year, Lang: lib.MetaLang}
		}
		return &tmdbPlan{Op: "none"}
	}
	if e.tmdbConfigured(ctx) && (kind == "series" || kind == "movie") {
		if aliasID := e.aliasTMDBID(ctx, name); aliasID != "" {
			return &tmdbPlan{Op: "details", TMDBID: aliasID, Why: "alias", Kind: kind, Name: name, Year: year, Lang: lib.MetaLang}
		}
		return &tmdbPlan{Op: "search", Name: name, Year: year, Kind: kind, ExistingID: it.TmdbID(), YearFromSuffix: suffixUsed, Lang: lib.MetaLang}
	}
	return &tmdbPlan{Op: "none"}
}

func (e *Env) tmdbConfigured(ctx context.Context) bool {
	if e.TMDB == nil {
		return false
	}
	return e.TMDB.Configured(ctx)
}

// detailsWithLang 是 _details_with_lang：无库级覆盖走旧签名（不带 lang）。
func (e *Env) detailsWithLang(ctx context.Context, tmdbID, kind, lang string) (map[string]any, error) {
	if lang != "" {
		return e.TMDB.Details(ctx, tmdbID, kind, lang)
	}
	return e.TMDB.Details(ctx, tmdbID, kind)
}

// ---- 批量三轮（_run_tmdb_batch） ----

type batchOut struct {
	Hit       map[string]any
	Details   map[string]any
	Transient bool
}

// RunTMDBBatch 执行一组 plan 的三轮批量取数，返回 key→batchOut。
func (e *Env) RunTMDBBatch(ctx context.Context, plans map[string]*tmdbPlan, keys []string) map[string]*batchOut {
	out := map[string]*batchOut{}
	for _, k := range keys {
		out[k] = &batchOut{}
	}
	if len(keys) == 0 || e.TMDB == nil {
		return out
	}
	// Round 1: details
	var r1Keys []string
	var r1IDs []tmdb.BatchDetailsQuery
	for _, k := range keys {
		p := plans[k]
		if p.Op == "details" {
			r1Keys = append(r1Keys, k)
			r1IDs = append(r1IDs, tmdb.BatchDetailsQuery{ID: p.TMDBID, Kind: p.Kind, Lang: p.Lang})
		}
	}
	r1Details := map[string]map[string]any{}
	r1Transient := map[string]bool{}
	if len(r1IDs) > 0 {
		results, transientIdx := e.TMDB.BatchDetails(ctx, r1IDs)
		for i, k := range r1Keys {
			r1Details[k] = results[i]
			if transientIdx[i] {
				r1Transient[k] = true
			}
		}
	}
	// Round 2: search（含 stale alias 回退）
	var r2Keys []string
	var r2Queries []tmdb.BatchSearchQuery
	r2Stale := map[string]bool{}
	for _, k := range keys {
		p := plans[k]
		if p.Op == "search" {
			r2Keys = append(r2Keys, k)
			r2Queries = append(r2Queries, tmdb.BatchSearchQuery{Name: p.Name, Year: p.Year, Kind: p.Kind, Lang: p.Lang})
		} else if p.Op == "details" && p.Why == "alias" {
			if r1Details[k] == nil && !r1Transient[k] {
				r2Keys = append(r2Keys, k)
				r2Queries = append(r2Queries, tmdb.BatchSearchQuery{Name: p.Name, Year: p.Year, Kind: p.Kind, Lang: p.Lang})
				r2Stale[k] = true
			}
		}
	}
	r2Hits := map[string]map[string]any{}
	r2Transient := map[string]bool{}
	if len(r2Queries) > 0 {
		hits, transientIdx := e.TMDB.BatchSearch(ctx, r2Queries)
		for i, k := range r2Keys {
			r2Hits[k] = hits[i]
			if transientIdx[i] {
				r2Transient[k] = true
			}
		}
	}
	// Round 3: details for hits + existing_id fallback
	var r3Keys []string
	var r3IDs []tmdb.BatchDetailsQuery
	for _, k := range keys {
		hit, ok := r2Hits[k]
		if !ok {
			continue
		}
		p := plans[k]
		if hit != nil {
			r3Keys = append(r3Keys, k)
			r3IDs = append(r3IDs, tmdb.BatchDetailsQuery{ID: idStr(hit["id"]), Kind: p.Kind, Lang: p.Lang})
		} else if p.ExistingID != "" {
			r3Keys = append(r3Keys, k)
			r3IDs = append(r3IDs, tmdb.BatchDetailsQuery{ID: p.ExistingID, Kind: p.Kind, Lang: p.Lang})
		}
	}
	r3Details := map[string]map[string]any{}
	r3Transient := map[string]bool{}
	if len(r3IDs) > 0 {
		results, transientIdx := e.TMDB.BatchDetails(ctx, r3IDs)
		for i, k := range r3Keys {
			r3Details[k] = results[i]
			if transientIdx[i] {
				r3Transient[k] = true
			}
		}
	}
	for _, k := range keys {
		p := plans[k]
		if p.Op == "search" || r2Stale[k] {
			out[k].Hit = r2Hits[k]
			out[k].Details = r3Details[k]
			out[k].Transient = r2Transient[k] || r3Transient[k]
		} else {
			out[k].Details = r1Details[k]
			out[k].Transient = r1Transient[k]
		}
	}
	return out
}

// applyTMDBPlanResult 是 _apply_tmdb_plan_result。
func (e *Env) applyTMDBPlanResult(ctx context.Context, f *Fetched, it *Item, plan *tmdbPlan, bo *batchOut) {
	if bo.Transient {
		f.OK = false
		f.Error = "tmdb transient, retry later"
		return
	}
	switch {
	case plan.Op == "details" && plan.Why == "nfo":
		f.TMDBDetails = bo.Details
	case plan.Op == "details" && plan.Why == "stored":
		// 已存 id：必须自己置 TMDBID（NFO 分支不置是因为
		// FetchPre 已置过）。置后 gateCand == existing、
		// isNew=false，绑定复核门直接放行；无 hit，降级从严
		// 不拦截。详情取不到（404）时不接 alias 的 stale 回退
		//（与 NFO 一致）：回落按名搜索正是错误命中的来源，
		// 宁可本轮无详情，不绑错身份。
		f.TMDBID = plan.TMDBID
		f.TMDBDetails = bo.Details
	case plan.Op == "details" && plan.Why == "alias":
		e.noteStage("enrich_alias_hit", 1)
		if bo.Details != nil {
			f.TMDBID = plan.TMDBID
			f.TMDBDetails = bo.Details
		} else {
			e.noteStage("enrich_alias_stale", 1)
			e.Log.Warn("alias tmdb_id stale (TMDB 404), fallback to search",
				slog.String("tmdb_id", plan.TMDBID), slog.String("name", it.Name()))
			f.TMDBHit = bo.Hit
			if bo.Hit != nil && idStr(bo.Hit["id"]) != "" {
				f.TMDBID = idStr(bo.Hit["id"])
			}
			f.TMDBDetails = bo.Details
		}
	case plan.Op == "search":
		f.TMDBHit = bo.Hit
		f.TMDBDetails = bo.Details
	}
}

// tmdbWork 是 scanner._tmdb_work：同线程跑完搜索→详情。
// existingID 只在无命中且 wantDetails 时拉详情，不参与搜索。
func (e *Env) tmdbWork(ctx context.Context, needSearch bool, name string, year *int, kind, existingID string, wantDetails bool, lang string) (map[string]any, map[string]any, error) {
	var hit map[string]any
	var err error
	if needSearch {
		hit, err = e.TMDB.Search(ctx, name, year, kind, tmdb.SearchOptions{Lang: lang})
		if err != nil {
			return nil, nil, err
		}
	}
	var details map[string]any
	if hit != nil {
		if wantDetails {
			details, err = e.detailsWithLang(ctx, idStr(hit["id"]), kind, lang)
			if err != nil {
				return nil, nil, err
			}
		}
	} else if existingID != "" && wantDetails {
		details, err = e.detailsWithLang(ctx, existingID, kind, lang)
		if err != nil {
			return nil, nil, err
		}
	}
	return hit, details, nil
}

// FetchPost 是 _enrich_fetch_tmdb_post。bo != nil 时走批量结果应用，
// 否则走单条 _tmdb_work 路径。返回 f（原地修改）。
func (e *Env) FetchPost(ctx context.Context, it *Item, f *Fetched, tc *tmdbCtx, bo *batchOut) *Fetched {
	kind := tc.Kind
	lib := e.itemLibLang(ctx, it)
	early := e.fetchPostMain(ctx, it, f, tc, bo, lib)
	if early {
		return f
	}
	// 3.5 多源补缺：TMDB 已认出但字段仍缺时问一轮多源（失败轮次不问）。
	if f.OK {
		func() {
			defer func() { _ = recover() }()
			if e.shouldMultisourceFillMissing(ctx, it, kind, f) {
				if e.collectMultisourceGuarded(ctx, it, kind, f) {
					e.noteStage("enrich_multisource_fill", 1)
				} else {
					e.noteStage("enrich_multisource_fill_skip", 1)
				}
			}
		}()
	}
	// 4. 图片预热（IO 阶段）：演员头像口径与写库落 emby_people 同一份。
	castURLs := []string{}
	for _, c := range tmdb.CastList(e.TMDB.ImageBase(ctx), f.TMDBDetails, tmdb.CastLimit) {
		if c.Image != "" {
			castURLs = append(castURLs, c.Image)
		}
	}
	if len(castURLs) == 0 {
		for _, c := range f.DoubanCast {
			if c.Image != "" {
				castURLs = append(castURLs, c.Image)
			}
		}
	}
	if len(castURLs) == 0 {
		for _, c := range f.BangumiCast {
			if c.Image != "" {
				castURLs = append(castURLs, c.Image)
			}
		}
	}
	if len(castURLs) == 0 && f.Multisource != nil {
		for _, c := range f.Multisource.Cast {
			if c.Image != "" {
				castURLs = append(castURLs, c.Image)
			}
		}
	}
	var urls []string
	if e.TMDB != nil {
		for _, spec := range tmdb.ImageSpecs(e.TMDB.ImageBase(ctx), f.TMDBHit, f.TMDBDetails) {
			urls = append(urls, spec[1])
		}
	}
	if f.DoubanHit != nil && f.DoubanHit.Image != "" {
		urls = append(urls, f.DoubanHit.Image)
	}
	if f.BangumiHit != nil && f.BangumiHit.Image != "" {
		urls = append(urls, f.BangumiHit.Image)
	}
	if f.Multisource != nil {
		if p := mStr(f.Multisource.Fields, "poster"); p != "" {
			urls = append(urls, p)
		}
	}
	urls = append(urls, castURLs...)
	if PrewarmEnabled() {
		Prewarm(ctx, urls)
		f.ImagesPrewarmed = true
	}
	// 季海报 IO（Python 在 apply 内做；Go 写库阶段不碰网络，移到此处，
	// 偏差 D-S2-14）。
	e.fetchSeasonPosters(ctx, it, f)
	return f
}

// fetchPostMain 是 post 的主 try 段。返回 true 表示 Python 在此处
// return result（封禁直返），跳过 3.5 与预热。
func (e *Env) fetchPostMain(ctx context.Context, it *Item, f *Fetched, tc *tmdbCtx, bo *batchOut, lib libLang) (early bool) {
	kind := tc.Kind
	defer func() {
		if r := recover(); r != nil {
			e.Log.Warn("enrich fetch post panic", slog.Any("panic", r), slog.String("name", it.Name()))
			f.OK = false
			f.Error = trunc200Str(r)
			early = false
		}
	}()
	fail := func(err error) bool {
		e.Log.Warn("补全 TMDB 失败", slog.String("path", it.Str("file_path")), slog.Any("err", err))
		f.OK = false
		f.Error = trunc200(err.Error())
		return false
	}

	// 3. TMDB 本体
	if bo != nil {
		e.applyTMDBPlanResult(ctx, f, it, tc.Plan, bo)
	} else if f.NFO != nil && f.NFO.TmdbID != "" {
		tid := f.NFO.TmdbID
		f.TMDBID = tid
		// 缺 studios 也要取详情（与 tmdbPlan NFO 分支同决策，
		// 否则单条目段/批量关时的非批量回退照样断腿）。
		wantDetails := wantDetailsForNFO(it, tc.NeedsRepair) ||
			!(it.ImdbID() != "" && it.Str("aliases") != "")
		if wantDetails && e.tmdbConfigured(ctx) {
			_, det, err := e.tmdbWork(ctx, false, "", nil, kind, tid, true, lib.MetaLang)
			if err != nil {
				return fail(err)
			}
			f.TMDBDetails = det
		}
	} else if e.tmdbConfigured(ctx) && (kind == "series" || kind == "movie") {
		// 已存 id 分支（2026-12-09 日历断腿第二修，与 tmdbPlan
		// stored 分支同决策）：先按存的 id 直接取详情；取到则
		// 跳过 alias/search，取不到（404 得 nil）才落回现有流程。
		storedDone := false
		if storedID := it.TmdbID(); storedID != "" {
			// networks 一项是 2026-12-09 播出平台 PR-2 补的（仅剧，
			// 与 tmdbPlan stored 分支同决策）：缺 networks 的剧
			// 同样要取详情，否则 networks 回填翻队白跑。
			// studios 一项是 2026-12-09 PR-1 收尾补的（同决策）。
			// logo 两项是 2026-12-09 播出平台 PR-3 补的（同决策）：
			// 缺 studios_logos（剧/电影）或 networks_logos（仅剧）
			// 的行同样要取详情，否则 logo 回填翻队白跑。
			wantDetails := tc.NeedsRepair || !it.HasPoster() || it.TimePtr("premiere_date") == nil || networksMissing(it) || strings.TrimSpace(it.Str("studios")) == "" || studiosLogosMissing(it) || networksLogosMissing(it)
			if wantDetails {
				_, det, err := e.tmdbWork(ctx, false, "", nil, kind, storedID, true, lib.MetaLang)
				if err != nil {
					return fail(err)
				}
				if det != nil {
					f.TMDBID = storedID
					f.TMDBDetails = det
					storedDone = true
				}
			}
		}
		if !storedDone {
			if aliasID := e.aliasTMDBID(ctx, it.Name()); aliasID != "" {
				e.noteStage("enrich_alias_hit", 1)
				_, det, err := e.tmdbWork(ctx, false, "", nil, kind, aliasID, true, lib.MetaLang)
				if err != nil {
					return fail(err)
				}
				if det == nil {
					e.noteStage("enrich_alias_stale", 1)
					e.Log.Warn("alias tmdb_id stale (TMDB 404), fallback to search",
						slog.String("tmdb_id", aliasID), slog.String("name", it.Name()))
					hit, det2, err := e.tmdbWork(ctx, true, it.Name(), it.Year(), kind, "", true, lib.MetaLang)
					if err != nil {
						return fail(err)
					}
					f.TMDBHit = hit
					if hit != nil && idStr(hit["id"]) != "" {
						f.TMDBID = idStr(hit["id"])
					}
					f.TMDBDetails = det2
				} else {
					f.TMDBID = aliasID
					f.TMDBDetails = det
				}
			} else {
				hit, det, err := e.tmdbWork(ctx, true, it.Name(), it.Year(), kind, it.TmdbID(), true, lib.MetaLang)
				if err != nil {
					return fail(err)
				}
				f.TMDBHit = hit
				f.TMDBDetails = det
			}
		}
	}

	// 文件夹名并行候选重试：存名没搜中时用文件夹标题再搜一次。
	if fc := tc.FolderCandidate; fc != nil && (kind == "series" || kind == "movie") &&
		e.tmdbConfigured(ctx) && !f.DoubanBanned && f.TMDBHit == nil &&
		f.TMDBID == "" && it.TmdbID() == "" {
		year := fc.Year
		if year == nil {
			year = it.Year()
		}
		hit, det, err := e.tmdbWork(ctx, true, fc.Title, year, kind, "", true, lib.MetaLang)
		if err != nil {
			return fail(err)
		}
		if hit != nil {
			f.TMDBHit = hit
			f.TMDBDetails = det
			f.TMDBHitFolderTitle = fc.Title
			f.TMDBHitFolderYear = fc.Year
			e.noteStage("enrich_folder_candidate_hit", 1)
			e.Log.Info("文件夹名候选命中",
				slog.Int64("id", it.ID()), slog.String("stored", it.Name()),
				slog.String("folder", fc.Title), slog.String("tmdb_id", idStr(hit["id"])))
		}
	}

	// 降级从严：封禁降级期 TMDB 命中须标题+年份都对上（只筛 search 命中）。
	if e.BanDowngradeActive(ctx) && f.TMDBHit != nil {
		th := f.TMDBHit
		titles := []string{mStr(th, "title"), mStr(th, "name"), mStr(th, "original_title"), mStr(th, "original_name")}
		tYear := ""
		if d := mStr(th, "first_air_date"); d != "" {
			tYear = d
		} else {
			tYear = mStr(th, "release_date")
		}
		if len(tYear) > 4 {
			tYear = tYear[:4]
		}
		knownYear := KnownItemYear(it)
		strictOK := false
		for _, t := range titles {
			if t != "" && StrictHitOK(it.Name(), knownYear, t, tYear) {
				strictOK = true
				break
			}
		}
		if !strictOK && f.TMDBHitFolderTitle != "" {
			fy := f.TMDBHitFolderYear
			if fy == nil {
				fy = knownYear
			}
			for _, t := range titles {
				if t != "" && StrictHitOK(f.TMDBHitFolderTitle, fy, t, tYear) {
					strictOK = true
					break
				}
			}
		}
		if !strictOK {
			e.Log.Info("豆瓣封禁降级期 TMDB 命中从严丢弃",
				slog.String("name", it.Name()), slog.String("hit_title", firstNonEmpty(mStr(th, "title"), mStr(th, "name"))))
			f.TMDBHit = nil
			f.TMDBDetails = nil
			f.TMDBHitFolderTitle = ""
			f.TMDBHitFolderYear = nil
			f.TMDBStrictRejected = true
		}
	}

	// 绑定复核门：本轮新绑定在落库前过客观复核。
	if e.bindingGate(ctx, it, f, kind, lib) {
		// gate 内瞬态：ok=False 已置（tmdb transient, retry later）。
	}

	// 原语言海报预取（解析语言非 system 或无文字优先才请求）。
	if lib.PosterPref != "system" || lib.Textless {
		tid := ""
		if f.TMDBHit != nil {
			tid = idStr(f.TMDBHit["id"])
		}
		if tid == "" {
			tid = it.TmdbID()
		}
		if tid != "" && e.TMDB != nil {
			imgs, err := e.TMDB.ImagesWithLanguage(ctx, tid, kind, nil, lib.PosterPref, lib.Textless)
			if err != nil {
				f.TMDBImagesLang = nil
			} else {
				f.TMDBImagesLang = imgs
				f.TMDBPosterTextless1st = lib.Textless
			}
		}
	}

	// pre 阶段已判定封禁跳过：不再试豆瓣兜底，直接返回。
	if f.DoubanBanned {
		return true
	}

	// 豆瓣 rich 兜底 → 多源 / 轻量兜底链。
	if (kind == "series" || kind == "movie") && it.Str("tmdb_id") == "" && f.TMDBHit == nil {
		var fb string
		if e.BanDowngradeActive(ctx) {
			e.Log.Info("豆瓣封禁降级激活：跳过豆瓣 rich 兜底，走多源兜底", slog.String("name", it.Name()))
			f.BanDowngradeSkipDouban = true
			fb = ""
		} else {
			fb = e.doubanRichFallback(ctx, it, kind, f, "", nil)
			if fb == "" && tc.FolderCandidate != nil {
				fb = e.doubanRichFallback(ctx, it, kind, f, tc.FolderCandidate.Title, tc.FolderCandidate.Year)
				if fb == "hit" {
					e.noteStage("enrich_folder_candidate_hit", 1)
				}
			}
		}
		if fb == "banned" {
			f.OK = false
			f.DoubanBanned = true
			f.Error = "douban banned on fallback"
			return true
		}
		if fb == "hit" {
			// 豆瓣兜底已命中，不再走多源/轻量兜底。
		} else if e.UnifiedFallbackOn(ctx) {
			e.fallbackUnified(ctx, it, kind, f, tc.NeedsRepair)
		} else if e.tmdbConfigured(ctx) && !tc.NeedsRepair {
			func() {
				defer func() { _ = recover() }()
				if e.shouldMultisourceOnTMDBMiss(ctx, it, kind) {
					if e.collectMultisourceGuarded(ctx, it, kind, f) {
						e.noteStage("enrich_multisource_fallback", 1)
					} else {
						e.noteStage("enrich_fallback_skip", 1)
					}
				} else {
					e.noteStage("enrich_fallback_skip", 1)
				}
			}()
		} else {
			if e.collectMultisource(ctx, it, kind, f) {
				e.noteStage("enrich_multisource", 1)
			} else {
				e.altmetaLightFallback(ctx, it, kind, f)
			}
		}
	}
	return false
}

// bindingGate 是绑定复核门。返回 true 表示瞬态中断（f.OK 已置 false）。
func (e *Env) bindingGate(ctx context.Context, it *Item, f *Fetched, kind string, lib libLang) bool {
	var gateHit map[string]any
	if f.TMDBHit != nil {
		gateHit = f.TMDBHit
	}
	gateCand := f.TMDBID
	if gateCand == "" && gateHit != nil {
		gateCand = idStr(gateHit["id"])
	}
	existing := strings.TrimSpace(it.Str("tmdb_id"))
	var nfoTMDB string
	if f.NFO != nil {
		nfoTMDB = f.NFO.TmdbID
	}
	isNew := gateCand != "" && gateCand != existing
	if gateCand == "" || !isNew || (kind != "series" && kind != "movie") ||
		(nfoTMDB != "" && nfoTMDB == gateCand) || !e.tmdbConfigured(ctx) {
		return false
	}
	// 证据优先级：完整 details（有 id）> 现拉 details > 残缺退 hit 判 > 放行。
	var evidence map[string]any
	rawDetails := f.TMDBDetails
	switch {
	case rawDetails != nil && idStr(rawDetails["id"]) != "":
		evidence = rawDetails
	case rawDetails == nil:
		fresh, err := e.detailsWithLang(ctx, gateCand, kind, lib.MetaLang)
		if err != nil {
			if tmdb.IsTransient(err) {
				f.OK = false
				f.Error = "tmdb transient, retry later"
				return true
			}
			// 非瞬态错误等同查不到（details 为空走下方判拒路径需证据；
			// Python 现拉抛非瞬态异常会进外层 except 整条失败——此处
			// 按「无证据放行」处理，巡检兜底，偏差见 INVENTORY D-S2-15）。
		} else if fresh != nil {
			f.TMDBDetails = fresh
			evidence = fresh
		}
	default:
		if gateHit != nil && idStr(gateHit["id"]) != "" {
			evidence = gateHit
		}
	}
	if evidence == nil {
		return false
	}
	var reason string
	if f.TMDBHitFolderTitle != "" {
		if f.TMDBHitFolderYear != nil {
			reason = tmdb.BindingRejectReason(evidence, kind, f.TMDBHitFolderYear)
		} else {
			reason = BindingRejectReasonForItem(evidence, kind, it)
		}
	} else {
		reason = BindingRejectReasonForItem(evidence, kind, it)
	}
	if reason != "" {
		e.Log.Warn("绑定复核门拒绝",
			slog.Int64("id", it.ID()), slog.String("name", it.Name()),
			slog.String("tmdb_id", gateCand), slog.String("reason", reason))
		e.rejectGateHitWithExistingFallback(ctx, f, it, kind, reason, existing, lib)
		return false
	}
	// search 来源标题硬门。
	fromSearch := gateHit != nil && idStr(gateHit["id"]) != "" && idStr(gateHit["id"]) == gateCand
	if fromSearch {
		var extra []string
		if f.TMDBHitFolderTitle != "" {
			extra = []string{f.TMDBHitFolderTitle}
		}
		if tr := SearchBindingTitleRejectReason(evidence, it, extra); tr != "" {
			e.Log.Warn("绑定复核门拒绝（标题）",
				slog.Int64("id", it.ID()), slog.String("name", it.Name()),
				slog.String("tmdb_id", gateCand), slog.String("reason", tr))
			e.rejectGateHitWithExistingFallback(ctx, f, it, kind, tr, existing, lib)
			return false
		}
	}
	// 名字对账（仅记录）。
	detNames := []string{mStr(evidence, "name"), mStr(evidence, "title"), mStr(evidence, "original_name"), mStr(evidence, "original_title")}
	itemName := it.Name()
	if itemName != "" {
		anyName := false
		overlap := false
		for _, n := range detNames {
			if n != "" {
				anyName = true
				if strings.Contains(itemName, n) || strings.Contains(n, itemName) {
					overlap = true
				}
			}
		}
		if anyName && !overlap {
			e.Log.Info("绑定复核门名字对账无交集（仅记录）",
				slog.Int64("id", it.ID()), slog.String("name", itemName), slog.String("tmdb_id", gateCand))
		}
	}
	return false
}
