package metasources

import (
	"math"
	"regexp"
	"strconv"
	"strings"
)

// 合并与源共用小工具：复刻 sources.py 的 _number/_year_of/_clean_tags/
// _norm/_title_consistent 与 engine._merge。

var MergeFields = []string{"title", "original_title", "overview", "genres", "rating", "year", "poster"}
var localizedFields = map[string]bool{"title": true, "overview": true}

const (
	MaxSources     = 7
	CollectTimeout = 40.0 // 秒（config.COLLECT_TIMEOUT_SEC）
)

var DefaultOrder = []string{"bangumi", "douban", "anilist", "tvmaze", "omdb", "tvdb", "tmdb"}

// Merge 按顺序填充字段 + 合并外部 ID（engine._merge 纯函数口径）。
// 中文优先只影响 title/overview 的取值顺序；其余字段按 hits 原序；
// external_ids 按 hits 顺序 setdefault 合并（只收非空值）。
func Merge(result *CollectResult, hits []*Hit) {
	if result.Fields == nil {
		result.Fields = map[string]any{}
	}
	if result.ExternalIDs == nil {
		result.ExternalIDs = map[string]string{}
	}
	for _, hit := range hits {
		for name, value := range hit.ExternalIDs {
			if value == "" {
				continue
			}
			if _, ok := result.ExternalIDs[name]; !ok {
				result.ExternalIDs[name] = value
			}
		}
	}
	ordered := hits
	if result.PreferChinese {
		var zh, rest []*Hit
		for _, h := range hits {
			if h.Lang == "zh" {
				zh = append(zh, h)
			} else {
				rest = append(rest, h)
			}
		}
		ordered = append(zh, rest...)
	}
	for _, name := range MergeFields {
		candidates := hits
		if localizedFields[name] && result.PreferChinese {
			candidates = ordered
		}
		for _, hit := range candidates {
			if hit.Has(name) {
				result.Fields[name] = fieldValue(hit, name)
				break
			}
		}
	}
}

func fieldValue(h *Hit, name string) any {
	switch name {
	case "title":
		return h.Title
	case "original_title":
		return h.OriginalTitle
	case "overview":
		return h.Overview
	case "genres":
		return h.Genres
	case "rating":
		return *h.Rating
	case "year":
		return *h.Year
	case "poster":
		return *h.Poster
	}
	return nil
}

// ---- sources.py 小工具 ----

// Number 评分归一（_number）：>10 按 /10 归一到 10 分制、
// round 2 位（Python round 的银行家舍入）、[0,10] 外回 nil。
func Number(v any) *float64 {
	var f float64
	switch t := v.(type) {
	case float64:
		f = t
	case int:
		f = float64(t)
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		if err != nil {
			return nil
		}
		f = parsed
	case nil:
		return nil
	default:
		return nil
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil
	}
	if f > 10 {
		f = f / 10.0
	}
	r := math.RoundToEven(f*100) / 100
	if r < 0 || r > 10 {
		return nil
	}
	return &r
}

// YearOf 取前 4 字符数字为年份（_year_of）。
func YearOf(raw any) *int {
	var text string
	switch t := raw.(type) {
	case string:
		text = t
	case float64:
		text = strconv.FormatFloat(t, 'f', -1, 64)
	case int:
		text = strconv.Itoa(t)
	case *int:
		if t == nil {
			return nil
		}
		text = strconv.Itoa(*t)
	case nil:
		return nil
	default:
		return nil
	}
	if len(text) > 4 {
		text = text[:4]
	}
	if text == "" {
		return nil
	}
	for _, r := range text {
		if r < '0' || r > '9' {
			return nil
		}
	}
	n, err := strconv.Atoi(text)
	if err != nil {
		return nil
	}
	return &n
}

var htmlTagRe = regexp.MustCompile(`<[^>]+>`)

// CleanTags 剥 HTML 标签（_clean_tags）。
func CleanTags(text string) string {
	return strings.TrimSpace(htmlTagRe.ReplaceAllString(text, ""))
}

var sourcesNormRe = regexp.MustCompile(`[\s.\-_:,!！?？'"“”‘’()（）\[\]]`)

// NormTitle 源内标题归一（sources._norm）：去空白与标点后小写。
func NormTitle(text string) string {
	return strings.ToLower(sourcesNormRe.ReplaceAllString(text, ""))
}

// TitleConsistent 标题一致性（_title_consistent）：归一后全等或
// 互为前缀；任一为空即不一致。
func TitleConsistent(want, got string) bool {
	w := NormTitle(want)
	g := NormTitle(got)
	if w == "" || g == "" {
		return false
	}
	return g == w || strings.HasPrefix(g, w) || strings.HasPrefix(w, g)
}

// HasCJK 是否含 CJK 字（_has_cjk：一 ≤ ch ≤ 鿿）。
func HasCJK(text string) bool {
	for _, ch := range text {
		if ch >= '一' && ch <= '鿿' {
			return true
		}
	}
	return false
}
