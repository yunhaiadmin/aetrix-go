package metasources

// 本文件补齐第 4 步 S2 留账的两件：
//  1. ApplyToItem —— metasources/engine.py 的 apply_to_item 落库部分
//     （S0 时只移植了采集/归并引擎，落库留给 enrich 族接线时补）；
//  2. OverrideDoubanRate —— S0 挂账：豆瓣源 rate 特殊口径以豆瓣
//     客户端 MinInterval 覆盖（config.go SnapshotFromConfig 注释）。

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

// OverrideDoubanRate 把快照里豆瓣源的 Rate 覆盖为豆瓣客户端的
// MinInterval（秒）。Python 侧 metasources 的豆瓣源 rate 取
// douban.min_interval 配置（豆瓣自己的限速口径），不用统一的
// meta_source_rate_douban。minIntervalSec<=0 时不覆盖。
func OverrideDoubanRate(snap *Snapshot, minIntervalSec float64) {
	if snap == nil || minIntervalSec <= 0 {
		return
	}
	for i := range snap.Sources {
		if snap.Sources[i].ID == "douban" {
			snap.Sources[i].Rate = minIntervalSec
		}
	}
}

// ApplyItem 是 ApplyToItem 需要的条目字段面（enrich.Item 实现）。
type ApplyItem interface {
	Name() string
	SetName(string)
	Overview() string
	SetOverview(string)
	Genres() string
	SetGenres(string)
	Rating() *float64
	SetRating(float64)
	Year() *int
	SetYear(int)
	PosterPath() string
	PrimaryImageURL() string
	SetPrimaryImageURL(string)
	TmdbID() string
	SetTmdbID(string)
	ImdbID() string
	SetImdbID(string)
	ExternalIDs() string
	SetExternalIDs(string)
	MetadataSource() string
	SetMetadataSource(string)
}

// ApplyToItem 对应 engine.apply_to_item：把归并结果落到条目上，
// 返回实际写入的字段名列表。默认只补空缺（fillMissingOnly=true）；
// 修复轮（repair）传 false 可覆盖。cast 落库经 applyCast 回调
// （enrich 的 people 行唯一写入实现），回调返回是否写了行；
// 回调为 nil 时演员跳过（与 Python 不给 db 时同口径）。
func ApplyToItem(item ApplyItem, result *CollectResult, fillMissingOnly bool, applyCast func([]CastRow) bool) []string {
	if result == nil {
		return nil
	}
	if len(result.Fields) == 0 && len(result.ExternalIDs) == 0 && len(result.Cast) == 0 {
		return nil
	}
	var changed []string
	blank := func(s string) bool { return strings.TrimSpace(s) == "" }

	if v, ok := result.Fields["title"]; ok {
		if title, _ := v.(string); title != "" && (!fillMissingOnly || blank(item.Name())) {
			if cleaned := tmdb.CleanTitle(title); cleaned != "" && cleaned != item.Name() {
				item.SetName(cleaned)
				changed = append(changed, "name")
			}
		}
	}
	if v, ok := result.Fields["overview"]; ok {
		if overview, _ := v.(string); overview != "" && (!fillMissingOnly || blank(item.Overview())) {
			if overview != item.Overview() {
				item.SetOverview(overview)
				changed = append(changed, "overview")
			}
		}
	}
	if v, ok := result.Fields["genres"]; ok {
		var genres []string
		switch g := v.(type) {
		case []string:
			genres = g
		case []any:
			for _, e := range g {
				if s, _ := e.(string); s != "" {
					genres = append(genres, s)
				}
			}
		}
		if len(genres) > 0 && (!fillMissingOnly || blank(item.Genres())) {
			text := strings.Join(genres, ",")
			if text != "" && text != item.Genres() {
				item.SetGenres(text)
				changed = append(changed, "genres")
			}
		}
	}
	if v, ok := result.Fields["rating"]; ok && v != nil {
		if rating, isNum := numOf(v); isNum && (!fillMissingOnly || item.Rating() == nil) {
			if item.Rating() == nil || *item.Rating() != rating {
				item.SetRating(rating)
				changed = append(changed, "community_rating")
			}
		}
	}
	if v, ok := result.Fields["year"]; ok && v != nil {
		if year, isNum := intOf(v); isNum && year != 0 && (!fillMissingOnly || item.Year() == nil) {
			if item.Year() == nil || *item.Year() != year {
				item.SetYear(year)
				changed = append(changed, "production_year")
			}
		}
	}
	if v, ok := result.Fields["poster"]; ok {
		if poster, _ := v.(string); poster != "" && (!fillMissingOnly || (item.PosterPath() == "" && item.PrimaryImageURL() == "")) {
			// 只写 URL，不在这里下载（写库阶段不发 HTTP）。
			if poster != item.PrimaryImageURL() {
				item.SetPrimaryImageURL(poster)
				changed = append(changed, "primary_image_url")
			}
		}
	}

	beforeIDs := loadExternalIDs(item.ExternalIDs())
	ids := make(map[string]string, len(beforeIDs))
	for k, v := range beforeIDs {
		ids[k] = v
	}
	for k, v := range result.ExternalIDs {
		if v != "" {
			ids[k] = v
		}
	}
	// 与已有独立列保持一致：列里的值优先于本轮采到的。
	if item.TmdbID() != "" {
		ids["tmdb"] = item.TmdbID()
	} else if result.ExternalIDs["tmdb"] != "" {
		item.SetTmdbID(result.ExternalIDs["tmdb"])
		changed = append(changed, "tmdb_id")
	}
	if item.ImdbID() != "" {
		ids["imdb"] = item.ImdbID()
	} else if result.ExternalIDs["imdb"] != "" {
		item.SetImdbID(result.ExternalIDs["imdb"])
		changed = append(changed, "imdb_id")
	}
	if !equalStringMap(ids, beforeIDs) {
		if raw, err := marshalExternalIDs(ids); err == nil {
			item.SetExternalIDs(raw)
			changed = append(changed, "external_ids")
		}
	}

	if applyCast != nil && len(result.Cast) > 0 {
		if applyCast(result.Cast) {
			changed = append(changed, "cast")
		}
	}

	if len(changed) > 0 && item.MetadataSource() == "" {
		primary := result.Primary()
		if primary == "" {
			primary = "multisource"
		}
		item.SetMetadataSource(primary)
	}
	return changed
}

// loadExternalIDs 解析条目 external_ids（坏 JSON / 非 dict 一律空）。
func loadExternalIDs(raw string) map[string]string {
	out := map[string]string{}
	if strings.TrimSpace(raw) == "" {
		return out
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return out
	}
	for k, v := range parsed {
		switch t := v.(type) {
		case string:
			out[k] = t
		case float64:
			out[k] = strconv.FormatFloat(t, 'f', -1, 64)
		}
	}
	return out
}

// marshalExternalIDs 对应 json.dumps(ids, ensure_ascii=False,
// sort_keys=True)：Go 的 map 序列化按 key 排序；关 HTML 转义以贴近
// Python 输出（编号值一般为 ASCII，差异面极小）。
func marshalExternalIDs(ids map[string]string) (string, error) {
	var sb strings.Builder
	enc := json.NewEncoder(&sb)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(ids); err != nil {
		return "", err
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}

func equalStringMap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

func numOf(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case int:
		return float64(t), true
	case *float64:
		if t != nil {
			return *t, true
		}
	}
	return 0, false
}

func intOf(v any) (int, bool) {
	switch t := v.(type) {
	case int:
		return t, true
	case float64:
		return int(t), true
	case *int:
		if t != nil {
			return *t, true
		}
	}
	return 0, false
}
