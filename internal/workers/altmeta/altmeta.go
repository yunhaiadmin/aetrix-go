// Package altmeta 复刻 cedar-stack backend/emby_server/altmeta.py：
// 豆瓣 subject_suggest 兜底搜 + Bangumi 搜 + Bangumi 演职员拉取。
// 成败在本层喂 metasources 熔断（tmdb.Shared* 共享口径），异常一律
// 吞成未命中——上层分不清「没搜到」与「源坏了」，口径与 Python 一致。
package altmeta

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

// 可注入的端点（测试用假服务器覆盖）。
var (
	SuggestURL       = "https://movie.douban.com/j/subject_suggest"
	BangumiSearchURL = "https://api.bgm.tv/search/subject"
	BangumiAPIBase   = "https://api.bgm.tv/v0"
)

const (
	ConfigEnabled     = "altmeta_enabled"
	ConfigRate        = "altmeta_douban_rate"
	ConfigBangumiRate = "altmeta_bangumi_rate"

	DefaultMinInterval = 1.0
	requestTimeout     = 15 * time.Second
	userAgent          = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0 Safari/537.36"
	castLimit          = 10 // TMDB_CAST_LIMIT
)

var seriesTypes = map[string]bool{"tv": true, "show": true, "series": true}
var bangumiSeriesTypes = map[string]bool{"2": true, "6": true}

// ConfigFunc 读配置（store.get_value 的 Go 形态）。
type ConfigFunc func(key, def string) string

// Enabled altmeta 总开关（altmeta_enabled == "1"）。
func Enabled(cfg ConfigFunc) bool {
	if cfg == nil {
		return false
	}
	return cfg(ConfigEnabled, "0") == "1"
}

// MinInterval 豆瓣两次请求最小间隔秒数（0 = 不限速）。
func MinInterval(cfg ConfigFunc) float64 { return rateOf(cfg, ConfigRate) }

// MinIntervalBangumi Bangumi 两次请求最小间隔秒数。
func MinIntervalBangumi(cfg ConfigFunc) float64 { return rateOf(cfg, ConfigBangumiRate) }

func rateOf(cfg ConfigFunc, key string) float64 {
	if cfg == nil {
		return DefaultMinInterval
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(cfg(key, strconv.FormatFloat(DefaultMinInterval, 'f', -1, 64))), 64)
	if err != nil || v < 0 {
		return DefaultMinInterval
	}
	return v
}

// ---- 最小间隔限速（_RateLimiter）----

type rateLimiter struct {
	mu   sync.Mutex
	last time.Time
}

func (l *rateLimiter) acquire(ctx context.Context, minInterval float64) {
	// 无论是否限速都要记时间戳（与 Python 同口径）。
	if minInterval <= 0 {
		l.mu.Lock()
		l.last = time.Now()
		l.mu.Unlock()
		return
	}
	for {
		l.mu.Lock()
		now := time.Now()
		var wait time.Duration
		if !l.last.IsZero() {
			wait = time.Duration(minInterval*float64(time.Second)) - now.Sub(l.last)
		}
		if wait <= 0 {
			l.last = now
			l.mu.Unlock()
			return
		}
		l.mu.Unlock()
		if wait > 5*time.Second {
			wait = 5 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

var (
	doubanLimiter  = &rateLimiter{}
	bangumiLimiter = &rateLimiter{}
)

// ---- HTTP ----

var httpClient = &http.Client{Timeout: requestTimeout}

// SetHTTPClient 测试注入。
func SetHTTPClient(c *http.Client) { httpClient = c }

type httpError struct {
	status int
	msg    string
}

func (e *httpError) Error() string { return e.msg }

func getJSON(ctx context.Context, rawURL string) (any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, &httpError{status: 0, msg: err.Error()}
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, &httpError{status: 0, msg: err.Error()}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, &httpError{status: 0, msg: err.Error()}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &httpError{status: resp.StatusCode, msg: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	var data any
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, &httpError{status: 0, msg: "返回的不是 JSON"}
	}
	return data, nil
}

func breakerStatus(err error) int {
	if he, ok := err.(*httpError); ok {
		return he.status
	}
	return 0
}

// ---- 标题清洗 ----

var cleanStripRe = regexp.MustCompile(`[\s:：·\-—_.,，!！?？~～'"“”‘’()（）\[\]]+`)

// CleanTitle 归一化标题用于比对（altmeta._clean）。
func CleanTitle(title string) string {
	return cleanStripRe.ReplaceAllString(strings.ToLower(title), "")
}

// Hit 与 Python search/search_bangumi 返回同形状。
type Hit struct {
	ID            string
	Title         string
	OriginalTitle string
	Year          any // int 或 nil
	Image         string
	Type          string
	URL           string
}

func strOf(v any) string {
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

func yearOf(v any) any {
	s := strOf(v)
	if len(s) >= 4 {
		if n, err := strconv.Atoi(s[:4]); err == nil {
			return n
		}
	}
	return nil
}

// Search 豆瓣 subject_suggest 搜一条（altmeta.search）：只取首条、
// 标题清洗后全等或互为前缀、年份相等、剧集类型对位才认。
func Search(ctx context.Context, title string, year *int, kind string, minInterval float64) *Hit {
	q := strings.TrimSpace(title)
	if q == "" {
		return nil
	}
	if !tmdb.SharedAllow("douban") {
		return nil
	}
	doubanLimiter.acquire(ctx, minInterval)
	rawURL := SuggestURL + "?q=" + url.QueryEscape(q)
	data, err := getJSON(ctx, rawURL)
	if err != nil {
		tmdb.SharedRecordFailure("douban", breakerStatus(err), err.Error())
		return nil
	}
	tmdb.SharedRecordSuccess("douban")
	list, _ := data.([]any)
	if len(list) == 0 {
		return nil
	}
	hit, _ := list[0].(map[string]any)
	if hit == nil {
		return nil
	}
	got := CleanTitle(strOf(hit["title"]))
	want := CleanTitle(q)
	if got == "" || want == "" {
		return nil
	}
	if got != want && !strings.HasPrefix(got, want) && !strings.HasPrefix(want, got) {
		return nil
	}
	if year != nil && hit["year"] != nil {
		if hy, err := strconv.Atoi(strOf(hit["year"])); err == nil && hy != *year {
			return nil
		}
	}
	if kind == "series" || kind == "season" || kind == "episode" {
		if !seriesTypes[strOf(hit["type"])] {
			return nil
		}
	}
	return &Hit{
		ID:    strOf(hit["id"]),
		Title: strOf(hit["title"]),
		Year:  yearOf(hit["year"]),
		Image: strOf(hit["img"]),
		Type:  strOf(hit["type"]),
		URL:   strOf(hit["url"]),
	}
}

// SearchBangumi Bangumi 搜一条（altmeta.search_bangumi）：只认清洗后
// 标题完全相等（中文名或原名任一全等），剧集只收 type 2/6。
func SearchBangumi(ctx context.Context, title string, year *int, kind string, minInterval float64) *Hit {
	q := strings.TrimSpace(title)
	if q == "" {
		return nil
	}
	q = tmdb.StripYearTail(q)
	if q == "" {
		return nil
	}
	if !tmdb.SharedAllow("bangumi") {
		return nil
	}
	bangumiLimiter.acquire(ctx, minInterval)
	rawURL := BangumiSearchURL + "/" + url.PathEscape(q)
	data, err := getJSON(ctx, rawURL)
	if err != nil {
		tmdb.SharedRecordFailure("bangumi", breakerStatus(err), err.Error())
		return nil
	}
	tmdb.SharedRecordSuccess("bangumi")
	obj, _ := data.(map[string]any)
	var items []any
	if obj != nil {
		items, _ = obj["list"].([]any)
	}
	want := CleanTitle(q)
	for i, raw := range items {
		if i >= 5 {
			break
		}
		it, _ := raw.(map[string]any)
		if it == nil {
			continue
		}
		if kind == "series" || kind == "season" || kind == "episode" {
			if !bangumiSeriesTypes[strOf(it["type"])] {
				continue
			}
		}
		var cleaned []string
		for _, n := range []any{it["name_cn"], it["name"]} {
			if s := strOf(n); s != "" {
				cleaned = append(cleaned, CleanTitle(s))
			}
		}
		if len(cleaned) == 0 {
			continue
		}
		matched := false
		for _, c := range cleaned {
			if c == want {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		img, _ := it["images"].(map[string]any)
		cover := ""
		if img != nil {
			cover = strOf(img["large"])
			if cover == "" {
				cover = strOf(img["common"])
			}
			if cover == "" {
				cover = strOf(img["medium"])
			}
		}
		air := strOf(it["air_date"])
		var yr any
		if len(air) >= 4 {
			yr = yearOf(air[:4])
		}
		titleOut := strOf(it["name_cn"])
		if titleOut == "" {
			titleOut = strOf(it["name"])
		}
		return &Hit{
			ID:            strOf(it["id"]),
			Title:         titleOut,
			OriginalTitle: strOf(it["name"]),
			Year:          yr,
			Image:         cover,
			Type:          "tv",
			URL:           strOf(it["url"]),
		}
	}
	return nil
}

// CastRow 与 TMDB cast_list 同形状的行。
type CastRow struct {
	Name      string `json:"name"`
	Role      string `json:"role"`
	Image     string `json:"image"`
	SortOrder int    `json:"sort_order"`
	PersonID  string `json:"person_id"`
}

func bgmImage(images any) string {
	img, _ := images.(map[string]any)
	if img == nil {
		return ""
	}
	for _, k := range []string{"medium", "large", "small"} {
		if v := strOf(img[k]); v != "" {
			return v
		}
	}
	return ""
}

// FetchBangumiCharacters 拉 Bangumi 演职员表（altmeta.
// fetch_bangumi_characters）：失败/熔断一律返回空表。
func FetchBangumiCharacters(ctx context.Context, subjectID string, minInterval float64) []CastRow {
	sid := strings.TrimSpace(subjectID)
	if sid == "" {
		return nil
	}
	if !tmdb.SharedAllow("bangumi") {
		return nil
	}
	bangumiLimiter.acquire(ctx, minInterval)
	rawURL := BangumiAPIBase + "/subjects/" + url.PathEscape(sid) + "/characters"
	data, err := getJSON(ctx, rawURL)
	if err != nil {
		tmdb.SharedRecordFailure("bangumi", breakerStatus(err), err.Error())
		return nil
	}
	tmdb.SharedRecordSuccess("bangumi")
	list, _ := data.([]any)
	if list == nil {
		return nil
	}
	var actorRows, characterRows []CastRow
	seen := map[string]bool{}
	for _, raw := range list {
		entry, _ := raw.(map[string]any)
		if entry == nil {
			continue
		}
		charName := strings.TrimSpace(strOf(entry["name"]))
		if charName == "" {
			continue
		}
		var actors []map[string]any
		if arr, _ := entry["actors"].([]any); arr != nil {
			for _, a := range arr {
				if am, _ := a.(map[string]any); am != nil && strings.TrimSpace(strOf(am["name"])) != "" {
					actors = append(actors, am)
				}
			}
		}
		if len(actors) == 0 {
			key := charName + "\x00"
			if !seen[key] {
				seen[key] = true
				characterRows = append(characterRows, CastRow{
					Name: charName, Role: "", Image: bgmImage(entry["images"]),
					SortOrder: len(characterRows),
				})
			}
			continue
		}
		for _, actor := range actors {
			actorName := strings.TrimSpace(strOf(actor["name"]))
			key := actorName + "\x00" + charName
			if seen[key] {
				continue
			}
			seen[key] = true
			actorRows = append(actorRows, CastRow{
				Name: actorName, Role: charName, Image: bgmImage(actor["images"]),
				SortOrder: len(actorRows),
			})
		}
	}
	rows := actorRows
	if len(rows) == 0 {
		rows = characterRows
	}
	if len(rows) > castLimit {
		rows = rows[:castLimit]
	}
	for i := range rows {
		rows[i].SortOrder = i
	}
	return rows
}
