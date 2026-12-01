package enrich

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
)

// TMDB/多源载荷（map[string]any）的取值小工具，与 Python dict.get +
// 类型宽容同口径。

func mStr(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	switch v := m[key].(type) {
	case string:
		return v
	case float64:
		if v == float64(int64(v)) {
			return strconv.FormatInt(int64(v), 10)
		}
		return strconv.FormatFloat(v, 'f', -1, 64)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	}
	return ""
}

func mMap(m map[string]any, key string) map[string]any {
	if m == nil {
		return nil
	}
	v, _ := m[key].(map[string]any)
	return v
}

func mList(m map[string]any, key string) []any {
	if m == nil {
		return nil
	}
	v, _ := m[key].([]any)
	return v
}

// mFloat 取数值（不存在/非数值返回 nil），对应 Python 的真值前检查。
func mFloat(m map[string]any, key string) *float64 {
	if m == nil {
		return nil
	}
	switch v := m[key].(type) {
	case json.Number:
		if f, err := v.Float64(); err == nil {
			return &f
		}
		return nil
	case float64:
		return &v
	case int:
		f := float64(v)
		return &f
	case int64:
		f := float64(v)
		return &f
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			return &f
		}
	}
	return nil
}

// idStr 把 TMDB 编号归一为字符串（JSON 数字 123 → "123"）。
func idStr(v any) string {
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	}
	return ""
}

func round1(f float64) float64 { return math.Round(f*10) / 10 }

// cleanID 身份值归一（identify_two_stage._clean_identity）：
// None/纯空白 → ""；其余 strip 后返回。
func cleanID(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(t)
	default:
		return strings.TrimSpace(idStr(v))
	}
}

// firstIdentity 按优先序取第一个非空身份（_first_identity）。
func firstIdentity(values ...any) string {
	for _, v := range values {
		if s := cleanID(v); s != "" {
			return s
		}
	}
	return ""
}

func strSlice(v any) []string {
	list, _ := v.([]any)
	var out []string
	for _, e := range list {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func anyInt(v any) *int {
	switch t := v.(type) {
	case int:
		return &t
	case int64:
		i := int(t)
		return &i
	case float64:
		i := int(t)
		return &i
	case string:
		s := strings.TrimSpace(t)
		if len(s) > 4 {
			s = s[:4]
		}
		if n, err := strconv.Atoi(s); err == nil {
			return &n
		}
	}
	return nil
}

// itemKind 把 item_type 归一为四类（其余 ""），与 _enrich_fetch_pre 口径一致。
func itemKind(t string) string {
	switch t {
	case "series", "season", "episode", "movie":
		return t
	}
	return ""
}

// yearFromAny 把 any 形态的年份（int/float/数字串）转 *int。
func yearFromAny(v any) *int {
	if v == nil {
		return nil
	}
	switch t := v.(type) {
	case int:
		return &t
	case int64:
		n := int(t)
		return &n
	case float64:
		n := int(t)
		return &n
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(t))
		if err != nil {
			return nil
		}
		return &n
	}
	return nil
}

// anyFloatVal 把 any 形态的评分转 *float64。
func anyFloatVal(v any) *float64 {
	switch t := v.(type) {
	case json.Number:
		if f, err := t.Float64(); err == nil {
			return &f
		}
		return nil
	case float64:
		return &t
	case float32:
		f := float64(t)
		return &f
	case int:
		f := float64(t)
		return &f
	case int64:
		f := float64(t)
		return &f
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		if err != nil {
			return nil
		}
		return &f
	}
	return nil
}
