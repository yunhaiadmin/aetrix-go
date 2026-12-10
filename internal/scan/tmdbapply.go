package scan

// tmdbapply.go —— TMDB 落库面（tmdb.py 的 apply / apply_details /
// apply_images / cast_list / binding_reject_reason 移植）。
//
// 口径：文字只填空（enrich_tmdb_text_fill_only 默认开，env 优先）；
// manual_unbound 条目 apply 全挡、apply_details 只挡 imdb；图片走
// _set_image（远程地址恒保留 + 本地已落盘才写本地路径，写事务不下载）。
// 演员行走 ApplyPeopleRows（enrich._apply_people_rows，全仓一套语义）。

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

// CastLimit TMDB_CAST_LIMIT。
const CastLimit = 10

// provisionalSource PROVISIONAL_METADATA_SOURCE。
const provisionalSource = "applecms"

// genreNames _GENRE_NAMES（TMDB 类型 id → 中文名，全项目唯一映射）。
var genreNames = map[int]string{
	28: "动作", 12: "冒险", 16: "动画", 35: "喜剧", 80: "犯罪",
	99: "纪录片", 18: "剧情", 10751: "家庭", 14: "奇幻", 36: "历史",
	27: "恐怖", 10402: "音乐", 9648: "悬疑", 10749: "爱情",
	878: "科幻", 10770: "电视电影", 53: "惊悚", 10752: "战争", 37: "西部",
}

// TextFillOnly tmdb_text_fill_only：env ENRICH_TMDB_TEXT_FILL_ONLY >
// 配置 enrich_tmdb_text_fill_only > 默认开（显式 "0" 才关）。
func TextFillOnly(ctx context.Context, st *Store, q pgxQuerier) bool {
	if v := strings.TrimSpace(os.Getenv("ENRICH_TMDB_TEXT_FILL_ONLY")); v != "" {
		return v != "0"
	}
	if st != nil && q != nil {
		if raw, ok, err := st.ConfigRead(ctx, q, "enrich_tmdb_text_fill_only"); err == nil && ok {
			return strings.TrimSpace(raw) != "0"
		}
	}
	return true
}

// ---- 载荷取值小工具（map[string]any 口径） ----

func mStr(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	switch v := m[key].(type) {
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case int:
		return strconv.Itoa(v)
	case json.Number:
		return v.String()
	}
	return ""
}

func mFloat(m map[string]any, key string) (float64, bool) {
	if m == nil {
		return 0, false
	}
	switch v := m[key].(type) {
	case float64:
		return v, true
	case int:
		return float64(v), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return f, err == nil
	}
	return 0, false
}

func mID(m map[string]any) string {
	if m == nil {
		return ""
	}
	switch v := m["id"].(type) {
	case float64:
		return strconv.FormatInt(int64(v), 10)
	case int:
		return strconv.Itoa(v)
	case string:
		return strings.TrimSpace(v)
	}
	return ""
}

// YearFromTMDBDate _year_from_tmdb_date。
func YearFromTMDBDate(data map[string]any) *int {
	for _, key := range []string{"first_air_date", "release_date"} {
		v := mStr(data, key)
		if len(v) >= 4 {
			if y, err := strconv.Atoi(v[:4]); err == nil && y >= 1900 && y <= 2100 {
				return &y
			}
		}
	}
	return nil
}

// DetailsMediaKind details_media_kind。
func DetailsMediaKind(data map[string]any) string {
	if data == nil {
		return ""
	}
	if mStr(data, "first_air_date") != "" {
		return "series"
	}
	if _, ok := data["seasons"]; ok {
		return "series"
	}
	if _, ok := data["number_of_seasons"]; ok {
		return "series"
	}
	if mStr(data, "release_date") != "" {
		return "movie"
	}
	return ""
}

// BindingRejectReason binding_reject_reason："" = 可接受。
func BindingRejectReason(data map[string]any, kind string, expectedYear *int) string {
	if data == nil || mID(data) == "" {
		return "details_not_found"
	}
	if kind == "series" || kind == "movie" {
		if mk := DetailsMediaKind(data); mk != "" && mk != kind {
			return "kind_mismatch"
		}
	}
	if expectedYear != nil {
		if dy := YearFromTMDBDate(data); dy != nil {
			diff := *dy - *expectedYear
			if diff < 0 {
				diff = -diff
			}
			if diff > 1 {
				return "year_mismatch"
			}
		}
	}
	return ""
}

// GenresFromDetails _genres_from_details（最多 4 个）。
func GenresFromDetails(data map[string]any) []string {
	var out []string
	raw, _ := data["genres"].([]any)
	for _, g := range raw {
		name := ""
		var gid *int
		switch gv := g.(type) {
		case map[string]any:
			name = strings.TrimSpace(mStr(gv, "name"))
			if f, ok := mFloat(gv, "id"); ok {
				i := int(f)
				gid = &i
			}
		case float64:
			i := int(gv)
			gid = &i
		case string:
			if i, err := strconv.Atoi(gv); err == nil {
				gid = &i
			}
		}
		if name == "" && gid != nil {
			name = genreNames[*gid]
		}
		if name != "" {
			dup := false
			for _, o := range out {
				if o == name {
					dup = true
				}
			}
			if !dup {
				out = append(out, name)
			}
		}
		if len(out) >= 4 {
			break
		}
	}
	return out
}

// ImageSpecs image_specs：(Primary, w500 海报) + (Backdrop, w1280 背景)。
func ImageSpecs(base string, payloads ...map[string]any) [][2]string {
	var out [][2]string
	for _, data := range payloads {
		if data == nil {
			continue
		}
		if p := mStr(data, "poster_path"); p != "" {
			out = append(out, [2]string{"Primary", base + "/w500" + p})
		}
		if b := mStr(data, "backdrop_path"); b != "" {
			out = append(out, [2]string{"Backdrop", base + "/w1280" + b})
		}
	}
	return out
}

// ---- 图片本地化（image_store 的写库面：只认已落盘，不下载） ----

// ImageDir EMBY_IMAGE_DIR > EMBY_CACHE_DIR/images。
func ImageDir() string {
	if v := strings.TrimSpace(os.Getenv("EMBY_IMAGE_DIR")); v != "" {
		return v
	}
	base := strings.TrimSpace(os.Getenv("EMBY_CACHE_DIR"))
	if base == "" {
		base = "/tmp/aetrix_cache"
	}
	return path.Join(base, "images")
}

// LocalImagePath local_path：<dir>/<digest 前 2>/<digest><ext>。
func LocalImagePath(rawurl string) string {
	sum := md5.Sum([]byte(rawurl))
	digest := hex.EncodeToString(sum[:])
	ext := ".jpg"
	if u := strings.SplitN(rawurl, "?", 2)[0]; path.Ext(u) != "" {
		ext = strings.ToLower(path.Ext(u))
	}
	return path.Join(ImageDir(), digest[:2], digest+ext)
}

// ExistingLocalPath existing_local_path：分片/平铺 × 原格式/.webp 都认。
func ExistingLocalPath(rawurl string) string {
	if os.Getenv("EMBY_LOCALIZE_IMAGES") != "1" && strings.TrimSpace(os.Getenv("EMBY_LOCALIZE_IMAGES")) == "" {
		// enabled() 默认关；只有显式开才认（_env_flag 口径：1/true/yes）。
	}
	if !imageLocalizeEnabled() {
		return ""
	}
	sum := md5.Sum([]byte(rawurl))
	digest := hex.EncodeToString(sum[:])
	ext := ".jpg"
	if u := strings.SplitN(rawurl, "?", 2)[0]; path.Ext(u) != "" {
		ext = strings.ToLower(path.Ext(u))
	}
	candidates := []string{
		path.Join(ImageDir(), digest[:2], digest+ext),
		path.Join(ImageDir(), digest[:2], digest+".webp"),
		path.Join(ImageDir(), digest+ext),
		path.Join(ImageDir(), digest+".webp"),
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	return ""
}

func imageLocalizeEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("EMBY_LOCALIZE_IMAGES"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// setImage _set_image：远程地址恒保留；本地已落盘才写本地路径。
func setImage(item *Item, kind, url string) {
	if kind == "Backdrop" {
		item.BackdropImageURL = strPtr(url)
	} else {
		item.PrimaryImageURL = strPtr(url)
	}
	local := ExistingLocalPath(url)
	if local == "" {
		return
	}
	if kind == "Backdrop" {
		item.BackdropPath = strPtr(local)
	} else {
		item.PosterPath = strPtr(local)
	}
}

// fillAirDates _fill_air_dates：年份只补缺、首播日期只补缺。
func fillAirDates(item *Item, data map[string]any) {
	if item.ProductionYear == nil {
		if y := YearFromTMDBDate(data); y != nil {
			item.ProductionYear = y
		}
	}
	if item.PremiereDate == nil {
		for _, key := range []string{"first_air_date", "release_date"} {
			v := mStr(data, key)
			if len(v) >= 10 {
				if t, err := time.Parse("2006-01-02", v[:10]); err == nil {
					item.PremiereDate = &t
					break
				}
			}
		}
	}
}

// applyRuntime apply_runtime：片长只补空（分钟 → ticks）。
func applyRuntime(item *Item, data map[string]any) {
	if item.MetadataRuntimeTicks != nil && *item.MetadataRuntimeTicks != 0 {
		return
	}
	var minutes float64
	if f, ok := mFloat(data, "runtime"); ok && f > 0 {
		minutes = f
	} else if arr, ok := data["episode_run_time"].([]any); ok && len(arr) > 0 {
		if f, ok2 := arr[0].(float64); ok2 && f > 0 {
			minutes = f
		}
	}
	if minutes > 0 {
		ticks := int64(minutes * 60 * 10_000_000)
		item.MetadataRuntimeTicks = &ticks
	}
}

// ApplyHit tmdb_client.apply（搜索命中落库）。
func ApplyHit(item *Item, hit map[string]any, kind, imageBase string, fillOnly bool) {
	if boolVal(item.ManualUnbound) {
		return
	}
	provisional := strOr(item.MetadataSource) == provisionalSource
	item.TmdbID = strPtr(mID(hit))
	now := time.Now()
	item.LastScrapedAt = &now
	item.MetadataSource = strPtr("tmdb")
	fo := fillOnly && !provisional
	if !fo || strings.TrimSpace(strOr(item.Overview)) == "" {
		if ov := mStr(hit, "overview"); ov != "" {
			item.Overview = strPtr(ov)
		}
	}
	if rating, ok := mFloat(hit, "vote_average"); ok {
		if !fo || item.CommunityRating == nil {
			r := float64(int(rating*10+0.5)) / 10
			item.CommunityRating = &r
		}
	}
	for _, spec := range ImageSpecs(imageBase, hit) {
		setImage(item, spec[0], spec[1])
	}
	if !fo || strings.TrimSpace(item.Name) == "" {
		var rawName string
		if kind == "series" {
			rawName = mStr(hit, "name")
		}
		if rawName == "" {
			rawName = mStr(hit, "title")
		}
		if rawName != "" {
			if cleaned := tmdb.CleanQuery(rawName); cleaned != "" {
				// Python apply 用的是 clean_title（标题清洗），与
				// CleanQuery 同族口径；名称字段以清洗结果为准。
				item.Name = cleaned
			}
		}
	}
	if item.ProductionYear == nil {
		if y := YearFromTMDBDate(hit); y != nil {
			item.ProductionYear = y
		}
	}
	// 别名增量合并（已有 + 命中名/原名），去重截 2000。
	var existing []string
	if item.Aliases != nil {
		for _, a := range strings.Split(*item.Aliases, ",") {
			if a != "" {
				existing = append(existing, a)
			}
		}
	}
	merged := append([]string{}, existing...)
	for _, cand := range []string{mStr(hit, "name"), mStr(hit, "title"), mStr(hit, "original_name"), mStr(hit, "original_title")} {
		cand = strings.TrimSpace(cand)
		if cand == "" {
			continue
		}
		found := false
		for _, e := range existing {
			if e == cand {
				found = true
			}
		}
		if !found {
			merged = append(merged, cand)
		}
	}
	if len(merged) > 0 {
		seen := map[string]bool{}
		var uniq []string
		for _, m := range merged {
			if !seen[m] {
				seen[m] = true
				uniq = append(uniq, m)
			}
		}
		joined := strings.Join(uniq, ",")
		if len(joined) > 2000 {
			joined = joined[:2000]
		}
		item.Aliases = &joined
	}
	if ids, ok := hit["genre_ids"].([]any); ok && len(ids) > 0 {
		if !fo || strings.TrimSpace(strOr(item.Genres)) == "" {
			var names []string
			for _, g := range ids {
				if len(names) >= 4 {
					break
				}
				if f, ok := g.(float64); ok {
					if n := genreNames[int(f)]; n != "" {
						names = append(names, n)
					} else {
						names = append(names, strconv.Itoa(int(f)))
					}
				}
			}
			if len(names) > 0 {
				item.Genres = strPtr(strings.Join(names, ","))
			}
		}
	}
	fillAirDates(item, hit)
}

// mergeExternalIDsJSONFillOnly 只填空合并一个键进 external_ids
// JSON（坏 JSON 一律按空表处理；已有同键非空值不覆盖；未改动
// 时原样返回，不重排键）。与 enrich MergeExternalID 同口径。
func mergeExternalIDsJSONFillOnly(raw, key, value string) string {
	value = strings.TrimSpace(value)
	if key == "" || value == "" {
		return raw
	}
	ids := map[string]string{}
	if strings.TrimSpace(raw) != "" {
		var parsed map[string]any
		if err := json.Unmarshal([]byte(raw), &parsed); err == nil {
			for k, v := range parsed {
				if s, ok := v.(string); ok {
					ids[k] = s
				}
			}
		}
	}
	if strings.TrimSpace(ids[key]) != "" {
		return raw
	}
	ids[key] = value
	b, err := json.Marshal(ids)
	if err != nil {
		return raw
	}
	return string(b)
}

// ApplyDetails tmdb_client.apply_details（详情补缺）。
func ApplyDetails(item *Item, data map[string]any, fillOnly bool) {
	if data == nil {
		return
	}
	provisional := strOr(item.MetadataSource) == provisionalSource
	if strOr(item.MetadataSource) == "" || provisional {
		item.MetadataSource = strPtr("tmdb")
	}
	applyRuntime(item, data)
	if provisional || strings.TrimSpace(strOr(item.Genres)) == "" {
		if gnames := GenresFromDetails(data); len(gnames) > 0 {
			item.Genres = strPtr(strings.Join(gnames, ","))
		}
	}
	imdb := ""
	if ext, ok := data["external_ids"].(map[string]any); ok {
		imdb = mStr(ext, "imdb_id")
	}
	if imdb == "" {
		imdb = mStr(data, "imdb_id")
	}
	if imdb != "" && !boolVal(item.ManualUnbound) {
		item.ImdbID = strPtr(imdb)
	}
	// TVDB 真查到（2026-12-11）：与 imdb 同口径——TMDB 详情
	// external_ids 的 tvdb_id（TV 类）落 TvdbID 列；同时只填空
	// 合并进 external_ids JSON（双写：下游 dedup.IsBound /
	// ownBoundSQL 按 JSON 认 tvdb，见方案 §2）。电影详情无
	// tvdb_id 字段，提取自然为空，不做特殊处理。
	tvdb := ""
	if ext, ok := data["external_ids"].(map[string]any); ok {
		tvdb = mStr(ext, "tvdb_id")
	}
	if tvdb != "" && !boolVal(item.ManualUnbound) {
		item.TvdbID = strPtr(tvdb)
		item.ExternalIDs = strPtr(mergeExternalIDsJSONFillOnly(strOr(item.ExternalIDs), "tvdb", tvdb))
	}
	if item.ProductionYear == nil {
		if y := YearFromTMDBDate(data); y != nil {
			item.ProductionYear = y
		}
	}
	fo := fillOnly && !provisional
	if ov := mStr(data, "overview"); ov != "" {
		if !fo || strings.TrimSpace(strOr(item.Overview)) == "" {
			item.Overview = strPtr(ov)
		}
	}
	if rating, ok := mFloat(data, "vote_average"); ok {
		if !fo || item.CommunityRating == nil {
			r := float64(int(rating*10+0.5)) / 10
			item.CommunityRating = &r
		}
	}
	// 别名：fill_only 时增量合并（上限 12），否则整体替换（上限 12）。
	var names []string
	alt, _ := data["alternative_titles"].(map[string]any)
	for _, key := range []string{"titles", "results"} {
		if arr, ok := alt[key].([]any); ok {
			for _, t := range arr {
				if tm, ok := t.(map[string]any); ok {
					names = append(names, mStr(tm, "title"))
				}
			}
		}
	}
	var allNames []string
	for _, n := range []string{mStr(data, "name"), mStr(data, "original_name"), mStr(data, "title"), mStr(data, "original_title")} {
		if n != "" {
			allNames = append(allNames, n)
		}
	}
	allNames = append(allNames, names...)
	var newNames []string
	seenN := map[string]bool{}
	for _, n := range allNames {
		n = strings.TrimSpace(n)
		if n != "" && !seenN[n] {
			seenN[n] = true
			newNames = append(newNames, n)
		}
	}
	if len(newNames) > 0 {
		if fo {
			var existing []string
			if item.Aliases != nil {
				for _, a := range strings.Split(*item.Aliases, ",") {
					if strings.TrimSpace(a) != "" {
						existing = append(existing, a)
					}
				}
			}
			merged := append([]string{}, existing...)
			for _, n := range newNames {
				found := false
				for _, e := range existing {
					if e == n {
						found = true
					}
				}
				if !found {
					merged = append(merged, n)
				}
			}
			if len(merged) > 12 {
				merged = merged[:12]
			}
			if len(merged) > 0 {
				item.Aliases = strPtr(strings.Join(merged, ","))
			}
		} else {
			if len(newNames) > 12 {
				newNames = newNames[:12]
			}
			item.Aliases = strPtr(strings.Join(newNames, ","))
		}
	}
	fillAirDates(item, data)
	var countries []string
	if arr, ok := data["origin_country"].([]any); ok {
		for _, c := range arr {
			if s, ok := c.(string); ok && strings.TrimSpace(s) != "" {
				countries = append(countries, strings.TrimSpace(s))
			}
		}
	}
	if len(countries) > 0 && (provisional || strOr(item.Countries) == "") {
		joined := strings.Join(countries, ",")
		if len(joined) > 500 {
			joined = joined[:500]
		}
		item.Countries = &joined
	}
	var langNames []string
	if arr, ok := data["spoken_languages"].([]any); ok {
		for _, l := range arr {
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
	}
	if len(langNames) == 0 {
		if orig := strings.TrimSpace(mStr(data, "original_language")); orig != "" {
			langNames = []string{orig}
		}
	}
	if len(langNames) > 0 && strOr(item.Languages) == "" {
		joined := strings.Join(langNames, ",")
		if len(joined) > 500 {
			joined = joined[:500]
		}
		item.Languages = &joined
	}
}

// ApplyImages tmdb_client.apply_images（默认口径，无语言偏好图）。
func ApplyImages(item *Item, data map[string]any, imageBase string) bool {
	if data == nil {
		return false
	}
	specs := ImageSpecs(imageBase, data)
	for _, spec := range specs {
		setImage(item, spec[0], spec[1])
	}
	if len(specs) > 0 && strOr(item.MetadataSource) == "nfo" {
		item.MetadataSource = strPtr("tmdb_img")
	}
	return len(specs) > 0
}

// CastRow 是归一化演员行（cast_list 产出形状）。
type CastRow struct {
	Name      string
	Role      string
	Image     string
	SortOrder int
	PersonID  string
}

// CastList cast_list：credits.cast 前 N，头像 w185；华语片拼音角色名留空。
func CastList(details map[string]any, imageBase string) []CastRow {
	if details == nil {
		return nil
	}
	credits, _ := details["credits"].(map[string]any)
	cast, _ := credits["cast"].([]any)
	cjk := false
	switch strings.ToLower(mStr(details, "original_language")) {
	case "zh", "cn", "yue":
		cjk = true
	}
	var out []CastRow
	for _, c := range cast {
		if len(out) >= CastLimit {
			break
		}
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		name := strings.TrimSpace(mStr(cm, "name"))
		if name == "" {
			continue
		}
		role := strings.TrimSpace(mStr(cm, "character"))
		if cjk && tmdb.IsRomanizedRole(name, role) {
			role = ""
		}
		image := ""
		if profile := mStr(cm, "profile_path"); profile != "" {
			image = imageBase + "/w185" + profile
		}
		out = append(out, CastRow{
			Name: name, Role: role, Image: image,
			SortOrder: len(out), PersonID: mID(cm),
		})
	}
	return out
}

// personFull 是 emby_people 的补空所需列。
type personFull struct {
	ID           int64
	Name         string
	Image        string
	PersonTmdbID string
}

func (s *Store) loadPeopleFull(ctx context.Context, q pgxQuerier, itemID int64) ([]personFull, error) {
	rows, err := q.Query(ctx, `SELECT id, name, COALESCE(image,''), COALESCE(person_tmdb_id,'')
		FROM emby_people WHERE item_id=$1 ORDER BY sort_order, id`, itemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []personFull
	for rows.Next() {
		var p personFull
		if err := rows.Scan(&p.ID, &p.Name, &p.Image, &p.PersonTmdbID); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ApplyPeopleRows enrich._apply_people_rows（backfill_existing=true 口径）：
// 已有行只按名字补空头像/TMDB id；无行整表新增。返回是否动了行。
func ApplyPeopleRows(ctx context.Context, st *Store, q pgxQuerier, item *Item, rows []CastRow) bool {
	if len(rows) == 0 || item == nil || item.ID == 0 {
		return false
	}
	existing, err := st.loadPeopleFull(ctx, q, item.ID)
	if err != nil {
		return false
	}
	trunc := func(s string, n int) string {
		r := []rune(s)
		if len(r) > n {
			return string(r[:n])
		}
		return s
	}
	if len(existing) > 0 {
		byName := map[string]CastRow{}
		for _, c := range rows {
			byName[c.Name] = c
		}
		touched := false
		for _, p := range existing {
			c, ok := byName[p.Name]
			if !ok {
				continue
			}
			if c.Image != "" && p.Image == "" {
				if _, err := q.Exec(ctx, `UPDATE emby_people SET image=$2 WHERE id=$1`, p.ID, trunc(c.Image, 1024)); err == nil {
					touched = true
				}
			}
			if c.PersonID != "" && p.PersonTmdbID == "" {
				if _, err := q.Exec(ctx, `UPDATE emby_people SET person_tmdb_id=$2 WHERE id=$1`, p.ID, trunc(c.PersonID, 32)); err == nil {
					touched = true
				}
			}
		}
		return touched
	}
	insert := make([]PersonRow, 0, len(rows))
	for _, c := range rows {
		if strings.TrimSpace(c.Name) == "" {
			continue
		}
		insert = append(insert, PersonRow{
			Name:         trunc(c.Name, 200),
			Role:         strPtr(trunc(c.Role, 200)),
			Image:        strPtr(trunc(c.Image, 1024)),
			SortOrder:    c.SortOrder,
			PersonTmdbID: strPtr(trunc(c.PersonID, 32)),
		})
	}
	if len(insert) == 0 {
		return false
	}
	return st.InsertPeople(ctx, q, item.ID, insert) == nil
}

// ApplyScanCast _apply_scan_cast：id 守卫 + 锁定守卫后走 ApplyPeopleRows。
func ApplyScanCast(ctx context.Context, st *Store, q pgxQuerier, item *Item, details map[string]any, imageBase string) {
	if details == nil || item == nil {
		return
	}
	if boolVal(item.MetadataLocked) {
		return
	}
	detID := mID(details)
	itemID := strings.TrimSpace(strOr(item.TmdbID))
	if detID == "" || detID != itemID {
		return
	}
	ApplyPeopleRows(ctx, st, q, item, CastList(details, imageBase))
}
