// Package enrich 是第 4 步 S2：cedar enrich_worker 刮削族的 Go 移植。
//
// 组成：双队列（identify 识别 / fill 补资料，两段式）组认领工人
// （C1）、enrich janitor 环（C2）、季海报补齐决策（C6，随 fetch/apply
// 落地）、metasources 落库接线与 S0 两挂账的接线点。
//
// 工人形态照第 3 步框架定版：有界 goroutine 池＋channel 背压、认领
// FOR UPDATE SKIP LOCKED、每任务 context、errgroup＋SetLimit、重试
// 指数退避＋抖动、官方 rate 限流、panic recover 隔离、slog。
// 字段口径逐项以 cedar-stack 现行代码实查为准（盘点对照表见
// tools/workers-parity/enrich/INVENTORY.md）。
package enrich

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// ItemColumns 是 emby_items 中 enrich 族读写的列全集（写回只写与
// 载入时不同的列，等价 Python ORM 的脏字段提交）。
var ItemColumns = []string{
	"id", "guid", "library_id", "item_type", "name", "original_title",
	"sort_name", "overview", "tagline", "parent_id", "series_id",
	"season_number", "episode_number", "production_year",
	"community_rating", "official_rating", "genres", "tags", "studios",
	"networks", "studios_logos", "networks_logos", "platforms", "tmdb_id", "imdb_id", "tvdb_id", "tmdb_loose_repair_at", "aliases",
	"pinyin_full", "pinyin_initials", "pinyin_initials_variants",
	"countries", "languages",
	"file_path", "drive_file_id", "source_id", "provider_file_id",
	"scan_title", "scan_year", "content_hash", "content_hash_algo",
	"identity_json", "chapters_json", "drive_share_ok",
	"drive_share_checked_at", "container", "size", "file_mtime",
	"duration_ticks", "metadata_runtime_ticks", "bitrate", "width",
	"height", "video_codec", "audio_codec", "audio_languages",
	"subtitle_languages", "video_resolution", "media_source",
	"poster_path", "backdrop_path", "primary_image_url",
	"backdrop_image_url", "primary_image_source", "poster_blur_hash",
	"backdrop_blur_hash", "last_probed_at", "moov_position",
	"probe_status", "probe_priority", "probe_attempts",
	"probe_next_retry_at", "probe_claimed_at", "probe_last_error",
	"last_scraped_at", "repair_requested_at", "is_hidden", "date_added",
	"last_content_added_at", "premiere_date", "date_modified",
	"file_fingerprint", "enrich_status", "enrich_attempts",
	"enrich_next_retry_at", "enrich_claimed_at", "enrich_claim_token",
	"enrich_last_error", "enrich_failed_reschedules",
	"enrich_none_reschedules", "enrich_priority",
	"enrich_field_refill_done", "metadata_locked", "manual_unbound",
	"metadata_source", "external_ids", "identity_bound", "has_identity",
	"deleted_at", "missing_since", "missing_count", "merged_into_id",
	"upstream_source_id",
}

var itemColumnSet = func() map[string]bool {
	m := make(map[string]bool, len(ItemColumns))
	for _, c := range ItemColumns {
		m[c] = true
	}
	return m
}()

// Item 是一条 emby_items 行的值袋：cols 保存当前值、orig 保存载入
// 时的快照，Save 时只回写差异列。
type Item struct {
	cols map[string]any
	orig map[string]any
}

// NewItemFromRow 由一行查询结果构造（值须已归一化为
// string/int64/float64/bool/time.Time/nil 之一）。
func NewItemFromRow(row map[string]any) *Item {
	cols := make(map[string]any, len(row))
	orig := make(map[string]any, len(row))
	for k, v := range row {
		cols[k] = v
		orig[k] = v
	}
	return &Item{cols: cols, orig: orig}
}

// ID 条目 id。
func (it *Item) ID() int64 { return it.Int("id") }

// Get 取原始列值。
func (it *Item) Get(col string) any { return it.cols[col] }

// Set 写列值（仅限 ItemColumns 内的列）。
func (it *Item) Set(col string, v any) {
	if itemColumnSet[col] {
		it.cols[col] = v
	}
}

// Str 取字符串列（nil → ""）。
func (it *Item) Str(col string) string {
	switch v := it.cols[col].(type) {
	case string:
		return v
	case nil:
		return ""
	default:
		return ""
	}
}

// StrPtr 取可空字符串列。
func (it *Item) StrPtr(col string) *string {
	if v, ok := it.cols[col].(string); ok {
		s := v
		return &s
	}
	return nil
}

// Int 取整数列（nil → 0）。
func (it *Item) Int(col string) int64 {
	switch v := it.cols[col].(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case float64:
		return int64(v)
	default:
		return 0
	}
}

// IntPtr 取可空整数列。
func (it *Item) IntPtr(col string) *int {
	if v := it.cols[col]; v != nil {
		n := int(it.Int(col))
		return &n
	}
	return nil
}

// FloatPtr 取可空浮点列。
func (it *Item) FloatPtr(col string) *float64 {
	switch v := it.cols[col].(type) {
	case float64:
		f := v
		return &f
	case int64:
		f := float64(v)
		return &f
	default:
		return nil
	}
}

// Bool 取布尔列（nil → false）。
func (it *Item) Bool(col string) bool {
	b, _ := it.cols[col].(bool)
	return b
}

// BoolPtr 取可空布尔列。
func (it *Item) BoolPtr(col string) *bool {
	if v, ok := it.cols[col].(bool); ok {
		return &v
	}
	return nil
}

// TimePtr 取可空时间列。
func (it *Item) TimePtr(col string) *time.Time {
	if v, ok := it.cols[col].(time.Time); ok {
		t := v
		return &t
	}
	return nil
}

// ---- metasources.ApplyItem 接口 ----

func (it *Item) Name() string                { return it.Str("name") }
func (it *Item) SetName(s string)            { it.Set("name", s) }
func (it *Item) Overview() string            { return it.Str("overview") }
func (it *Item) SetOverview(s string)        { it.Set("overview", s) }
func (it *Item) Genres() string              { return it.Str("genres") }
func (it *Item) SetGenres(s string)          { it.Set("genres", s) }
func (it *Item) Rating() *float64            { return it.FloatPtr("community_rating") }
func (it *Item) SetRating(f float64)         { it.Set("community_rating", f) }
func (it *Item) Year() *int                  { return it.IntPtr("production_year") }
func (it *Item) SetYear(y int)               { it.Set("production_year", int64(y)) }
func (it *Item) PosterPath() string          { return it.Str("poster_path") }
func (it *Item) PrimaryImageURL() string     { return it.Str("primary_image_url") }
func (it *Item) SetPrimaryImageURL(s string) { it.Set("primary_image_url", s) }
func (it *Item) TmdbID() string              { return it.Str("tmdb_id") }
func (it *Item) SetTmdbID(s string)          { it.Set("tmdb_id", s) }
func (it *Item) ImdbID() string              { return it.Str("imdb_id") }
func (it *Item) SetImdbID(s string)          { it.Set("imdb_id", s) }
func (it *Item) TvdbID() string              { return it.Str("tvdb_id") }
func (it *Item) SetTvdbID(s string)          { it.Set("tvdb_id", s) }
func (it *Item) ExternalIDs() string         { return it.Str("external_ids") }
func (it *Item) SetExternalIDs(s string)     { it.Set("external_ids", s) }
func (it *Item) MetadataSource() string      { return it.Str("metadata_source") }
func (it *Item) SetMetadataSource(s string)  { it.Set("metadata_source", s) }

// ---- 身份口径（identity_gate，全仓唯一一份的 Go 侧实现） ----

// ExternalIDKeys 对应 EXTERNAL_ID_KEYS：在用的外部编号来源键。
var ExternalIDKeys = []string{"tmdb", "imdb", "douban", "bangumi", "anilist", "tvmaze", "tvdb"}

// ExternalIDsMap 解析 external_ids JSON（坏 JSON / 非对象一律空表）。
func (it *Item) ExternalIDsMap() map[string]string {
	out := map[string]string{}
	raw := strings.TrimSpace(it.Str("external_ids"))
	if raw == "" {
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
		case bool:
			if t {
				out[k] = "True"
			} else {
				out[k] = "False"
			}
		}
	}
	return out
}

// SetExternalIDsMap 写回 external_ids（sort_keys 口径）。
func (it *Item) SetExternalIDsMap(ids map[string]string) {
	if len(ids) == 0 {
		it.Set("external_ids", nil)
		return
	}
	anyMap := make(map[string]any, len(ids))
	for k, v := range ids {
		anyMap[k] = v
	}
	b, err := marshalSortedJSON(anyMap)
	if err == nil {
		it.Set("external_ids", b)
	}
}

// IsBoundRow 对应 identity_gate.is_bound_row：tmdb/imdb 独立列任一
// 非空，或 external_ids 任一在用来源键非空（strip 后）。
func (it *Item) IsBoundRow() bool {
	if strings.TrimSpace(it.Str("tmdb_id")) != "" || strings.TrimSpace(it.Str("imdb_id")) != "" {
		return true
	}
	ids := it.ExternalIDsMap()
	for _, k := range ExternalIDKeys {
		if strings.TrimSpace(ids[k]) != "" {
			return true
		}
	}
	return false
}

// ExternalID 取某个外部编号：独立列优先（tmdb/imdb/tvdb），否则
// external_ids（对应 _external_id 的列优先口径）。
func (it *Item) ExternalID(key string) string {
	switch key {
	case "tmdb":
		if v := strings.TrimSpace(it.Str("tmdb_id")); v != "" {
			return v
		}
	case "imdb":
		if v := strings.TrimSpace(it.Str("imdb_id")); v != "" {
			return v
		}
	case "tvdb":
		if v := strings.TrimSpace(it.Str("tvdb_id")); v != "" {
			return v
		}
	}
	return strings.TrimSpace(it.ExternalIDsMap()[key])
}

// MergeExternalID 对应 _merge_external_id：只填空（已有同键非空值
// 不覆盖）；tmdb/imdb/tvdb 同步独立列（同样只填空）。返回是否有写入。
func (it *Item) MergeExternalID(key, value string) bool {
	value = strings.TrimSpace(value)
	if key == "" || value == "" {
		return false
	}
	changed := false
	ids := it.ExternalIDsMap()
	if strings.TrimSpace(ids[key]) == "" {
		ids[key] = value
		it.SetExternalIDsMap(ids)
		changed = true
	}
	switch key {
	case "tmdb":
		if strings.TrimSpace(it.Str("tmdb_id")) == "" {
			it.Set("tmdb_id", value)
			changed = true
		}
	case "imdb":
		if strings.TrimSpace(it.Str("imdb_id")) == "" {
			it.Set("imdb_id", value)
			changed = true
		}
	case "tvdb":
		if strings.TrimSpace(it.Str("tvdb_id")) == "" {
			it.Set("tvdb_id", value)
			changed = true
		}
	}
	return changed
}

// RepairRequested 对应 repair 标记在场判定（repair_requested_at 非空）。
func (it *Item) RepairRequested() bool { return it.cols["repair_requested_at"] != nil }

// HasPoster 对应 _has_poster（任一海报通道非空即算有）。
func (it *Item) HasPoster() bool {
	return it.Str("poster_path") != "" || it.Str("primary_image_url") != ""
}

// HasBackdrop 对应 _has_backdrop。
func (it *Item) HasBackdrop() bool {
	return it.Str("backdrop_path") != "" || it.Str("backdrop_image_url") != ""
}

// ItemYear 对应 _item_year 的年份取值部分：production_year 优先，
// 否则 date_added 的年份。
func (it *Item) ItemYear() *int {
	if y := it.IntPtr("production_year"); y != nil && *y > 0 {
		return y
	}
	if t := it.TimePtr("date_added"); t != nil {
		y := t.Year()
		return &y
	}
	return nil
}

// marshalSortedJSON 对应 json.dumps(..., sort_keys=True,
// ensure_ascii=False, separators 默认)：Go map 序列化按 key 排序，
// 关 HTML 转义、分隔符与 Python 默认一致（", " / ": " 需要手工对齐
// —— Python 默认 separators 是 (', ', ': ')，Go 是 (',', ':')；
// 本仓 external_ids 的既有写入方含 Python，两边对拍以「解析后相等」
// 为准，字节差异在夹具归一化中说明）。
func marshalSortedJSON(v map[string]any) (string, error) {
	var sb strings.Builder
	enc := json.NewEncoder(&sb)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}

// valuesEqual 比较两个列值是否相等（时间按时刻比）。
func valuesEqual(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	switch av := a.(type) {
	case time.Time:
		bv, ok := b.(time.Time)
		return ok && av.Equal(bv)
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	case int64:
		switch bv := b.(type) {
		case int64:
			return av == bv
		case int:
			return av == int64(bv)
		case float64:
			return float64(av) == bv
		}
		return false
	case float64:
		switch bv := b.(type) {
		case float64:
			return av == bv
		case int64:
			return av == float64(bv)
		case int:
			return av == float64(bv)
		}
		return false
	}
	return false
}
