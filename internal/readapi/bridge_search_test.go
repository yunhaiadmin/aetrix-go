package readapi

import (
	"reflect"
	"testing"
)

// normalizeSearchTypes 对齐 search_api 两端点的 IncludeItemTypes
// 口径：逗号拆分 → strip → lower → 丢空 → type_map 映射
// （movie/series/episode/season 恒等，其余原样透传小写形）。
func TestNormalizeSearchTypes(t *testing.T) {
	cases := []struct {
		raw  string
		want []string
	}{
		{"", nil},
		{"Movie", []string{"movie"}},
		{"Movie, episode ,, Series", []string{"movie", "episode", "series"}},
		{"Season", []string{"season"}},
		{"MusicVideo", []string{"musicvideo"}}, // 未知类型透传（查无此类型 → 空结果，与 Python 一致）
		{" , ", nil},
	}
	for _, c := range cases {
		if got := normalizeSearchTypes(c.raw); !reflect.DeepEqual(got, c.want) {
			t.Fatalf("normalizeSearchTypes(%q) = %v, want %v", c.raw, got, c.want)
		}
	}
}
