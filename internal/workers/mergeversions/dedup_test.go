package mergeversions

import "testing"

func TestNormalizeName(t *testing.T) {
	cases := map[string]string{
		"测试剧 (2024)":  "测试剧2024",
		"Test Show [2020": "testshow",
		"ＡＢＣ　１２３":      "abc123",
		"剧名（2019":       "剧名",
		"普通名":           "普通名",
	}
	for in, want := range cases {
		if got := NormalizeName(in); got != want {
			t.Errorf("NormalizeName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNormalizeNameLoose(t *testing.T) {
	env := func(string) string { return "" }
	if got := NormalizeNameLoose("测试剧 2024", env); got != "测试剧" {
		t.Errorf("loose year strip: %q", got)
	}
	if got := NormalizeNameLoose("我的剧", env); got != "我剧" {
		t.Errorf("loose particle strip: %q", got)
	}
}

func TestSeasonSuffixParts(t *testing.T) {
	type want struct {
		base    string
		season  int
		hasSeas bool
		kind    string
	}
	cases := map[string]want{
		"折叠剧第二季":   {"折叠剧", 2, true, "explicit"},
		"折叠剧 第十季":  {"折叠剧", 10, true, "explicit"},
		"Show Season 3": {"Show", 3, true, "explicit"},
		"Show.S02":       {"Show.", 2, true, "explicit"},
		// 空格先被整体剥除，"Show S02" 变 "ShowS02"：S 前是
		// 字母、SXX 后顾不命中，落尾数 digit 路径（与 Python 同）。
		"Show S02": {"ShowS02", 2, true, "digit"},
		"剧名2":           {"剧名2", 2, true, "digit"},
		"普通剧名":         {"普通剧名", 0, false, ""},
		"动画剧动画版":       {"动画剧", 0, false, ""},
	}
	for in, w := range cases {
		base, season, kind := seasonSuffixParts(in)
		if base != w.base || kind != w.kind {
			t.Errorf("seasonSuffixParts(%q) = (%q, %v, %q), want base=%q kind=%q",
				in, base, season, kind, w.base, w.kind)
			continue
		}
		if w.hasSeas && (season == nil || *season != w.season) {
			t.Errorf("seasonSuffixParts(%q) season = %v, want %d", in, season, w.season)
		}
		if !w.hasSeas && season != nil {
			t.Errorf("seasonSuffixParts(%q) season = %v, want nil", in, *season)
		}
	}
}

func TestCNNumber(t *testing.T) {
	for in, want := range map[string]int{
		"一": 1, "九": 9, "十": 10, "十二": 12, "二十": 20, "二十三": 23, "５": 5,
	} {
		got := cnNumber(in)
		if got == nil || *got != want {
			t.Errorf("cnNumber(%q) = %v, want %d", in, got, want)
		}
	}
	if got := cnNumber("百二"); got != nil {
		t.Errorf("cnNumber(百二) = %v, want nil", *got)
	}
}
