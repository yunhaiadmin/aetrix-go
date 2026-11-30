package dynamiclibrary

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// 规则规范化（dynamic_library.normalize_rule / parse_rule 的逐字
// 移植）：非法规则在这里挡下，错误消息与 Python ValueError 文案
// 一致（文案会落进 last_refresh_error，是对拍面）。

const (
	KindDynamic       = "dynamic"
	HardLimit         = 1000
	DefaultLimit      = 50
	DefaultRefreshTime = "04:30"
)

var (
	contentTypes   = []string{"movie", "series"}
	mediaKinds     = []string{"movie", "tv", "all"}
	sortValues     = []string{"chart", "rating", "year_desc", "date_added_desc", "name"}
	refreshModes   = []string{"manual", "hourly", "daily", "weekly"}
	mediaSourceValues = []string{"WEB-DL", "BluRay", "WEBRip", "HDTV", "DVDRip", "REMUX"}
	resolutionValues  = []string{"2160p", "1080p", "720p", "480p"}
	timeRe         = regexp.MustCompile(`^([01]\d|2[0-3]):([0-5]\d)$`)
	remuxRe        = regexp.MustCompile(`(?i)remux`)
)

// ruleError 对应 Python ValueError（parse_rule/normalize_rule 抛出，
// refresh_library 只对这类错误走 _fail 落状态）。
type ruleError struct{ Msg string }

func (e *ruleError) Error() string { return e.Msg }

func ruleErr(format string, args ...any) *ruleError {
	return &ruleError{Msg: fmt.Sprintf(format, args...)}
}

// chartRule 是规范化后的榜单配置（window 为 "" 表示 Python 的 None）。
type chartRule struct {
	Source    string
	MediaKind string
	Window    string
	Pages     int
}

type filterRule struct {
	Genres       []string
	YearMin      *int
	YearMax      *int
	RatingMin    *float64
	PersonTMDBID string // "" = 未设置
	PersonName   string
	MediaSources []string
	Resolutions  []string
}

type refreshRule struct {
	Mode    string
	Time    string
	Weekday int
}

// Rule 是规范化后的动态库规则（normalize_rule 的返回）。
type Rule struct {
	Version         int
	ContentTypes    []string
	SourceLibraryIDs []int64
	Chart           *chartRule
	Filters         filterRule
	Sort            string
	Limit           int
	Refresh         refreshRule
}

// chartSourceDef 是 chart_sources() 注册表一行。
type chartSourceDef struct {
	ID         string
	Name       string
	Available  bool
	Reason     string
	MediaKinds []string
	Windows    []string
}

// chartSources 对应 chart_sources()：TMDB 三榜可用性只看 TMDB
// 是否已配置；mdblist 一期置灰。
func chartSources(tmdbConfigured bool) []chartSourceDef {
	reason := ""
	if !tmdbConfigured {
		reason = "未配置 TMDB API Key"
	}
	kinds := []string{"movie", "tv", "all"}
	return []chartSourceDef{
		{ID: "tmdb_trending", Name: "TMDB 趋势", Available: tmdbConfigured,
			Reason: reason, MediaKinds: kinds, Windows: []string{"day", "week"}},
		{ID: "tmdb_popular", Name: "TMDB 热门", Available: tmdbConfigured,
			Reason: reason, MediaKinds: kinds},
		{ID: "tmdb_top_rated", Name: "TMDB 高分", Available: tmdbConfigured,
			Reason: reason, MediaKinds: kinds},
		{ID: "mdblist", Name: "MDBList 榜单（烂番茄等）", Available: false,
			Reason: "二期接入（需管理员配置 MDBList API Key）", MediaKinds: kinds},
	}
}

func findChartSource(list []chartSourceDef, id string) *chartSourceDef {
	for i := range list {
		if list[i].ID == id {
			return &list[i]
		}
	}
	return nil
}

func inList(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// pyStr 复刻 Python str()（JSON 值域）：nil→"None"、bool→
// "True"/"False"、float 整数值不带小数点。
func pyStr(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'g', -1, 64)
	case json.Number:
		return t.String()
	default:
		return fmt.Sprintf("%v", t)
	}
}

// pyTruthy 复刻 Python 真值（JSON 值域）。
func pyTruthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case float64:
		return t != 0
	case []any:
		return len(t) > 0
	case map[string]any:
		return len(t) > 0
	default:
		return true
	}
}

// pyInt 复刻 Python int(v)（JSON 值域）：float 截断、字符串按
// 十进制解析（容忍首尾空白与符号）、bool→1/0；失败 ok=false。
func pyInt(v any) (int64, bool) {
	switch t := v.(type) {
	case float64:
		return int64(t), true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		if err != nil {
			return 0, false
		}
		return n, true
	case bool:
		if t {
			return 1, true
		}
		return 0, true
	case json.Number:
		n, err := t.Int64()
		if err != nil {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

// pyFloat 复刻 Python float(v)。
func pyFloat(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		if err != nil {
			return 0, false
		}
		return f, true
	case bool:
		if t {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

// pyMod 复刻 Python %（结果与除数同号）。
func pyMod(a, b int) int {
	r := a % b
	if r != 0 && (r < 0) != (b < 0) {
		r += b
	}
	return r
}

// NormalizeRule 对应 normalize_rule。tmdbConfigured 决定榜单源
// 可用性（chart_sources 的集中判定）。
func NormalizeRule(raw any, tmdbConfigured bool) (*Rule, error) {
	if raw == nil {
		raw = map[string]any{}
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return nil, ruleErr("规则必须是对象")
	}
	rule := &Rule{Version: 1}

	// content_types
	rawTypes := obj["content_types"]
	if rawTypes == nil {
		rule.ContentTypes = append([]string{}, contentTypes...)
	} else {
		var list []any
		switch t := rawTypes.(type) {
		case []any:
			list = t
		case string:
			for _, ch := range t {
				list = append(list, string(ch))
			}
		default:
			return nil, fmt.Errorf("content_types 不可迭代")
		}
		for _, t := range list {
			if s, ok := t.(string); ok && inList(contentTypes, s) {
				rule.ContentTypes = append(rule.ContentTypes, s)
			}
		}
		if len(rule.ContentTypes) == 0 {
			return nil, ruleErr("至少选择一种内容类型（电影 / 剧集）")
		}
	}

	// source_library_ids
	if arr, ok := obj["source_library_ids"].([]any); ok {
		for _, v := range arr {
			n, ok := pyInt(v)
			if !ok {
				return nil, ruleErr("来源库 id 非法")
			}
			rule.SourceLibraryIDs = append(rule.SourceLibraryIDs, n)
		}
	}

	// chart
	if rawChart := obj["chart"]; rawChart != nil {
		chartObj, ok := rawChart.(map[string]any)
		if !ok {
			return nil, ruleErr("榜单配置必须是对象")
		}
		srcID := ""
		if v := chartObj["source"]; pyTruthy(v) {
			srcID = pyStr(v)
		}
		src := findChartSource(chartSources(tmdbConfigured), srcID)
		if src == nil {
			return nil, ruleErr("未知榜单源：%s", pyStr(chartObj["source"]))
		}
		if !src.Available {
			reason := src.Reason
			if reason == "" {
				reason = src.Name
			}
			return nil, ruleErr("榜单源暂不可用：%s", reason)
		}
		mediaKind := "all"
		if v := chartObj["media_kind"]; pyTruthy(v) {
			mediaKind = pyStr(v)
		}
		if !inList(mediaKinds, mediaKind) {
			return nil, ruleErr("榜单类型只能是 movie / tv / all")
		}
		window := ""
		if len(src.Windows) > 0 {
			window = "week"
			if v := chartObj["window"]; pyTruthy(v) {
				window = pyStr(v)
			}
			if !inList(src.Windows, window) {
				return nil, ruleErr("榜单窗口只能是 %s", strings.Join(src.Windows, " / "))
			}
		}
		pages := int64(2)
		if v := chartObj["pages"]; pyTruthy(v) {
			n, ok := pyInt(v)
			if !ok {
				return nil, ruleErr("榜单页数非法")
			}
			pages = n
		}
		if pages < 1 {
			pages = 1
		}
		if pages > 5 {
			pages = 5
		}
		rule.Chart = &chartRule{Source: src.ID, MediaKind: mediaKind,
			Window: window, Pages: int(pages)}
	}

	// filters
	filtersIn := map[string]any{}
	if fv := obj["filters"]; fv != nil {
		if fm, ok := fv.(map[string]any); ok {
			filtersIn = fm
		} else if pyTruthy(fv) {
			return nil, ruleErr("筛选条件必须是对象")
		}
	}
	intOrNone := func(key string) (*int, error) {
		v := filtersIn[key]
		if v == nil || (func() bool { s, ok := v.(string); return ok && s == "" })() {
			return nil, nil
		}
		n, ok := pyInt(v)
		if !ok {
			return nil, ruleErr("%s 必须是整数", key)
		}
		iv := int(n)
		return &iv, nil
	}
	var err error
	if rule.Filters.YearMin, err = intOrNone("year_min"); err != nil {
		return nil, err
	}
	if rule.Filters.YearMax, err = intOrNone("year_max"); err != nil {
		return nil, err
	}
	if rv := filtersIn["rating_min"]; rv != nil && !(func() bool { s, ok := rv.(string); return ok && s == "" })() {
		f, ok := pyFloat(rv)
		if !ok {
			return nil, ruleErr("评分下限必须是数字")
		}
		if !(f > 0 && f <= 10) {
			return nil, ruleErr("评分下限需在 0~10 之间")
		}
		rule.Filters.RatingMin = &f
	}
	for _, g := range anyList(filtersIn["genres"]) {
		if s := strings.TrimSpace(pyStr(g)); s != "" {
			rule.Filters.Genres = append(rule.Filters.Genres, s)
		}
	}
	for _, s := range anyList(filtersIn["media_sources"]) {
		if str, ok := s.(string); ok && inList(mediaSourceValues, str) {
			rule.Filters.MediaSources = append(rule.Filters.MediaSources, str)
		}
	}
	for _, s := range anyList(filtersIn["resolutions"]) {
		if str, ok := s.(string); ok && inList(resolutionValues, str) {
			rule.Filters.Resolutions = append(rule.Filters.Resolutions, str)
		}
	}
	if v := filtersIn["person_tmdb_id"]; pyTruthy(v) {
		rule.Filters.PersonTMDBID = strings.TrimSpace(pyStr(v))
	}
	if v := filtersIn["person_name"]; pyTruthy(v) {
		rule.Filters.PersonName = strings.TrimSpace(pyStr(v))
	}

	// sort
	sortVal := ""
	if v := obj["sort"]; pyTruthy(v) {
		sortVal = pyStr(v)
	} else if rule.Chart != nil {
		sortVal = "chart"
	} else {
		sortVal = "rating"
	}
	if !inList(sortValues, sortVal) {
		return nil, ruleErr("未知排序：%s", sortVal)
	}
	if sortVal == "chart" && rule.Chart == nil {
		return nil, ruleErr("按榜单序排序必须先选榜单")
	}
	rule.Sort = sortVal

	// limit
	limitRaw, hasLimit := obj["limit"]
	var limit int64
	if !hasLimit {
		limit = DefaultLimit
	} else {
		n, ok := pyInt(limitRaw)
		if !ok {
			return nil, ruleErr("成员上限必须是整数")
		}
		limit = n
	}
	if limit < 0 || limit > HardLimit {
		return nil, ruleErr("成员上限需在 0~%d 之间（0 = 不限，仍受硬顶约束）", HardLimit)
	}
	rule.Limit = int(limit)

	// refresh
	refreshIn := map[string]any{}
	if rv := obj["refresh"]; rv != nil {
		if rm, ok := rv.(map[string]any); ok {
			refreshIn = rm
		} else if pyTruthy(rv) {
			return nil, fmt.Errorf("refresh 不可迭代")
		}
	}
	mode := "daily"
	if v := refreshIn["mode"]; pyTruthy(v) {
		mode = pyStr(v)
	}
	if !inList(refreshModes, mode) {
		return nil, ruleErr("未知刷新模式：%s", mode)
	}
	rtime := DefaultRefreshTime
	if v := refreshIn["time"]; pyTruthy(v) {
		rtime = pyStr(v)
	}
	if mode == "daily" || mode == "weekly" {
		m := timeRe.FindStringSubmatch(strings.TrimSpace(rtime))
		if m == nil {
			return nil, ruleErr("刷新时间必须是 HH:MM 格式")
		}
		rtime = m[1] + ":" + m[2]
	}
	weekday := int64(0)
	if v := refreshIn["weekday"]; pyTruthy(v) {
		n, ok := pyInt(v)
		if !ok {
			return nil, ruleErr("刷新星期非法")
		}
		weekday = n
	}
	rule.Refresh = refreshRule{Mode: mode, Time: rtime,
		Weekday: pyMod(int(weekday), 7)}
	return rule, nil
}

func anyList(v any) []any {
	if arr, ok := v.([]any); ok {
		return arr
	}
	return nil
}

// ParseRule 对应 parse_rule：读库行规则 JSON 并规范化。
func ParseRule(dynamicRule *string, tmdbConfigured bool) (*Rule, error) {
	if dynamicRule == nil || *dynamicRule == "" {
		return nil, ruleErr("动态库未配置规则")
	}
	var data any
	if err := json.Unmarshal([]byte(*dynamicRule), &data); err != nil {
		return nil, ruleErr("动态库规则损坏：%v", err)
	}
	return NormalizeRule(data, tmdbConfigured)
}
