package biz

import "testing"

// 线路权益分开（2026-12-30 用户追加定版）：单值语义——
// 国际版只含国际线路、移动直连版只含国内直连；多值声明
// （上一单生产改动）只取首段自动失效；空声明（无有效订阅）
// 不过滤。
func TestLineCategoryMatches(t *testing.T) {
	cases := []struct {
		declared, category string
		want               bool
	}{
		{"国际线路,国内直连", "国际线路", true},
		{"国际线路,国内直连", "国内直连", false},
		{"国内直连,国际线路", "国内直连", true},
		{"国内直连,国际线路", "国际线路", false},
		{"国际线路", "国际线路", true},
		{"国际线路", "国内直连", false},
		{"国内直连", "国内直连", true},
		{"国内直连", "国际线路", false},
		{"", "国内直连", true},
		{"  ", "国际线路", true},
	}
	for _, c := range cases {
		if got := lineCategoryMatches(c.declared, c.category); got != c.want {
			t.Errorf("lineCategoryMatches(%q, %q) = %v, want %v", c.declared, c.category, got, c.want)
		}
	}
}

func TestSingleLineCategory(t *testing.T) {
	cases := map[string]string{
		"国际线路,国内直连": "国际线路",
		"国内直连":      "国内直连",
		"":          defaultLineCategory,
		" ，国内直连":    "国内直连",
	}
	for in, want := range cases {
		if got := singleLineCategory(in); got != want {
			t.Errorf("singleLineCategory(%q) = %q, want %q", in, got, want)
		}
	}
}
