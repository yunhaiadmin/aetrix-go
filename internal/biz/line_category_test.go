package biz

import "testing"

// line_category 多大类声明（2026-12-30 国内移动直连）：
// 同一订阅「国际线路,国内直连」两条线路都下发；单值旧口径不变；
// 空声明（无有效订阅）不过滤。
func TestLineCategoryMatches(t *testing.T) {
	cases := []struct {
		declared, category string
		want               bool
	}{
		{"国际线路,国内直连", "国际线路", true},
		{"国际线路,国内直连", "国内直连", true},
		{"国际线路,国内直连", "国内线路", false},
		{"国际线路，国内直连", "国内直连", true},
		{"国际线路、国内直连", "国内直连", true},
		{" 国际线路 , 国内直连 ", "国内直连", true},
		{"国际线路", "国际线路", true},
		{"国际线路", "国内直连", false},
		{"", "国内直连", true},
		{"  ", "国际线路", true},
	}
	for _, c := range cases {
		if got := lineCategoryMatches(c.declared, c.category); got != c.want {
			t.Errorf("lineCategoryMatches(%q, %q) = %v, want %v", c.declared, c.category, got, c.want)
		}
	}
}
