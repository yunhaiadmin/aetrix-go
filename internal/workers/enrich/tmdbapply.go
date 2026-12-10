package enrich

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

// 本文件是 tmdb.py 的 apply 家族（apply / apply_details / apply_images /
// apply_episode / apply_runtime / _fill_air_dates）在 Item 上的落点。
// 图片写入一律经 imagestore.SetImage（写事务不发网络，与 Python
// _set_image 同口径）。

// ApplyRuntime 元数据片长只补空（apply_runtime）。
func ApplyRuntime(it *Item, details map[string]any) bool {
	ticks := tmdb.RuntimeTicksFrom(details)
	if ticks > 0 && it.Int("metadata_runtime_ticks") == 0 {
		it.Set("metadata_runtime_ticks", ticks)
		return true
	}
	return false
}

// FillAirDates 首播/上映日期只补缺项（_fill_air_dates）。
func FillAirDates(it *Item, data map[string]any) {
	year, premiere := tmdb.ExtractAirDates(data)
	if year != nil && it.Year() == nil {
		it.SetYear(*year)
	}
	if premiere != nil && it.TimePtr("premiere_date") == nil {
		it.Set("premiere_date", *premiere)
	}
}

// ApplyTmdbImages 把详情图片落到条目（apply_images），返回是否拿到图。
func (e *Env) ApplyTmdbImages(ctx context.Context, it *Item, data map[string]any, imagesLang map[string]any, textlessFirst bool) bool {
	if data == nil {
		return false
	}
	base := e.TMDB.ImageBase(ctx)
	specs := tmdb.ImageSpecs(base, data)
	if imagesLang != nil {
		var posters []map[string]any
		for _, p := range mList(imagesLang, "posters") {
			if pm, ok := p.(map[string]any); ok && mStr(pm, "file_path") != "" {
				posters = append(posters, pm)
			}
		}
		if len(posters) > 0 {
			picked := tmdb.PickPrimaryPoster(posters, textlessFirst)
			langPoster := base + "/w500" + mStr(picked, "file_path")
			var rest [][2]string
			for _, s := range specs {
				if s[0] != "Primary" {
					rest = append(rest, s)
				}
			}
			specs = append([][2]string{{"Primary", langPoster}}, rest...)
		}
	}
	for _, s := range specs {
		SetImage(ctx, it, s[0], s[1])
	}
	if len(specs) > 0 && it.MetadataSource() == "nfo" {
		it.SetMetadataSource("tmdb_img")
	}
	return len(specs) > 0
}

// joinStudios 公司名拼接：裸逗号连接，总长按整名粒度钳 500
// （与 ApplyTmdbDetails 里 countries / languages 的 500 上限
// 同口径，但不切半个公司名——studios 是 facet 来源，半截名
// 会变成假工作室）。
func joinStudios(names []string) string {
	if len(names) == 0 {
		return ""
	}
	joined := names[0]
	for _, n := range names[1:] {
		if len(joined)+1+len(n) > 500 {
			break
		}
		joined += "," + n
	}
	return joined
}

// FillStudios 把详情的出品公司落 studios（只填空，绝不覆盖
// 已有值——含 NFO 来源的存量）。拼接口径与 NFO 写入
// （ApplyNFO 的 strings.Join(data.Studios, ",")）及存量文本
// 逐字一致（裸逗号）。返回是否写入。
func FillStudios(it *Item, data map[string]any) bool {
	if data == nil || strings.TrimSpace(it.Str("studios")) != "" {
		return false
	}
	names := tmdb.StudiosFromDetails(data)
	if len(names) == 0 {
		return false
	}
	it.Set("studios", joinStudios(names))
	return true
}

// joinNetworks 网络名拼接：与 joinStudios 同口径（裸逗号连接，
// 总长按整名粒度钳 500，不切半个网络名——networks 是 facet
// 来源，半截名会变成假平台）。
func joinNetworks(names []string) string {
	if len(names) == 0 {
		return ""
	}
	joined := names[0]
	for _, n := range names[1:] {
		if len(joined)+1+len(n) > 500 {
			break
		}
		joined += "," + n
	}
	return joined
}

// networksMissing 是 networks 缺失判定（仅剧）：TMDB 详情里
// networks 只在电视剧详情里有，电影详情天生无该字段——电影
// 的 networks 空是正常态，绝不能算缺失（否则每部电影每轮
// 都取详情烧配额）。单集/季亦不认（网络是剧级属性）。
func networksMissing(it *Item) bool {
	return it.Str("item_type") == "series" &&
		strings.TrimSpace(it.Str("networks")) == ""
}

// FillNetworks 把详情的播出网络落 networks（只填空，绝不覆盖
// 已有值）。电影详情无 networks 字段时不写（空是正常态）。
// networks 绝不许写进 studios 列，studios 语义一字不改。
// 返回是否写入。
func FillNetworks(it *Item, data map[string]any) bool {
	if data == nil || strings.TrimSpace(it.Str("networks")) != "" {
		return false
	}
	names := tmdb.NetworksFromDetails(data)
	if len(names) == 0 {
		return false
	}
	it.Set("networks", joinNetworks(names))
	return true
}

// joinLogos 是 logo_path 拼接：裸逗号连接、空位保留（空串即
// 该位公司/网络无 logo），总长按整条粒度钳 500（与
// joinStudios/joinNetworks 同口径）。调用方须先把 logos 截到
// 与名单存活条目数一致，位置才一一对应。
func joinLogos(logos []string) string {
	if len(logos) == 0 {
		return ""
	}
	joined := logos[0]
	for _, l := range logos[1:] {
		if len(joined)+1+len(l) > 500 {
			break
		}
		joined += "," + l
	}
	return joined
}

// logosAlignedJoin 按名单拼接后的存活条目数对齐 logo：先用
// joinNames 把名单按 500 字节整名截断、数出存活条目，再取
// logos 前同样多条拼接。返回（拼接串，是否有任一非空 logo）。
// 名单与 logo 均源自同一详情数组、同序同去重，长度本就相等；
// min 是防御性兜底。读侧按位 zip，短了只当尾部无 logo。
func logosAlignedJoin(joinNames func([]string) string, names, logos []string) (string, bool) {
	joined := joinNames(names)
	n := strings.Count(joined, ",") + 1
	if n > len(logos) {
		n = len(logos)
	}
	anyLogo := false
	for _, l := range logos[:n] {
		if strings.TrimSpace(l) != "" {
			anyLogo = true
			break
		}
	}
	if !anyLogo {
		return "", false
	}
	return joinLogos(logos[:n]), true
}

// FillStudiosLogos 把详情的出品公司 logo 落 studios_logos
// （只填空，绝不覆盖已有值）。与 studios 名单位置一一对应、
// 空 logo 以空位保留；全站无一 logo 时不写（不写空串占位，
// 免得把列标成已填、堵死以后 TMDB 补 logo 的路）。
// 与 FillStudios 独立：studios 已有值（NFO 来源）的行同样
// 可以只补 logo。返回是否写入。
func FillStudiosLogos(it *Item, data map[string]any) bool {
	if data == nil || strings.TrimSpace(it.Str("studios_logos")) != "" {
		return false
	}
	names := tmdb.StudiosFromDetails(data)
	if len(names) == 0 {
		return false
	}
	joined, ok := logosAlignedJoin(joinStudios, names, tmdb.StudiosLogosFromDetails(data))
	if !ok {
		return false
	}
	it.Set("studios_logos", joined)
	return true
}

// FillNetworksLogos 把详情的播出网络 logo 落 networks_logos
// （只填空，绝不覆盖已有值）。口径与 FillStudiosLogos 同款：
// 位置与 networks 名单一—一对应、空位保留、全无 logo 不写。
// 电影详情天生无 networks 字段时不写。返回是否写入。
func FillNetworksLogos(it *Item, data map[string]any) bool {
	if data == nil || strings.TrimSpace(it.Str("networks_logos")) != "" {
		return false
	}
	names := tmdb.NetworksFromDetails(data)
	if len(names) == 0 {
		return false
	}
	joined, ok := logosAlignedJoin(joinNetworks, names, tmdb.NetworksLogosFromDetails(data))
	if !ok {
		return false
	}
	it.Set("networks_logos", joined)
	return true
}

// studiosLogosMissing 是 studios logo 缺失判定（剧/电影）：
// studios_logos 列空即缺。单集/季不认（logo 是剧/影级属性）。
func studiosLogosMissing(it *Item) bool {
	t := it.Str("item_type")
	return (t == "series" || t == "movie") &&
		strings.TrimSpace(it.Str("studios_logos")) == ""
}

// networksLogosMissing 是 networks logo 缺失判定（仅剧，
// 与 networksMissing 同口径）：电影详情天生无 networks 字段，
// networks_logos 空是正常态，绝不能算缺失。
func networksLogosMissing(it *Item) bool {
	return it.Str("item_type") == "series" &&
		strings.TrimSpace(it.Str("networks_logos")) == ""
}

// ApplyTmdbDetails 把详情落到条目（apply_details，只补缺项）。
func (e *Env) ApplyTmdbDetails(ctx context.Context, it *Item, data map[string]any) {
	if data == nil {
		return
	}
	provisional := it.MetadataSource() == tmdb.ProvisionalMetadataSource
	if it.MetadataSource() == "" || provisional {
		it.SetMetadataSource("tmdb")
	}
	ApplyRuntime(it, data)
	if provisional || strings.TrimSpace(it.Genres()) == "" {
		if names := tmdb.GenresFromDetails(data); len(names) > 0 {
			it.SetGenres(strings.Join(names, ","))
		}
	}
	FillStudios(it, data)
	FillNetworks(it, data)
	FillStudiosLogos(it, data)
	FillNetworksLogos(it, data)
	imdb := mStr(mMap(data, "external_ids"), "imdb_id")
	if imdb == "" {
		imdb = mStr(data, "imdb_id")
	}
	if imdb != "" && !it.Bool("manual_unbound") {
		it.SetImdbID(imdb)
	}
	// TVDB 真查到（2026-12-11）：TMDB 详情 external_ids 自带
	// tvdb_id（TV 类），与 imdb 同口径落列；同时只填空合并进
	// external_ids JSON（双写：下游 ownProviderIDs / ownBoundSQL /
	// dedup.IsBound 按 JSON 认 tvdb，见方案 §2）。
	tvdb := mStr(mMap(data, "external_ids"), "tvdb_id")
	if tvdb != "" && !it.Bool("manual_unbound") {
		it.SetTvdbID(tvdb)
		it.MergeExternalID("tvdb", tvdb)
	}
	if it.Year() == nil {
		if y := tmdb.YearFromTMDBDate(data); y != nil {
			it.SetYear(*y)
		}
	}
	fillOnly := e.TMDB.TextFillOnly(ctx) && !provisional
	if ov := mStr(data, "overview"); ov != "" &&
		(!fillOnly || strings.TrimSpace(it.Overview()) == "") {
		it.SetOverview(ov)
	}
	if rating := mFloat(data, "vote_average"); rating != nil &&
		(!fillOnly || it.Rating() == nil) {
		it.SetRating(round1(*rating))
	}
	// 别名：name/original_name/title/original_title + alternative_titles。
	var names []string
	for _, k := range []string{"name", "original_name", "title", "original_title"} {
		if v := mStr(data, k); v != "" {
			names = append(names, v)
		}
	}
	alt := mMap(data, "alternative_titles")
	for _, key := range []string{"titles", "results"} {
		for _, t := range mList(alt, key) {
			if tm, ok := t.(map[string]any); ok {
				if v := mStr(tm, "title"); v != "" {
					names = append(names, v)
				}
			}
		}
	}
	if len(names) > 0 {
		seen := map[string]bool{}
		var dedup []string
		for _, n := range names {
			n = strings.TrimSpace(n)
			if n != "" && !seen[n] {
				seen[n] = true
				dedup = append(dedup, n)
			}
		}
		if fillOnly {
			// 增量合并（保留已有、追加新增，上限 12 条——apply_details 口径）
			var existing []string
			for _, a := range strings.Split(it.Str("aliases"), ",") {
				if strings.TrimSpace(a) != "" {
					existing = append(existing, a)
				}
			}
			merged := append([]string{}, existing...)
			for _, n := range dedup {
				found := false
				for _, x := range existing {
					if x == n {
						found = true
						break
					}
				}
				if !found {
					merged = append(merged, n)
				}
			}
			if len(merged) > 0 {
				if len(merged) > 12 {
					merged = merged[:12]
				}
				it.Set("aliases", strings.Join(merged, ","))
			}
		} else if len(dedup) > 0 {
			if len(dedup) > 12 {
				dedup = dedup[:12]
			}
			it.Set("aliases", strings.Join(dedup, ","))
		}
	}
	FillAirDates(it, data)
	var countries []string
	for _, c := range mList(data, "origin_country") {
		if s, ok := c.(string); ok && strings.TrimSpace(s) != "" {
			countries = append(countries, strings.TrimSpace(s))
		}
	}
	if len(countries) > 0 && (provisional || it.Str("countries") == "") {
		v := strings.Join(countries, ",")
		if len(v) > 500 {
			v = v[:500]
		}
		it.Set("countries", v)
	}
	var langNames []string
	for _, l := range mList(data, "spoken_languages") {
		if lm, ok := l.(map[string]any); ok {
			n := strings.TrimSpace(mStr(lm, "english_name"))
			if n == "" {
				n = strings.TrimSpace(mStr(lm, "name"))
			}
			if n != "" {
				langNames = append(langNames, n)
			}
		}
	}
	if len(langNames) == 0 {
		if orig := strings.TrimSpace(mStr(data, "original_language")); orig != "" {
			langNames = []string{orig}
		}
	}
	if len(langNames) > 0 && it.Str("languages") == "" {
		v := strings.Join(langNames, ",")
		if len(v) > 500 {
			v = v[:500]
		}
		it.Set("languages", v)
	}
}

// ApplyTmdbHit 把搜索命中落到条目（apply）。
func (e *Env) ApplyTmdbHit(ctx context.Context, it *Item, hit map[string]any, kind string) {
	if it.Bool("manual_unbound") || hit == nil {
		return
	}
	provisional := it.MetadataSource() == tmdb.ProvisionalMetadataSource
	it.SetTmdbID(idStr(hit["id"]))
	now := time.Now()
	it.Set("last_scraped_at", now)
	it.SetMetadataSource("tmdb")
	fillOnly := e.TMDB.TextFillOnly(ctx) && !provisional
	if !fillOnly || strings.TrimSpace(it.Overview()) == "" {
		if ov := mStr(hit, "overview"); ov != "" {
			it.SetOverview(ov)
		}
	}
	if rating := mFloat(hit, "vote_average"); rating != nil &&
		(!fillOnly || it.Rating() == nil) {
		it.SetRating(round1(*rating))
	}
	base := e.TMDB.ImageBase(ctx)
	for _, s := range tmdb.ImageSpecs(base, hit) {
		SetImage(ctx, it, s[0], s[1])
	}
	if !fillOnly || strings.TrimSpace(it.Name()) == "" {
		var raw string
		if kind == "series" {
			raw = mStr(hit, "name")
		} else {
			raw = mStr(hit, "title")
		}
		if raw != "" {
			if cleaned := tmdb.CleanTitle(raw); cleaned != "" {
				it.SetName(cleaned)
			}
		}
	}
	if it.Year() == nil {
		if y := tmdb.YearFromTMDBDate(hit); y != nil {
			it.SetYear(*y)
		}
	}
	mergeAliases(it, mStr(hit, "name"), mStr(hit, "title"),
		mStr(hit, "original_name"), mStr(hit, "original_title"))
	genreIDs := mList(hit, "genre_ids")
	if len(genreIDs) > 0 && (!fillOnly || strings.TrimSpace(it.Genres()) == "") {
		var names []string
		for _, g := range genreIDs {
			if len(names) >= 4 {
				break
			}
			id := 0
			switch v := g.(type) {
			case float64:
				id = int(v)
			case int:
				id = v
			}
			if n, ok := tmdb.GenreNames[id]; ok {
				names = append(names, n)
			} else {
				names = append(names, strconv.Itoa(id))
			}
		}
		it.SetGenres(strings.Join(names, ","))
	}
	FillAirDates(it, hit)
}

// ApplyEpisodeTmdb 把单集 TMDB 数据落到条目（TmdbClient.apply_episode）。
// fields 为分项开关（title/overview/still），返回 (是否有更新, still 路径)。
// 播出日期（2026-12-09 日历数据落地 W1）：air_date 非空且 premiere_date
// 为空时写 premiere_date，只填空、非法值丢弃；不走 title/overview/still
// 三开关（缺日期的单集三开关全关也要拉取写回）；metadata_locked 与
// manual_unbound 行不写 TMDB 来源日期。
func ApplyEpisodeTmdb(it *Item, data map[string]any, fields map[string]bool) (bool, string) {
	updated := false
	stillPath := ""
	if data == nil {
		return false, ""
	}
	enabled := map[string]bool{"title": true, "overview": true, "still": true}
	for k, v := range fields {
		if _, ok := enabled[k]; ok {
			enabled[k] = v
		}
	}
	tmdbName := strings.TrimSpace(mStr(data, "name"))
	isPlaceholder := tmdbName == "" ||
		strings.HasPrefix(strings.ToLower(tmdbName), "episode ") ||
		episodePlaceholderRe.MatchString(tmdbName)
	current := strings.TrimSpace(it.Name())
	isGeneric := tmdb.IsPlaceholderEpisodeTitle(current)
	if enabled["title"] && !isPlaceholder && isGeneric {
		if cleaned := tmdb.CleanTitle(tmdbName); cleaned != "" {
			it.SetName(cleaned)
			it.Set("sort_name", MakeSortName(cleaned))
			updated = true
		}
	}
	ov := strings.TrimSpace(mStr(data, "overview"))
	if enabled["overview"] && ov != "" && strings.TrimSpace(it.Overview()) == "" {
		it.SetOverview(ov)
		updated = true
	}
	if ApplyRuntime(it, data) {
		updated = true
	}
	if !it.Bool("metadata_locked") && !it.Bool("manual_unbound") {
		if airDate := tmdb.EpisodeAirDate(data); airDate != nil && it.TimePtr("premiere_date") == nil {
			it.Set("premiere_date", *airDate)
			updated = true
		}
	}
	if enabled["still"] {
		if sp := mStr(data, "still_path"); sp != "" {
			stillPath = sp
		}
	}
	return updated, stillPath
}
