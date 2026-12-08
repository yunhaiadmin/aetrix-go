package tmdb

// 本文件是 cedar tmdb.py 中「落库口径纯函数」的移植（第 4 步 S2）：
// clean_title / 绑定复核门 / cast_list / image_specs / apply_runtime
// 的取值口径。写 item 字段的 apply 族在 enrich 包内（依赖条目结构），
// 这里只放不依赖条目结构的纯函数，供 enrich 与 metasources 共用
// （横切能力只许一套）。

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// CastLimit 对应 TMDB_CAST_LIMIT：演员表一次取前 10。
const CastLimit = 10

// ProvisionalMetadataSource 对应 PROVISIONAL_METADATA_SOURCE：
// 源站暂定填充的 metadata_source 值，不享受「只填空」保护。
const ProvisionalMetadataSource = "applecms"

var (
	yearSuffixRe          = regexp.MustCompile(`\s*[\(（]\s*(?:19|20)\d{2}\s*[\)）]\s*$`)
	nameYearSuffixValueRe = regexp.MustCompile(`[\(（]\s*((?:19|20)\d{2})\s*[\)）]\s*$`)
	titleSplitRe          = regexp.MustCompile(`[:：]`)
	titleCtrlRe           = regexp.MustCompile("[\x00-\x1f\x7f\\\\\"<>|]")
	titleInvisibleRe      = regexp.MustCompile("[\u200b-\u200f\u202a-\u202e\u2060-\u2064\u2066-\u2069\ufeff]")
	spaceRunRe            = regexp.MustCompile(`\s+`)
)

// StripYearSuffix 对应 strip_year_suffix：去掉标题末尾的年份后缀
// （半角/全角括号都认）。
func StripYearSuffix(name string) string {
	if name == "" {
		return ""
	}
	return strings.TrimSpace(yearSuffixRe.ReplaceAllString(name, ""))
}

// YearFromNameSuffix 对应 year_from_name_suffix：标题末尾年份后缀里的
// 年份值，无后缀返回 nil。
func YearFromNameSuffix(name string) *int {
	m := nameYearSuffixValueRe.FindStringSubmatch(name)
	if m == nil {
		return nil
	}
	y, err := strconv.Atoi(m[1])
	if err != nil {
		return nil
	}
	return &y
}

// CleanTitle 对应 clean_title：写 item.name 的唯一入口（TMDB / 豆瓣 /
// 多源共用，一套口径）。顺序：去年份后缀 → 切冒号副标题 → 清控制/
// 零宽/反斜杠 → 折叠空白。清完为空返回 ""，调用方不写空名。
func CleanTitle(name string) string {
	s := StripYearSuffix(name)
	if s == "" {
		return ""
	}
	if loc := titleSplitRe.FindStringIndex(s); loc != nil {
		head := strings.Trim(strings.TrimRight(s[:loc[0]], " ·—–-"), " ")
		if head != "" {
			s = head
		} else {
			// 「:xxx」这种开头就冒号的怪名：退回全串并把冒号降级为空格
			s = titleSplitRe.ReplaceAllString(StripYearSuffix(name), " ")
		}
	}
	s = titleCtrlRe.ReplaceAllString(s, " ")
	s = titleInvisibleRe.ReplaceAllString(s, "")
	return strings.TrimSpace(spaceRunRe.ReplaceAllString(s, " "))
}

// YearFromTMDBDate 对应 _year_from_tmdb_date：从 first_air_date /
// release_date 取年份。
func YearFromTMDBDate(data map[string]any) *int {
	if data == nil {
		return nil
	}
	for _, key := range []string{"first_air_date", "release_date"} {
		v, ok := data[key].(string)
		if !ok || len(v) < 4 {
			continue
		}
		head := v[:4]
		if y, err := strconv.Atoi(head); err == nil && y >= 1900 && y <= 2100 {
			return &y
		}
	}
	return nil
}

// DetailsMediaKind 对应 details_media_kind：从 TMDB 载荷判媒体类型，
// 判不出返回 ""。
func DetailsMediaKind(data map[string]any) string {
	if data == nil {
		return ""
	}
	if s, _ := data["first_air_date"].(string); s != "" {
		return "series"
	}
	if _, ok := data["seasons"]; ok {
		return "series"
	}
	if _, ok := data["number_of_seasons"]; ok {
		return "series"
	}
	if s, _ := data["release_date"].(string); s != "" {
		return "movie"
	}
	return ""
}

// BindingRejectReason 对应 binding_reject_reason（全仓唯一口径）：
// 返回 "" = 可接受绑定；否则 "details_not_found" / "kind_mismatch" /
// "year_mismatch"（年份差 >1 年；任一侧缺失不判）。
func BindingRejectReason(data map[string]any, kind string, expectedYear *int) string {
	// Python 口径：data.get("id") 真值判定——数字 id 同样算有 id，
	// 只有缺失/空串/0 才算查不到（idStr 统一数值与字符串形态）。
	if data == nil || strOf(data["id"]) == "" || strOf(data["id"]) == "0" {
		return "details_not_found"
	}
	if kind == "series" || kind == "movie" {
		if mk := DetailsMediaKind(data); mk != "" && mk != kind {
			return "kind_mismatch"
		}
	}
	dy := YearFromTMDBDate(data)
	if expectedYear != nil && dy != nil {
		d := *dy - *expectedYear
		if d < 0 {
			d = -d
		}
		if d > 1 {
			return "year_mismatch"
		}
	}
	return ""
}

// ExtractAirDates 对应 extract_air_dates：从 TMDB 负载提取
// (production_year, premiere_date)。
func ExtractAirDates(data map[string]any) (*int, *time.Time) {
	raw := ""
	if data != nil {
		if s, _ := data["first_air_date"].(string); s != "" {
			raw = strings.TrimSpace(s)
		} else if s, _ := data["release_date"].(string); s != "" {
			raw = strings.TrimSpace(s)
		}
	}
	m := regexp.MustCompile(`^(\d{4})(?:-(\d{1,2})(?:-(\d{1,2}))?)?$`).FindStringSubmatch(raw)
	if m == nil {
		return nil, nil
	}
	year, err := strconv.Atoi(m[1])
	if err != nil {
		return nil, nil
	}
	var premiere *time.Time
	if m[2] != "" && m[3] != "" {
		mo, _ := strconv.Atoi(m[2])
		da, _ := strconv.Atoi(m[3])
		t := time.Date(year, time.Month(mo), da, 0, 0, 0, 0, time.Local)
		if t.Year() == year && int(t.Month()) == mo && t.Day() == da {
			premiere = &t
		}
	}
	return &year, premiere
}

// EpisodeAirDate 取单集 TMDB 载荷的 air_date（2026-12-09 日历数据
// 落地 W1）。只认严格 YYYY-MM-DD：空串、"0000-00-00"、不存在的
// 日历日（2026-02-30）一律丢弃（未定档的集常见空值）。
// 与 ExtractAirDates 同口径：日期零点落库（time.Local），
// 回绕校验防脏值；返回 nil 表示未知、不写。
func EpisodeAirDate(data map[string]any) *time.Time {
	raw := ""
	if data != nil {
		if s, _ := data["air_date"].(string); s != "" {
			raw = strings.TrimSpace(s)
		}
	}
	m := regexp.MustCompile(`^(\d{4})-(\d{1,2})-(\d{1,2})$`).FindStringSubmatch(raw)
	if m == nil {
		return nil
	}
	year, _ := strconv.Atoi(m[1])
	mo, _ := strconv.Atoi(m[2])
	da, _ := strconv.Atoi(m[3])
	t := time.Date(year, time.Month(mo), da, 0, 0, 0, 0, time.Local)
	if t.Year() == year && int(t.Month()) == mo && t.Day() == da {
		return &t
	}
	return nil
}

// RuntimeTicksFrom 对应 runtime_ticks_from：TMDB 载荷片长（分钟）→
// 100ns ticks。电影/单集是 runtime；剧集是 episode_run_time 取第一个
// 正数。没有返回 0。
func RuntimeTicksFrom(details map[string]any) int64 {
	if details == nil {
		return 0
	}
	var cands []any
	cands = append(cands, details["runtime"])
	if ert, ok := details["episode_run_time"].([]any); ok {
		cands = append(cands, ert...)
	}
	for _, v := range cands {
		minutes := 0
		switch n := v.(type) {
		case json.Number:
			if f, err := n.Float64(); err == nil {
				minutes = int(f)
			}
		case float64:
			minutes = int(n)
		case int:
			minutes = n
		case string:
			minutes, _ = strconv.Atoi(n)
		}
		if minutes > 0 && minutes < 24*60 {
			return int64(minutes) * 60 * 10_000_000
		}
	}
	return 0
}

// ImageSpecs 对应 image_specs：一次刮削要落的图片 (kind, url) 列表
// （海报 w500 / 背景 w1280，尺寸口径只此一处）。
func ImageSpecs(imageBase string, payloads ...map[string]any) [][2]string {
	var out [][2]string
	for _, data := range payloads {
		if data == nil {
			continue
		}
		if p, _ := data["poster_path"].(string); p != "" {
			out = append(out, [2]string{"Primary", imageBase + "/w500" + p})
		}
		if b, _ := data["backdrop_path"].(string); b != "" {
			out = append(out, [2]string{"Backdrop", imageBase + "/w1280" + b})
		}
	}
	return out
}

// SeasonPosterURL 对应 _season_poster_url：季详情载荷 → 季海报完整 URL。
func SeasonPosterURL(imageBase string, data map[string]any) string {
	if data == nil {
		return ""
	}
	p, _ := data["poster_path"].(string)
	if p == "" {
		return ""
	}
	return imageBase + "/w500" + p
}

// CastRow 与 metasources.CastRow / Python cast_list 行同形状。
type CastRow struct {
	Name      string `json:"name"`
	Role      string `json:"role"`
	Image     string `json:"image"`
	SortOrder int    `json:"sort_order"`
	PersonID  string `json:"person_id"`
}

var cjkOriginalLangs = map[string]bool{"zh": true, "cn": true}

// CastList 对应 cast_list：从 details 的 credits 取前 N 个演员
// （头像 w185；华语片拼音角色名留空）。
func CastList(imageBase string, details map[string]any, limit int) []CastRow {
	if details == nil {
		return nil
	}
	if limit <= 0 {
		limit = CastLimit
	}
	credits, _ := details["credits"].(map[string]any)
	if credits == nil {
		return nil
	}
	cast, _ := credits["cast"].([]any)
	origLang, _ := details["original_language"].(string)
	cjkTitle := cjkOriginalLangs[strings.ToLower(origLang)]
	var out []CastRow
	for _, cv := range cast {
		if len(out) >= limit {
			break
		}
		c, _ := cv.(map[string]any)
		if c == nil {
			continue
		}
		name := strings.TrimSpace(strOf(c["name"]))
		if name == "" {
			continue
		}
		role := strings.TrimSpace(strOf(c["character"]))
		if cjkTitle && IsRomanizedRole(name, role) {
			role = ""
		}
		image := ""
		if p, _ := c["profile_path"].(string); p != "" {
			image = imageBase + "/w185" + p
		}
		out = append(out, CastRow{
			Name:      name,
			Role:      role,
			Image:     image,
			SortOrder: len(out),
			PersonID:  strOf(c["id"]),
		})
	}
	return out
}

// AggregateCastList 对应 aggregate_cast_list：aggregate_credits 载荷 →
// 与 CastList 同形状（角色取 roles 数组第一个角色名）。
func AggregateCastList(imageBase string, data map[string]any, limit int, originalLanguage string) []CastRow {
	if data == nil {
		return nil
	}
	if limit <= 0 {
		limit = CastLimit
	}
	cast, _ := data["cast"].([]any)
	cjkTitle := cjkOriginalLangs[strings.ToLower(originalLanguage)]
	var out []CastRow
	for _, cv := range cast {
		if len(out) >= limit {
			break
		}
		c, _ := cv.(map[string]any)
		if c == nil {
			continue
		}
		name := strings.TrimSpace(strOf(c["name"]))
		if name == "" {
			continue
		}
		role := ""
		if roles, ok := c["roles"].([]any); ok {
			for _, rv := range roles {
				if r, _ := rv.(map[string]any); r != nil {
					role = strings.TrimSpace(strOf(r["character"]))
					if role != "" {
						break
					}
				}
			}
		}
		if role == "" {
			role = strings.TrimSpace(strOf(c["character"]))
		}
		if cjkTitle && IsRomanizedRole(name, role) {
			role = ""
		}
		image := ""
		if p, _ := c["profile_path"].(string); p != "" {
			image = imageBase + "/w185" + p
		}
		out = append(out, CastRow{
			Name:      name,
			Role:      role,
			Image:     image,
			SortOrder: len(out),
			PersonID:  strOf(c["id"]),
		})
	}
	return out
}

// PickPrimaryPoster 对应 pick_primary_poster：textless_first 开时把
// 无文字海报（iso_639_1 为空）稳定排到最前再取第一张。
func PickPrimaryPoster(posters []map[string]any, textlessFirst bool) map[string]any {
	if len(posters) == 0 {
		return nil
	}
	if !textlessFirst {
		return posters[0]
	}
	for _, p := range posters {
		if p != nil {
			if iso, _ := p["iso_639_1"].(string); iso == "" {
				return p
			}
		}
	}
	return posters[0]
}

var (
	episodePlaceholderRe1 = regexp.MustCompile(`^第\s*\d+\s*集$`)
	episodePlaceholderRe2 = regexp.MustCompile(`^.+ 第\s*\d+\s*集( .+)? S\d{1,2}E\d{1,3}$`)
)

// IsPlaceholderEpisodeTitle 对应 _is_placeholder_episode_title：
// 单集占位标题判定（严格：宁可漏判不许误伤真实标题）。
func IsPlaceholderEpisodeTitle(name string) bool {
	n := strings.TrimSpace(name)
	if n == "" {
		return true
	}
	if episodePlaceholderRe1.MatchString(n) {
		return true
	}
	if episodePlaceholderRe2.MatchString(n) {
		return true
	}
	return false
}

// strOf 把 JSON 标量转字符串（数字按 Python str() 口径：整数不带小数点）。
func strOf(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		if t {
			return "True"
		}
		return "False"
	default:
		return ""
	}
}
