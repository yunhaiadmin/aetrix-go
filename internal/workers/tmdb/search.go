// TMDB 搜索管线：复刻 cedar-stack tmdb.py 的 _search_raw / search /
// search_candidates / find_by_imdb / batch_search / batch_details。
// 置信打分在 norm.go（HitScore）。批量走 errgroup + SetLimit(8)，
// 与 Python ThreadPoolExecutor(max_workers=8) 同并发度；单项异常
// 隔离、瞬态下标单独回传（return_transient 口径）。
package tmdb

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/errgroup"
	"github.com/yunhaiadmin/aetrix-go/internal/singleflight"
)

// languageOptions 见 client.go（zh-CN/zh-TW/en-US/ja-JP）。
var movieDBFallbackLanguages = []string{"zh-CN", "zh-HK", "zh-TW", "ja-JP", "en-US"}

// fallbackMaxLangs TMDB_FALLBACK_MAX_LANGS：env 覆盖、默认 2、钳 [0,5]。
func fallbackMaxLangs() int {
	n := 2
	if v := strings.TrimSpace(os.Getenv("TMDB_FALLBACK_MAX_LANGS")); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil {
			n = parsed
		}
	}
	if n < 0 {
		n = 0
	}
	if n > len(movieDBFallbackLanguages) {
		n = len(movieDBFallbackLanguages)
	}
	return n
}

// LanguageFallbackChain 语言 fallback 链：首选打头 + 备选（去重、深度受限）。
func (c *Client) LanguageFallbackChain(ctx context.Context, preferred string) []string {
	head := preferred
	if !languageOptions[head] {
		head = c.PreferredLanguage(ctx)
	}
	chain := []string{head}
	maxLangs := fallbackMaxLangs()
	for _, lang := range movieDBFallbackLanguages {
		if len(chain) > maxLangs {
			break
		}
		dup := false
		for _, x := range chain {
			if x == lang {
				dup = true
				break
			}
		}
		if !dup {
			chain = append(chain, lang)
		}
	}
	return chain
}

// searchChain search() 用的语言链（_search_chain）。
func (c *Client) searchChain(ctx context.Context, lang string) []string {
	if languageOptions[lang] {
		return c.LanguageFallbackChain(ctx, lang)
	}
	return c.LanguageFallbackChain(ctx, "")
}

var searchSF singleflight.Group

// SearchRaw 原始搜索（_search_raw）：L1 → L2 磁盘 → 单飞发请求。
// 瞬态失败抛 *ErrTransient（不写缓存）；未配置/全 key 401 同样瞬态；
// 其余非瞬态 4xx 返回空结果并写 L1 短缓存（不写 L2）。
func (c *Client) SearchRaw(ctx context.Context, query string, year *int, kind, lang string) ([]any, error) {
	endpoint := "movie"
	if kind == "series" {
		endpoint = "tv"
	}
	norm := normTextBase(query)
	if lang == "" {
		lang = c.PreferredLanguage(ctx)
	}
	y := 0
	if year != nil {
		y = *year
	}
	l1Key := fmt.Sprintf("search|%s|%s|%d|%s", endpoint, norm, y, lang)
	if v, ok := c.cacheGet(l1Key); ok {
		if arr, ok := v.([]any); ok {
			return arr, nil
		}
		return nil, nil
	}
	if c.cache != nil {
		if hit, results := c.cache.LoadSearch(endpoint, norm, y, lang); hit {
			c.cachePut(l1Key, results)
			return results, nil
		}
	}
	v, err, _ := searchSF.Do(l1Key, func() (any, error) {
		ctx, cancel := flightCtx(ctx)
		defer cancel()
		if v2, ok := c.cacheGet(l1Key); ok {
			if arr, ok := v2.([]any); ok {
				return arr, nil
			}
			return nil, nil
		}
		if c.cache != nil {
			if hit, results := c.cache.LoadSearch(endpoint, norm, y, lang); hit {
				c.cachePut(l1Key, results)
				return results, nil
			}
		}
		params := map[string]string{"language": lang, "query": query}
		if y != 0 {
			if endpoint == "tv" {
				params["first_air_date_year"] = strconv.Itoa(y)
			} else {
				params["year"] = strconv.Itoa(y)
			}
		}
		data, status, err := c.getWithStatus(ctx, "/search/"+endpoint, params)
		if err != nil {
			return nil, err
		}
		if data != nil {
			if rawResults, has := data["results"]; has {
				results, _ := rawResults.([]any)
				if results == nil {
					results = []any{}
				}
				if c.cache != nil {
					c.cache.SaveSearch(endpoint, norm, y, results, lang, data)
				}
				c.cachePut(l1Key, results)
				return results, nil
			}
			// HTTP 成功但无 results 数组的错误载荷：按瞬态抛。
			return nil, transientf("TMDB 搜索响应异常（无 results 数组）: %s", query)
		}
		if status == 401 || status == 0 {
			return nil, transientf("TMDB 搜索未执行（status=%d：未配置或全部 key 401）: %s", status, query)
		}
		empty := []any{}
		c.cachePut(l1Key, empty)
		return empty, nil
	})
	if err != nil {
		return nil, err
	}
	if arr, ok := v.([]any); ok {
		return arr, nil
	}
	return nil, nil
}

// SearchOptions 对应 search() 的 loose_ok / lang 可选参数。
type SearchOptions struct {
	LooseOK bool
	Lang    string
}

// Search 智能搜索（search()）：语言链 × 候选 × 置信打分，只返回
// 高置信命中（map 即 hit 原始载荷）；无命中返回 (nil, nil)；
// 全部候选瞬态失败且无命中时返回 *ErrTransient。
func (c *Client) Search(ctx context.Context, name string, year *int, kind string, opts SearchOptions) (map[string]any, error) {
	var looseQuery string
	if opts.LooseOK {
		looseQuery = NormalizeNameLoose(name)
	}
	cands := func() []searchCand {
		cs := SearchCandidatesQueries(name, year)
		if looseQuery != "" {
			dup := false
			for _, cd := range cs {
				if cd.Query == looseQuery {
					dup = true
					break
				}
			}
			if !dup {
				cs = append(cs, searchCand{Query: looseQuery, FuzzyOK: false})
			}
		}
		return cs
	}
	var aliasPool []map[string]any
	poolSeen := map[string]bool{}
	noteHit := func(hit map[string]any, firstLang bool) {
		if !firstLang || hit == nil {
			return
		}
		idv, ok := hit["id"]
		if !ok || idv == nil {
			return
		}
		key := fmt.Sprintf("%v", idv)
		if poolSeen[key] {
			return
		}
		poolSeen[key] = true
		aliasPool = append(aliasPool, hit)
	}
	type bestT struct {
		sc  score
		hit map[string]any
	}
	firstLang := true
	for _, chainLang := range c.searchChain(ctx, opts.Lang) {
		var best *bestT
		var transientErr error
		for _, cd := range cands() {
			if best != nil && best.sc.Tier == 2 {
				break
			}
			results, err := c.SearchRaw(ctx, cd.Query, year, kind, chainLang)
			if err != nil {
				if IsTransient(err) && transientErr == nil {
					transientErr = err
				}
				continue
			}
			for i, rawHit := range results {
				if i >= 10 {
					break
				}
				hit, _ := rawHit.(map[string]any)
				if hit == nil {
					continue
				}
				noteHit(hit, firstLang)
				sc := HitScore(name, cd.Query, hit, cd.FuzzyOK, year)
				if sc == nil && looseQuery != "" && cd.Query == looseQuery {
					for _, k := range []string{"name", "title", "original_name", "original_title"} {
						if hv, ok := hit[k].(string); ok && hv != "" && NormalizeNameLoose(hv) == looseQuery {
							s2 := confirmYear(score{Tier: 2, Rank: len([]rune(looseQuery))}, year, hit)
							sc = &s2
							break
						}
					}
				}
				if sc != nil && (best == nil || sc.greater(best.sc)) {
					best = &bestT{sc: *sc, hit: hit}
				}
			}
		}
		if best != nil {
			return best.hit, nil
		}
		if year != nil && *year != 0 {
			for _, cd := range cands() {
				results, err := c.SearchRaw(ctx, cd.Query, nil, kind, opts.Lang)
				if err != nil {
					if IsTransient(err) && transientErr == nil {
						transientErr = err
					}
					continue
				}
				for i, rawHit := range results {
					if i >= 10 {
						break
					}
					hit, _ := rawHit.(map[string]any)
					if hit == nil {
						continue
					}
					noteHit(hit, firstLang)
					sc := HitScore(name, cd.Query, hit, cd.FuzzyOK, year)
					if sc != nil && (best == nil || sc.greater(best.sc)) {
						best = &bestT{sc: *sc, hit: hit}
					}
				}
			}
			if best != nil {
				return best.hit, nil
			}
		}
		if transientErr != nil {
			return nil, transientErr
		}
		firstLang = false
	}
	// 别名补拉：全部通道全灭后，对首选语言候选池前至多 3 个 hit
	// 补拉 details 把别名并入标题集按同一套口径重打分。
	if len(aliasPool) > 0 {
		var best *bestT
		fetched := 0
		for _, hit := range aliasPool {
			if fetched >= 3 {
				break
			}
			idv, ok := hit["id"]
			if !ok || idv == nil {
				continue
			}
			fetched++
			var det map[string]any
			var err error
			if opts.Lang != "" {
				det, err = c.Details(ctx, fmt.Sprintf("%v", idv), kind, opts.Lang)
			} else {
				det, err = c.Details(ctx, fmt.Sprintf("%v", idv), kind)
			}
			if err != nil || det == nil {
				continue
			}
			at, ok := det["alternative_titles"]
			if !ok || at == nil {
				continue
			}
			merged := make(map[string]any, len(hit)+1)
			for k, v := range hit {
				merged[k] = v
			}
			merged["alternative_titles"] = at
			for _, cd := range cands() {
				sc := HitScore(name, cd.Query, merged, cd.FuzzyOK, year)
				if sc != nil && (best == nil || sc.greater(best.sc)) {
					best = &bestT{sc: *sc, hit: merged}
				}
			}
		}
		if best != nil {
			return best.hit, nil
		}
	}
	return nil, nil
}

// SearchCandidates 原始候选搜索（search_candidates）：不做置信裁剪，
// 失败返回空表（不把网络抖动打成报错）。
func (c *Client) SearchCandidates(ctx context.Context, name, kind string, limit int) []map[string]any {
	if limit <= 0 {
		limit = 6
	}
	query := CleanQuery(name)
	if query == "" {
		query = strings.TrimSpace(name)
	}
	if query == "" {
		return nil
	}
	results, err := c.SearchRaw(ctx, query, nil, kind, "")
	if err != nil {
		slog.Warn("TMDB 候选搜索暂时不可用", "query", query, "err", err)
		return nil
	}
	var out []map[string]any
	for i, rawHit := range results {
		if i >= limit {
			break
		}
		if hit, _ := rawHit.(map[string]any); hit != nil {
			out = append(out, hit)
		}
	}
	return out
}

// FindByImdb 按 IMDb ID 反查 TMDB（find_by_imdb），L1 按 imdb_id 缓存。
func (c *Client) FindByImdb(ctx context.Context, imdbID, lang string) (map[string]any, error) {
	iid := strings.TrimSpace(imdbID)
	if iid == "" {
		return nil, nil
	}
	effLang := lang
	if !languageOptions[effLang] {
		effLang = c.PreferredLanguage(ctx)
	}
	l1Key := fmt.Sprintf("find|imdb|%s|%s", iid, effLang)
	if v, ok := c.cacheGet(l1Key); ok {
		if m, ok := v.(map[string]any); ok {
			return m, nil
		}
		return nil, nil
	}
	v, err, _ := fetchSF.Do(l1Key, func() (any, error) {
		ctx, cancel := flightCtx(ctx)
		defer cancel()
		if v, ok := c.cacheGet(l1Key); ok {
			if m, ok := v.(map[string]any); ok {
				return m, nil
			}
			return nil, nil
		}
		data, err := c.get(ctx, "/find/"+iid, map[string]string{
			"external_source": "imdb_id",
			"language":        effLang,
		})
		if err != nil {
			return nil, err
		}
		c.cachePut(l1Key, data)
		return data, nil
	})
	if err != nil {
		return nil, err
	}
	if m, ok := v.(map[string]any); ok {
		return m, nil
	}
	return nil, nil
}

// BatchSearchQuery 批量搜索的一项（元组第 4 位 Lang 可空）。
type BatchSearchQuery struct {
	Name string
	Year *int
	Kind string
	Lang string
}

// BatchSearch 批量搜索（batch_search）：8 并发，单项异常隔离；
// 返回全下标结果（未命中/失败为 nil）与瞬态下标集（瞬态或意外
// 异常都记瞬态，与 Python 口径一致）。
func (c *Client) BatchSearch(ctx context.Context, queries []BatchSearchQuery) (map[int]map[string]any, map[int]bool) {
	results := make(map[int]map[string]any, len(queries))
	transient := map[int]bool{}
	if len(queries) == 0 {
		return results, transient
	}
	type res struct {
		idx int
		hit map[string]any
		err error
	}
	ch := make(chan res, len(queries))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(8)
	for i, q := range queries {
		i, q := i, q
		g.Go(func() error {
			hit, err := func() (h map[string]any, err error) {
				defer func() {
					if r := recover(); r != nil {
						err = fmt.Errorf("batch search panic: %v", r)
					}
				}()
				return c.Search(gctx, q.Name, q.Year, q.Kind, SearchOptions{Lang: q.Lang})
			}()
			ch <- res{idx: i, hit: hit, err: err}
			return nil
		})
	}
	_ = g.Wait()
	close(ch)
	for r := range ch {
		if r.err != nil {
			transient[r.idx] = true
			results[r.idx] = nil
		} else {
			results[r.idx] = r.hit
		}
	}
	return results, transient
}

// BatchDetailsQuery 批量详情的一项（元组第 3 位 Lang 可空）。
type BatchDetailsQuery struct {
	ID   string
	Kind string
	Lang string
}

// BatchDetails 批量取详情（batch_details）：口径同 BatchSearch。
func (c *Client) BatchDetails(ctx context.Context, ids []BatchDetailsQuery) (map[int]map[string]any, map[int]bool) {
	results := make(map[int]map[string]any, len(ids))
	transient := map[int]bool{}
	if len(ids) == 0 {
		return results, transient
	}
	type res struct {
		idx  int
		data map[string]any
		err  error
	}
	ch := make(chan res, len(ids))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(8)
	for i, e := range ids {
		i, e := i, e
		g.Go(func() error {
			data, err := func() (d map[string]any, err error) {
				defer func() {
					if r := recover(); r != nil {
						err = fmt.Errorf("batch details panic: %v", r)
					}
				}()
				if e.Lang != "" {
					return c.Details(gctx, e.ID, e.Kind, e.Lang)
				}
				return c.Details(gctx, e.ID, e.Kind)
			}()
			ch <- res{idx: i, data: data, err: err}
			return nil
		})
	}
	_ = g.Wait()
	close(ch)
	for r := range ch {
		if r.err != nil {
			transient[r.idx] = true
			results[r.idx] = nil
		} else {
			results[r.idx] = r.data
		}
	}
	return results, transient
}

// ---- 类型名映射（_GENRE_NAMES，全项目唯一一份） ----

var GenreNames = map[int]string{
	28: "动作", 12: "冒险", 16: "动画", 35: "喜剧", 80: "犯罪",
	99: "纪录片", 18: "剧情", 10751: "家庭", 14: "奇幻", 36: "历史",
	27: "恐怖", 10402: "音乐", 9648: "悬疑", 10749: "爱情",
	878: "科幻", 10770: "电视电影", 53: "惊悚", 10752: "战争", 37: "西部",
}

const maxGenres = 4

// GenresFromDetails 从详情载荷提取类型名（_genres_from_details）。
func GenresFromDetails(data map[string]any) []string {
	if data == nil {
		return nil
	}
	raw, _ := data["genres"].([]any)
	var out []string
	seen := map[string]bool{}
	for _, g := range raw {
		name := ""
		var gid *int
		switch gv := g.(type) {
		case map[string]any:
			if n, ok := gv["name"].(string); ok {
				name = strings.TrimSpace(n)
			}
			if idf, ok := gv["id"].(float64); ok {
				iv := int(idf)
				gid = &iv
			}
		case float64:
			iv := int(gv)
			gid = &iv
		case string:
			if iv, err := strconv.Atoi(gv); err == nil {
				gid = &iv
			}
		}
		if name == "" && gid != nil {
			name = GenreNames[*gid]
		}
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
		if len(out) >= maxGenres {
			break
		}
	}
	return out
}

// StudiosFromDetails 从详情载荷提取出品公司名
// （production_companies[].name）：strip、去空、去重保序。
// 详情主载荷自带该字段，不需要 append_to_response 追加请求。
// 与 GenresFromDetails 的差异：公司无本地 id→名映射表，不做
// id 回退；数量不设上限（落库侧按整名粒度截断总长）。
func StudiosFromDetails(data map[string]any) []string {
	if data == nil {
		return nil
	}
	raw, _ := data["production_companies"].([]any)
	var out []string
	seen := map[string]bool{}
	for _, c := range raw {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		name, _ := cm["name"].(string)
		name = strings.TrimSpace(name)
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

// StudiosLogosFromDetails 从详情载荷提取出品公司 logo_path
// （production_companies[].logo_path）：与 StudiosFromDetails
// 同序、同去重——无 logo（字段缺失/null/空串）的公司以空串
// 占位，位置与名单一一对应；条目形态异常跳过。
// logo_path 原值带前导 "/"（TMDB 图片相对路径），此处只
// TrimSpace、不改写，由读侧拼图片根地址。
func StudiosLogosFromDetails(data map[string]any) []string {
	if data == nil {
		return nil
	}
	raw, _ := data["production_companies"].([]any)
	var out []string
	seen := map[string]bool{}
	for _, c := range raw {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		name, _ := cm["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		logo, _ := cm["logo_path"].(string)
		out = append(out, strings.TrimSpace(logo))
	}
	return out
}

// NetworksLogosFromDetails 从详情载荷提取播出网络 logo_path
// （networks[].logo_path），与 NetworksFromDetails 同序、同去重，
// 空位占位口径与 StudiosLogosFromDetails 一致。电影详情天生
// 无 networks 字段，缺字段即空，不算异常。
func NetworksLogosFromDetails(data map[string]any) []string {
	if data == nil {
		return nil
	}
	raw, _ := data["networks"].([]any)
	var out []string
	seen := map[string]bool{}
	for _, n := range raw {
		nm, ok := n.(map[string]any)
		if !ok {
			continue
		}
		name, _ := nm["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		logo, _ := nm["logo_path"].(string)
		out = append(out, strings.TrimSpace(logo))
	}
	return out
}

// NetworksFromDetails 从详情载荷提取播出网络名
// （networks[].name）：strip、去空、去重保序，与
// StudiosFromDetails 同口径。TMDB 详情里 networks 只有电视剧
// 才有（电影详情无该字段），缺字段即空，不算异常；数量不设
// 上限（落库侧按整名粒度截断总长）。
func NetworksFromDetails(data map[string]any) []string {
	if data == nil {
		return nil
	}
	raw, _ := data["networks"].([]any)
	var out []string
	seen := map[string]bool{}
	for _, n := range raw {
		nm, ok := n.(map[string]any)
		if !ok {
			continue
		}
		name, _ := nm["name"].(string)
		name = strings.TrimSpace(name)
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}
