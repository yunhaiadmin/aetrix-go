package proto

import "testing"

// 线路权益分开：声明单值收敛（多值只取首段，存量多值自动失效）。
func TestSingleCategoryOf(t *testing.T) {
	cases := map[string]string{
		"国际线路,国内直连": "国际线路",
		"国内直连":       "国内直连",
		"":           lineGateDefaultCategory,
		" ，国内直连":     "国内直连",
	}
	for in, want := range cases {
		if got := singleCategoryOf(in); got != want {
			t.Errorf("singleCategoryOf(%q) = %q, want %q", in, got, want)
		}
	}
}
