package missingepisodes

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// NormalizeMissingDetail 规范 detail 为 {季号: [集号升序]}；脏值丢弃对应条目。
func NormalizeMissingDetail(raw any) map[int][]int {
	out := map[int][]int{}
	if raw == nil {
		return out
	}
	// Go 侧内部形态：map[int][]int（与 JSON 解出的 map[string]any 同口径归一）。
	if m, ok := raw.(map[int][]int); ok {
		conv := map[string]any{}
		for k, v := range m {
			anyList := make([]any, len(v))
			for i, n := range v {
				anyList[i] = n
			}
			conv[strconv.Itoa(k)] = anyList
		}
		raw = conv
	}
	if s, ok := raw.(string); ok {
		var decoded any
		if err := json.Unmarshal([]byte(s), &decoded); err != nil {
			return out
		}
		raw = decoded
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return out
	}
	for key, eps := range m {
		season, err := strconv.Atoi(strings.TrimSpace(key))
		if err != nil || season < 0 {
			continue
		}
		list, ok := eps.([]any)
		if !ok {
			continue
		}
		nums := map[int]bool{}
		for _, ep := range list {
			n, ok := toInt(ep)
			if !ok || n <= 0 {
				continue
			}
			nums[n] = true
		}
		if len(nums) > 0 {
			sorted := make([]int, 0, len(nums))
			for n := range nums {
				sorted = append(sorted, n)
			}
			sort.Ints(sorted)
			out[season] = sorted
		}
	}
	return out
}

func toInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		return int(i), err == nil
	case string:
		i, err := strconv.Atoi(strings.TrimSpace(n))
		return i, err == nil
	}
	return 0, false
}

// sortedSeasons 返回季号升序。
func sortedSeasons(detail map[int][]int) []int {
	keys := make([]int, 0, len(detail))
	for k := range detail {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	return keys
}

// missingDetailJSONInner 把规范 detail 序列化为 {"1":[2,5]}（季号数值升序、
// 紧凑分隔符，与 Python missing_detail_to_json 逐字节同形）。
func missingDetailJSONInner(detail map[int][]int) string {
	norm := NormalizeMissingDetail(detail)
	var b strings.Builder
	b.WriteString("{")
	for i, sn := range sortedSeasons(norm) {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, "%q:[", strconv.Itoa(sn))
		for j, ep := range norm[sn] {
			if j > 0 {
				b.WriteString(",")
			}
			fmt.Fprintf(&b, "%d", ep)
		}
		b.WriteString("]")
	}
	b.WriteString("}")
	return b.String()
}

// MissingDetailToJSON 复刻 missing_detail_to_json。
func MissingDetailToJSON(detail map[int][]int) string {
	return missingDetailJSONInner(detail)
}

// MissingCount 复刻 missing_count。
func MissingCount(detail map[int][]int) int {
	n := 0
	for _, eps := range NormalizeMissingDetail(detail) {
		n += len(eps)
	}
	return n
}

// BuildRequestDetail 复刻 build_request_detail：求片行快照 JSON。
func BuildRequestDetail(seriesItemID int64, detail map[int][]int, checkedAt time.Time) string {
	norm := NormalizeMissingDetail(detail)
	count := 0
	for _, eps := range norm {
		count += len(eps)
	}
	return fmt.Sprintf(`{"series_item_id":%d,"missing":%s,"missing_count":%d,"checked_at":%q}`,
		seriesItemID, missingDetailJSONInner(norm), count,
		checkedAt.Format("2006-01-02T15:04:05"))
}

// ParseRequestDetail 复刻 parse_request_detail：脏值/空 → 空 dict。
func ParseRequestDetail(raw string) map[string]any {
	if strings.TrimSpace(raw) == "" {
		return map[string]any{}
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		return map[string]any{}
	}
	if data == nil {
		return map[string]any{}
	}
	return data
}

// SnapshotSeriesID 取求片快照里的 series_item_id（没有/脏值 → ok=false）。
func SnapshotSeriesID(raw string) (int64, bool) {
	v := ParseRequestDetail(raw)["series_item_id"]
	if v == nil {
		return 0, false
	}
	n, ok := toInt(v)
	if !ok {
		return 0, false
	}
	return int64(n), true
}

// ComputeMissing 复刻 compute_missing：应有 − 实有 → 规范缺集明细。
func ComputeMissing(expected map[int]map[int]bool, actual map[int]map[int]bool) map[int][]int {
	missing := map[int][]int{}
	for sn, eps := range expected {
		var lack []int
		for en := range eps {
			if !actual[sn][en] {
				lack = append(lack, en)
			}
		}
		if len(lack) > 0 {
			sort.Ints(lack)
			missing[sn] = lack
		}
	}
	return missing
}

// ParseAirDate 复刻 _parse_air_date：取前 10 字符按 %Y-%m-%d 解析。
func ParseAirDate(raw any) time.Time {
	if raw == nil {
		return time.Time{}
	}
	s := fmt.Sprint(raw)
	if len(s) < 10 {
		return time.Time{}
	}
	t, err := time.Parse("2006-01-02", s[:10])
	if err != nil {
		return time.Time{}
	}
	return t
}
