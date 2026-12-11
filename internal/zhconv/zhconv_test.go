package zhconv

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// TestOpenCCGoldenSamples 钉住与原 gocc（OpenCC t2s/s2t）的等价口径：
// 词组优先于单字、多候选取首选、词组表无命中才查单字表。
// 全量对拍（77,954 条输入：四表全部键 + CJK 基本区逐字 + 随机组合，
// 双向零不一致）在批 15a/16 施工时以 gocc 现行版生成金标准完成；
// 此处留代表性样本防回归。
func TestOpenCCGoldenSamples(t *testing.T) {
	cases := []struct{ in, t2s, s2t string }{
		{"乾坤", "乾坤", "乾坤"}, // 词组表命中，乾不转干
		{"乾隆", "乾隆", "乾隆"}, //
		{"干燥", "干燥", "乾燥"}, //
		{"干杯", "干杯", "乾杯"}, // STPhrases 词组
		{"头发", "头发", "頭髮"}, // 发->髮 词组
		{"髮絲", "发丝", "髮絲"}, //
		{"瞭解", "了解", "瞭解"}, // TSPhrases
		{"一目瞭然", "一目了然", "一目瞭然"},
		{"万岁", "万岁", "萬歲"},
		{"丑陋", "丑陋", "醜陋"},
		{"么麼", "幺麽", "麼麼"},
		{"繁體字", "繁体字", "繁體字"},
		{"简体字", "简体字", "簡體字"},
		{"「繁體」『簡體』", "「繁体」『简体』", "「繁體」『簡體』"},
		{"Hello 世界", "Hello 世界", "Hello 世界"},
		{"", "", ""},
		{"123abc", "123abc", "123abc"},
	}
	for _, c := range cases {
		if got := ToSimplified(c.in); got != c.t2s {
			t.Errorf("ToSimplified(%q) = %q, want %q", c.in, got, c.t2s)
		}
		if got := ToTraditional(c.in); got != c.s2t {
			t.Errorf("ToTraditional(%q) = %q, want %q", c.in, got, c.s2t)
		}
	}
}

// TestOpenCCAllKeysConvertEveryDictKey 全表覆盖：四张词典的每个键
// 单独转换必须等于其首选值经词组优先规则的结果——至少保证每个键
// 都被解析进表且转换不丢字（键长与值长可不同，只查非空与确定性）。
func TestOpenCCAllKeysConvertEveryDictKey(t *testing.T) {
	openCC()
	for name, conv := range map[string]*converter{"t2s": t2sConv, "s2t": s2tConv} {
		for _, d := range conv.dicts {
			for k := range d.m {
				out := conv.convert(k)
				if out == "" {
					t.Fatalf("%s: convert(%q) = empty", name, k)
				}
				if again := conv.convert(k); again != out {
					t.Fatalf("%s: convert(%q) nondeterministic: %q vs %q", name, k, out, again)
				}
			}
		}
	}
	// 表规模钉死，防数据文件被误改/截断。
	if got := len(t2sConv.dicts[0].m); got != 273 {
		t.Errorf("TSPhrases size = %d, want 273", got)
	}
	if got := len(t2sConv.dicts[1].m); got != 4189 {
		t.Errorf("TSCharacters size = %d, want 4189", got)
	}
	if got := len(s2tConv.dicts[0].m); got != 48932 {
		t.Errorf("STPhrases size = %d, want 48932", got)
	}
	if got := len(s2tConv.dicts[1].m); got != 3899 {
		t.Errorf("STCharacters size = %d, want 3899", got)
	}
}

// TestCharTablesMatchFormerGenTables 逐字表与原 tmdb gen 码表等价：
// 规模钉死 + 抽样 + 全表往返自洽（每键转换结果等于表内值）。
func TestCharTablesMatchFormerGenTables(t *testing.T) {
	charDicts()
	if got := len(charT2S); got != 4704 {
		t.Errorf("zh_t2s size = %d, want 4704", got)
	}
	if got := len(charS2T); got != 3909 {
		t.Errorf("zh_s2t size = %d, want 3909", got)
	}
	for k, v := range charT2S {
		if got := CharToSimplified(string(k)); got != string(v) {
			t.Fatalf("CharToSimplified(%q) = %q, want %q", k, got, v)
		}
	}
	for k, v := range charS2T {
		if got := CharToTraditional(string(k)); got != string(v) {
			t.Fatalf("CharToTraditional(%q) = %q, want %q", k, got, v)
		}
	}
	// 两套口径确实不同（防误把逐字表接到 OpenCC 调用方）：
	// 瞭 逐字表转了，OpenCC 单字表保留瞭（靠词组才转）。
	if got := CharToSimplified("瞭"); got != "了" {
		t.Errorf("CharToSimplified(瞭) = %q, want 了", got)
	}
	if got := ToSimplified("瞭"); got != "瞭" {
		t.Errorf("ToSimplified(瞭) = %q, want 瞭", got)
	}
}

func TestConvertInvalidUTF8(t *testing.T) {
	// 与 gocc 的 range 语义一致：非法字节输出 U+FFFD。
	in := "繁\xff體"
	want := "繁" + string(utf8.RuneError) + "体"
	if got := ToSimplified(in); got != want {
		t.Errorf("ToSimplified(%q) = %q, want %q", in, got, want)
	}
	if !strings.ContainsRune(CharToSimplified(in), utf8.RuneError) {
		t.Errorf("CharToSimplified(%q) should contain RuneError", in)
	}
}
