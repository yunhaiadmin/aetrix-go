package envx

import (
	"encoding/json"
	"strings"
)

// TermList 解析 JSON 字符串数组（scan 口径）：空/非法回 nil，
// 过滤空串；全空时回 nil。
func TermList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var arr []string
	if err := json.Unmarshal([]byte(raw), &arr); err != nil {
		return nil
	}
	var out []string
	for _, t := range arr {
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}

// TermListEmpty 同 TermList，但 enrich 口径全空/空数组时回
// 空切片而非 nil（空/非法仍回 nil）。
func TermListEmpty(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var parsed []string
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil
	}
	out := []string{}
	for _, t := range parsed {
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}
