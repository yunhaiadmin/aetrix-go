package main

import (
	"encoding/json"
	"testing"
)

// TMDB external_ids.tvdb_id 是 JSON 数字（实测 /tv/91121 返回
// 367340），不是字符串；提取必须与 enrich/scan 的 mStr 同口径，
// 数字/字符串/json.Number 都认。2026-12-11 回填 --commit 因
// 只认 string 全军覆没（found=0、missing=7,826、写 0 行）。
func TestExtractTvdbID(t *testing.T) {
	cases := []struct {
		name string
		data map[string]any
		want string
	}{
		{
			name: "数字 float64（TMDB 实际形态）",
			data: map[string]any{"external_ids": map[string]any{"tvdb_id": float64(367340)}},
			want: "367340",
		},
		{
			name: "数字 int",
			data: map[string]any{"external_ids": map[string]any{"tvdb_id": 367340}},
			want: "367340",
		},
		{
			name: "数字 json.Number",
			data: map[string]any{"external_ids": map[string]any{"tvdb_id": json.Number("367340")}},
			want: "367340",
		},
		{
			name: "字符串去空格",
			data: map[string]any{"external_ids": map[string]any{"tvdb_id": " 367340 "}},
			want: "367340",
		},
		{
			name: "无 tvdb_id 键",
			data: map[string]any{"external_ids": map[string]any{"imdb_id": "tt0000001"}},
			want: "",
		},
		{
			name: "tvdb_id 为 null（无 TVDB 映射）",
			data: map[string]any{"external_ids": map[string]any{"tvdb_id": nil}},
			want: "",
		},
		{
			name: "无 external_ids",
			data: map[string]any{"id": float64(91121)},
			want: "",
		},
		{
			name: "data 为 nil",
			data: nil,
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractTvdbID(tc.data); got != tc.want {
				t.Fatalf("extractTvdbID(%v) = %q, want %q", tc.data, got, tc.want)
			}
		})
	}
}
