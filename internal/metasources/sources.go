package metasources

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/altmeta"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

// 七个源的具体客户端：复刻 metasources/sources.py。源只负责取到并
// 归一化，不负责要不要写进条目（那是 engine 的事）。

const (
	requestTimeout = 12 * time.Second
	sourcesUA      = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0 Safari/537.36"
)

// FrodoHit douban_frodo 的命中形状（search_by_title / find_by_imdb）。
type FrodoHit struct {
	ID            string
	Title         string
	OriginalTitle string
	Overview      string
	Genres        []string
	Rating        *float64
	Year          *int
	Image         string
}

// FrodoSearcher 豆瓣 Frodo 腿接口。按用户定版（2026-11-30 豆瓣线
// 关闭、全量换 TMDB），默认实现 DisabledFrodo 不发任何请求、恒未
// 命中——与 Python 在 Frodo 无可用通道时 fail-fast 返回 None 的
// 行为等价；不新增 Frodo 能力。
type FrodoSearcher interface {
	SearchByTitle(ctx context.Context, title string, year *int, kind string) (*FrodoHit, error)
	FindByImdb(ctx context.Context, imdbID string, year *int, kind string) (*FrodoHit, error)
}

// DisabledFrodo Frodo 线关闭形态：恒未命中、不发请求。
type DisabledFrodo struct{}

func (DisabledFrodo) SearchByTitle(context.Context, string, *int, string) (*FrodoHit, error) {
	return nil, nil
}
func (DisabledFrodo) FindByImdb(context.Context, string, *int, string) (*FrodoHit, error) {
	return nil, nil
}

// Deps 引擎与源的外部依赖（S2 接线时注入真实实现）。
type Deps struct {
	TMDB  *tmdb.Client
	Frodo FrodoSearcher
	// DoubanEnabled 豆瓣可选开关（douban_enabled）；nil 时按关处理
	// （Python _douban_switch_on 读不到配置时 fail-closed）。
	DoubanEnabled func(ctx context.Context) bool
	// DoubanBanned 豆瓣全局封禁中；nil 时按未封禁。
	DoubanBanned func() bool
	// Now 时钟注入（对拍/测试用）；nil 用 time.Now。
	Now func() time.Time
	// HTTPClient 源 HTTP 客户端注入（测试用）；nil 用默认 12s 客户端。
	HTTPClient *http.Client
}

func (d *Deps) now() time.Time {
	if d != nil && d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d *Deps) frodo() FrodoSearcher {
	if d != nil && d.Frodo != nil {
		return d.Frodo
	}
	return DisabledFrodo{}
}

func (d *Deps) httpClient() *http.Client {
	if d != nil && d.HTTPClient != nil {
		return d.HTTPClient
	}
	return &http.Client{Timeout: requestTimeout}
}

// ---- HTTP 小工具（_http_json / _http_obj）----

func (d *Deps) httpJSON(ctx context.Context, rawURL string, headers map[string]string, body []byte) (any, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	method := http.MethodGet
	if body != nil {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return nil, NewSourceError(err.Error())
	}
	req.Header.Set("User-Agent", sourcesUA)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := d.httpClient().Do(req)
	if err != nil {
		return nil, NewSourceError(err.Error())
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, NewSourceError(err.Error())
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, NewStatusError(fmt.Sprintf("HTTP %d: %s", resp.StatusCode, http.StatusText(resp.StatusCode)), resp.StatusCode)
	}
	var data any
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, NewSourceError("返回的不是 JSON")
	}
	return data, nil
}

func (d *Deps) httpObj(ctx context.Context, rawURL string, headers map[string]string, body []byte) (map[string]any, error) {
	data, err := d.httpJSON(ctx, rawURL, headers, body)
	if err != nil {
		return nil, err
	}
	obj, ok := data.(map[string]any)
	if !ok {
		return nil, NewSourceError("返回结构不是对象")
	}
	return obj, nil
}

// ---- 通用取值 ----

func strVal(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case nil:
		return ""
	default:
		return fmt.Sprintf("%v", t)
	}
}

func strList(v any) []string {
	arr, _ := v.([]any)
	var out []string
	for _, e := range arr {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func strPtrOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// ---- 1. TMDB ----

// HitFromTMDBRaw TMDB 搜索/find 结果 → Hit（_hit_from_tmdb_raw）。
func (d *Deps) HitFromTMDBRaw(ctx context.Context, raw map[string]any, kind string) *Hit {
	var genres []string
	if arr, _ := raw["genres"].([]any); arr != nil {
		for _, g := range arr {
			if gm, ok := g.(map[string]any); ok {
				genres = append(genres, strVal(gm["name"]))
			}
		}
	}
	var poster *string
	if path := strVal(raw["poster_path"]); path != "" && d.TMDB != nil {
		p := d.TMDB.ImageBase(ctx) + "/w500" + path
		poster = &p
	}
	ext := map[string]string{}
	if id := strVal(raw["id"]); id != "" {
		ext["tmdb"] = id
	}
	kindHint := "tv"
	if kind == "movie" {
		kindHint = "movie"
	}
	return &Hit{
		Source:        "tmdb",
		Title:         firstStr(raw, "title", "name"),
		OriginalTitle: firstStr(raw, "original_title", "original_name"),
		Overview:      strVal(raw["overview"]),
		Genres:        genres,
		Rating:        Number(raw["vote_average"]),
		Year:          YearOf(firstNonEmpty(raw, "release_date", "first_air_date")),
		Poster:        poster,
		Lang:          "en",
		ExternalIDs:   ext,
		KindHint:      kindHint,
	}
}

func firstStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s := strVal(m[k]); s != "" {
			return s
		}
	}
	return ""
}

func firstNonEmpty(m map[string]any, keys ...string) any {
	for _, k := range keys {
		if v := m[k]; v != nil && strVal(v) != "" {
			return v
		}
	}
	return nil
}

func (d *Deps) searchTMDB(ctx context.Context, title string, year *int, kind string, pool *KeyPool, gate *RateGate) (*Hit, error) {
	gate.Acquire(ctx)
	if d.TMDB == nil || !d.TMDB.Configured(ctx) {
		return nil, NewPrecheckError("没有可用的 TMDB 密钥")
	}
	raw, err := d.TMDB.Search(ctx, title, year, kind, tmdb.SearchOptions{})
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, nil
	}
	return d.HitFromTMDBRaw(ctx, raw, kind), nil
}

// FindTMDBByImdb IMDb 编号 → TMDB 精确落点（find_tmdb_by_imdb，
// 年份差 >1 跳过）。
func (d *Deps) FindTMDBByImdb(ctx context.Context, imdbID string, year *int, kind string, pool *KeyPool, gate *RateGate) (*Hit, error) {
	gate.Acquire(ctx)
	if d.TMDB == nil || !d.TMDB.Configured(ctx) {
		return nil, NewPrecheckError("没有可用的 TMDB 密钥")
	}
	found, err := d.TMDB.FindByImdb(ctx, imdbID, "")
	if err != nil {
		return nil, err
	}
	if found == nil {
		return nil, nil
	}
	key := "tv_results"
	if kind == "movie" {
		key = "movie_results"
	}
	arr, _ := found[key].([]any)
	for _, rawAny := range arr {
		raw, _ := rawAny.(map[string]any)
		if raw == nil {
			continue
		}
		candYear := YearOf(firstNonEmpty(raw, "release_date", "first_air_date"))
		if year != nil && candYear != nil && abs(*candYear-*year) > 1 {
			continue
		}
		return d.HitFromTMDBRaw(ctx, raw, kind), nil
	}
	return nil, nil
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// ---- 2. 豆瓣 ----

func (d *Deps) searchDouban(ctx context.Context, title string, year *int, kind string, pool *KeyPool, gate *RateGate) (*Hit, error) {
	gate.Acquire(ctx)
	hit := altmeta.Search(ctx, title, year, kind, 0.0)
	if hit != nil {
		ext := map[string]string{}
		if hit.ID != "" {
			ext["douban"] = hit.ID
		}
		return &Hit{
			Source:      "douban",
			Title:       hit.Title,
			Overview:    "", // subject_suggest 不给简介（如实留空）
			Rating:      nil,
			Year:        YearOf(hit.Year),
			Poster:      strPtrOrNil(hit.Image),
			Lang:        "zh",
			ExternalIDs: ext,
		}, nil
	}
	found, err := d.frodo().SearchByTitle(ctx, title, year, kind)
	if err != nil {
		return nil, err
	}
	if found == nil {
		return nil, nil
	}
	ext := map[string]string{}
	if found.ID != "" {
		ext["douban"] = found.ID
	}
	return &Hit{
		Source:        "douban",
		Title:         found.Title,
		OriginalTitle: found.OriginalTitle,
		Overview:      found.Overview,
		Genres:        found.Genres,
		Rating:        found.Rating,
		Year:          found.Year,
		Poster:        strPtrOrNil(found.Image),
		Lang:          "zh",
		ExternalIDs:   ext,
	}, nil
}

// ---- 3. Bangumi ----

func (d *Deps) searchBangumi(ctx context.Context, title string, year *int, kind string, pool *KeyPool, gate *RateGate) (*Hit, error) {
	gate.Acquire(ctx)
	hit := altmeta.SearchBangumi(ctx, title, year, kind, 0.0)
	if hit == nil {
		return nil, nil
	}
	ext := map[string]string{}
	if hit.ID != "" {
		ext["bangumi"] = hit.ID
	}
	return &Hit{
		Source:        "bangumi",
		Title:         hit.Title,
		OriginalTitle: hit.OriginalTitle,
		Year:          YearOf(hit.Year),
		Poster:        strPtrOrNil(hit.Image),
		Lang:          "zh",
		ExternalIDs:   ext,
	}, nil
}

// FetchBangumiCast 按已确认的 Bangumi 编号拉演职员行（失败回空）。
func FetchBangumiCast(ctx context.Context, bangumiID string) []CastRow {
	if strings.TrimSpace(bangumiID) == "" {
		return nil
	}
	rows := altmeta.FetchBangumiCharacters(ctx, bangumiID, altmeta.DefaultMinInterval)
	out := make([]CastRow, len(rows))
	for i, r := range rows {
		out[i] = CastRow{Name: r.Name, Role: r.Role, Image: r.Image, SortOrder: r.SortOrder, PersonID: r.PersonID}
	}
	return out
}

// ---- 4. AniList ----

const anilistURL = "https://graphql.anilist.co"
const anilistQuery = `
query ($search: String, $year: Int, $type: MediaType) {
  Page(page: 1, perPage: 5) {
    media(search: $search, type: $type, startDate_greater: $year, startDate_lesser: $year) {
      id title { romaji english native } description(asHtml: false)
      averageScore genres coverImage { extraLarge large } startDate { year } format
    }
  }
}
`

func (d *Deps) searchAniList(ctx context.Context, title string, year *int, kind string, pool *KeyPool, gate *RateGate) (*Hit, error) {
	gate.Acquire(ctx)
	wanted := "TV"
	if kind == "movie" {
		wanted = "MOVIE"
	}
	y := 0
	if year != nil {
		y = *year
	}
	payload, _ := json.Marshal(map[string]any{
		"query": anilistQuery,
		"variables": map[string]any{
			"search": strings.TrimSpace(title), "year": y, "type": wanted,
		},
	})
	data, err := d.httpObj(ctx, anilistURL, map[string]string{"Content-Type": "application/json"}, payload)
	if err != nil {
		return nil, err
	}
	if errs, _ := data["errors"].([]any); len(errs) > 0 {
		msg := "GraphQL 报错"
		if first, ok := errs[0].(map[string]any); ok && strVal(first["message"]) != "" {
			msg = strVal(first["message"])
		}
		return nil, NewSourceError(msg)
	}
	var media []any
	if dataObj, ok := data["data"].(map[string]any); ok {
		if page, ok := dataObj["Page"].(map[string]any); ok {
			media, _ = page["media"].([]any)
		}
	}
	if len(media) == 0 {
		return nil, nil
	}
	hit := bestAniList(media, title)
	if hit == nil {
		return nil, nil
	}
	titles, _ := hit["title"].(map[string]any)
	native := strVal(titles["native"])
	romaji := strVal(titles["romaji"])
	cover, _ := hit["coverImage"].(map[string]any)
	poster := strVal(cover["extraLarge"])
	if poster == "" {
		poster = strVal(cover["large"])
	}
	titleOut := native
	if titleOut == "" {
		titleOut = romaji
	}
	lang := "en"
	if HasCJK(native) {
		lang = "zh"
	}
	ext := map[string]string{}
	if id := strVal(hit["id"]); id != "" {
		ext["anilist"] = id
	}
	var yearPtr *int
	if sd, ok := hit["startDate"].(map[string]any); ok {
		yearPtr = YearOf(sd["year"])
	}
	return &Hit{
		Source:        "anilist",
		Title:         titleOut,
		OriginalTitle: romaji,
		Overview:      CleanTags(strVal(hit["description"])),
		Genres:        strList(hit["genres"]),
		Rating:        Number(hit["averageScore"]),
		Year:          yearPtr,
		Poster:        strPtrOrNil(poster),
		Lang:          lang,
		ExternalIDs:   ext,
		KindHint:      strVal(hit["format"]),
	}, nil
}

func bestAniList(media []any, want string) map[string]any {
	target := NormTitle(want)
	for _, item := range media {
		m, _ := item.(map[string]any)
		if m == nil {
			continue
		}
		titles, _ := m["title"].(map[string]any)
		for _, candKey := range []string{"native", "romaji", "english"} {
			got := NormTitle(strVal(titles[candKey]))
			if got != "" && (got == target || strings.HasPrefix(got, target) || strings.HasPrefix(target, got)) {
				return m
			}
		}
	}
	return nil
}

// ---- 5. TVmaze ----

const tvmazeSearch = "https://api.tvmaze.com/search/shows"

func (d *Deps) searchTVmaze(ctx context.Context, title string, year *int, kind string, pool *KeyPool, gate *RateGate) (*Hit, error) {
	if kind == "movie" {
		return nil, nil // TVmaze 只有剧集
	}
	gate.Acquire(ctx)
	rawURL := tvmazeSearch + "?q=" + url.QueryEscape(strings.TrimSpace(title))
	data, err := d.httpJSON(ctx, rawURL, nil, nil)
	if err != nil {
		return nil, err
	}
	var items []any
	switch v := data.(type) {
	case []any:
		items = v
	default:
		items = []any{v}
	}
	target := NormTitle(title)
	var best map[string]any
	for _, entry := range items {
		em, _ := entry.(map[string]any)
		if em == nil {
			continue
		}
		show, _ := em["show"].(map[string]any)
		if show == nil {
			continue
		}
		got := NormTitle(strVal(show["name"]))
		if got != "" && (got == target || strings.HasPrefix(got, target) || strings.HasPrefix(target, got)) {
			best = show
			break
		}
	}
	if best == nil {
		return nil, nil
	}
	image, _ := best["image"].(map[string]any)
	poster := strVal(image["original"])
	if poster == "" {
		poster = strVal(image["medium"])
	}
	ext := map[string]string{}
	if id := strVal(best["id"]); id != "" {
		ext["tvmaze"] = id
	}
	if externals, ok := best["externals"].(map[string]any); ok {
		if imdb := strVal(externals["imdb"]); imdb != "" {
			ext["imdb"] = imdb
		}
	}
	var rating *float64
	if rm, ok := best["rating"].(map[string]any); ok {
		rating = Number(rm["average"])
	}
	premiered := strVal(best["premiered"])
	if len(premiered) > 4 {
		premiered = premiered[:4]
	}
	return &Hit{
		Source:      "tvmaze",
		Title:       strVal(best["name"]),
		Overview:    CleanTags(strVal(best["summary"])),
		Genres:      strList(best["genres"]),
		Rating:      rating,
		Year:        YearOf(premiered),
		Poster:      strPtrOrNil(poster),
		Lang:        "en",
		ExternalIDs: ext,
	}, nil
}

// ---- 6. OMDb ----

const omdbURL = "http://www.omdbapi.com/"

func (d *Deps) searchOMDb(ctx context.Context, title string, year *int, kind string, pool *KeyPool, gate *RateGate) (*Hit, error) {
	if kind != "movie" {
		return nil, nil // OMDb 不索引剧集
	}
	key := pool.PickAny()
	if key == "" {
		return nil, NewPrecheckError("没有可用的 OMDb 密钥")
	}
	gate.Acquire(ctx)
	params := url.Values{"apikey": {key}, "t": {strings.TrimSpace(title)}}
	if year != nil && *year != 0 {
		params.Set("y", strconv.Itoa(*year))
	}
	data, err := d.httpObj(ctx, omdbURL+"?"+params.Encode(), nil, nil)
	if err != nil {
		return nil, err
	}
	if strings.ToLower(strVal(data["Response"])) == "false" {
		errText := strVal(data["Error"])
		if strings.Contains(strings.ToLower(errText), "key") {
			pool.NoteInvalid(key)
			return nil, NewSourceError("OMDb 密钥无效")
		}
		return nil, nil
	}
	if !TitleConsistent(title, strVal(data["Title"])) {
		return nil, nil
	}
	gotYear := YearOf(data["Year"])
	if year != nil && gotYear != nil && *year != *gotYear {
		return nil, nil
	}
	var genres []string
	for _, g := range strings.Split(strVal(data["Genre"]), ",") {
		if g = strings.TrimSpace(g); g != "" {
			genres = append(genres, g)
		}
	}
	ext := map[string]string{}
	if id := strVal(data["imdbID"]); id != "" {
		ext["imdb"] = id
	}
	return &Hit{
		Source:      "omdb",
		Title:       strVal(data["Title"]),
		Overview:    strVal(data["Plot"]),
		Genres:      genres,
		Rating:      Number(data["imdbRating"]),
		Year:        gotYear,
		Poster:      strPtrOrNil(strVal(data["Poster"])),
		Lang:        "en",
		ExternalIDs: ext,
	}, nil
}

// ---- 7. TheTVDB ----

const (
	tvdbSearch = "https://api4.thetvdb.com/v4/search"
	tvdbLogin  = "https://api4.thetvdb.com/v4/login"
)

var (
	tvdbTokenMu    sync.Mutex
	tvdbTokenCache = map[string]tvdbToken{}
)

type tvdbToken struct {
	token string
	at    time.Time
}

const tvdbTokenTTL = 20 * time.Hour

func (d *Deps) tvdbBearer(ctx context.Context, apiKey string) (string, error) {
	tvdbTokenMu.Lock()
	if hit, ok := tvdbTokenCache[apiKey]; ok && time.Since(hit.at) < tvdbTokenTTL {
		tvdbTokenMu.Unlock()
		return hit.token, nil
	}
	tvdbTokenMu.Unlock()
	body, _ := json.Marshal(map[string]string{"apikey": apiKey})
	data, err := d.httpObj(ctx, tvdbLogin, map[string]string{"Content-Type": "application/json"}, body)
	if err != nil {
		return "", err
	}
	token := ""
	if dm, ok := data["data"].(map[string]any); ok {
		token = strVal(dm["token"])
	}
	if token == "" {
		return "", NewSourceError("TheTVDB 登录失败：没拿到 token")
	}
	tvdbTokenMu.Lock()
	tvdbTokenCache[apiKey] = tvdbToken{token: token, at: time.Now()}
	tvdbTokenMu.Unlock()
	return token, nil
}

func tvdbInvalidate(apiKey string) {
	tvdbTokenMu.Lock()
	delete(tvdbTokenCache, apiKey)
	tvdbTokenMu.Unlock()
}

func (d *Deps) searchTVDB(ctx context.Context, title string, year *int, kind string, pool *KeyPool, gate *RateGate) (*Hit, error) {
	if kind == "movie" {
		return nil, nil // v4 的 search 只覆盖剧集
	}
	key := pool.PickAny()
	if key == "" {
		return nil, NewPrecheckError("没有可用的 TheTVDB 密钥")
	}
	gate.Acquire(ctx)
	query := strings.TrimSpace(title)
	if year != nil && *year != 0 {
		query = strings.TrimSpace(title + " " + strconv.Itoa(*year))
	}
	rawURL := tvdbSearch + "?query=" + url.QueryEscape(query) + "&limit=5"
	bearer, err := d.tvdbBearer(ctx, key)
	if err != nil {
		return nil, err
	}
	data, err := d.httpObj(ctx, rawURL, map[string]string{"Authorization": "Bearer " + bearer}, nil)
	if err != nil {
		if se, ok := err.(*SourceError); ok && (strings.Contains(se.Message, "401") || strings.Contains(strings.ToLower(se.Message), "unauthorized")) {
			tvdbInvalidate(key)
			bearer, err = d.tvdbBearer(ctx, key)
			if err != nil {
				return nil, err
			}
			data, err = d.httpObj(ctx, rawURL, map[string]string{"Authorization": "Bearer " + bearer}, nil)
			if err != nil {
				return nil, err
			}
		} else {
			return nil, err
		}
	}
	results, _ := data["data"].([]any)
	target := NormTitle(title)
	var best map[string]any
	for _, entry := range results {
		em, _ := entry.(map[string]any)
		if em == nil {
			continue
		}
		objectType := strVal(em["objectType"])
		if objectType == "" {
			objectType = "series"
		}
		if objectType != "series" {
			continue
		}
		got := NormTitle(strVal(em["name"]))
		if got != "" && (got == target || strings.HasPrefix(got, target) || strings.HasPrefix(target, got)) {
			best = em
			break
		}
	}
	if best == nil {
		return nil, nil
	}
	ids := map[string]string{}
	if remote, _ := best["remote_ids"].([]any); remote != nil {
		for _, r := range remote {
			rm, _ := r.(map[string]any)
			if rm == nil {
				continue
			}
			if id := strVal(rm["id"]); id != "" {
				ids[strVal(rm["sourceName"])] = id
			}
		}
	}
	if _, ok := ids["tvdb"]; !ok {
		ids["tvdb"] = strVal(best["tvdbId"])
	}
	for k, v := range ids {
		if v == "" {
			delete(ids, k)
		}
	}
	var genres []string
	if arr, _ := best["genres"].([]any); arr != nil {
		for _, g := range arr {
			if gm, ok := g.(map[string]any); ok {
				genres = append(genres, strVal(gm["name"]))
			}
		}
	}
	return &Hit{
		Source:      "tvdb",
		Title:       strVal(best["name"]),
		Overview:    strVal(best["overview"]),
		Genres:      genres,
		Rating:      Number(best["score"]),
		Year:        YearOf(strVal(best["year"])),
		Lang:        "en",
		ExternalIDs: ids,
	}, nil
}

// ---- SPECS 注册表 ----

// Specs 返回七个源的静态元信息与搜索实现（sources.SPECS 同序）。
func (d *Deps) Specs() []*SourceSpec {
	return []*SourceSpec{
		{ID: "bangumi", Label: "Bangumi（番组）", RequiresKey: false, Lang: "zh",
			Note: "中文番剧最准；公开接口，按 UA 礼仪限速", Search: d.searchBangumi},
		{ID: "douban", Label: "豆瓣", RequiresKey: false, Lang: "zh",
			Note: "中文剧命中率高；subject_suggest 只给标题/年份/海报，Frodo 兜底可带回简介与评分", Search: d.searchDouban},
		{ID: "anilist", Label: "AniList", RequiresKey: false, Lang: "zh",
			Note: "动漫覆盖好，简介与评分齐全；GraphQL 公开接口", Search: d.searchAniList},
		{ID: "tvmaze", Label: "TVmaze", RequiresKey: false, Lang: "en",
			Note: "英文剧集强、免费无 key；中文片名常常搜不到", Search: d.searchTVmaze},
		{ID: "omdb", Label: "OMDb（IMDb 数据）", RequiresKey: true, Lang: "en",
			Note:       "需要免费 key；只索引电影，剧集不参与",
			ApplyURL:   "https://www.omdbapi.com/apikey.aspx",
			ApplyHint:  "OMDb key 免费申请：填个邮箱就能拿到，每日 1000 次（够个人用）。只索引**电影**，剧集条目不会用它。",
			KeyStorage: "meta_source_keys_omdb", Search: d.searchOMDb},
		{ID: "tvdb", Label: "TheTVDB", RequiresKey: true, Lang: "en",
			Note:       "需要 API key；只索引剧集",
			ApplyURL:   "https://thetvdb.com/",
			ApplyHint:  "TheTVDB key 免费申请：注册账号后在「API」页申请 v4 API key，免费档每月 5000 次查询。只索引**剧集**。",
			KeyStorage: "meta_source_keys_tvdb", Search: d.searchTVDB},
		{ID: "tmdb", Label: "TMDB", RequiresKey: true, Lang: "en",
			Note:       "字段最全，但中文剧集/综艺收录偏少，默认排在最后",
			ApplyURL:   "https://www.themoviedb.org/settings/api",
			ApplyHint:  "TMDB key 免费申请：账号设置页直接生成 v3 API Key。密钥填在下方「TMDB 密钥池与镜像」卡片里（那里也是唯一入口）。",
			KeyStorage: "tmdb_api_keys", Search: d.searchTMDB},
	}
}

// SpecByID 按 id 取 spec。
func (d *Deps) SpecByID(id string) *SourceSpec {
	for _, s := range d.Specs() {
		if s.ID == id {
			return s
		}
	}
	return nil
}
